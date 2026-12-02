// Package update exercises the built CLI, not its implementation package.
package update

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

const revision = "0123456789abcdef0123456789abcdef01234567"
const buildinfo = "github.com/yesi-dev/yesi/internal/buildinfo"

type result struct {
	stdout, stderr string
	code           int
}
type releaseResult struct {
	Status    string  `json:"status"`
	Installed string  `json:"installed"`
	Latest    *string `json:"latest"`
}
type fixture struct {
	mu       sync.Mutex
	requests []string
	server   *httptest.Server
}

func newFixture(t *testing.T, status int, body string, delay bool) *fixture {
	t.Helper()
	f := &fixture{}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.requests = append(f.requests, r.Method+" "+r.URL.RequestURI())
		f.mu.Unlock()
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if delay {
			select {
			case <-time.After(4 * time.Second):
			case <-r.Context().Done():
				return
			}
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(f.server.Close)
	return f
}
func (f *fixture) log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}
func metadata(tag string, draft, prerelease bool) string {
	return fmt.Sprintf(`{"tag_name":%q,"draft":%t,"prerelease":%t,"ignored":123}`, tag, draft, prerelease)
}

// All CLI processes run under a network sandbox. Without it a broken or missing
// injection implementation could accidentally contact the real release service.
func requireSandbox(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("offline subprocess sandbox requires macOS sandbox-exec; no network isolation configured on this platform")
	}
	p, err := exec.LookPath("sandbox-exec")
	if err != nil {
		t.Skip("sandbox-exec unavailable; refusing to run CLI with network access")
	}
	return p
}

const profile = `(version 1) (allow default) (deny network-outbound) (allow network-outbound (remote ip "localhost:*"))`

func build(t *testing.T, dir, version string, tagged bool) string {
	t.Helper()
	mode := "production"
	if tagged {
		mode = "fixture"
	}
	binary := filepath.Join(dir, "yesi-"+mode+"-"+version)
	args := []string{"build", "-mod=vendor", "-buildvcs=false"}
	if tagged {
		args = append(args, "-tags", "yesi_update_test")
	}
	args = append(args, "-ldflags", "-X "+buildinfo+".version="+version+" -X "+buildinfo+".revision="+revision, "-o", binary, "./cmd/yesi")
	cmd := exec.Command("go", args...)
	cmd.Dir = filepath.Join("..", "..")
	cmd.Env = append(os.Environ(), "GOPROXY=off", "GOSUMDB=off")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, output)
	}
	return binary
}
func run(t *testing.T, sandbox, binary, home, cwd, url string, args ...string) result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 9*time.Second)
	defer cancel()
	argv := append([]string{"-p", profile, binary}, args...)
	cmd := exec.CommandContext(ctx, sandbox, argv...)
	cmd.Dir = cwd
	cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "YESI_TEST_RELEASE_URL=" + url, "HTTP_PROXY=http://127.0.0.1:1", "HTTPS_PROXY=http://127.0.0.1:1", "NO_PROXY=127.0.0.1,localhost"}
	var out, errout bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errout
	err := cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("CLI exceeded deadline: %v", ctx.Err())
	}
	code := 0
	if err != nil {
		e, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatal(err)
		}
		code = e.ExitCode()
	}
	return result{out.String(), errout.String(), code}
}
func jsonResult(t *testing.T, got result, code int, status, installed string, latest *string) {
	t.Helper()
	if got.code != code || got.stderr != "" {
		t.Fatalf("exit/stderr: %+v, want %d and empty stderr", got, code)
	}
	if !strings.HasSuffix(got.stdout, "\n") || strings.Count(got.stdout, "\n") != 1 {
		t.Fatalf("not one newline-terminated JSON object: %q", got.stdout)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(got.stdout), &raw); err != nil || len(raw) != 3 || raw["status"] == nil || raw["installed"] == nil || raw["latest"] == nil {
		t.Fatalf("unexpected JSON shape %q: %v", got.stdout, err)
	}
	var value releaseResult
	if err := json.Unmarshal([]byte(got.stdout), &value); err != nil {
		t.Fatal(err)
	}
	if value.Status != status || value.Installed != installed || (value.Latest == nil) != (latest == nil) || (latest != nil && *value.Latest != *latest) {
		t.Fatalf("got %+v, want %s %s %v", value, status, installed, latest)
	}
}
func str(s string) *string { return &s }

