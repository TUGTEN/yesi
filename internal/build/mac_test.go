package build

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/yesi-dev/yesi/internal/contract"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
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

func TestManifestProvenanceAndAtomicPublication(t *testing.T) {
	repo := contract.Repository{ID: 1, InstallationID: 2, Name: "fixture/notes"}
	m, err := NewMac(repo, []string{"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "source")
	data := []byte("artifact bytes")
	if err = os.WriteFile(source, data, 0600); err != nil {
		t.Fatal(err)
	}
	sum := digestBytes(data)
	dest := filepath.Join(m.dir, strings.TrimPrefix(sum, "sha256:"))
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); errs <- publishFile(m.dir, dest, source, 0500, sum) }()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	manifest := contract.ArtifactManifest{Version: 1, RepoID: 1, Commit: strings.Repeat("a", 40), TargetSystem: "aarch64-darwin", LockDigest: digestBytes([]byte("lock")), Digest: sum, Entrypoint: "bin/notes", Class: contract.DevFixture, TestsPassed: true, BuiltAt: time.Now().UTC()}
	a := contract.Artifact{Location: dest, Manifest: manifest}
	if ok, _ := m.Available(context.Background(), a); ok {
		t.Fatal("unpublished manifest accepted")
	}
	if err = m.storeManifest(manifest); err != nil {
		t.Fatal(err)
	}
	if ok, err := m.Available(context.Background(), a); err != nil || !ok {
		t.Fatalf("available: %v %v", ok, err)
	}
	reopened, err := NewMac(repo, []string{"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, m.dir)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := reopened.Available(context.Background(), a); err != nil || !ok {
		t.Fatal("manifest not persistent", err)
	}
	for _, mutate := range []func(*contract.ArtifactManifest){func(m *contract.ArtifactManifest) { m.Commit = strings.Repeat("b", 40) }, func(m *contract.ArtifactManifest) { m.TargetSystem = "x86_64-darwin" }, func(m *contract.ArtifactManifest) { m.LockDigest = digestBytes([]byte("other")) }, func(m *contract.ArtifactManifest) { m.Entrypoint = "bin/other" }} {
		changed := a
		mutate(&changed.Manifest)
		if ok, err := m.Available(context.Background(), changed); err != nil || ok {
			t.Fatalf("altered manifest accepted: %v %v", ok, err)
		}
	}
	b, _ := json.Marshal(manifest)
	mp := m.manifestPath(b)
	if err = os.Chmod(mp, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(mp, bytes.Repeat([]byte("x"), len(b)), 0600); err != nil {
		t.Fatal(err)
	}
	if ok, err := m.Available(context.Background(), a); err != nil || ok {
		t.Fatal("altered stored manifest accepted")
	}
	if err = m.storeManifest(manifest); err == nil {
		t.Fatal("collision accepted")
	}
	if err = os.WriteFile(source, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = publishFile(m.dir, filepath.Join(m.dir, "other"), source, 0500, sum); err == nil {
		t.Fatal("wrong source digest accepted")
	}
}
func TestTreeDigestGitExecutableMarker(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f")
	if err := os.WriteFile(path, []byte("x"), 0700); err != nil {
		t.Fatal(err)
	}
	a, err := TreeDigest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(path, 0755); err != nil {
		t.Fatal(err)
	}
	b, err := TreeDigest(dir)
	if err != nil || a != b {
		t.Fatal("group/other modes changed digest")
	}
	if err = os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	c, err := TreeDigest(dir)
	if err != nil || c == b {
		t.Fatal("executable marker ignored")
	}
}
func TestBoundedOutput(t *testing.T) {
	b := &boundedOutput{limit: 4}
	n, err := b.Write([]byte("abcdef"))
	if n != 6 || err != nil || b.buf.String() != "abcd" {
		t.Fatal(n, err, b.buf.String())
	}
	b.Write([]byte("more"))
	if b.buf.String() != "abcd" {
		t.Fatal("output exceeded limit")
	}
}
