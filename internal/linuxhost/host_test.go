package linuxhost

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yesi-dev/yesi/internal/contract"
)

func fixture(t *testing.T) (Config, contract.Activation) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "root")
	artifacts := filepath.Join(base, "artifacts")
	for _, p := range []string{root, artifacts} {
		if err := os.Mkdir(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	app := contract.App{Slug: "notes", Repository: contract.Repository{ID: 1}, TargetSystem: "x86_64-linux"}
	data := []byte("fake nix export")
	sum := sha256.Sum256(data)
	path := filepath.Join(artifacts, "export")
	if err := os.WriteFile(path, data, 0400); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".root", []byte("/nix/store/"+strings.Repeat("a", 32)+"-app\n"), 0400); err != nil {
		t.Fatal(err)
	}
	return Config{Root: root, ArtifactDir: artifacts, App: app}, contract.Activation{ID: "op", App: app, Env: contract.Staging, Artifact: contract.Artifact{Location: path, Manifest: contract.ArtifactManifest{Version: contract.ManifestVersion, RepoID: 1, Commit: strings.Repeat("a", 40), TargetSystem: app.TargetSystem, LockDigest: "sha256:" + strings.Repeat("a", 64), Digest: fmt.Sprintf("sha256:%x", sum), Entrypoint: "bin/app", Class: contract.LinuxGuest, TestsPassed: true}}}
}
func TestArtifactHandoff(t *testing.T) {
	cfg, a := fixture(t)
	if err := verifyArtifact(cfg, a.Artifact); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name   string
		mutate func(*contract.Artifact)
	}{
		{"digest", func(a *contract.Artifact) { a.Manifest.Digest = "sha256:" + strings.Repeat("0", 64) }},
		{"fixture class", func(a *contract.Artifact) { a.Manifest.Class = contract.DevFixture }},
		{"entrypoint", func(a *contract.Artifact) { a.Manifest.Entrypoint = "bin/../app" }},
		{"outside", func(a *contract.Artifact) { a.Location = filepath.Join(cfg.Root, "missing") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := a.Artifact
			tt.mutate(&b)
			if verifyArtifact(cfg, b) == nil {
				t.Fatal("accepted invalid artifact")
			}
		})
	}
	if err := os.Chmod(a.Artifact.Location+".root", 0600); err != nil {
		t.Fatal(err)
	}
	if verifyArtifact(cfg, a.Artifact) == nil {
		t.Fatal("accepted mutable descriptor")
	}
}
func TestUnavailableLifecycleAndWriterLease(t *testing.T) {
	cfg, a := fixture(t)
	h, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(cfg); err == nil {
		t.Fatal("second writer accepted")
	}
	if _, err := h.Prepare(context.Background(), a, nil); err == nil {
		t.Fatal("prepare succeeded without controller")
	}
	if _, err := h.Status(context.Background(), a.ID); err == nil {
		t.Fatal("status invented observation")
	}
	if _, err := h.Current(context.Background(), a.App, a.Env); err == nil {
		t.Fatal("current invented state")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	if w.Code != 503 {
		t.Fatalf("status %d", w.Code)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	h2, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	if _, err := h2.Prepare(context.Background(), a, nil); err == nil {
		t.Fatal("restart activated without observation")
	}
}
