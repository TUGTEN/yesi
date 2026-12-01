package devhost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"net/http/httptest"

	"github.com/yesi-dev/yesi/internal/contract"
)

const helper = `package main
import ("net"; "net/http"; "os"; "strings"; "path/filepath")
func main() {
  data := filepath.Join(os.Getenv("DATA_DIR"), "count")
  counter, _ := os.OpenFile(data, os.O_APPEND | os.O_CREATE | os.O_WRONLY, 0600)
  counter.WriteString("1")
  counter.Close()
  l, err := net.Listen("unix", strings.TrimPrefix(os.Getenv("LISTEN_ADDR"), "unix:"))
  if err != nil { panic(err) }
  http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter,r *http.Request) {
    w.Header().Set("X-Yesi-Commit", os.Getenv("YESI_COMMIT"))
    count, _ := os.ReadFile(data)
    w.Write([]byte(os.Getenv("YESI_COMMIT")+":"+string(count)))
  }))
}`

func TestFixtureGateAndGeneration(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{Root: filepath.Join(dir, "run"), ArtifactDir: filepath.Join(dir, "artifacts"), Slug: "notes", RepoID: 7, Password: "test-only"}
	h, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })

	if other, err := Open(cfg); err == nil {
		_ = other.Close()
		t.Fatal("second dev fixture writer acquired the lease")
	}

	source := filepath.Join(dir, "fixture.go")
	if err := os.WriteFile(source, []byte(helper), 0600); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(cfg.ArtifactDir, "fixture")
	cmd := exec.Command("go", "build", "-o", binary, source)
	cmd.Env = append(os.Environ(), "GOTOOLCHAIN=local", "GOPROXY=off", "GOSUMDB=off")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building fixture test process: %v\n%s", err, output)
	}
	if err := os.Chmod(binary, 0500); err != nil {
		t.Fatal(err)
	}
	bytes, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(bytes)
	a := strings.Repeat("a", 40)
	app := contract.App{Slug: "notes", Repository: contract.Repository{ID: 7}}
	req := contract.Activation{
		ID: "op-1", App: app, Env: contract.Staging,
		Artifact: contract.Artifact{Location: binary, Manifest: contract.ArtifactManifest{
			Version: contract.ManifestVersion, RepoID: app.Repository.ID,
			Commit: a, Digest: "sha256:" + hex.EncodeToString(digest[:]), TargetSystem: targetSystem(),
			Class: contract.DevFixture, TestsPassed: true,
		}},
	}
	ctx := context.Background()
	bad := req
	bad.Env = contract.Production
	if _, err := h.Prepare(ctx, bad, nil); err == nil {
		t.Fatal("dev artifact activated for production")
	}
	bad = req
	bad.Artifact.Manifest.Digest = "sha256:" + strings.Repeat("f", 64)
	if _, err := h.Prepare(ctx, bad, nil); err == nil {
		t.Fatal("mismatched digest activated")
	}
	r, err := h.Prepare(ctx, req, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkHTTP(t, h, 503, "")
	if _, err := h.Confirm(ctx, r); err == nil {
		t.Fatal("confirmed without readiness probe")
	}
	waitProbe(t, h, r)
	active, err := h.Confirm(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	checkHTTP(t, h, 200, a+":1")
	wrong := active
	wrong.Generation++
	if observed, err := h.Probe(ctx, wrong); err != nil || observed.Ready {
		t.Fatalf("wrong generation passed: %+v %v", observed, err)
	}

	b := strings.Repeat("b", 40)
	req.ID = "op-2"
	req.ExpectedGeneration = active.Generation
	req.Artifact.Manifest.Commit = b
	r, err = h.Prepare(ctx, req, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkHTTP(t, h, 503, "")
	if observed, err := h.Probe(ctx, active); err != nil || observed.Ready {
		t.Fatalf("old writer remained ready: %+v %v", observed, err)
	}
	waitProbe(t, h, r)
	if _, err := h.Confirm(ctx, r); err != nil {
		t.Fatal(err)
	}
	checkHTTP(t, h, 200, b+":11")
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}

	restarted, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.Close() })
	checkHTTP(t, restarted, 503, "")
	if current, _ := restarted.Current(ctx, app, contract.Staging); current.Generation != 2 || current.Phase != contract.Unknown {
		t.Fatalf("unsafe restart state: %+v", current)
	}
}

func checkHTTP(t *testing.T, h *Host, code int, body string) {
	t.Helper()
	r := httptest.NewRequest("GET", "/version", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != code || w.Body.String() != body {
		t.Fatalf("public fixture got %d %q; want %d %q", w.Code, w.Body.String(), code, body)
	}
}

func waitProbe(t *testing.T, h *Host, r contract.Receipt) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		if observation, err := h.Probe(ctx, r); err != nil {
			t.Fatal(err)
		} else if observation.Ready {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("fixture did not become ready")
		case <-time.After(10 * time.Millisecond):
		}
	}
}
