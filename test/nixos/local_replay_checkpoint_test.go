package nixos_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/yesi-dev/yesi/internal/build"
	"github.com/yesi-dev/yesi/internal/contract"
)

const replayCheckpointVersion = 1

// The fixture runtime volume identity is repeated here so metadata tests can
// run without the Linux-only runtime helpers.
const replayVolumeID = "db78badf-7fe7-402b-8cb0-48ccdb29db3e"

// A replay checkpoint is the immutable outcome of one planned stop at B: the
// verified synthetic export, the retained notes volume and the stopped
// controller state. Replay copies it and calls Reattach; it never rebuilds or
// activates the app again.
type replayCheckpoint struct {
	Version         int                       `json:"version"`
	App             contract.App              `json:"app"`
	VolumeID        string                    `json:"volume_id"`
	Head            string                    `json:"head"`
	Receipt         contract.Receipt          `json:"receipt"`
	Artifact        contract.ArtifactManifest `json:"artifact"`
	ArtifactFiles   []string                  `json:"artifact_files"`
	Commits         []string                  `json:"commits"`
	Trace           []string                  `json:"trace"`
	VolumeDigest    string                    `json:"volume_digest"`
	ControlDBDigest string                    `json:"control_db_digest"`
	CreatedAt       string                    `json:"created_at"`
}

type replayStoppedState struct {
	Identity struct {
		App      contract.App         `json:"app"`
		Env      contract.Environment `json:"env"`
		VolumeID string               `json:"volume_id"`
		BootID   string               `json:"boot_id"`
	} `json:"identity"`
	Receipt contract.Receipt `json:"receipt"`
	Stopped bool             `json:"stopped"`
	Intent  json.RawMessage  `json:"intent"`
}

func replayFixtureApp() contract.App {
	return contract.App{Slug: "notes", Repository: contract.Repository{ID: 1, InstallationID: 2, Name: "fixture/notes"},
		StagingURL: "https://notes.example.test", TargetSystem: map[string]string{"arm64": "aarch64-linux", "amd64": "x86_64-linux"}[runtime.GOARCH]}
}

// validateReplayCheckpoint only reads the checkpoint. It derives every accepted
// path from validated metadata; no name from the checkpoint is joined to a read
// or write before the exact artifact set has been confirmed.
func checkReplayCheckpointRoot(root string) error {
	if !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return fmt.Errorf("checkpoint path is not absolute and clean")
	}
	realParent, err := filepath.EvalSymlinks(filepath.Dir(root))
	if err != nil {
		return fmt.Errorf("checkpoint parent path is missing")
	}
	real, err := filepath.EvalSymlinks(root)
	if err != nil || real != filepath.Join(realParent, filepath.Base(root)) {
		return fmt.Errorf("checkpoint path itself is a symlink or is missing")
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0222 != 0 {
		return fmt.Errorf("checkpoint directory is missing, symlinked or writable")
	}
	parent, err := os.Lstat(filepath.Dir(root))
	if err != nil || !parent.IsDir() || parent.Mode()&os.ModeSymlink != 0 || parent.Mode().Perm()&0022 != 0 {
		return fmt.Errorf("checkpoint parent directory is missing, symlinked or group/world writable")
	}
	return nil
}

