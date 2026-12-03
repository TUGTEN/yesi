package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yesi-dev/yesi/internal/guestruntime"
)

// fakeRoot creates a private tree that stands in for the declared store root,
// with a real executable entrypoint at bin/notes.
func fakeRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "bin"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "bin", "notes"), []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}
	return root
}

func exportDigest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// nixRunner answers the closure questions for root and records the bytes and the
// file handed to nix-store --import instead of running the real store tool. The
// synthetic closure path keeps the store-shape check independent of the
// temporary tree that stands in for the declared root.
func nixRunner(root string) *fakeRunner {
	closure := "/nix/store/" + strings.Repeat("0", 32) + "-notes"
	return &fakeRunner{
		output: map[string]string{
			mainPIDKey(): "0\n",
			tool("nix-store") + " --query --requisites " + root: closure + "\n",
		},
		stdout:    map[string]string{tool("nix-store") + " --import": root + "\n"},
		stdin:     map[string][]byte{},
		stdinPath: map[string]string{},
	}
}

func TestVerifyExportImportsTheStagedBytes(t *testing.T) {
	a := testAgent(t)
	root := fakeRoot(t)
	export := []byte("verified-export-bytes")
	path := filepath.Join(a.HandoffMount, "export")
	if err := os.WriteFile(path, export, 0600); err != nil {
		t.Fatal(err)
	}
	importKey := tool("nix-store") + " --import"
	runner := nixRunner(root)
	runner.onRun = func(key string) {
		if key == importKey {
			if err := os.WriteFile(path, []byte("replaced-during-import"), 0600); err != nil {
				t.Error(err)
			}
		}
	}
	a.run = runner
	job := guestruntime.Job{Root: root, Entrypoint: "bin/notes", MaxExportBytes: 1 << 20, Digest: exportDigest(export)}
	if err := a.verifyExport(context.Background(), path, job); err != nil {
		t.Fatal(err)
	}
	if got := runner.stdin[importKey]; !bytes.Equal(got, export) {
		t.Fatalf("imported bytes changed with the handoff export: %q", got)
	}
	staged := runner.stdinPath[importKey]
	if staged == "" || staged == path || filepath.Dir(staged) != a.StateDir {
		t.Fatalf("import did not read a guest-private copy: %q", staged)
	}
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Fatal("staged export was not removed after import")
	}
}

func TestVerifyExportRejectsDigestMismatchBeforeImport(t *testing.T) {
	a := testAgent(t)
	root := fakeRoot(t)
	export := []byte("verified-export-bytes")
	path := filepath.Join(a.HandoffMount, "export")
	if err := os.WriteFile(path, export, 0600); err != nil {
		t.Fatal(err)
	}
	runner := nixRunner(root)
	a.run = runner
	job := guestruntime.Job{Root: root, Entrypoint: "bin/notes", MaxExportBytes: 1 << 20, Digest: exportDigest([]byte("other"))}
	err := a.verifyExport(context.Background(), path, job)
	if err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatalf("verify accepted mismatched export bytes: %v", err)
	}
	if strings.Contains(strings.Join(runner.runs, "\n"), "--import") {
		t.Fatal("mismatched export reached the store import")
	}
}

func TestVerifyExportBoundsTheExportBytes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		export []byte
		max    int64
	}{
		{"empty", nil, 4096},
		{"oversized", bytes.Repeat([]byte{0x2a}, 4097), 4096},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := testAgent(t)
			root := fakeRoot(t)
			path := filepath.Join(a.HandoffMount, "export")
			if err := os.WriteFile(path, tc.export, 0600); err != nil {
				t.Fatal(err)
			}
			runner := nixRunner(root)
			a.run = runner
			job := guestruntime.Job{Root: root, Entrypoint: "bin/notes", MaxExportBytes: tc.max, Digest: exportDigest(tc.export)}
			if err := a.verifyExport(context.Background(), path, job); err == nil {
				t.Fatal("verify accepted an unbounded export")
			}
			if strings.Contains(strings.Join(runner.runs, "\n"), "--import") {
				t.Fatal("unbounded export reached the store import")
			}
		})
	}
}

func TestVerifyExportRejectsEntrypointOutsideTheRoot(t *testing.T) {
	a := testAgent(t)
	root := fakeRoot(t)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "notes"), []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(root, "bin")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "bin")); err != nil {
		t.Fatal(err)
	}
	export := []byte("verified-export-bytes")
	path := filepath.Join(a.HandoffMount, "export")
	if err := os.WriteFile(path, export, 0600); err != nil {
		t.Fatal(err)
	}
	a.run = nixRunner(root)
	job := guestruntime.Job{Root: root, Entrypoint: "bin/notes", MaxExportBytes: 1 << 20, Digest: exportDigest(export)}
	err := a.verifyExport(context.Background(), path, job)
	if err == nil || !strings.Contains(err.Error(), "entrypoint") {
		t.Fatalf("verify accepted a symlinked entrypoint parent: %v", err)
	}
}

func TestStageExportKeepsExactBoundedCopy(t *testing.T) {
	a := testAgent(t)
	export := []byte("verified-export-bytes")
	source := filepath.Join(a.HandoffMount, "export")
	if err := os.WriteFile(source, export, 0600); err != nil {
		t.Fatal(err)
	}
	staged, digest, err := a.stageExport(source, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if digest != exportDigest(export) {
		t.Fatalf("staged digest: %q", digest)
	}
	if staged == source || filepath.Dir(staged) != a.StateDir {
		t.Fatalf("staged export is not guest-private: %q", staged)
	}
	if err := os.Remove(source); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(staged)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(b, export) {
		t.Fatalf("staged copy changed with the handoff export: %q", b)
	}
	info, err := os.Stat(staged)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("staged export mode: %v", info.Mode())
	}
	if _, _, err := a.stageExport(source, 1<<20); err == nil {
		t.Fatal("stage accepted a missing export")
	}
}

func TestStatWithinRootRejectsSymlinkComponentsAndEscapes(t *testing.T) {
	root := fakeRoot(t)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "notes"), []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "notes"), filepath.Join(root, "bin", "linked")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "bin", "plain"), []byte("#!/bin/sh\n"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		rel  string
		ok   bool
	}{
		{"entrypoint", "bin/notes", true},
		{"not-executable", "bin/plain", true},
		{"parent-symlink", "link/notes", false},
		{"leaf-symlink", "bin/linked", false},
		{"escape", "../notes", false},
		{"missing", "bin/missing", false},
		{"unclean", "bin/../bin/notes", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := statWithinRoot(root, tc.rel)
			if tc.ok && err != nil {
				t.Fatalf("rejected a real path: %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("accepted a path outside the real tree")
			}
		})
	}
	if err := checkEntrypoint(root, "bin/plain"); err == nil {
		t.Fatal("accepted a non-executable entrypoint")
	}
	if err := checkEntrypoint(root, "bin/linked"); err == nil {
		t.Fatal("accepted a symlinked entrypoint")
	}
	if err := checkEntrypoint(root, "link/notes"); err == nil {
		t.Fatal("accepted an entrypoint below a symlink")
	}
	linkedRoot := filepath.Join(t.TempDir(), "root")
	if err := os.Symlink(root, linkedRoot); err != nil {
		t.Fatal(err)
	}
	if err := checkEntrypoint(linkedRoot, "bin/notes"); err == nil {
		t.Fatal("accepted a symlinked root")
	}
}
