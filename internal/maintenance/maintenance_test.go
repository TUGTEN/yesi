package maintenance

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/transport"
)

func receipt() contract.Receipt {
	return contract.Receipt{OperationID: "job-7", App: "notes", Env: contract.Staging,
		Commit: strings.Repeat("b", 40), Digest: "sha256:" + strings.Repeat("c", 64),
		Generation: 2, Phase: contract.Active}
}

type fakeRuntime struct {
	mu         sync.Mutex
	stops      int
	reattaches int
	err        error
	started    chan struct{}
	release    chan struct{}
}

func (f *fakeRuntime) PlannedStop(context.Context) (contract.Receipt, error) {
	if f.started != nil {
		close(f.started)
		<-f.release
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return contract.Receipt{}, f.err
	}
	f.stops++
	return receipt(), nil
}

func (f *fakeRuntime) PlannedReattach(context.Context) (contract.Receipt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return contract.Receipt{}, f.err
	}
	f.reattaches++
	return receipt(), nil
}

func (f *fakeRuntime) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stops, f.reattaches
}

// shortDir keeps the socket path inside the platform limit; t.TempDir is too
// long for a Unix socket on macOS.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "yesi-maint-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func serveFake(t *testing.T, runtime Runtime) string {
	t.Helper()
	dir := shortDir(t)
	listener, err := Listen(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, listener, runtime) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("maintenance server: %v", err)
		}
	})
	return filepath.Join(dir, SocketName)
}

func TestPrivateSocketServesBothActions(t *testing.T) {
	runtime := &fakeRuntime{}
	socket := serveFake(t, runtime)
	info, err := os.Lstat(socket)
	if err != nil || info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0600 {
		t.Fatalf("maintenance socket is not a private socket: %v (%v)", info, err)
	}
	for _, action := range []Action{Stop, Reattach} {
		reply, err := Send(t.Context(), socket, action)
		if err != nil || !reply.OK || reply.Problem != nil || reply.Receipt == nil || *reply.Receipt != receipt() {
			t.Fatalf("%s reply: %+v (%v)", action, reply, err)
		}
	}
	if stops, reattaches := runtime.counts(); stops != 1 || reattaches != 1 {
		t.Fatalf("actions reached the runtime %d/%d times", stops, reattaches)
	}
}

func TestRefusesSecondActionWhileOneRuns(t *testing.T) {
	runtime := &fakeRuntime{started: make(chan struct{}), release: make(chan struct{})}
	socket := serveFake(t, runtime)
	first := make(chan Reply, 1)
	go func() {
		reply, err := Send(t.Context(), socket, Stop)
		if err != nil {
			reply = failure(contract.InternalError, err.Error())
		}
		first <- reply
	}()
	select {
	case <-runtime.started:
	case <-time.After(5 * time.Second):
		t.Fatal("planned stop did not start")
	}
	reply, err := Send(t.Context(), socket, Reattach)
	if err != nil || reply.OK || reply.Problem == nil || reply.Problem.Reason != contract.Blocked ||
		!strings.Contains(reply.Problem.Message, "another local maintenance action") {
		t.Fatalf("concurrent action was not refused: %+v (%v)", reply, err)
	}
	close(runtime.release)
	if done := <-first; !done.OK {
		t.Fatalf("first action failed: %+v", done)
	}
	if stops, reattaches := runtime.counts(); stops != 1 || reattaches != 0 {
		t.Fatalf("refused action reached the runtime: %d/%d", stops, reattaches)
	}
}

func TestRejectsControlBridgeProtocol(t *testing.T) {
	runtime := &fakeRuntime{}
	socket := serveFake(t, runtime)
	c, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// The SSH control bridge frames a contract.Request with a length prefix.
	body := []byte(`{"version":1,"verb":"status"}`)
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(body)))
	if _, err := c.Write(append(header[:], body...)); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	reply, err := readReply(c)
	if err != nil || reply.OK || reply.Problem == nil || reply.Problem.Reason != contract.InvalidRequest {
		t.Fatalf("control bridge frame was not rejected: %+v (%v)", reply, err)
	}
	if stops, reattaches := runtime.counts(); stops != 0 || reattaches != 0 {
		t.Fatalf("foreign protocol reached the runtime: %d/%d", stops, reattaches)
	}
}

func TestRejectsUnmarkedRequests(t *testing.T) {
	runtime := &fakeRuntime{}
	socket := serveFake(t, runtime)
	for _, body := range []string{
		// A v1 control request with newline framing instead of a length prefix.
		`{"version":1,"verb":"status","app":"notes"}` + "\n",
		// A maintenance request without the protocol marker.
		`{"version":1,"action":"stop"}` + "\n",
		// An action outside the two supported operations.
		`{"protocol":"yesi-maintenance-v1","version":1,"action":"repair"}` + "\n",
	} {
		c, err := net.Dial("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		reply, err := readReply(c)
		c.Close()
		if err != nil || reply.OK || reply.Problem == nil || reply.Problem.Reason != contract.InvalidRequest {
			t.Fatalf("%q was not rejected: %+v (%v)", body, reply, err)
		}
	}
	if stops, reattaches := runtime.counts(); stops != 0 || reattaches != 0 {
		t.Fatalf("unmarked requests reached the runtime: %d/%d", stops, reattaches)
	}
}

func TestRefusalKeepsAdapterDetailOffTheWire(t *testing.T) {
	socket := serveFake(t, &fakeRuntime{err: errors.New("secret adapter detail: /dev/mapper/notes")})
	reply, err := Send(t.Context(), socket, Stop)
	if err != nil || reply.OK || reply.Problem == nil || reply.Problem.Reason != contract.InternalError {
		t.Fatalf("adapter error was not contained: %+v (%v)", reply, err)
	}
	if strings.Contains(reply.Problem.Message, "secret") || strings.Contains(reply.Problem.Message, "/dev/") {
		t.Fatalf("adapter detail crossed the socket: %q", reply.Problem.Message)
	}
}

func TestListenRefusesUnsafePaths(t *testing.T) {
	shared := t.TempDir()
	if err := os.Chmod(shared, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := Listen(shared); err == nil {
		t.Fatal("accepted a non-private state directory")
	}
	if _, err := Listen("relative/state"); err == nil {
		t.Fatal("accepted a relative state directory")
	}
	private := shortDir(t)
	if err := os.WriteFile(filepath.Join(private, SocketName), []byte("not a socket"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Listen(private); err == nil {
		t.Fatal("replaced a non-socket maintenance path")
	}
	long := t.TempDir() + "/" + strings.Repeat("d", 100)
	if err := os.Mkdir(long, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := Listen(long); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Fatalf("accepted an unusable socket path: %v", err)
	}
}

func TestSendRefusesMissingSocket(t *testing.T) {
	dir := t.TempDir()
	if _, err := Send(t.Context(), filepath.Join(dir, SocketName), Stop); err == nil {
		t.Fatal("reached a socket that does not exist")
	}
	if _, err := Send(t.Context(), filepath.Join(dir, SocketName), Action("repair")); err == nil {
		t.Fatal("accepted an unsupported action")
	}
}

func readReply(r io.Reader) (Reply, error) {
	var reply Reply
	line, err := bufio.NewReaderSize(io.LimitReader(r, MaxReplyBytes+1), MaxReplyBytes).ReadBytes('\n')
	if err != nil {
		return reply, err
	}
	err = transport.Decode(bytes.NewReader(bytes.TrimSuffix(line, []byte("\n"))), MaxReplyBytes, &reply)
	return reply, err
}
