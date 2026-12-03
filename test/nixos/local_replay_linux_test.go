package nixos_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/yesi-dev/yesi/internal/build"
	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/statedb"
)

// TestLocalStagingCheckpointPrepare runs A -> B once and records the planned
// stop at B as a read-only checkpoint for TestLocalStagingBReplay.
func TestLocalStagingCheckpointPrepare(t *testing.T) {
	if os.Getenv("YESI_LOCAL_STAGING") != "1" {
		t.Skip("use run-local-staging.sh --prepare-checkpoint")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 46*time.Minute)
	defer cancel()
	clock := newPhaseClock(t)
	checkpoint := replayCheckpointPath(t)
	runtimeExe, mkfs := replayRuntimeBinaries(t)
	commits := replayCommits(t)
	a, b := commits[0], commits[1]
	guest, err := newRuntimeVM(ctx, t, runtimeExe, mkfs)
	mustOK(t, err)
	lifecycle := guest.serveLifecycle(t)
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	mustOK(t, err)
	defer listener.Close()
	route := loopbackRoute{"http://" + listener.Addr().String(), &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 10 * time.Second}}
	cfg := controllerConfig{Root: t.TempDir(), GuestDir: guest.dir, Head: a}
	mustOK(t, os.Mkdir(cfg.hostConfig(nil).Root, 0700))
	clock.begin("controller-start")
	p, startup := startController(t, ctx, listener, cfg)
	if startup.Problem != nil || startup.Ready || startup.Receipt.Phase != contract.Unknown {
		t.Fatalf("initial observation: %+v", startup)
	}
	enrolled := p.call(t, controllerCommand{Verb: "enroll"}).Reply
	if !enrolled.OK {
		t.Fatal(enrolled.Problem)
	}
	route.get(t, "/version", 503)
	clock.begin("build-activate-a")
	_, activeA := deployFixture(t, p, a, 1)
	ra := inspectActive(t, ctx, guest, activeA)
	route.request(t, "POST", "/notes", false, 401)
	route.request(t, "POST", "/notes", true, 201)
	assertService(t, route, "A", "local recovery note", ra)
	clock.begin("build-activate-b")
	builtB, activeB := deployFixture(t, p, b, 2)
	rb := inspectActive(t, ctx, guest, activeB)
	assertService(t, route, "B", migratedNote, rb)
	assertMigration(t, ctx, guest)
	traceBytes, err := guest.run(ctx, "trace")
	mustOK(t, err)
	trace := strings.Split(strings.TrimSpace(string(traceBytes)), "\n")
	if len(trace) != 3 {
		t.Fatalf("unexpected trace before the planned stop: %q", trace)
	}
	clock.begin("planned-stop")
	if err := p.call(t, controllerCommand{Verb: "stop", Receipt: activeB}).Problem; err != nil {
		t.Fatal(err)
	}
	assertLifecycle(t, lifecycle, 1, 1, false)
	route.get(t, "/version", 503)
	stopped := snapshotStoppedFixture(t, ctx, cfg, guest)
	p.stop(t, cfg)
	clock.begin("checkpoint-write")
	writeReplayCheckpoint(t, checkpoint, cfg.hostConfig(nil).ArtifactDir, stopped, builtB, activeB, append(trace, stopEvent(rb)), commits)
	clock.stop()
	t.Logf("checkpoint %s prepared: commit=%s operation=%s generation=%d digest=%s", checkpoint, activeB.Commit, activeB.OperationID, activeB.Generation, activeB.Digest)
}

