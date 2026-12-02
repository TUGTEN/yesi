package linuxhost

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yesi-dev/yesi/internal/build"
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
	app := contract.App{
		Slug: "notes", TargetSystem: "x86_64-linux",
		Repository: contract.Repository{ID: 1, InstallationID: 2, Name: "owner/notes"},
	}
	b, err := build.NewLinux(build.LinuxConfig{
		Repo: app.Repository, TargetSystem: app.TargetSystem, ArtifactDir: artifacts,
		Runner: fakeGuestBuild{},
	})
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(base, "source")
	if err := os.Mkdir(src, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "flake.lock"), []byte(`{"version":7}`), 0600); err != nil {
		t.Fatal(err)
	}
	a, err := b.Build(context.Background(), contract.BuildRequest{
		App: app, Revision: contract.Revision{Repository: app.Repository, Commit: strings.Repeat("a", 40)}, SourceDir: src,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return Config{Root: root, ArtifactDir: artifacts, App: app}, contract.Activation{ID: "op", App: app, Env: contract.Staging, Artifact: a}
}

// This verifies the actual adapters' file handoff, not the semantics of a Nix closure.
type fakeGuestBuild struct{}

func (fakeGuestBuild) Run(_ context.Context, job build.GuestJob) (build.GuestResult, error) {
	err := os.WriteFile(job.ExportPath, []byte("synthetic closure bytes"), 0600)
	return build.GuestResult{Root: "/nix/store/" + strings.Repeat("a", 32) + "-notes", Entrypoint: "bin/notes"}, err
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
	if err := os.Remove(a.Artifact.Location + ".root"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a.Artifact.Location+".root", []byte("/nix/store/"+strings.Repeat("b", 32)+"-notes\n"), 0400); err != nil {
		t.Fatal(err)
	}
	if verifyArtifact(cfg, a.Artifact) == nil {
		t.Fatal("accepted a well-formed root not bound to the manifest")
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
