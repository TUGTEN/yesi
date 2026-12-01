package main

import (
	"bytes"
	"context"
	"github.com/yesi-dev/yesi/internal/transport"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yesi-dev/yesi/internal/contract"
)

func TestFakeSSH(t *testing.T) {
	d := t.TempDir()
	p := filepath.Join(d, "ssh")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$ARGS\"\ncat > \"$REQUEST\"\nprintf '%s\\n' '{\"version\":1,\"ok\":true}'\n"
	if e := os.WriteFile(p, []byte(script), 0700); e != nil {
		t.Fatal(e)
	}
	t.Setenv("PATH", d+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("ARGS", filepath.Join(d, "args"))
	t.Setenv("REQUEST", filepath.Join(d, "request"))
	t.Setenv("YESI_HOST", "")
	var out, errs bytes.Buffer
	if got := run([]string{"status", "demo", "--host", "server", "--json"}, &out, &errs); got != 0 {
		t.Fatalf("%d %s", got, errs.String())
	}
	args, _ := os.ReadFile(filepath.Join(d, "args"))
	if string(args) != "-T\n-o\nBatchMode=yes\n-o\nStrictHostKeyChecking=yes\nserver\nyesi-control\n" {
		t.Fatal(string(args))
	}
	b, _ := os.ReadFile(filepath.Join(d, "request"))
	if !strings.Contains(string(b), `"app":"demo"`) || strings.Contains(string(b), "grant") {
		t.Fatal(string(b))
	}
}
func TestInvalidAndFailure(t *testing.T) {
	t.Setenv("YESI_HOST", "")
	var out, err bytes.Buffer
	if n := run([]string{"wait", "build", "demo", "--commit", "bad", "--json"}, &out, &err); n != 2 || !strings.Contains(out.String(), "invalid_request") {
		t.Fatalf("%d %s", n, out.String())
	}
	if code(contract.Unauthorized) != 3 || code(contract.Timeout) != 5 || code(contract.TransportError) != 6 {
		t.Fatal("exit codes")
	}
	_, e := exchange(context.Background(), filepath.Join(t.TempDir(), "missing"), "", contract.Request{})
	if e == nil {
		t.Fatal("expected socket error")
	}
}
func TestInferRepo(t *testing.T) {
	d := t.TempDir()
	git := filepath.Join(d, "git")
	if e := os.WriteFile(git, []byte("#!/bin/sh\nprintf '%s\\n' 'origin git@github.com:Owner/Repo.git (fetch)' 'origin git@github.com:Owner/Repo.git (push)'\n"), 0700); e != nil {
		t.Fatal(e)
	}
	t.Setenv("PATH", d)
	r, e := inferRepo()
	if e != nil || r != "owner/repo" {
		t.Fatalf("%q %v", r, e)
	}
	os.WriteFile(git, []byte("#!/bin/sh\nprintf '%s\\n' 'a https://github.com/o/a (fetch)' 'b https://github.com/o/b (fetch)'\n"), 0700)
	if _, e = inferRepo(); e == nil {
		t.Fatal("expected ambiguity")
	}
}

type socketControl struct{}

func (socketControl) Handle(_ context.Context, _ contract.Grant, _ contract.Request) contract.Reply {
	return contract.Failure(contract.Unauthorized, "not permitted")
}
func TestUnixSocketAndAuthorization(t *testing.T) {
	l, e := net.Listen("unix", filepath.Join(t.TempDir(), "socket"))
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- transport.Serve(ctx, l, contract.Observe, socketControl{}) }()
	defer func() { cancel(); <-done }()
	t.Setenv("YESI_HOST", "configured-host")
	var out, stderr bytes.Buffer
	n := run([]string{"status", "demo", "--socket", l.Addr().String(), "--json"}, &out, &stderr)
	if n != 3 || !strings.Contains(out.String(), `"unauthorized"`) {
		t.Fatalf("%d %s %s", n, out.String(), stderr.String())
	}
}