func TestUpdateSubprocess(t *testing.T) {
	sandbox := requireSandbox(t)
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	cwd := filepath.Join(dir, "work")
	for _, d := range []string{home, cwd, filepath.Join(cwd, ".git")} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	// Representative local state is deliberately not a functioning repository.
	for _, p := range []string{filepath.Join(home, "operator-state"), filepath.Join(cwd, ".git", "config")} {
		if err := os.WriteFile(p, []byte("unchanged\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	stable := build(t, dir, "1.4.2", true)
	dev := build(t, dir, "0.1.0-dev", true)
	production := build(t, dir, "1.4.2", false)
	cases := []struct {
		name       string
		status     int
		body, want string
		latest     *string
		code       int
		delay      bool
	}{
		{"newer", 200, metadata("v1.5.0", false, false), "available", str("1.5.0"), 0, false},
		{"equal", 200, metadata("1.4.2", false, false), "current", str("1.4.2"), 0, false},
		{"older", 200, metadata("1.3.9", false, false), "ahead", str("1.3.9"), 0, false},
		{"numeric", 200, metadata("1.10.0", false, false), "available", str("1.10.0"), 0, false},
		{"not-found", 404, "", "no_stable_release", nil, 0, false},
		{"draft", 200, metadata("1.5.0", true, false), "no_stable_release", nil, 0, false},
		{"prerelease", 200, metadata("1.5.0-rc.1", false, true), "no_stable_release", nil, 0, false},
		{"malformed", 200, `{"tag_name":"1.5.0"}`, "error", nil, 4, false},
		{"rate-limit", 429, "", "error", nil, 6, false},
		{"timeout", 200, metadata("1.5.0", false, false), "error", nil, 5, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, tc.status, tc.body, tc.delay)
			got := run(t, sandbox, stable, home, cwd, f.server.URL, "update", "--json")
			jsonResult(t, got, tc.code, tc.want, "1.4.2", tc.latest)
			if log := f.log(); len(log) != 1 || log[0] != "GET /" {
				t.Fatalf("requests: %v", log)
			}
		})
	}
	t.Run("outage", func(t *testing.T) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := l.Addr().String()
		l.Close()
		jsonResult(t, run(t, sandbox, stable, home, cwd, "http://"+addr, "update", "--json"), 6, "error", "1.4.2", nil)
	})
	t.Run("human-and-other-commands", func(t *testing.T) {
		f := newFixture(t, 200, metadata("v1.5.0", false, false), false)
		got := run(t, sandbox, stable, home, cwd, f.server.URL, "update")
		want := "yesi 1.5.0 is available (installed: 1.4.2)\nhttps://github.com/TUGTEN/yesi/releases\nUpdate your CLI pin.\n"
		if got.code != 0 || got.stdout != want || got.stderr != "" || strings.Count(got.stdout, " is available ") != 1 {
			t.Fatalf("human output: %+v", got)
		}
		if len(f.log()) != 1 {
			t.Fatalf("update requests: %v", f.log())
		}
		version := run(t, sandbox, stable, home, cwd, f.server.URL, "--version")
		if version.code != 0 || version.stdout != "yesi 1.4.2 (revision: "+revision+")\n" || version.stderr != "" {
			t.Fatalf("version output: %+v", version)
		}
		for _, args := range [][]string{{"status", "--json"}, {"wait"}, {"unknown"}} {
			run(t, sandbox, stable, home, cwd, f.server.URL, args...)
		}
		jsonResult(t, run(t, sandbox, stable, home, cwd, f.server.URL, "update", "--json", "unexpected"), 2, "error", "1.4.2", nil)
		if len(f.log()) != 1 {
			t.Fatalf("ordinary commands queried releases: %v", f.log())
		}
	})
	t.Run("development-and-production-injection", func(t *testing.T) {
		f := newFixture(t, 200, metadata("1.5.0", false, false), false)
		jsonResult(t, run(t, sandbox, dev, home, cwd, f.server.URL, "update", "--json"), 0, "development", "0.1.0-dev", nil)
		got := run(t, sandbox, production, home, cwd, f.server.URL, "update", "--json")
		jsonResult(t, got, 6, "error", "1.4.2", nil)
		if len(f.log()) != 0 {
			t.Fatalf("development or production queried test injection: %v", f.log())
		}
	})
	for _, p := range []string{filepath.Join(home, "operator-state"), filepath.Join(cwd, ".git", "config")} {
		data, err := os.ReadFile(p)
		if err != nil || string(data) != "unchanged\n" {
			t.Errorf("local state %s changed: %q %v", p, data, err)
		}
	}
}