func validateReplayCheckpoint(root string, meta replayCheckpoint, app contract.App, volumeID string) ([]string, error) {
	if err := checkReplayCheckpointRoot(root); err != nil {
		return nil, err
	}
	if meta.Version != replayCheckpointVersion || meta.App != app || meta.VolumeID != volumeID ||
		!contract.ValidCommit(meta.Head) || meta.Head != meta.Receipt.Commit || meta.Receipt.Phase != contract.Active ||
		meta.Receipt.App != meta.App.Slug || meta.Receipt.Env != contract.Staging || meta.Receipt.Generation != 2 ||
		!contract.ValidDigest(meta.Receipt.Digest) || meta.Receipt.OperationID == "" ||
		!contract.ValidDigest(meta.VolumeDigest) || !contract.ValidDigest(meta.ControlDBDigest) {
		return nil, fmt.Errorf("checkpoint metadata is not the active generation 2 B receipt")
	}
	if meta.Artifact.Commit != meta.Receipt.Commit || meta.Artifact.Digest != meta.Receipt.Digest ||
		meta.Artifact.Class != contract.LinuxGuest || !meta.Artifact.TestsPassed || meta.Artifact.Version != contract.ManifestVersion ||
		meta.Artifact.RepoID != meta.App.Repository.ID || meta.Artifact.TargetSystem != meta.App.TargetSystem {
		return nil, fmt.Errorf("checkpoint artifact does not match B")
	}
	if len(meta.Commits) != 3 || meta.Commits[1] != meta.Receipt.Commit {
		return nil, fmt.Errorf("checkpoint commits are not the A, B, C fixture revisions")
	}
	for i, sha := range meta.Commits {
		if !contract.ValidCommit(sha) || slices.Contains(meta.Commits[:i], sha) {
			return nil, fmt.Errorf("checkpoint commits are not distinct")
		}
	}
	if len(meta.Trace) < 3 || !strings.HasPrefix(meta.Trace[len(meta.Trace)-1], "stop ") {
		return nil, fmt.Errorf("checkpoint trace does not end at the planned stop")
	}

	base := strings.TrimPrefix(meta.Receipt.Digest, "sha256:")
	artifacts := filepath.Join(root, "artifacts")
	artifactsInfo, err := os.Lstat(artifacts)
	if err != nil || !artifactsInfo.IsDir() || artifactsInfo.Mode()&os.ModeSymlink != 0 || artifactsInfo.Mode().Perm()&0222 != 0 {
		return nil, fmt.Errorf("checkpoint artifacts directory is missing, symlinked or writable")
	}
	rootBytes, err := replayImmutableBytes(filepath.Join(artifacts, base+".root"), 256)
	if err != nil {
		return nil, err
	}
	rootText, ok := strings.CutSuffix(string(rootBytes), "\n")
	if !ok {
		return nil, fmt.Errorf("checkpoint store root descriptor has no newline")
	}
	manifestName, record := replayManifestFileName(meta.Artifact, rootText)
	expected := []string{base, base + ".root", manifestName}
	sort.Strings(expected)
	claimed := slices.Clone(meta.ArtifactFiles)
	sort.Strings(claimed)
	if len(claimed) != 3 || !slices.Equal(claimed, expected) {
		return nil, fmt.Errorf("checkpoint artifact list is not the exact three derived files: %v", meta.ArtifactFiles)
	}
	if !slices.Contains(meta.ArtifactFiles, base) || !slices.Contains(meta.ArtifactFiles, base+".root") {
		return nil, fmt.Errorf("checkpoint artifact list omits the retained export or root descriptor")
	}

	expectedPaths := map[string]bool{
		"checkpoint.json": true, "control.db": true,
		"runtime": true, "runtime/guest-state.json": true,
		"volume": true, "volume/notes.ext4": true,
		"artifacts": true,
	}
	for _, name := range expected {
		expectedPaths[filepath.Join("artifacts", name)] = true
	}
	expectedDirs := map[string]bool{"artifacts": true, "runtime": true, "volume": true}
	seen := make(map[string]bool, len(expectedPaths))
	err = filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if !expectedPaths[rel] {
			return fmt.Errorf("unexpected checkpoint entry %q", rel)
		}
		if seen[rel] {
			return fmt.Errorf("duplicate checkpoint entry %q", rel)
		}
		seen[rel] = true
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("checkpoint entry %q is a symlink", rel)
		}
		if info.IsDir() != expectedDirs[rel] {
			return fmt.Errorf("checkpoint entry %q has the wrong type", rel)
		}
		if info.IsDir() {
			if info.Mode().Perm()&0222 != 0 {
				return fmt.Errorf("checkpoint directory %q is writable", rel)
			}
			return nil
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0222 != 0 {
			return fmt.Errorf("checkpoint file %q is not an immutable regular file", rel)
		}
		max := int64(512 << 20)
		switch {
		case rel == "checkpoint.json" || rel == "runtime/guest-state.json" || strings.HasPrefix(rel, "artifacts/linux-manifest-"):
			max = 64 << 10
		case rel == filepath.Join("artifacts", base+".root"):
			max = 256
		case strings.HasPrefix(rel, "artifacts/"):
			max = build.LinuxExportLimit
		}
		if info.Size() < 1 || info.Size() > max {
			return fmt.Errorf("checkpoint file %q exceeds its size bound", rel)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for rel := range expectedPaths {
		if !seen[rel] {
			return nil, fmt.Errorf("checkpoint is missing %q", rel)
		}
	}
	if actual, err := replayImmutableBytes(filepath.Join(root, "artifacts", manifestName), 64<<10); err != nil || string(actual) != string(record) {
		return nil, fmt.Errorf("checkpoint manifest record does not match the validated artifact")
	}
	if digest, err := replayImmutableDigest(filepath.Join(root, "volume", "notes.ext4")); err != nil || digest != meta.VolumeDigest {
		return nil, fmt.Errorf("checkpoint volume bytes do not match the prepared fingerprint")
	}
	if digest, err := replayImmutableDigest(filepath.Join(root, "control.db")); err != nil || digest != meta.ControlDBDigest {
		return nil, fmt.Errorf("checkpoint control database does not match the prepared fingerprint")
	}
	return expected, nil
}

func replayManifestFileName(artifact contract.ArtifactManifest, rootText string) (string, []byte) {
	record, _ := json.Marshal(struct {
		Manifest contract.ArtifactManifest
		Root     string
	}{artifact, rootText})
	sum := sha256.Sum256(record)
	return "linux-manifest-" + hex.EncodeToString(sum[:]), record
}

func replayImmutableBytes(path string, max int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0222 != 0 || info.Size() < 1 || info.Size() > max {
		return nil, fmt.Errorf("checkpoint file is not an immutable bounded regular file: %s", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, max+1))
}

func replayBytesDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func replayFileDigest(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("not a regular file: %s", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

func replayImmutableDigest(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0222 != 0 {
		return "", fmt.Errorf("checkpoint file is not immutable: %s", path)
	}
	return replayFileDigest(path)
}

func copyReplayFile(t *testing.T, src, dest string, mode os.FileMode) {
	t.Helper()
	info, err := os.Lstat(src)
	mustReplayOK(t, err)
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("checkpoint input is not a regular file: %s", src)
	}
	in, err := os.Open(src)
	mustReplayOK(t, err)
	defer in.Close()
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	mustReplayOK(t, err)
	_, copyErr := io.Copy(out, in)
	mustReplayOK(t, mustReplayJoin(copyErr, out.Sync(), out.Close()))
	mustReplayOK(t, os.Chmod(dest, mode))
}

func readReplayFile(t *testing.T, path string, max int64) []byte {
	t.Helper()
	requireReplayFile(t, path, max)
	f, err := os.Open(path)
	mustReplayOK(t, err)
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	mustReplayOK(t, err)
	return b
}

func requireReplayFile(t *testing.T, path string, max int64) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0222 != 0 || info.Size() < 1 || info.Size() > max {
		t.Fatalf("checkpoint file is missing, writable or oversized: %s (%v)", path, err)
	}
}

func chmodReadOnlyTree(t *testing.T, root string) {
	t.Helper()
	mustReplayOK(t, filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if entry.IsDir() {
			return os.Chmod(path, 0500)
		}
		return os.Chmod(path, 0400)
	}))
}