// TestLocalStagingBReplay reattaches B on a fresh runtime system disk from a
// private copy of the prepared checkpoint. A pass proves the real reattach path
// without a build or another activation.
func TestLocalStagingBReplay(t *testing.T) {
	if os.Getenv("YESI_LOCAL_STAGING") != "1" {
		t.Skip("use run-local-staging.sh --replay-checkpoint")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 24*time.Minute)
	defer cancel()
	clock := newPhaseClock(t)
	checkpoint := replayCheckpointPath(t)
	runtimeExe := replayRuntimeExecutable(t)
	clock.begin("checkpoint-verify")
	meta, stopped := loadReplayCheckpoint(t, checkpoint)
	before := replayTreeFingerprint(t, checkpoint)
	wantVolume := meta.VolumeDigest

	clock.begin("private-copy")
	guest, err := newReplayRuntimeVM(ctx, t, runtimeExe, filepath.Join(checkpoint, "volume", "notes.ext4"))
	mustOK(t, err)
	guest.fixtureWrite = true
	lifecycle := guest.serveLifecycle(t)
	cfg, artifact := cloneReplayCheckpoint(t, checkpoint, meta, guest)
	setReplayChildEnvironment(t, meta)
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	mustOK(t, err)
	defer listener.Close()
	route := loopbackRoute{"http://" + listener.Addr().String(), &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 10 * time.Second}}
	clock.begin("controller-start")
	p, startup := startController(t, ctx, listener, cfg)
	if startup.Ready || startup.Problem == nil || startup.Problem.Reason != contract.Blocked {
		t.Fatalf("planned stop was not observed as blocked at startup: %+v", startup)
	}
	route.get(t, "/version", 503)
	clock.begin("reattach")
	if err := p.call(t, controllerCommand{Verb: "reattach", Artifact: artifact}).Problem; err != nil {
		t.Fatal(err)
	}
	clock.begin("verify")
	assertLifecycle(t, lifecycle, 1, 1, true)
	rb := inspectActive(t, ctx, guest, meta.Receipt)
	if rb.BootID == stopped.Identity.BootID || rb.VolumeID != meta.VolumeID {
		t.Fatalf("replay reused a boot or volume: stopped=%+v replay=%+v", stopped.Identity, rb)
	}
	assertService(t, route, "replay B", migratedNote, rb)
	assertMigration(t, ctx, guest)
	assertGuestTrace(t, ctx, guest, append(slices.Clone(meta.Trace), startEvent("resume", rb)))
	assertCurrent(t, p, meta.Head, meta.Receipt)
	ready := p.call(t, controllerCommand{Verb: "wait-ready", Commit: meta.Head}).Reply
	if !ready.OK || ready.Ready == nil || ready.Ready.Receipt != meta.Receipt {
		t.Fatalf("wait-ready did not confirm the stopped B receipt: %+v", ready)
	}
	if job := p.call(t, controllerCommand{Verb: "job", Commit: meta.Head}); job.Problem != nil || job.Job.State != "done" || job.Job.Operation != meta.Receipt.OperationID {
		t.Fatalf("replay changed the completed B job: %+v", job)
	}
	if got := artifactNames(t, cfg); !slices.Equal(got, meta.ArtifactFiles) {
		t.Fatalf("replay changed the artifact set: %v; want %v", got, meta.ArtifactFiles)
	}
	if _, err := os.Stat(filepath.Join(cfg.Root, "build-trace.jsonl")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("replay started a build")
	}
	clock.begin("planned-stop")
	if err := p.call(t, controllerCommand{Verb: "stop", Receipt: meta.Receipt}).Problem; err != nil {
		t.Fatal(err)
	}
	assertLifecycle(t, lifecycle, 1, 1, false)
	p.stop(t, cfg)
	clock.stop()
	if after := replayTreeFingerprint(t, checkpoint); after != before {
		t.Fatalf("replay changed the checkpoint: %s -> %s", before, after)
	}
	t.Logf("replay verified: boot=%s volume=%s operation=%s generation=%d digest=%s, no build or activation", rb.BootID, rb.VolumeID, rb.Receipt.OperationID, rb.Receipt.Generation, rb.Receipt.Digest)

	for _, tc := range []struct {
		name, message string
		requests      int
		launches      int
	}{
		{"missing-disk", "volume or replacement guest unavailable", 1, 0},
		{"conflicting-receipt", "reattach artifact conflicts with the stopped receipt", 0, 0},
		{"mismatched-export", "reattach export could not be verified", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			phases := newPhaseClock(t)
			phases.begin("private-copy")
			negative, err := newReplayRuntimeVM(ctx, t, runtimeExe, filepath.Join(checkpoint, "volume", "notes.ext4"))
			mustOK(t, err)
			cloneCfg, cloneArtifact := cloneReplayCheckpoint(t, checkpoint, meta, negative)
			switch tc.name {
			case "missing-disk":
				mustOK(t, os.Remove(negative.volume))
			case "conflicting-receipt":
				rewriteReplayStateReceipt(t, filepath.Join(cloneCfg.hostConfig(nil).Root, "guest-state.json"), meta.Commits[0])
			case "mismatched-export":
				corruptReplayExport(t, cloneArtifact.Location)
			}
			l := negative.serveLifecycle(t)
			phases.begin("controller-start")
			child, initial := startController(t, ctx, listener, cloneCfg)
			if initial.Ready || initial.Problem == nil || initial.Problem.Reason != contract.Blocked {
				t.Fatalf("bad checkpoint input was not blocked at startup: %+v", initial)
			}
			route.get(t, "/version", 503)
			phases.begin("reattach-refused")
			problem := child.call(t, controllerCommand{Verb: "reattach", Artifact: cloneArtifact}).Problem
			if problem == nil || problem.Reason != contract.Blocked || !strings.Contains(problem.Message, tc.message) {
				t.Fatalf("wrong replay refusal: %v", problem)
			}
			route.get(t, "/version", 503)
			// A second deliberate request must also refuse without another boot.
			if again := child.call(t, controllerCommand{Verb: "reattach", Artifact: cloneArtifact}).Problem; again == nil || again.Reason != contract.Blocked {
				t.Fatalf("refused replay was retried: %v", again)
			}
			assertLifecycle(t, l, tc.requests, tc.launches, false)
			switch tc.name {
			case "missing-disk":
				if _, err := os.Lstat(negative.volume); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("missing disk was initialized: %v", err)
				}
			case "conflicting-receipt":
				if got := replayStateReceiptCommit(t, filepath.Join(cloneCfg.hostConfig(nil).Root, "guest-state.json")); got != meta.Commits[0] {
					t.Fatalf("conflicting receipt was edited: %q", got)
				}
				if mustReplayDigest(t, cloneArtifact.Location) != meta.Receipt.Digest {
					t.Fatal("conflicting receipt changed the private export")
				}
			case "mismatched-export":
				if mustReplayDigest(t, negative.volume) != wantVolume {
					t.Fatal("mismatched export touched the retained disk")
				}
			}
			if got := artifactNames(t, cloneCfg); !slices.Equal(got, meta.ArtifactFiles) {
				t.Fatalf("negative replay changed the artifact set: %v", got)
			}
			if _, err := os.Stat(filepath.Join(cloneCfg.Root, "build-trace.jsonl")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("negative replay started a build")
			}
			child.stop(t, cloneCfg)
			phases.stop()
			t.Logf("%s: blocked (%s), route 503, boot requests=%d launches=%d, no build or activation", tc.name, problem.Message, tc.requests, tc.launches)
		})
	}
	if after := replayTreeFingerprint(t, checkpoint); after != before {
		t.Fatalf("negative replay changed the checkpoint: %s -> %s", before, after)
	}
}

