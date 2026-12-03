// Package maintenance implements the private local operator socket that takes
// an authorized Linux guest offline for a deliberate replacement and reattaches
// it afterwards. It is not the SSH-reachable control bridge: the socket sits in
// the private state directory with 0600 permissions, it speaks its own
// two-action protocol, and a request may not name a disk, operation, manifest
// or receipt. The daemon resolves those from its own durable state.
package maintenance

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/transport"
)

const (
	// Version is the local maintenance protocol version.
	Version = 1
	// Protocol marks both directions so a control-bridge client can never
	// decode a maintenance reply, and vice versa.
	Protocol = "yesi-maintenance-v1"
	// SocketName is the socket file name inside the private state directory.
	SocketName = "maintenance.sock"
	// MaxRequestBytes and MaxReplyBytes bound one local exchange.
	MaxRequestBytes = 4 << 10
	MaxReplyBytes   = 16 << 10
	// ActionTimeout bounds one action on both ends; a replacement guest may
	// need to boot and reimport the exact export before it reports ready.
	ActionTimeout = 10 * time.Minute
	// requestReadTimeout bounds a client that connects and sends nothing.
	requestReadTimeout = 2 * time.Second
)

type Action string

const (
	Stop     Action = "stop"
	Reattach Action = "reattach"
)

func (a Action) valid() bool { return a == Stop || a == Reattach }

// Request carries only the action. A caller cannot supply a receipt, artifact,
// disk, operation or path.
type Request struct {
	Protocol string `json:"protocol"`
	Version  int    `json:"version"`
	Action   Action `json:"action"`
}

// Reply reports the exact confirmed receipt the action resolved. It never
// carries a disk path, artifact location or raw adapter error.
type Reply struct {
	Protocol string            `json:"protocol"`
	Version  int               `json:"version"`
	OK       bool              `json:"ok"`
	Problem  *contract.Problem `json:"problem,omitempty"`
	Receipt  *contract.Receipt `json:"receipt,omitempty"`
}

// Runtime is the daemon-side seam, implemented by the installed controller. It
// must resolve the exact confirmed generation from trusted state, refuse a
// non-idle deployment queue or a busy worker, and never replay an operation.
type Runtime interface {
	PlannedStop(context.Context) (contract.Receipt, error)
	PlannedReattach(context.Context) (contract.Receipt, error)
}

// Listen creates the private maintenance socket. Only a stale socket may be
// replaced, and only the service identity can open the result.
func Listen(stateDir string) (*net.UnixListener, error) {
	if !filepath.IsAbs(stateDir) || filepath.Clean(stateDir) != stateDir {
		return nil, fmt.Errorf("state directory must be a clean absolute path")
	}
	info, err := os.Lstat(stateDir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, fmt.Errorf("state directory must be a private directory")
	}
	path := filepath.Join(stateDir, SocketName)
	if len(path) >= 104 {
		return nil, fmt.Errorf("state path is too long for the local maintenance socket")
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("refusing to replace a non-socket maintenance path")
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0600); err != nil {
		_ = listener.Close()
		return nil, err
	}
	return listener, nil
}

// Serve handles one bounded action per connection until cancellation. A second
// action is refused rather than queued, so two operators cannot interleave a
// stop and a reattach.
func Serve(ctx context.Context, listener net.Listener, runtime Runtime) error {
	var (
		mu     sync.Mutex
		conns  = map[net.Conn]bool{}
		action sync.Mutex
		wg     sync.WaitGroup
	)
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = listener.Close()
			mu.Lock()
			for c := range conns {
				_ = c.Close()
			}
			mu.Unlock()
		case <-done:
		}
	}()
	defer func() {
		close(done)
		mu.Lock()
		for c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
		wg.Wait()
	}()
	for {
		c, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		mu.Lock()
		if ctx.Err() != nil {
			mu.Unlock()
			_ = c.Close()
			return nil
		}
		conns[c] = true
		mu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { mu.Lock(); delete(conns, c); mu.Unlock(); _ = c.Close() }()
			handle(ctx, c, runtime, &action)
		}()
	}
}

func handle(ctx context.Context, c net.Conn, runtime Runtime, action *sync.Mutex) {
	_ = c.SetReadDeadline(time.Now().Add(requestReadTimeout))
	req, err := readRequest(c)
	if err != nil {
		_ = c.SetWriteDeadline(time.Now().Add(requestReadTimeout))
		writeReply(c, failure(contract.InvalidRequest, "invalid local maintenance request"))
		return
	}
	reply := perform(ctx, runtime, action, req)
	_ = c.SetWriteDeadline(time.Now().Add(requestReadTimeout))
	writeReply(c, reply)
}

