package execmgr

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"

	"gosuda.org/webjjonku/internal/platform"
)

type stdinWriter interface {
	io.WriteCloser
	SetWriteDeadline(time.Time) error
}

type session struct {
	id            int
	ownerChatID   string
	cmdStr        string
	workdir       string
	shellName     string
	rawOnly       bool
	startedAt     time.Time
	pg            *platform.ProcessGroup
	buf           *PendingBuffer
	stdinW        stdinWriter
	stdinBlocking bool
	stdinTasks    sync.WaitGroup
	pipeR         *os.File
	sessCancel    context.CancelFunc
	exitedCh      chan struct{}
	eofCh         chan struct{}
	escCancel     chan struct{}
	escDone       chan struct{}

	mu              sync.Mutex
	lastActivity    time.Time
	inUse           int
	exited          bool
	exitCode        int
	exitedAt        time.Time
	stdinErr        error
	escStarted      bool
	interrupted     bool
	finalized       bool
	stdinCloseOnce  sync.Once
	pipeCloseOnce   sync.Once
	pgCloseOnce     sync.Once
	escCancelOnce   sync.Once
	stdinWriteGuard chan struct{}
}

func (s *session) readOutputLoop() {
	defer func() {
		s.buf.CloseEOF()
		close(s.eofCh)
	}()

	chunk := make([]byte, readChunkSize)
	for {
		n, err := s.pipeR.Read(chunk)
		if n > 0 {
			_, _ = s.buf.Write(chunk[:n])
			s.touchActivity()
		}
		if err != nil {
			return
		}
	}
}

func (s *session) waitLoop(cmd *exec.Cmd) {
	err := cmd.Wait()
	code := exitCodeFromError(err)

	s.mu.Lock()
	s.exited = true
	s.exitCode = code
	s.exitedAt = time.Now()
	s.mu.Unlock()

	close(s.exitedCh)
}

func (s *session) touchActivity() {
	s.mu.Lock()
	s.lastActivity = time.Now()
	s.mu.Unlock()
}

func (s *session) beginUse() {
	s.mu.Lock()
	s.inUse++
	s.lastActivity = time.Now()
	s.mu.Unlock()
}

func (s *session) endUse() {
	s.mu.Lock()
	if s.inUse > 0 {
		s.inUse--
	}
	s.lastActivity = time.Now()
	s.mu.Unlock()
}

func (s *session) isExited() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exited
}

func (s *session) markInterrupted() {
	s.mu.Lock()
	s.interrupted = true
	s.mu.Unlock()
}

func (s *session) isInterrupted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.interrupted
}

func (s *session) claimFinalize() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.finalized {
		return false
	}
	s.finalized = true
	return true
}

func (s *session) getExitCode() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exitCode
}

func (s *session) evictionState() (exited bool, exitedAt time.Time, inUse int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exited, s.exitedAt, s.inUse
}

func (s *session) isIdleExpired(now time.Time, idleTimeout time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inUse > 0 {
		return false
	}
	return now.Sub(s.lastActivity) >= idleTimeout
}

func (s *session) info() SessionInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	info := SessionInfo{
		SessionID:    s.id,
		OwnerChatID:  s.ownerChatID,
		Cmd:          s.cmdStr,
		Workdir:      s.workdir,
		Shell:        s.shellName,
		PID:          s.pg.PID(),
		StartedAt:    s.startedAt,
		LastActivity: s.lastActivity,
		Exited:       s.exited,
	}
	if s.exited {
		code := s.exitCode
		info.ExitCode = &code
	}
	return info
}

func (s *session) initStdinWriter() error {
	s.stdinWriteGuard = make(chan struct{}, 1)
	if err := s.stdinW.SetWriteDeadline(time.Time{}); !errors.Is(err, os.ErrNoDeadline) {
		return err
	}
	s.stdinBlocking = true
	return nil
}

