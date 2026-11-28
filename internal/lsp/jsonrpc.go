package lsp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	maxFrameSize   = 16 * 1024 * 1024 // 16 MiB
	maxHeaderLines = 64
)

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("lsp rpc error %d: %s", e.Code, e.Message)
}

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcResult struct {
	raw json.RawMessage
	err error
}

type rpcConn struct {
	w              io.WriteCloser
	r              *bufio.Reader
	rc             io.Closer
	closeROnce     sync.Once
	writeMu        sync.Mutex // guards writes to w
	pendingMu      sync.Mutex // guards pending and closed
	pending        map[int64]chan rpcResult
	closed         bool
	nextID         atomic.Int64
	done           chan struct{}
	handlerWG      sync.WaitGroup
	onNotification func(method string, params json.RawMessage)
	onRequest      func(method string, params json.RawMessage) (any, *rpcError)
}

func newRPCConn(
	r io.Reader,
	w io.WriteCloser,
	onNotification func(method string, params json.RawMessage),
	onRequest func(method string, params json.RawMessage) (any, *rpcError),
) *rpcConn {
	rc, _ := r.(io.Closer)
	c := &rpcConn{
		w:              w,
		r:              bufio.NewReaderSize(r, 64*1024),
		rc:             rc,
		pending:        make(map[int64]chan rpcResult),
		done:           make(chan struct{}),
		onNotification: onNotification,
		onRequest:      onRequest,
	}
	go c.readLoop()
	return c
}

func (c *rpcConn) closeReader() error {
	var err error
	c.closeROnce.Do(func() {
		if c.rc != nil {
			err = c.rc.Close()
		}
	})
	return err
}

