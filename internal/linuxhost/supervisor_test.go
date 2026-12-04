package linuxhost

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yesi-dev/yesi/internal/contract"
)

func testSupervisor(t *testing.T, fn http.HandlerFunc) ReattachDriver {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "yesi-sock-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: fn}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	d := NewSupervisorDriver(socket)
	t.Cleanup(func() { d.Close() })
	return d
}
func TestSupervisorUsesExactObservationAndOnlyForwardsNotesRoutes(t *testing.T) {
	receipt := contract.Receipt{OperationID: "job-2", Phase: contract.Active, Generation: 2, App: "notes", Env: contract.Staging, Commit: strings.Repeat("a", 40), Digest: "sha256:" + strings.Repeat("b", 64)}
	g := GuestReport{"boot-2", "disk", receipt, true, 271}
	var calls atomic.Int32
	d := testSupervisor(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			t.Error("unexpected method")
		}
		switch r.URL.Path {
		case "/v1/inspect":
			json.NewEncoder(w).Encode(g)
		case "/v1/forward":
			var req forwardRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			if req.BootID != g.BootID || req.VolumeID != g.VolumeID || req.Receipt != receipt || req.Method != "POST" || req.Path != "/notes" || len(req.Headers) != 1 || req.Headers.Get("Authorization") != "Basic Zm9vOmJhcg==" {
				t.Error("wrong forwarded identity/route/headers")
			}
			calls.Add(1)
			json.NewEncoder(w).Encode(map[string]any{"status": 201, "body": []byte("{}"), "headers": map[string][]string{"Set-Cookie": {"bad=1"}}})
		case "/v1/stop":
			var got struct{ Receipt contract.Receipt }
			if json.NewDecoder(r.Body).Decode(&got) != nil || got.Receipt != receipt {
				t.Error("stop not bound to receipt")
			}
			w.WriteHeader(204)
		default:
			t.Errorf("unexpected supervisor RPC %s", r.URL.Path)
			w.WriteHeader(404)
		}
	})
	if _, err := d.Inspect(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/v1/stop", "/version?", "/%6eotes", "/notes?x=y"} {
		w := httptest.NewRecorder()
		d.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 404 {
			t.Errorf("%s: %d", path, w.Code)
		}
	}
	req := httptest.NewRequest("POST", "/notes", nil)
	req.Header.Set("Authorization", "Basic Zm9vOmJhcg==")
	req.Header.Set("Cookie", "ignored")
	req.Header.Set("X-Forwarded-Host", "ignored")
	w := httptest.NewRecorder()
	d.ServeHTTP(w, req)
	if w.Code != 201 || w.Body.String() != "{}" || calls.Load() != 1 || w.Header().Get("Set-Cookie") != "" {
		t.Fatalf("route: %+v", w)
	}
	if err := d.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	} // never sends stop on detach
}

func TestSupervisorChallengesAnonymousNotesWithoutForwarding(t *testing.T) {
	g := GuestReport{"boot-2", "disk", contract.Receipt{OperationID: "job-2", Phase: contract.Active, Generation: 2, App: "notes", Env: contract.Staging, Commit: strings.Repeat("a", 40), Digest: "sha256:" + strings.Repeat("b", 64)}, true, 271}
	var forwards atomic.Int32
	d := testSupervisor(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/inspect" {
			json.NewEncoder(w).Encode(g)
			return
		}
		forwards.Add(1)
		w.WriteHeader(http.StatusConflict)
	})
	if _, err := d.Inspect(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method string
		auth   []string
	}{
		{http.MethodGet, nil},
		{http.MethodPost, []string{""}},
	} {
		req := httptest.NewRequest(tc.method, "/notes", nil)
		for _, auth := range tc.auth {
			req.Header.Add("Authorization", auth)
		}
		w := httptest.NewRecorder()
		d.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") != `Basic realm="fixture"` {
			t.Errorf("%s /notes = %d, challenge %q; want 401 and Basic challenge", tc.method, w.Code, w.Header().Get("WWW-Authenticate"))
		}
	}
	if n := forwards.Load(); n != 0 {
		t.Errorf("forwarded %d anonymous Notes requests; want zero", n)
	}
}

func TestSupervisorRejectsMalformedObservationsAndRedirects(t *testing.T) {
	for _, body := range []string{`{"boot_id":"b","volume_id":"v","ready":true}`, `{"boot_id":"b","boot_id":"c","volume_id":"v"}`, strings.Repeat(" ", 16<<10) + `{}`} {
		d := testSupervisor(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) })
		if _, err := d.Inspect(t.Context()); err == nil {
			t.Fatal("accepted invalid report")
		}
	}
	var requests atomic.Int32
	d := testSupervisor(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Redirect(w, r, "/v1/stop", http.StatusTemporaryRedirect)
	})
	if err := d.Boot(context.Background()); err == nil || requests.Load() != 1 {
		t.Fatalf("redirect: err=%v requests=%d", err, requests.Load())
	}
}