func replayTreeFingerprint(t *testing.T, root string) string {
	t.Helper()
	type checkpointEntry struct {
		rel  string
		dir  bool
		mode os.FileMode
	}
	var entries []checkpointEntry
	mustReplayOK(t, filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil || rel == "." {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !entry.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("unexpected checkpoint entry %s", rel)
		}
		entries = append(entries, checkpointEntry{rel, entry.IsDir(), info.Mode().Perm()})
		return nil
	}))
	sort.Slice(entries, func(i, j int) bool { return entries[i].rel < entries[j].rel })
	h := sha256.New()
	for _, entry := range entries {
		_, _ = fmt.Fprintf(h, "%s %o\x00", entry.rel, entry.mode)
		if entry.dir {
			continue
		}
		f, err := os.Open(filepath.Join(root, entry.rel))
		mustReplayOK(t, err)
		_, copyErr := io.Copy(h, f)
		mustReplayOK(t, mustReplayJoin(copyErr, f.Close()))
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// phaseClock logs elapsed phases and the last completed phase even when the
// test fails, so a timeout can be attributed without re-running.
type phaseClock struct {
	t       *testing.T
	start   time.Time
	name    string
	started time.Time
	parts   []string
}

func newPhaseClock(t *testing.T) *phaseClock {
	c := &phaseClock{t: t, start: time.Now()}
	t.Cleanup(c.report)
	return c
}

func (c *phaseClock) begin(name string) {
	c.stop()
	c.name, c.started = name, time.Now()
}

func (c *phaseClock) stop() {
	if c.name == "" {
		return
	}
	c.parts = append(c.parts, fmt.Sprintf("%s=%s", c.name, time.Since(c.started).Round(time.Millisecond)))
	c.name = ""
}

// snapshot separates a phase that was still running when the test failed from
// phases that actually completed. A failed phase is never reported as complete.
func (c *phaseClock) snapshot(failed bool, now time.Time) (completed []string, inProgress string) {
	completed = slices.Clone(c.parts)
	if c.name == "" {
		return completed, ""
	}
	entry := fmt.Sprintf("%s=%s", c.name, now.Sub(c.started).Round(time.Millisecond))
	if failed {
		return completed, entry
	}
	return append(completed, entry), ""
}

func (c *phaseClock) report() {
	completed, inProgress := c.snapshot(c.t.Failed(), time.Now())
	last := "none"
	if n := len(completed); n > 0 {
		last, _, _ = strings.Cut(completed[n-1], "=")
	}
	message := fmt.Sprintf("elapsed phases (last completed: %s): %s", last, strings.Join(completed, " "))
	if inProgress != "" {
		message += "; in progress at failure: " + inProgress
	}
	c.t.Logf("%s; total=%s", message, time.Since(c.start).Round(time.Millisecond))
}

func mustReplayOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func mustReplayJoin(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// TestReplayCheckpointValidation covers the lightweight metadata and tree
// rejections. These tests never boot a guest or touch the shared fixture.
func TestReplayCheckpointValidation(t *testing.T) {
	valid, validMeta := newReplayCheckpointTree(t, nil)
	if _, err := validateReplayCheckpoint(valid, validMeta, replayFixtureApp(), replayVolumeID); err != nil {
		t.Fatalf("valid checkpoint was rejected: %v", err)
	}

	for _, tc := range []struct {
		name    string
		mutate  func(root string, meta *replayCheckpoint)
		after   func(root string, meta replayCheckpoint)
		wantErr string
	}{
		{"generation-three", func(_ string, meta *replayCheckpoint) { meta.Receipt.Generation = 3 }, nil, "generation 2"},
		{"arbitrary-artifact", func(_ string, meta *replayCheckpoint) {
			meta.ArtifactFiles[2] = "linux-manifest-" + strings.Repeat("0", 64)
		}, nil, "exact three derived files"},
		{"path-artifact", func(_ string, meta *replayCheckpoint) { meta.ArtifactFiles[1] = "../escape" }, nil, "exact three derived files"},
		{"extra-artifact-file", nil, func(root string, _ replayCheckpoint) {
			mustReplayOK(t, os.Chmod(filepath.Join(root, "artifacts"), 0700))
			writeReplayTestFile(t, root, "artifacts/extra", []byte("x"))
			mustReplayOK(t, os.Chmod(filepath.Join(root, "artifacts"), 0500))
		}, "unexpected checkpoint entry"},
		{"unexpected-root-entry", nil, func(root string, _ replayCheckpoint) {
			mustReplayOK(t, os.Chmod(root, 0700))
			writeReplayTestFile(t, root, "notes.txt", []byte("x"))
			mustReplayOK(t, os.Chmod(root, 0500))
		}, "unexpected checkpoint entry"},
		{"symlinked-export", nil, func(root string, meta replayCheckpoint) {
			artifacts := filepath.Join(root, "artifacts")
			mustReplayOK(t, os.Chmod(artifacts, 0700))
			export := filepath.Join(artifacts, strings.TrimPrefix(meta.Receipt.Digest, "sha256:"))
			mustReplayOK(t, os.Remove(export))
			mustReplayOK(t, os.Symlink("elsewhere", export))
			mustReplayOK(t, os.Chmod(artifacts, 0500))
		}, "symlink"},
		{"writable-artifacts-dir", nil, func(root string, _ replayCheckpoint) {
			mustReplayOK(t, os.Chmod(filepath.Join(root, "artifacts"), 0700))
		}, "writable"},
		{"volume-digest", nil, func(root string, _ replayCheckpoint) {
			path := filepath.Join(root, "volume", "notes.ext4")
			mustReplayOK(t, os.Chmod(path, 0600))
			mustReplayOK(t, os.WriteFile(path, []byte("changed volume bytes"), 0600))
			mustReplayOK(t, os.Chmod(path, 0400))
		}, "volume bytes"},
		{"control-db-digest", nil, func(root string, _ replayCheckpoint) {
			path := filepath.Join(root, "control.db")
			mustReplayOK(t, os.Chmod(path, 0600))
			mustReplayOK(t, os.WriteFile(path, []byte("changed database bytes"), 0600))
			mustReplayOK(t, os.Chmod(path, 0400))
		}, "control database"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, meta := newReplayCheckpointTree(t, tc.mutate)
			if tc.after != nil {
				tc.after(root, meta)
			}
			if _, err := validateReplayCheckpoint(root, meta, replayFixtureApp(), replayVolumeID); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("validation error = %v; want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestPhaseClockDoesNotReportFailedPhaseAsCompleted(t *testing.T) {
	start := time.Now()
	c := &phaseClock{start: start}
	c.begin("boot")
	c.started = start.Add(-time.Second)
	completed, inProgress := c.snapshot(true, start)
	if len(completed) != 0 || !strings.HasPrefix(inProgress, "boot=") {
		t.Fatalf("failed phase was treated as completed: %v; in progress %q", completed, inProgress)
	}
	completed, inProgress = c.snapshot(false, start)
	if len(completed) != 1 || inProgress != "" || !strings.HasPrefix(completed[0], "boot=") {
		t.Fatalf("successful phase was not completed: %v; in progress %q", completed, inProgress)
	}
	c.begin("reattach")
	c.begin("verify")
	completed, inProgress = c.snapshot(true, start)
	if len(completed) != 2 || !strings.HasPrefix(completed[0], "boot=") || !strings.HasPrefix(completed[1], "reattach=") || !strings.HasPrefix(inProgress, "verify=") {
		t.Fatalf("completed and in-progress phases were not separated: %v; %q", completed, inProgress)
	}
}

// newReplayCheckpointTree builds a small but exact checkpoint tree. The export
// bytes are synthetic; full load still verifies them through build.Verify.
func newReplayCheckpointTree(t *testing.T, mutate func(root string, meta *replayCheckpoint)) (string, replayCheckpoint) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "checkpoint")
	mustReplayOK(t, os.Mkdir(root, 0700))
	for _, dir := range []string{"runtime", "artifacts", "volume"} {
		mustReplayOK(t, os.Mkdir(filepath.Join(root, dir), 0700))
	}
	app := replayFixtureApp()
	commitB := strings.Repeat("b", 40)
	export := []byte("synthetic replay export\n")
	digest := replayBytesDigest(export)
	rootText := "/nix/store/" + strings.Repeat("c", 32) + "-notes"
	artifact := contract.ArtifactManifest{Version: contract.ManifestVersion, RepoID: app.Repository.ID, Commit: commitB,
		TargetSystem: app.TargetSystem, LockDigest: "sha256:" + strings.Repeat("d", 64), Digest: digest,
		Entrypoint: "bin/notes", Class: contract.LinuxGuest, TestsPassed: true, BuiltAt: time.Unix(0, 0).UTC()}
	base := strings.TrimPrefix(digest, "sha256:")
	manifestName, record := replayManifestFileName(artifact, rootText)
	volume := []byte("synthetic ext4 volume bytes")
	db := []byte("synthetic sqlite control database bytes")
	state, err := json.Marshal(map[string]any{
		"version":  1,
		"identity": map[string]any{"app": app, "env": contract.Staging, "volume_id": replayVolumeID, "boot_id": "prepared-boot"},
		"receipt":  contract.Receipt{OperationID: "job-2", App: app.Slug, Env: contract.Staging, Commit: commitB, Digest: digest, Generation: 2, Phase: contract.Active},
		"stopped":  true,
	})
	mustReplayOK(t, err)
	writeReplayTestFile(t, root, filepath.Join("artifacts", base), export)
	writeReplayTestFile(t, root, filepath.Join("artifacts", base+".root"), []byte(rootText+"\n"))
	writeReplayTestFile(t, root, filepath.Join("artifacts", manifestName), record)
	writeReplayTestFile(t, root, filepath.Join("volume", "notes.ext4"), volume)
	writeReplayTestFile(t, root, "control.db", db)
	writeReplayTestFile(t, root, filepath.Join("runtime", "guest-state.json"), state)
	meta := replayCheckpoint{Version: replayCheckpointVersion, App: app, VolumeID: replayVolumeID, Head: commitB,
		Receipt:  contract.Receipt{OperationID: "job-2", App: app.Slug, Env: contract.Staging, Commit: commitB, Digest: digest, Generation: 2, Phase: contract.Active},
		Artifact: artifact, ArtifactFiles: []string{base, base + ".root", manifestName},
		Commits:         []string{strings.Repeat("a", 40), commitB, strings.Repeat("e", 40)},
		Trace:           []string{"prepare boot-a 1 job-1", "stop boot-a 1", "prepare boot-b 2 job-2"},
		VolumeDigest:    "sha256:" + hex.EncodeToString(func() []byte { s := sha256.Sum256(volume); return s[:] }()),
		ControlDBDigest: "sha256:" + hex.EncodeToString(func() []byte { s := sha256.Sum256(db); return s[:] }()),
		CreatedAt:       time.Unix(0, 0).UTC().Format(time.RFC3339)}
	meta.Trace = append(meta.Trace, "stop boot-b 2")
	if mutate != nil {
		mutate(root, &meta)
	}
	metadata, err := json.Marshal(meta)
	mustReplayOK(t, err)
	writeReplayTestFile(t, root, "checkpoint.json", metadata)
	chmodReadOnlyTree(t, root)
	t.Cleanup(func() { makeReplayTestTreeRemovable(root) })
	return root, meta
}

func makeReplayTestTreeRemovable(root string) {
	_ = os.Chmod(root, 0700)
	_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if entry.IsDir() {
			_ = os.Chmod(path, 0700)
		} else {
			_ = os.Chmod(path, 0600)
		}
		return nil
	})
}

func writeReplayTestFile(t *testing.T, root, rel string, data []byte) {
	t.Helper()
	path := filepath.Join(root, rel)
	mustReplayOK(t, os.MkdirAll(filepath.Dir(path), 0700))
	mustReplayOK(t, os.WriteFile(path, data, 0600))
}
