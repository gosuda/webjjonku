package hub

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"gosuda.org/webjjonku/internal/workspace"
)

func (h *Hub) acceptIPCLoop() {
	defer h.wg.Done()
	for {
		conn, err := h.ipcLn.Accept()
		if err != nil {
			if h.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		h.wg.Add(1)
		go func(c net.Conn) {
			defer h.wg.Done()
			h.handleIPCConn(c)
		}(conn)
	}
}

func (h *Hub) handleIPCConn(conn net.Conn) {
	defer conn.Close()
	stop := context.AfterFunc(h.ctx, func() { _ = conn.Close() })
	defer stop()

	reader := bufio.NewReaderSize(conn, 64*1024)
	line, err := readLineLimited(reader)
	if err != nil {
		return
	}

	var req Request
	if err := json.Unmarshal(line, &req); err != nil {
		_ = writeIPCMessage(conn, Message{Type: MsgTypeError, Error: "invalid request json"})
		return
	}
	if subtle.ConstantTimeCompare([]byte(req.Token), []byte(h.ipcToken)) != 1 {
		_ = writeIPCMessage(conn, Message{Type: MsgTypeError, Error: "unauthorized ipc token"})
		return
	}

	var actionErr error
	switch req.Action {
	case ActionAttach:
		h.handleAttach(conn, reader, req.Attach)
		return
	case ActionStatus, ActionShutdown:
	case ActionRotateKeys:
		_, _, _, actionErr = h.authEngine.RotateKeys()
	case ActionRevokeAll:
		actionErr = h.authEngine.RevokeAll()
	case ActionConfigPatch:
		actionErr = h.applyConfigPatch(req.ConfigPatch)
	default:
		actionErr = errors.New("unknown action: " + req.Action)
	}
	if actionErr != nil {
		_ = writeIPCMessage(conn, Message{Type: MsgTypeError, Error: actionErr.Error()})
		return
	}
	st := h.Status()
	_ = writeIPCMessage(conn, Message{Type: MsgTypeOK, Status: &st})
	if req.Action == ActionShutdown {
		go h.cancel()
	}
}

func (h *Hub) handleAttach(conn net.Conn, reader *bufio.Reader, req *AttachRequest) {
	if req == nil || strings.TrimSpace(req.Root) == "" {
		_ = writeIPCMessage(conn, Message{Type: MsgTypeError, Error: "attach root is required"})
		return
	}

	mt, err := h.runtime.AttachMount(h.ctx, workspace.Mount{
		Alias:    req.Alias,
		Root:     req.Root,
		Env:      req.Env,
		GitName:  req.GitName,
		GitEmail: req.GitEmail,
	})
	if err != nil {
		_ = writeIPCMessage(conn, Message{Type: MsgTypeError, Error: err.Error()})
		return
	}

	sub := h.registerAttacher()
	defer h.detachAttacher(sub, mt)

	h.broadcastMountLifecycle("attach", "attached", mt)

	st := h.Status()
	if err := writeIPCMessage(conn, Message{
		Type:    MsgTypeOK,
		MountID: mt.ID,
		Alias:   mt.Alias,
		Root:    mt.Root,
		Status:  &st,
	}); err != nil {
		return
	}

	h.serveAttacher(conn, reader, sub)
}

func (h *Hub) detachAttacher(sub *subscriber, mt workspace.Mount) {
	h.unregisterAttacher(sub.id)
	if err := h.runtime.DetachMount(h.ctx, mt.ID); err != nil {
		h.logger.Warn().Err(err).Msg("failed to detach workspace mount")
	}
	h.broadcastMountLifecycle("detach", "detached", mt)
}

func (h *Hub) broadcastMountLifecycle(kind, verb string, mt workspace.Mount) {
	h.broadcast(Event{
		Time:        time.Now().UTC(),
		Level:       "info",
		Kind:        kind,
		Workspace:   mt.Root,
		TargetPath:  mt.Root,
		TargetExtra: mt.Alias,
		Summary:     fmt.Sprintf("%s [%s] %s", verb, mt.Alias, mt.Root),
	})
}

func (h *Hub) serveAttacher(conn net.Conn, reader *bufio.Reader, sub *subscriber) {
	// Detect client disconnect (Ctrl-C / terminal closed / SIGKILL -> kernel socket EOF).
	peerClosed := make(chan struct{})
	go func() {
		defer close(peerClosed)
		buf := make([]byte, 256)
		for {
			if _, err := reader.Read(buf); err != nil {
				return
			}
		}
	}()

	for {
		select {
		case <-peerClosed:
			return
		case <-h.ctx.Done():
			return
		case <-sub.done:
			return
		case msg := <-sub.ch:
			if err := writeIPCMessage(conn, msg); err != nil {
				return
			}
		}
	}
}

func (h *Hub) registerAttacher() *subscriber {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.idleTimer != nil {
		h.idleTimer.Stop()
		h.idleTimer = nil
	}
	h.nextSubID++
	sub := &subscriber{
		id:   h.nextSubID,
		ch:   make(chan Message, 128),
		done: make(chan struct{}),
	}
	h.subs[sub.id] = sub
	h.attachers++
	h.hadAttach = true
	return sub
}

func (h *Hub) unregisterAttacher(id uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if sub, ok := h.subs[id]; ok {
		delete(h.subs, id)
		close(sub.done)
	}
	if h.attachers > 0 {
		h.attachers--
	}
	if !h.keepHub && h.hadAttach && h.attachers == 0 && !h.closed {
		if h.idleTimer != nil {
			h.idleTimer.Stop()
		}
		h.idleTimer = time.AfterFunc(h.idleTimeout, func() {
			h.mu.Lock()
			shouldStop := !h.keepHub && h.attachers == 0 && !h.closed
			h.mu.Unlock()
			if shouldStop {
				h.cancel()
			}
		})
	}
}

func readLineLimited(r *bufio.Reader) ([]byte, error) {
	var out []byte
	for {
		frag, isPrefix, err := r.ReadLine()
		if err != nil {
			return nil, err
		}
		out = append(out, frag...)
		if len(out) > maxIPCMessageBytes {
			return nil, errors.New("ipc message exceeds size limit")
		}
		if !isPrefix {
			return out, nil
		}
	}
}

func writeIPCMessage[T Request | Message](w io.Writer, msg T) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	_, err = w.Write(data)
	return err
}