func (s *session) writeStdin(ctx context.Context, data string) error {
	s.mu.Lock()
	if s.stdinWriteGuard == nil && s.stdinErr == nil {
		s.stdinErr = s.initStdinWriter()
	}
	guard, stdinErr := s.stdinWriteGuard, s.stdinErr
	s.mu.Unlock()
	if stdinErr != nil {
		return stdinErr
	}

	select {
	case guard <- struct{}{}:
		defer func() { <-guard }()
	case <-ctx.Done():
		return ctx.Err()
	case <-s.exitedCh:
		return io.ErrClosedPipe
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.stdinBlocking {
		return s.writeBlockingStdin(ctx, data)
	}
	if ctx.Done() == nil {
		return s.deliverStdin(data)
	}
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = s.stdinW.SetWriteDeadline(time.Now())
		close(done)
	})
	err := s.deliverStdin(data)
	if !stop() {
		<-done
		_ = s.stdinW.SetWriteDeadline(time.Time{})
		return ctx.Err()
	}
	return err
}

func (s *session) deliverStdin(data string) error {
	n, err := io.WriteString(s.stdinW, data)
	if err == nil && n != len(data) {
		return io.ErrShortWrite
	}
	return err
}

func (s *session) writeBlockingStdin(ctx context.Context, data string) error {
	s.mu.Lock()
	if s.stdinErr != nil || s.exited {
		s.mu.Unlock()
		return io.ErrClosedPipe
	}
	result := make(chan error, 1)
	s.stdinTasks.Go(func() {
		if err := ctx.Err(); err != nil {
			result <- err
			return
		}
		result <- s.deliverStdin(data)
	})
	s.mu.Unlock()

	var interrupted error
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		interrupted = ctx.Err()
	case <-s.exitedCh:
		interrupted = io.ErrClosedPipe
	}
	select {
	case err := <-result:
		return err
	default:
		s.closeStdin()
		return interrupted
	}
}

func (s *session) closeStdin() {
	s.stdinCloseOnce.Do(func() {
		s.mu.Lock()
		s.stdinErr = io.ErrClosedPipe
		blocking := s.stdinBlocking
		s.mu.Unlock()

		closeWriter := func() { _ = s.stdinW.Close() }
		if blocking {
			s.stdinTasks.Go(closeWriter)
		} else {
			closeWriter()
		}
	})
}

func (s *session) startEscalationTimer(grace time.Duration) {
	s.mu.Lock()
	if s.escStarted || s.exited {
		s.mu.Unlock()
		return
	}
	s.escStarted = true
	done := make(chan struct{})
	s.escDone = done
	s.mu.Unlock()

	go func() {
		defer close(done)
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-s.exitedCh:
			_ = s.pg.Kill()
		case <-s.escCancel:
		case <-timer.C:
			_ = s.pg.Kill()
		}
	}()
}

func (s *session) terminateAndClose() {
	if !s.isExited() {
		_ = s.pg.Kill()
		<-s.exitedCh
	}
	s.closeResources()
}

func (s *session) closeResources() {
	s.escCancelOnce.Do(func() {
		close(s.escCancel)
	})
	s.closeStdin()
	s.mu.Lock()
	escDone := s.escDone
	s.mu.Unlock()

	if escDone != nil {
		<-escDone
	}

	s.pipeCloseOnce.Do(func() {
		_ = s.pipeR.Close()
	})
	<-s.eofCh

	s.sessCancel()
	s.pgCloseOnce.Do(func() {
		_ = s.pg.Close()
	})
	s.stdinTasks.Wait()
}

func waitForExitOrYield(ctx context.Context, exitedCh <-chan struct{}, yield time.Duration) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	select {
	case <-exitedCh:
		return true, nil
	default:
	}

	timer := time.NewTimer(yield)
	defer timer.Stop()

	select {
	case <-exitedCh:
		return true, nil
	case <-timer.C:
		select {
		case <-exitedCh:
			return true, nil
		default:
			return false, nil
		}
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

func waitForEOFGrace(stopCh <-chan struct{}, eofCh <-chan struct{}, grace time.Duration) {
	select {
	case <-eofCh:
		return
	default:
	}

	timer := time.NewTimer(grace)
	defer timer.Stop()

	select {
	case <-eofCh:
	case <-timer.C:
	case <-stopCh:
	}
}
