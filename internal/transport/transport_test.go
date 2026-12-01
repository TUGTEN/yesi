package transport

import (
	"bytes"
	"context"
	"net"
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
	c, e := net.Dial("unix", l.Addr().String())
	if e != nil {
		t.Fatal(e)
	}
	c.Write([]byte(`{"version":1,"verb":"status","app":"demo"}`))
	c.(*net.UnixConn).CloseWrite()
	var r contract.Reply
	if e = Decode(c, contract.MaxReplyBytes, &r); e != nil || !r.OK {
		t.Fatalf("%+v %v", r, e)
	}
	c.Close()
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