func replayCheckpointPath(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("YESI_REPLAY_CHECKPOINT"); p != "" {
		if !filepath.IsAbs(p) {
			t.Fatalf("replay checkpoint path must be absolute: %q", p)
		}
		return p
	}
	if d := os.Getenv("STATE_DIRECTORY"); filepath.IsAbs(d) {
		return filepath.Join(d, "replay-checkpoint")
	}
	t.Fatal("missing YESI_REPLAY_CHECKPOINT")
	return ""
}

func replayRuntimeBinaries(t *testing.T) (string, string) {
	t.Helper()
	exe := replayRuntimeExecutable(t)
	mkfs := os.Getenv("YESI_MKFS")
	if !filepath.IsAbs(mkfs) {
		t.Fatal("missing volume provisioning tool")
	}
	return exe, mkfs
}

func replayRuntimeExecutable(t *testing.T) string {
	t.Helper()
	exe := os.Getenv("YESI_RUNTIME_VM")
	if !filepath.IsAbs(exe) {
		t.Fatal("missing pinned runtime VM")
	}
	return exe
}

func mustReplayDigest(t *testing.T, path string) string {
	t.Helper()
	digest, err := replayFileDigest(path)
	mustOK(t, err)
	return digest
}

func replayCommits(t *testing.T) []string {
	t.Helper()
	a, b, c := os.Getenv("YESI_NOTES_COMMIT"), os.Getenv("YESI_NOTES_B"), os.Getenv("YESI_NOTES_C")
	for _, sha := range []string{a, b, c} {
		if !contract.ValidCommit(sha) {
			t.Fatal("expected three distinct local archive commits")
		}
	}
	if a == b || b == c || a == c {
		t.Fatal("expected three distinct local archive commits")
	}
	return []string{a, b, c}
}

