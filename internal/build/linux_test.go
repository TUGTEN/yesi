package build

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yesi-dev/yesi/internal/contract"
)

type linuxFake struct {
	fail    bool
	root    string
	payload string
	job     GuestJob
}

func (f *linuxFake) Run(ctx context.Context, j GuestJob) (GuestResult, error) {
	f.job = j
	if f.fail {
		return GuestResult{}, errors.New("checks failed")
	}
	if err := os.WriteFile(j.ExportPath, []byte(f.payload), 0600); err != nil {
		return GuestResult{}, err
	}
	return GuestResult{f.root, "bin/notes"}, nil
}
func TestLinuxLifecycleAndIntegrity(t *testing.T) {
	repo := contract.Repository{ID: 1, InstallationID: 2, Name: "fixture/notes"}
	dir := filepath.Join(t.TempDir(), "artifacts")
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "flake.lock"), []byte("lock"), 0600); err != nil {
		t.Fatal(err)
	}
	f := &linuxFake{root: "/nix/store/" + strings.Repeat("a", 32) + "-notes", payload: "closure"}
	l, err := NewLinux(LinuxConfig{Repo: repo, TargetSystem: "x86_64-linux", ArtifactDir: dir, Runner: f, MaxExportBytes: 100})
	if err != nil {
		t.Fatal(err)
	}
	req := contract.BuildRequest{App: contract.App{Repository: repo, TargetSystem: "x86_64-linux"}, Revision: contract.Revision{Repository: repo, Commit: strings.Repeat("a", 40)}, SourceDir: src}
	a, err := l.Build(context.Background(), req, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Dir(f.job.SourceDir)); !os.IsNotExist(err) {
		t.Fatal("job not removed")
	}
	if a.Manifest.Class != contract.LinuxGuest {
		t.Fatal(a)
	}
	if ok, _ := l.Available(context.Background(), a); !ok {
		t.Fatal("not available")
	}
	wrong := a
	wrong.Manifest.Class = contract.DevFixture
	if ok, _ := l.Available(context.Background(), wrong); ok {
		t.Fatal("wrong class")
	}
	wrong = a
	wrong.Manifest.Commit = strings.Repeat("b", 40)
	if ok, _ := l.Available(context.Background(), wrong); ok {
		t.Fatal("wrong manifest")
	}
	if err = os.Chmod(a.Location+".root", 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(a.Location+".root", []byte("/nix/store/"+strings.Repeat("b", 32)+"-other\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if ok, _ := l.Available(context.Background(), a); ok {
		t.Fatal("wrong root")
	}
	f.fail = true
	if _, err = l.Build(context.Background(), req, nil); err == nil {
		t.Fatal("guest failure accepted")
	}
	if _, err = os.Stat(filepath.Dir(f.job.SourceDir)); !os.IsNotExist(err) {
		t.Fatal("failed job not removed")
	}
	f.fail = false
	f.payload = strings.Repeat("x", 101)
	if _, err = l.Build(context.Background(), req, nil); err == nil {
		t.Fatal("oversized export")
	}
	os.Remove(filepath.Join(src, "flake.lock"))
	if _, err = l.Build(context.Background(), req, nil); err == nil {
		t.Fatal("missing lock")
	}
}
func TestLinuxRejectsConfigurationAndSource(t *testing.T) {
	repo := contract.Repository{ID: 1, InstallationID: 2, Name: "fixture/notes"}
	if _, err := NewLinux(LinuxConfig{Repo: repo, TargetSystem: "x86_64-linux", ArtifactDir: t.TempDir()}); err == nil {
		t.Fatal("missing launcher")
	}
	src := t.TempDir()
	os.WriteFile(filepath.Join(src, "flake.lock"), []byte("lock"), 0600)
	os.Symlink("flake.lock", filepath.Join(src, "link"))
	f := &linuxFake{}
	l, err := NewLinux(LinuxConfig{Repo: repo, TargetSystem: "x86_64-linux", ArtifactDir: filepath.Join(t.TempDir(), "artifacts"), Runner: f, MaxSourceBytes: 10})
	if err != nil {
		t.Fatal(err)
	}
	req := contract.BuildRequest{App: contract.App{Repository: repo, TargetSystem: "x86_64-linux"}, Revision: contract.Revision{Repository: repo, Commit: strings.Repeat("a", 40)}, SourceDir: src}
	if _, err = l.Build(context.Background(), req, nil); err == nil {
		t.Fatal("symlink")
	}
	os.Remove(filepath.Join(src, "link"))
	os.WriteFile(filepath.Join(src, "large"), []byte(strings.Repeat("x", 11)), 0600)
	if _, err = l.Build(context.Background(), req, nil); err == nil {
		t.Fatal("source limit")
	}
}

func TestLinuxDefaultExportLimit(t *testing.T) {
	repo := contract.Repository{ID: 1, InstallationID: 2, Name: "fixture/notes"}
	l, err := NewLinux(LinuxConfig{Repo: repo, TargetSystem: "x86_64-linux", ArtifactDir: filepath.Join(t.TempDir(), "artifacts"), Runner: &linuxFake{}})
	if err != nil {
		t.Fatal(err)
	}
	if l.c.MaxExportBytes != 128<<20 {
		t.Fatalf("default export limit = %d", l.c.MaxExportBytes)
	}
}

func TestLinuxBuildSlotCancellation(t *testing.T) {
	repo := contract.Repository{ID: 1, InstallationID: 2, Name: "fixture/notes"}
	l, err := NewLinux(LinuxConfig{Repo: repo, TargetSystem: "x86_64-linux", ArtifactDir: filepath.Join(t.TempDir(), "artifacts"), Runner: &linuxFake{}})
	if err != nil {
		t.Fatal(err)
	}
	l.buildSlot <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := contract.BuildRequest{App: contract.App{Repository: repo, TargetSystem: "x86_64-linux"}, Revision: contract.Revision{Repository: repo, Commit: strings.Repeat("a", 40)}}
	if _, err := l.Build(ctx, req, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation waiting for slot, got %v", err)
	}
	<-l.buildSlot
}
