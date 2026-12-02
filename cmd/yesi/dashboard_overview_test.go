package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/transport"
)

func fixtureDashboardObserver(t *testing.T, reply contract.Reply) (string, *dashboardControl) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "yesi-overview-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "observer.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	c := &dashboardControl{reply: reply}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- transport.Serve(ctx, l, contract.Observe, c) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return path, c
}

func TestDashboardOverviewWithObservers(t *testing.T) {
	const base = "/local-capability/"
	const host = "127.0.0.1:12345"
	shaB, shaC, shaD := strings.Repeat("b", 40), strings.Repeat("c", 40), strings.Repeat("d", 40)
	site := contract.AppStatus{
		App:          contract.App{Slug: "site", Repository: contract.Repository{Name: "example/site"}},
		BuildFailure: &contract.Problem{Reason: contract.BuildFailed, Message: "safe build message"},
		Environments: []contract.EnvironmentStatus{
			{Env: contract.Staging, DesiredCommit: shaC, Current: &contract.Observation{Receipt: contract.Receipt{Commit: shaB}, Ready: true},
				Failure: &contract.Problem{Reason: contract.DeployFailed, Message: "safe build message"}, FailedCommit: shaC},
			{Env: contract.Production, Current: &contract.Observation{Receipt: contract.Receipt{Commit: shaD}}},
		},
	}
	notes := contract.AppStatus{App: contract.App{Slug: "notes", Repository: contract.Repository{Name: "example/notes"}},
		Environments: []contract.EnvironmentStatus{{Env: contract.Staging}}}
	reply := func(status *contract.AppStatus) contract.Reply {
		return contract.Reply{Version: contract.ProtocolVersion, OK: true, Status: status}
	}
	siteSocket, siteObserver := fixtureDashboardObserver(t, reply(&site))
	notesSocket, notesObserver := fixtureDashboardObserver(t, reply(&notes))
	h := dashboardHandler(host, base, dashboardView{overview: true, targets: []dashboardTarget{
		{App: "notes", Socket: notesSocket}, {App: "site", Socket: siteSocket}, {App: "worker", Socket: filepath.Join(t.TempDir(), "missing.sock")},
	}})
	request := func(method, path, authority string, code int) string {
		t.Helper()
		r := httptest.NewRequest(method, path, nil)
		r.Host = authority
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != code {
			t.Fatalf("expected HTTP %d, got %d", code, w.Code)
		}
		return w.Body.String()
	}
	verify := func(body string, wants, absent []string) {
		t.Helper()
		for _, s := range wants {
			if !strings.Contains(body, s) {
				t.Errorf("missing %q", s)
			}
		}
		for _, s := range absent {
			if strings.Contains(body, s) {
				t.Errorf("unexpected %q", s)
			}
		}
	}
	checkRequests := func(c *dashboardControl, wantApp string, count int) {
		t.Helper()
		c.mu.Lock()
		defer c.mu.Unlock()
		if len(c.requests) != count {
			t.Errorf("%s: got %d observer requests, want %d", wantApp, len(c.requests), count)
		}
		for _, r := range c.requests {
			if r != (contract.Request{Version: contract.ProtocolVersion, Verb: contract.Status, App: wantApp}) {
				t.Errorf("%s: unexpected observer request: %+v", wantApp, r)
			}
		}
	}
	request("GET", "/", host, 404)
	request("GET", base, "invalid.example:12345", 404)
	request("GET", base+"apps/site?extra=1", host, 404)
	request("GET", base+"apps/%73ite", host, 404)
	request("GET", base+"apps/unknown", host, 404)
	request("POST", base, host, 405)
	request("PUT", base+"apps/site", host, 405)
	checkRequests(siteObserver, "site", 0)
	checkRequests(notesObserver, "notes", 0)

	body := request("GET", base, host, 200)
	verify(body, []string{"3 configured apps", `href="apps/notes"`, `href="apps/site"`, `href="apps/worker"`, "example/notes", "example/site",
		"No observation", "Not reported", "Not ready", ">Ready</span>", "Build failed", "Observer unavailable", "<dt>Desired</dt><dd><code>" + shaC[:12],
		"<dt>Serving</dt><dd><code>" + shaB[:12], "<dt>Observed</dt><dd><code>" + shaD[:12]}, []string{"missing.sock", "DEMO", "safe build message", "<form"})
	body = request("GET", base+"apps/site", host, 200)
	verify(body, []string{`href="../"`, "safe build message", shaC, shaB, shaD}, []string{"example/notes"})
	body = request("GET", base+"apps/worker", host, 503)
	verify(body, []string{`href="../"`, "Observer unavailable"}, []string{"missing.sock"})
	checkRequests(siteObserver, "site", 2)
	checkRequests(notesObserver, "notes", 1)

	siteObserver.set(contract.Failure(contract.InternalError, "raw adapter secret"))
	body = request("GET", base, host, 200)
	verify(body, []string{"example/notes", `href="apps/site"`, "Observer unavailable"}, []string{"example/site", "Build failed", "raw adapter secret"})
	checkRequests(notesObserver, "notes", 2)
	checkRequests(siteObserver, "site", 3)
}