// writeReplayCheckpoint captures one stopped fixture without overwriting an
// earlier checkpoint. Every file is made read-only before the directory is
// renamed into place.
func writeReplayCheckpoint(t *testing.T, path, artifactDir string, s stoppedFixture, artifact contract.ArtifactManifest, r contract.Receipt, trace, commits []string) {
	t.Helper()
	if artifact.Commit != r.Commit || artifact.Digest != r.Digest {
		t.Fatalf("stopped receipt does not match its artifact: %+v vs %+v", r, artifact)
	}
	parent := filepath.Dir(path)
	mustOK(t, os.MkdirAll(parent, 0700))
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("checkpoint %s already exists; remove it deliberately before preparing a new one", path)
	}
	tmp, err := os.MkdirTemp(parent, ".replay-checkpoint-")
	mustOK(t, err)
	defer os.RemoveAll(tmp)
	for _, dir := range []string{"runtime", "artifacts", "volume"} {
		mustOK(t, os.Mkdir(filepath.Join(tmp, dir), 0700))
	}
	base := strings.TrimPrefix(r.Digest, "sha256:")
	rootBytes, err := replayImmutableBytes(filepath.Join(artifactDir, base+".root"), 256)
	mustOK(t, err)
	rootText, ok := strings.CutSuffix(string(rootBytes), "\n")
	if !ok {
		t.Fatal("prepared store root descriptor has no newline")
	}
	manifestName, _ := replayManifestFileName(artifact, rootText)
	files := []string{base, base + ".root", manifestName}
	sort.Strings(files)
	copyFixtureFile(t, s.state, filepath.Join(tmp, "runtime", "guest-state.json"))
	copyFixtureFile(t, s.db, filepath.Join(tmp, "control.db"))
	copyFixtureFile(t, s.volume, filepath.Join(tmp, "volume", "notes.ext4"))
	for _, name := range files {
		copyReplayFile(t, filepath.Join(artifactDir, name), filepath.Join(tmp, "artifacts", name), 0400)
	}
	if _, ok := build.VerifyLinuxArtifact(filepath.Join(tmp, "artifacts"), replayFixtureApp(), contract.Artifact{Manifest: artifact, Location: filepath.Join(tmp, "artifacts", base)}); !ok {
		t.Fatal("prepared checkpoint export does not verify")
	}
	volumeDigest, err := replayFileDigest(filepath.Join(tmp, "volume", "notes.ext4"))
	mustOK(t, err)
	dbDigest, err := replayFileDigest(filepath.Join(tmp, "control.db"))
	mustOK(t, err)
	meta := replayCheckpoint{Version: replayCheckpointVersion, App: replayFixtureApp(), VolumeID: volumeID, Head: r.Commit,
		Receipt: r, Artifact: artifact, ArtifactFiles: files, Commits: commits, Trace: trace,
		VolumeDigest: volumeDigest, ControlDBDigest: dbDigest, CreatedAt: time.Now().UTC().Format(time.RFC3339)}
	data, err := json.MarshalIndent(meta, "", "  ")
	mustOK(t, err)
	mustOK(t, os.WriteFile(filepath.Join(tmp, "checkpoint.json"), append(data, '\n'), 0400))
	chmodReadOnlyTree(t, tmp)
	if _, err := validateReplayCheckpoint(tmp, meta, replayFixtureApp(), volumeID); err != nil {
		t.Fatalf("prepared checkpoint is invalid: %v", err)
	}
	mustOK(t, os.Rename(tmp, path))
	loaded, _ := loadReplayCheckpoint(t, path)
	if loaded.Receipt != r {
		t.Fatalf("checkpoint did not round-trip B: %+v", loaded)
	}
	t.Logf("checkpoint fingerprint %s over %d artifact files", replayTreeFingerprint(t, path), len(files))
}