func perform(parent context.Context, runtime Runtime, action *sync.Mutex, req Request) Reply {
	if req.Protocol != Protocol || req.Version != Version || !req.Action.valid() {
		return failure(contract.InvalidRequest, "unsupported local maintenance action")
	}
	if !action.TryLock() {
		return failure(contract.Blocked, "another local maintenance action is in progress")
	}
	defer action.Unlock()
	ctx, cancel := context.WithTimeout(parent, ActionTimeout)
	defer cancel()
	var (
		receipt contract.Receipt
		err     error
	)
	switch req.Action {
	case Stop:
		receipt, err = runtime.PlannedStop(ctx)
	case Reattach:
		receipt, err = runtime.PlannedReattach(ctx)
	}
	if err != nil {
		return failureFrom(err)
	}
	return Reply{Protocol: Protocol, Version: Version, OK: true, Receipt: &receipt}
}

func failure(reason contract.Reason, message string) Reply {
	return Reply{Protocol: Protocol, Version: Version, Problem: &contract.Problem{Reason: reason, Message: message}}
}

// failureFrom keeps adapter detail off the wire; the controller already
// reports refusals as safe problems.
func failureFrom(err error) Reply {
	var p *contract.Problem
	if errors.As(err, &p) && p.Reason != "" {
		return failure(p.Reason, p.Message)
	}
	return failure(contract.InternalError, "local maintenance action failed")
}

func readRequest(r io.Reader) (Request, error) {
	var req Request
	// A control-bridge client starts with a four-byte length prefix; reject it
	// before reading a line so a misdirected bridge fails immediately.
	br := bufio.NewReaderSize(io.LimitReader(r, MaxRequestBytes+1), MaxRequestBytes)
	if first, err := br.Peek(1); err != nil || first[0] != '{' {
		return req, fmt.Errorf("not a local maintenance request")
	}
	line, err := br.ReadBytes('\n')
	if err != nil {
		return req, err
	}
	if len(line) > MaxRequestBytes {
		return req, fmt.Errorf("request too large")
	}
	if err := transport.Decode(bytes.NewReader(bytes.TrimSuffix(line, []byte("\n"))), MaxRequestBytes, &req); err != nil {
		return req, err
	}
	return req, nil
}

func writeReply(w io.Writer, reply Reply) {
	b, err := json.Marshal(reply)
	if err != nil || len(b)+1 > MaxReplyBytes {
		b, _ = json.Marshal(failure(contract.InternalError, "local maintenance reply unavailable"))
	}
	_, _ = w.Write(append(b, '\n'))
}

// Send performs one action against the daemon's private maintenance socket.
func Send(ctx context.Context, socket string, action Action) (Reply, error) {
	var reply Reply
	if !filepath.IsAbs(socket) || filepath.Clean(socket) != socket {
		return reply, fmt.Errorf("socket path must be a clean absolute path")
	}
	if !action.valid() {
		return reply, fmt.Errorf("unsupported local maintenance action")
	}
	info, err := os.Lstat(socket)
	if err != nil {
		return reply, err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return reply, fmt.Errorf("not a local maintenance socket")
	}
	c, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
	if err != nil {
		return reply, err
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	b, err := json.Marshal(Request{Protocol: Protocol, Version: Version, Action: action})
	if err != nil {
		return reply, err
	}
	if _, err := c.Write(append(b, '\n')); err != nil {
		return reply, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = c.SetReadDeadline(deadline)
	}
	br := bufio.NewReaderSize(io.LimitReader(c, MaxReplyBytes+1), MaxReplyBytes)
	line, err := br.ReadBytes('\n')
	if err != nil {
		return reply, err
	}
	if len(line) > MaxReplyBytes {
		return reply, fmt.Errorf("reply too large")
	}
	if err := transport.Decode(bytes.NewReader(bytes.TrimSuffix(line, []byte("\n"))), MaxReplyBytes, &reply); err != nil {
		return reply, err
	}
	if reply.Protocol != Protocol || reply.Version != Version || reply.OK == (reply.Problem != nil) || (reply.OK && reply.Receipt == nil) {
		return reply, fmt.Errorf("invalid local maintenance reply")
	}
	return reply, nil
}
