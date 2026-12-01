package build

import (
	"context"
	"github.com/yesi-dev/yesi/internal/contract"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestTreeDigestAndRejection(t *testing.T) {
	d := t.TempDir()
	if err := os.WriteFile(filepath.Join(d, "file"), []byte("one"), 0600); err != nil {
		t.Fatal(err)
	}
	a, err := TreeDigest(d)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(d, "file"), []byte("two"), 0600)
	b, err := TreeDigest(d)
	if err != nil || a == b {
		t.Fatal("digest did not change")
	}
	os.Symlink("file", filepath.Join(d, "link"))
	if _, err = TreeDigest(d); err == nil {
		t.Fatal("symlink accepted")
	}
}
func TestRejectsBeforeExecution(t *testing.T) {
	repo := contract.Repository{ID: 1, InstallationID: 2, Name: "fixture/notes"}
	d := t.TempDir()
	os.WriteFile(filepath.Join(d, "flake.lock"), []byte("x"), 0600)
	m, err := NewMac(repo, []string{"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, err = m.Build(context.Background(), contract.BuildRequest{App: contract.App{Repository: repo, TargetSystem: "aarch64-darwin"}, Revision: contract.Revision{Repository: repo, Commit: "0123456789012345678901234567890123456789"}, SourceDir: d}, nil)
	if err == nil {
		t.Fatal("unapproved source accepted")
	}
	ok, err := m.Available(context.Background(), contract.Artifact{Manifest: contract.ArtifactManifest{Class: contract.LinuxGuest}})
	if err != nil || ok {
		t.Fatal("production class accepted")
	}
}

func TestMacFixtureBuild(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("trusted Mac adapter")
	}
	src, err := filepath.Abs("../../examples/notes")
	if err != nil {
		t.Fatal(err)
	}
	digest, err := TreeDigest(src)
	if err != nil {
		t.Fatal(err)
	}
	repo := contract.Repository{ID: 1, InstallationID: 2, Name: "fixture/notes"}
	m, err := NewMac(repo, []string{digest}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target := map[string]string{"arm64": "aarch64-darwin", "amd64": "x86_64-darwin"}[runtime.GOARCH]
	req := contract.BuildRequest{App: contract.App{Repository: repo, TargetSystem: target}, Revision: contract.Revision{Repository: repo, Commit: "0123456789012345678901234567890123456789"}, SourceDir: src}
	a, err := m.Build(context.Background(), req, func(s string) { t.Log(s) })
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(a.Location) || a.Manifest.Entrypoint != "bin/notes" || a.Manifest.Class != contract.DevFixture {
		t.Fatal(a)
	}
	ok, err := m.Available(context.Background(), a)
	if err != nil || !ok {
		t.Fatalf("available %v %v", ok, err)
	}
	if err = os.Chmod(a.Location, 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(a.Location, []byte("tampered"), 0500); err != nil {
		t.Fatal(err)
	}
	ok, err = m.Available(context.Background(), a)
	if err != nil || ok {
		t.Fatal("tampering accepted")
	}
}