func (c *rpcConn) Call(ctx context.Context, method string, params any, out any) error {
	id := c.nextID.Add(1)
	idRaw := json.RawMessage(strconv.FormatInt(id, 10))

	var paramsRaw json.RawMessage
	if params != nil {
		encoded, err := json.Marshal(params)
		if err != nil {
			return fmt.Errorf("marshal params for %s: %w", method, err)
		}
		paramsRaw = encoded
	}

	ch := make(chan rpcResult, 1)
	c.pendingMu.Lock()
	if c.closed {
		c.pendingMu.Unlock()
		return errors.New("lsp connection closed")
	}
	c.pending[id] = ch
	c.pendingMu.Unlock()

	msg := rpcMessage{
		JSONRPC: "2.0",
		ID:      idRaw,
		Method:  method,
		Params:  paramsRaw,
	}
	if err := c.send(msg); err != nil {
		c.deletePending(id)
		return fmt.Errorf("send %s: %w", method, err)
	}

	select {
	case res := <-ch:
		if res.err != nil {
			return res.err
		}
		if out != nil && len(res.raw) > 0 && string(bytes.TrimSpace(res.raw)) != "null" {
			if err := json.Unmarshal(res.raw, out); err != nil {
				return fmt.Errorf("decode %s result: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		c.deletePending(id)
		return ctx.Err()
	case <-c.done:
		select {
		case res := <-ch:
			if res.err != nil {
				return res.err
			}
			if out != nil && len(res.raw) > 0 && string(bytes.TrimSpace(res.raw)) != "null" {
				if err := json.Unmarshal(res.raw, out); err != nil {
					return fmt.Errorf("decode %s result: %w", method, err)
				}
			}
			return nil
		default:
		}
		c.deletePending(id)
		return errors.New("lsp connection terminated")
	}
}

func (c *rpcConn) Notify(method string, params any) error {
	var paramsRaw json.RawMessage
	if params != nil {
		encoded, err := json.Marshal(params)
		if err != nil {
			return fmt.Errorf("marshal notification %s: %w", method, err)
		}
		paramsRaw = encoded
	}
	msg := rpcMessage{
		JSONRPC: "2.0",
		Method:  method,
		Params:  paramsRaw,
	}
	return c.send(msg)
}

func (c *rpcConn) Close() error {
	c.pendingMu.Lock()
	alreadyClosed := c.closed
	c.closed = true
	c.pendingMu.Unlock()
	if alreadyClosed {
		return nil
	}
	return c.w.Close()
}

func (c *rpcConn) deletePending(id int64) {
	c.pendingMu.Lock()
	delete(c.pending, id)
	c.pendingMu.Unlock()
}

func (c *rpcConn) send(msg rpcMessage) error {
	payload, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("marshal json-rpc frame: %w", err)
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return writeFrame(c.w, payload)
}

func (c *rpcConn) readLoop() {
	defer func() {
		_ = c.closeReader()
		c.failAllPending(errors.New("lsp connection closed"))
		close(c.done)
	}()

	for {
		body, err := readFrame(c.r, maxFrameSize)
		if err != nil {
			return
		}
		var msg rpcMessage
		if unmarshalErr := json.Unmarshal(body, &msg); unmarshalErr != nil {
			continue
		}

		hasID := len(bytes.TrimSpace(msg.ID)) > 0 && string(bytes.TrimSpace(msg.ID)) != "null"
		switch {
		case msg.Method == "" && hasID:
			c.handleResponse(msg)
		case msg.Method != "" && hasID:
			c.handleServerRequest(msg)
		case msg.Method != "":
			if c.onNotification != nil {
				c.onNotification(msg.Method, msg.Params)
			}
		}
	}
}

func (c *rpcConn) handleResponse(msg rpcMessage) {
	id, err := parseNumericID(msg.ID)
	if err != nil {
		return
	}
	c.pendingMu.Lock()
	ch, ok := c.pending[id]
	if ok {
		delete(c.pending, id)
	}
	c.pendingMu.Unlock()
	if !ok {
		return
	}
	if msg.Error != nil {
		ch <- rpcResult{err: msg.Error}
		return
	}
	ch <- rpcResult{raw: msg.Result}
}

func (c *rpcConn) handleServerRequest(msg rpcMessage) {
	c.handlerWG.Add(1)
	go func() {
		defer c.handlerWG.Done()
		var result any
		var rpcErr *rpcError
		if c.onRequest != nil {
			result, rpcErr = c.onRequest(msg.Method, msg.Params)
		}
		reply := rpcMessage{
			JSONRPC: "2.0",
			ID:      msg.ID,
			Error:   rpcErr,
		}
		if rpcErr == nil {
			if result == nil {
				reply.Result = json.RawMessage("null")
			} else {
				encoded, err := json.Marshal(result)
				if err != nil {
					reply.Error = &rpcError{Code: -32603, Message: err.Error()}
				} else {
					reply.Result = encoded
				}
			}
		}
		_ = c.send(reply)
	}()
}

func (c *rpcConn) failAllPending(err error) {
	c.pendingMu.Lock()
	c.closed = true
	pending := c.pending
	c.pending = make(map[int64]chan rpcResult)
	c.pendingMu.Unlock()

	for _, ch := range pending {
		select {
		case ch <- rpcResult{err: err}:
		default:
		}
	}
}

func parseNumericID(raw json.RawMessage) (int64, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return 0, errors.New("empty id")
	}
	if id, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		return id, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strconv.ParseInt(s, 10, 64)
	}
	return 0, fmt.Errorf("non-numeric rpc id %q", trimmed)
}

func writeFrame(w io.Writer, payload []byte) error {
	var buf bytes.Buffer
	buf.Grow(len(payload) + 32)
	fmt.Fprintf(&buf, "Content-Length: %d\r\n\r\n", len(payload))
	buf.Write(payload)
	_, err := w.Write(buf.Bytes())
	return err
}

func readFrame(r *bufio.Reader, maxBytes int) ([]byte, error) {
	contentLength := -1
	headerCount := 0

	for {
		line, err := r.ReadString('\n')
		if err != nil {
			if errors.Is(err, io.EOF) && headerCount == 0 && line == "" {
				return nil, io.EOF
			}
			return nil, fmt.Errorf("read lsp header: %w", err)
		}
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" {
			if headerCount == 0 {
				continue
			}
			break
		}
		headerCount++
		if headerCount > maxHeaderLines {
			return nil, errors.New("too many lsp header lines")
		}
		colon := strings.IndexByte(trimmed, ':')
		if colon <= 0 {
			return nil, fmt.Errorf("malformed lsp header %q", trimmed)
		}
		name := strings.ToLower(strings.TrimSpace(trimmed[:colon]))
		val := strings.TrimSpace(trimmed[colon+1:])
		if name == "content-length" {
			n, parseErr := strconv.Atoi(val)
			if parseErr != nil || n < 0 {
				return nil, fmt.Errorf("invalid Content-Length %q", val)
			}
			contentLength = n
		}
	}

	if contentLength < 0 {
		return nil, errors.New("missing Content-Length header")
	}
	if contentLength > maxBytes {
		return nil, fmt.Errorf("lsp frame size %d exceeds limit %d", contentLength, maxBytes)
	}
	body := make([]byte, contentLength)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, fmt.Errorf("read lsp frame body: %w", err)
	}
	return body, nil
}