// loadReplayCheckpoint only reads the checkpoint. Any mismatch is fatal rather
// than repaired, so an edited or partial checkpoint cannot silently pass.
func loadReplayCheckpoint(t *testing.T, path string) (replayCheckpoint, replayStoppedState) {
	t.Helper()
	if volumeID != replayVolumeID {
		t.Fatalf("fixture volume identity does not match the replay metadata tests")
	}
	if err := checkReplayCheckpointRoot(path); err != nil {
		t.Fatalf("invalid checkpoint %s: %v", path, err)
	}
	var meta replayCheckpoint
	mustOK(t, json.Unmarshal(readReplayFile(t, filepath.Join(path, "checkpoint.json"), 64<<10), &meta))
	expected, err := validateReplayCheckpoint(path, meta, replayFixtureApp(), volumeID)
	if err != nil {
		t.Fatalf("invalid checkpoint %s: %v", path, err)
	}
	meta.ArtifactFiles = expected
	var state replayStoppedState
	mustOK(t, json.Unmarshal(readReplayFile(t, filepath.Join(path, "runtime", "guest-state.json"), 64<<10), &state))
	if !state.Stopped || len(state.Intent) != 0 || state.Receipt != meta.Receipt || state.Identity.App != meta.App ||
		state.Identity.Env != contract.Staging || state.Identity.VolumeID != meta.VolumeID || state.Identity.BootID == "" {
		t.Fatalf("checkpoint controller state is not the stopped B receipt: %+v", state)
	}
	base := strings.TrimPrefix(meta.Receipt.Digest, "sha256:")
	if _, ok := build.VerifyLinuxArtifact(filepath.Join(path, "artifacts"), meta.App, contract.Artifact{Manifest: meta.Artifact, Location: filepath.Join(path, "artifacts", base)}); !ok {
		t.Fatalf("checkpoint export does not verify: %s", base)
	}
	var jobState, operation string
	dbPath := filepath.Join(t.TempDir(), "control.db")
	copyReplayFile(t, filepath.Join(path, "control.db"), dbPath, 0600)
	db, err := statedb.Open(dbPath)
	mustOK(t, err)
	defer db.Close()
	err = db.QueryRow(`SELECT state,COALESCE(operation,'') FROM jobs WHERE kind='push' AND commit_sha=? AND verified=1 ORDER BY id DESC LIMIT 1`, meta.Receipt.Commit).Scan(&jobState, &operation)
	if err != nil || jobState != "done" || operation != meta.Receipt.OperationID {
		t.Fatalf("checkpoint controller database does not match B: state=%q operation=%q (%v)", jobState, operation, err)
	}
	return meta, state
}