func TestDashboardInventory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "dashboard.json")
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	if targets, err := defaultDashboardInventory(); err != nil || len(targets) != 0 {
		t.Fatalf("missing default config should mean an empty inventory: %v %v", targets, err)
	}
	for _, tc := range []struct {
		name, input string
		want        int
	}{
		{"empty", `{"apps":[]}`, 0},
		{"valid", `{"apps":[{"app":"site","socket":"/tmp/site.sock"},{"app":"notes","socket":"/tmp/notes.sock"}]}`, 2},
		{"missing apps", `{}`, -1}, {"null apps", `{"apps":null}`, -1},
		{"invalid app", `{"apps":[{"app":"hello/world","socket":"/tmp/site.sock"}]}`, -1},
		{"relative socket", `{"apps":[{"app":"site","socket":"observer.sock"}]}`, -1},
		{"duplicate app", `{"apps":[{"app":"site","socket":"/tmp/site.sock"},{"app":"site","socket":"/tmp/other.sock"}]}`, -1},
		{"unknown field", `{"apps":[{"app":"site","socket":"/tmp/site.sock","admin":true}]}`, -1},
		{"duplicate field", `{"apps":[],"apps":[]}`, -1},
		{"trailing document", `{"apps":[]} {}`, -1},
		{"oversized", strings.Repeat(" ", dashboardConfigLimit) + `{"apps":[]}`, -1},
		{"too many apps", oversizedInventory(), -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(tc.input), 0600); err != nil {
				t.Fatal(err)
			}
			got, err := readDashboardInventory(path)
			if tc.want < 0 {
				if err == nil {
					t.Fatal("accepted an invalid inventory")
				}
				return
			}
			if err != nil || len(got) != tc.want {
				t.Fatalf("wanted %d entries: %v %v", tc.want, got, err)
			}
			if tc.want == 2 && (got[0].App != "notes" || got[1].App != "site") {
				t.Errorf("inventory not sorted: %v", got)
			}
		})
	}
}

func oversizedInventory() string {
	apps := make([]string, dashboardMaxApps+1)
	for i := range apps {
		apps[i] = fmt.Sprintf(`{"app":"app-%d","socket":"/tmp/app-%d.sock"}`, i, i)
	}
	return `{"apps":[` + strings.Join(apps, ",") + `]}`
}

func TestDashboardOverviewWithoutInventory(t *testing.T) {
	const host = "127.0.0.1:12345"
	r := httptest.NewRequest(http.MethodGet, "/local-capability/", nil)
	r.Host = host
	w := httptest.NewRecorder()
	dashboardHandler(host, r.URL.Path, dashboardView{overview: true}).ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "No apps configured") || strings.Contains(w.Body.String(), "Observer unavailable") {
		t.Fatal("empty inventory must render a configuration hint, not an observer error")
	}
}
