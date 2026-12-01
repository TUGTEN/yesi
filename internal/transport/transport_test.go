package transport

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yesi-dev/yesi/internal/contract"
)

type fakeControl struct{ called *bool }

func (f fakeControl) Handle(_ context.Context, g contract.Grant, r contract.Request) contract.Reply {
	*f.called = true
	return contract.Reply{Version: 1, OK: true}
}
func TestServeStreamStrictAndGrant(t *testing.T) {
	for _, tc := range []struct {
		input  string
		grant  contract.Grant
		reason contract.Reason
		called bool
	}{
		{`{"version":1,"verb":"status","app":"demo"}`, contract.Observe, "", true},
		{`{"version":1,"verb":"enroll","repo":"a/b"}`, contract.Observe, contract.Unauthorized, false},
		{`{"version":1,"verb":"status","app":"demo","grant":"admin"}`, contract.Admin, contract.InvalidRequest, false},
		{`{"version":1,"version":1,"verb":"status","app":"demo"}`, contract.Admin, contract.InvalidRequest, false},
		{`{"version":1,"VERSION":1,"verb":"status","app":"demo"}`, contract.Admin, contract.InvalidRequest, false},
		{`{"version":1,"verb":"status","app":"demo"} {}`, contract.Admin, contract.InvalidRequest, false},
		{strings.Repeat("x", contract.MaxRequestBytes+1), contract.Admin, contract.InvalidRequest, false},
	} {
		var b bytes.Buffer
		called := false
		if err := ServeStream(context.Background(), strings.NewReader(tc.input), &b, tc.grant, fakeControl{&called}); err != nil {
			t.Fatal(err)
		}
		var r contract.Reply
		if err := Decode(&b, contract.MaxReplyBytes, &r); err != nil {
			t.Fatal(err)
		}
		if called != tc.called || (tc.reason != "" && (r.Problem == nil || r.Problem.Reason != tc.reason)) {
			t.Fatalf("input %s: %+v called=%v", tc.input, r, called)
		}
	}
}
func TestServeUnix(t *testing.T) {
	l, e := net.Listen("unix", filepath.Join(t.TempDir(), "s"))
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithCancel(context.Background())
	called := false
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, l, contract.Observe, fakeControl{&called}) }()
	r, e := UnixRequest(context.Background(), l.Addr().String(), contract.Request{Version: 1, Verb: contract.Status, App: "demo"})
	if e != nil || !r.OK {
		t.Fatalf("%+v %v", r, e)
	}
	cancel()
	select {
	case e := <-done:
		if e != nil {
			t.Fatal(e)
		}
	case <-time.After(time.Second):
		t.Fatal("server did not stop")
	}
}

type waitingControl struct {
	started  chan struct{}
	canceled chan struct{}
}

func (f waitingControl) Handle(ctx context.Context, _ contract.Grant, _ contract.Request) contract.Reply {
	close(f.started)
	<-ctx.Done()
	close(f.canceled)
	return contract.Failure(contract.Timeout, "canceled")
}
func TestUnixDisconnectCancelsHandler(t *testing.T) {
	for _, mode := range []string{"disconnect", "extra", "shutdown", "client-context"} {
		t.Run(mode, func(t *testing.T) {
			dir, e := os.MkdirTemp("/tmp", "yesi-sock-")
			if e != nil {
				t.Fatal(e)
			}
			defer os.RemoveAll(dir)
			l, e := net.Listen("unix", filepath.Join(dir, "s"))
			if e != nil {
				t.Fatal(e)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f := waitingControl{make(chan struct{}), make(chan struct{})}
			done := make(chan error, 1)
			go func() { done <- Serve(ctx, l, contract.Observe, f) }()
			var c net.Conn
			var clientCancel context.CancelFunc
			clientDone := make(chan struct{})
			if mode == "client-context" {
				var clientCtx context.Context
				clientCtx, clientCancel = context.WithCancel(context.Background())
				defer clientCancel()
				go func() {
					UnixRequest(clientCtx, l.Addr().String(), contract.Request{Version: 1, Verb: contract.Status, App: "demo"})
					close(clientDone)
				}()
			} else {
				c, e = net.Dial("unix", l.Addr().String())
				if e != nil {
					t.Fatal(e)
				}
				defer c.Close()
				b := []byte(`{"version":1,"verb":"status","app":"demo"}`)
				var h [4]byte
				binary.BigEndian.PutUint32(h[:], uint32(len(b)))
				c.Write(append(h[:], b...))
			}
			select {
			case <-f.started:
			case <-time.After(time.Second):
				t.Fatal("handler did not start")
			}
			switch mode {
			case "disconnect":
				c.Close()
			case "extra":
				c.Write([]byte("x"))
			case "shutdown":
				cancel()
			case "client-context":
				clientCancel()
			}
			select {
			case <-f.canceled:
			case <-time.After(time.Second):
				t.Fatal("handler was not canceled")
			}
			if mode == "client-context" {
				select {
				case <-clientDone:
				case <-time.After(time.Second):
					t.Fatal("client did not stop")
				}
			}
			cancel()
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("server did not stop")
			}
		})
	}
}
func TestSeparateGrantsAndBridge(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir := t.TempDir()
	for _, tc := range []struct {
		grant   contract.Grant
		allowed bool
	}{{contract.Observe, false}, {contract.Admin, true}} {
		l, e := net.Listen("unix", filepath.Join(dir, string(tc.grant)))
		if e != nil {
			t.Fatal(e)
		}
		called := false
		done := make(chan error, 1)
		local, stop := context.WithCancel(ctx)
		go func() { done <- Serve(local, l, tc.grant, fakeControl{&called}) }()
		var out bytes.Buffer
		e = Bridge(ctx, l.Addr().String(), strings.NewReader(`{"version":1,"verb":"enroll","repo":"a/b"}`), &out)
		if e != nil {
			t.Fatal(e)
		}
		var r contract.Reply
		if e = Decode(&out, contract.MaxReplyBytes, &r); e != nil {
			t.Fatal(e)
		}
		if r.OK != tc.allowed || called != tc.allowed {
			t.Fatalf("grant %s: %+v called %v", tc.grant, r, called)
		}
		stop()
		<-done
	}
}

func TestBridgeCancellation(t *testing.T) {
	dir, e := os.MkdirTemp("/tmp", "yesi-bridge-")
	if e != nil {
		t.Fatal(e)
	}
	defer os.RemoveAll(dir)
	l, e := net.Listen("unix", filepath.Join(dir, "s"))
	if e != nil {
		t.Fatal(e)
	}
	serverCtx, stop := context.WithCancel(context.Background())
	defer stop()
	f := waitingControl{make(chan struct{}), make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- Serve(serverCtx, l, contract.Observe, f) }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bridged := make(chan error, 1)
	go func() {
		bridged <- Bridge(ctx, l.Addr().String(), strings.NewReader(`{"version":1,"verb":"status","app":"demo"}`), io.Discard)
	}()
	select {
	case <-f.started:
	case <-time.After(time.Second):
		t.Fatal("handler did not start")
	}
	cancel()
	select {
	case <-f.canceled:
	case <-time.After(time.Second):
		t.Fatal("bridge did not cancel handler")
	}
	if err := <-bridged; err == nil {
		t.Fatal("expected bridge error")
	}
	stop()
	<-done
}