func cloneReplayCheckpoint(t *testing.T, source string, meta replayCheckpoint, v *runtimeVM) (controllerConfig, contract.Artifact) {
	t.Helper()
	base := strings.TrimPrefix(meta.Receipt.Digest, "sha256:")
	rootBytes, err := replayImmutableBytes(filepath.Join(source, "artifacts", base+".root"), 256)
	mustOK(t, err)
	rootText, ok := strings.CutSuffix(string(rootBytes), "\n")
	if !ok {
		t.Fatal("checkpoint store root descriptor has no newline")
	}
	manifestName, _ := replayManifestFileName(meta.Artifact, rootText)
	files := []string{base, base + ".root", manifestName}
	sort.Strings(files)
	claimed := slices.Clone(meta.ArtifactFiles)
	sort.Strings(claimed)
	if !slices.Equal(claimed, files) {
		t.Fatalf("refusing to copy an unvalidated artifact list: %v", meta.ArtifactFiles)
	}
	cfg := controllerConfig{Root: t.TempDir(), GuestDir: v.dir, Head: meta.Head}
	host := cfg.hostConfig(nil)
	mustOK(t, os.Mkdir(host.Root, 0700))
	mustOK(t, os.Mkdir(host.ArtifactDir, 0700))
	copyReplayFile(t, filepath.Join(source, "runtime", "guest-state.json"), filepath.Join(host.Root, "guest-state.json"), 0600)
	copyReplayFile(t, filepath.Join(source, "control.db"), filepath.Join(cfg.Root, "control.db"), 0600)
	for _, name := range files {
		copyReplayFile(t, filepath.Join(source, "artifacts", name), filepath.Join(host.ArtifactDir, name), 0400)
	}
	return cfg, contract.Artifact{Manifest: meta.Artifact, Location: filepath.Join(host.ArtifactDir, base)}
}

// newReplayRuntimeVM copies the retained volume directly. It deliberately does
// not mkfs an intermediate disk, so replay exercises the exact prepared bytes.
func newReplayRuntimeVM(ctx context.Context, t *testing.T, executable, source string) (*runtimeVM, error) {
	t.Helper()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "yesi-runtime-")
	if err != nil {
		return nil, err
	}
	v := &runtimeVM{executable: executable, dir: dir, volume: filepath.Join(dir, "notes.ext4"),
		runtimeGuest: &runtimeGuest{handoff: filepath.Join(dir, "handoff"), socket: filepath.Join(dir, "agent.sock"), t: t}}
	t.Cleanup(func() { v.Close(); os.RemoveAll(dir) })
	if err := os.Mkdir(v.handoff, 0700); err != nil {
		return nil, err
	}
	in, err := os.Open(source)
	if err != nil {
		return nil, err
	}
	defer in.Close()
	out, err := os.OpenFile(v.volume, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return nil, err
	}
	if err := mustReplayJoin(out.Sync(), out.Close()); err != nil {
		return nil, err
	}
	info, err := os.Lstat(v.volume)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return nil, fmt.Errorf("replay volume copy is invalid: %v", err)
	}
	v.disk = info
	return v, nil
}

// setReplayChildEnvironment gives the existing recovery child three empty
// archive directories. Replay never enqueues or fetches; the child only needs
// the exact stopped controller state it opens from the private copy.
func setReplayChildEnvironment(t *testing.T, meta replayCheckpoint) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "source")
	dirs := make(map[string]string, len(meta.Commits))
	for _, sha := range meta.Commits {
		p := filepath.Join(dir, sha)
		mustOK(t, os.MkdirAll(p, 0700))
		dirs[sha] = p
	}
	t.Setenv("YESI_NOTES_COMMIT", meta.Commits[0])
	t.Setenv("YESI_NOTES_B", meta.Commits[1])
	t.Setenv("YESI_NOTES_C", meta.Commits[2])
	t.Setenv("YESI_NOTES_SOURCE", dirs[meta.Commits[0]])
}

func rewriteReplayStateReceipt(t *testing.T, path, commit string) {
	t.Helper()
	var state map[string]any
	mustOK(t, json.Unmarshal([]byte(readFixtureFile(t, path)), &state))
	receipt, ok := state["receipt"].(map[string]any)
	if !ok {
		t.Fatalf("checkpoint state has no receipt: %s", path)
	}
	receipt["commit"] = commit
	data, err := json.Marshal(state)
	mustOK(t, err)
	mustOK(t, os.WriteFile(path, data, 0600))
}

func replayStateReceiptCommit(t *testing.T, path string) string {
	t.Helper()
	var state replayStoppedState
	mustOK(t, json.Unmarshal([]byte(readFixtureFile(t, path)), &state))
	return state.Receipt.Commit
}

func corruptReplayExport(t *testing.T, path string) {
	t.Helper()
	mustOK(t, os.Chmod(path, 0600))
	mustOK(t, os.WriteFile(path, []byte("not the retained export\n"), 0600))
	mustOK(t, os.Chmod(path, 0400))
}
