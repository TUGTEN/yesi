package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/transport"
)

type urlWriter chan string

func (w urlWriter) Write(p []byte) (int, error) {
	w <- strings.TrimSpace(string(p))
	return len(p), nil
}

type dashboardControl struct {
	mu       sync.Mutex
	requests []contract.Request
	reply    contract.Reply
}

func (c *dashboardControl) Handle(_ context.Context, grant contract.Grant, req contract.Request) contract.Reply {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests = append(c.requests, req)
	if grant != contract.Observe {
		panic("wrong grant")
	}
	return c.reply
}
func (c *dashboardControl) set(r contract.Reply) { c.mu.Lock(); defer c.mu.Unlock(); c.reply = r }

func TestDashboardListenerAndObserver(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "yesi-observer-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	l, err := net.Listen("unix", filepath.Join(dir, "observer.sock"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &dashboardControl{reply: contract.Reply{Version: 1, OK: true, Status: &contract.AppStatus{App: contract.App{Slug: "demo"}, BuildFailure: &contract.Problem{Message: "OLD-FAILURE"}}}}
	done := make(chan error, 1)
	go func() { done <- transport.Serve(ctx, l, contract.Observe, c) }()
	defer func() { cancel(); <-done }()
	urls := make(urlWriter, 1)
	serverCtx, stop := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() {
		served <- serveDashboard(serverCtx, urls, singleDashboard("demo", l.Addr().String(), false, ""))
	}()
	defer func() {
		stop()
		if err := <-served; err != nil {
			t.Error(err)
		}
	}()
	u := <-urls
	if !strings.HasPrefix(u, "http://127.0.0.1:") {
		t.Fatal("dashboard listener did not print an IPv4 loopback URL")
	}
	client := &http.Client{Timeout: 3 * time.Second}
	get := func(target, method, host string) (int, string, http.Header) {
		t.Helper()
		req, e := http.NewRequest(method, target, nil)
		if e != nil {
			t.Fatal(e)
		}
		if host != "" {
			req.Host = host
		}
		resp, e := client.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b), resp.Header
	}
	code, body, h := get(u, "GET", "")
	if code != 200 || !strings.Contains(body, "OLD-FAILURE") || h.Get("Cache-Control") != "private, no-store" || !strings.Contains(h.Get("Content-Security-Policy"), "style-src 'unsafe-inline'") || h.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("first request did not show the current failure with private response headers: HTTP %d", code)
	}
	origin := u[:strings.LastIndex(u, "/")]
	for i, tc := range []struct {
		target, method, host string
		code                 int
	}{{origin + "/", "GET", "", 404}, {u, "HEAD", "", 405}, {u + "?x=1", "GET", "", 404}, {u + "/", "GET", "", 404}, {u, "GET", "localhost", 404}, {u, "POST", "", 405}, {u + "%2f", "GET", "", 404}} {
		code, _, _ := get(tc.target, tc.method, tc.host)
		if code != tc.code {
			t.Errorf("negative case %d: got HTTP %d, want %d", i, code, tc.code)
		}
	}
	c.mu.Lock()
	if len(c.requests) != 1 || c.requests[0].Verb != contract.Status || c.requests[0].App != "demo" {
		t.Errorf("requests: %+v", c.requests)
	}
	c.mu.Unlock()
	c.set(contract.Reply{Version: 1, OK: true, Status: &contract.AppStatus{App: contract.App{Slug: "demo"}}})
	code, body, _ = get(u, "GET", "")
	if code != 200 || strings.Contains(body, "OLD-FAILURE") {
		t.Fatalf("refresh: %d %s", code, body)
	}
	c.set(contract.Reply{Version: 1, OK: true, Status: &contract.AppStatus{App: contract.App{Slug: "other"}}})
	code, body, _ = get(u, "GET", "")
	if code != 503 || strings.Contains(body, "OLD-FAILURE") {
		t.Fatalf("%d %s", code, body)
	}
	c.set(contract.Failure(contract.InternalError, "SECRET-ADAPTER-ERROR"))
	code, body, _ = get(u, "GET", "")
	if code != 503 || strings.Contains(body, "SECRET-ADAPTER-ERROR") || strings.Contains(body, "OLD-FAILURE") {
		t.Fatalf("%d %s", code, body)
	}
}

func TestDashboardDemoAndMissingObserver(t *testing.T) {
	for _, demo := range []bool{true, false} {
		t.Run(map[bool]string{true: "demo", false: "missing"}[demo], func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			urls := make(urlWriter, 1)
			done := make(chan error, 1)
			go func() {
				done <- serveDashboard(ctx, urls, singleDashboard("demo", filepath.Join(t.TempDir(), "missing"), demo, "failed"))
			}()
			u := <-urls
			resp, err := http.Get(u)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			want := 503
			if demo {
				want = 200
			}
			if resp.StatusCode != want {
				t.Errorf("got %d want %d", resp.StatusCode, want)
			}
			cancel()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}
func TestDashboardArguments(t *testing.T) {
	for _, args := range [][]string{
		{"dashboard", "BAD!", "--demo"}, {"dashboard", "app"}, {"dashboard", "app", "--demo", "--socket", "x"},
		{"dashboard", "app", "--socket", "x", "--scenario", "failed"}, {"dashboard", "app", "--demo", "--scenario", "unknown"},
		{"dashboard", "--demo", "--config", "x"}, {"dashboard", "--socket", "x"}, {"dashboard", "--scenario", "failed"},
		{"dashboard", "app", "--config", "x"}, {"dashboard", "--config="},
	} {
		if got := run(args, io.Discard, io.Discard); got != 2 {
			t.Errorf("%v: %d", args, got)
		}
	}
}
