package nixos_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/linuxhost"
	"github.com/yesi-dev/yesi/internal/statedb"
)

const migratedNote = "local recovery note migrated"

func TestLocalStagingUpgradeRecovery(t *testing.T) {
	if os.Getenv("YESI_LOCAL_STAGING") != "1" {
		t.Skip("use run-local-staging.sh --upgrade-recovery")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 94*time.Minute)
	t.Cleanup(cancel)
	root := t.TempDir()
	t.Cleanup(func() {
		// PrivateTmp contains only this service's runners.
		for _, prefix := range []string{"yesi-build-", "yesi-runtime-"} {
			entries, err := filepath.Glob(filepath.Join(os.TempDir(), prefix+"*"))
			if err != nil || len(entries) != 0 {
				t.Errorf("leftover guest directories: %v (%v)", entries, err)
			}
		}
	})
	runtimeExe, mkfs := os.Getenv("YESI_RUNTIME_VM"), os.Getenv("YESI_MKFS")
	if !filepath.IsAbs(runtimeExe) || !filepath.IsAbs(mkfs) {
		t.Fatal("missing pinned runtime or volume tools")
	}
	guest, err := newRuntimeVM(ctx, t, runtimeExe, mkfs)
	mustOK(t, err)
	lifecycle := guest.serveLifecycle(t)
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	mustOK(t, err)
	defer listener.Close()
	route := loopbackRoute{"http://" + listener.Addr().String(), &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 10 * time.Second}}
	a, b, c := os.Getenv("YESI_NOTES_COMMIT"), os.Getenv("YESI_NOTES_B"), os.Getenv("YESI_NOTES_C")
	cfg := controllerConfig{Root: root, GuestDir: guest.dir, Head: a}
	mustOK(t, os.Mkdir(cfg.hostConfig(nil).Root, 0700))
	p, startup := startController(t, ctx, listener, cfg)
	if startup.Problem != nil || startup.Ready || startup.Receipt.Phase != contract.Unknown {
		t.Fatalf("initial observation: %+v", startup)
	}
	enrolled := p.call(t, controllerCommand{Verb: "enroll"}).Reply
	if !enrolled.OK {
		t.Fatal(enrolled.Problem)
	}
	route.get(t, "/version", 503)
	builtA, activeA := deployFixture(t, p, a, 1)
	ra := inspectActive(t, ctx, guest, activeA)
	controllerBoot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	mustOK(t, err)
	if ra.BootID == strings.TrimSpace(string(controllerBoot)) {
		t.Fatal("runtime is not a separate guest boot")
	}
	route.request(t, "POST", "/notes", false, 401)
	route.request(t, "POST", "/notes", true, 201)
	assertService(t, route, "A", "local recovery note", ra)
	assertLifecycle(t, lifecycle, 1, 1, true)

	builtB, activeB := deployFixture(t, p, b, 2)
	rb := inspectActive(t, ctx, guest, activeB)
	if rb.BootID != ra.BootID || rb.VolumeID != ra.VolumeID || rb.PID == ra.PID ||
		activeB.OperationID == activeA.OperationID || activeB.Digest == builtA.Digest {
		t.Fatalf("warm switch used a different guest or reused the previous deployment: A=%+v B=%+v", ra, rb)
	}
	assertService(t, route, "B", migratedNote, rb)
	assertMigration(t, ctx, guest)
	traceB := []string{startEvent("prepare", ra), stopEvent(ra), startEvent("prepare", rb)}
	assertGuestTrace(t, ctx, guest, traceB)
	assertLifecycle(t, lifecycle, 1, 1, true)

	artifacts := artifactNames(t, cfg)
	if err := p.call(t, controllerCommand{Verb: "enqueue", Commit: c}).Problem; err != nil {
		t.Fatal(err)
	}
	failed := p.call(t, controllerCommand{Verb: "wait-build", Commit: c}).Reply
	if failed.OK || failed.Artifact != nil || failed.Problem == nil || failed.Problem.Reason != contract.BuildFailed {
		t.Fatalf("C wait_build did not report build_failed: %+v", failed)
	}
	jc := p.call(t, controllerCommand{Verb: "job", Commit: c})
	if jc.Problem != nil || jc.Job.State != "failed" || jc.Job.Operation != "" || jc.Job.Location != "" || !slices.Equal(artifacts, artifactNames(t, cfg)) {
		t.Fatalf("C published an artifact or attempted an activation: %+v", jc)
	}
	assertFailedBuilder(t, cfg)
	buildLog := readFixtureFile(t, filepath.Join(root, "build-trace.jsonl"))
	assertLifecycle(t, lifecycle, 1, 1, true)
	assertCurrent(t, p, c, activeB)
	assertGuestTrace(t, ctx, guest, traceB)
	if observed := inspectActive(t, ctx, guest, activeB); observed != rb {
		t.Fatalf("C changed the serving guest: %+v", observed)
	}
	assertService(t, route, "C failed (B remains active)", migratedNote, rb)

	p.stop(t, cfg)
	cfg.Head = c
	p, restarted := startController(t, ctx, listener, cfg)
	if restarted.PID == startup.PID || restarted.Problem != nil || !restarted.Ready || restarted.Receipt != activeB {
		t.Fatalf("replacement controller did not freshly reconcile B: %+v", restarted)
	}
	if observed := inspectActive(t, ctx, guest, activeB); observed != rb {
		t.Fatalf("controller restart changed the serving guest: %+v", observed)
	}
	assertCurrent(t, p, c, activeB)
	assertService(t, route, "after controller restart", migratedNote, rb)
	assertGuestTrace(t, ctx, guest, traceB)
	assertMigration(t, ctx, guest)
	assertLifecycle(t, lifecycle, 1, 1, true)
	t.Logf("controller PID %d -> %d, writer lease released and reacquired; no build, activation, or writer restart", startup.PID, restarted.PID)

	artifact := contract.Artifact{Manifest: builtB, Location: filepath.Join(cfg.hostConfig(nil).ArtifactDir, strings.TrimPrefix(activeB.Digest, "sha256:"))}
	if err := p.call(t, controllerCommand{Verb: "stop", Receipt: activeB}).Problem; err != nil {
		t.Fatal(err)
	}
	assertLifecycle(t, lifecycle, 1, 1, false)
	route.get(t, "/version", 503)
	t.Logf("planned stop: guest reaped, route 503, retained B generation=%d", activeB.Generation)
	stoppedTrace := append(slices.Clone(traceB), stopEvent(rb))
	cold := snapshotStoppedFixture(t, ctx, cfg, guest)
	if err := p.call(t, controllerCommand{Verb: "reattach", Artifact: artifact}).Problem; err != nil {
		t.Fatal(err)
	}
	assertLifecycle(t, lifecycle, 2, 2, true)
	rb2 := inspectActive(t, ctx, guest, activeB)
	if rb2.BootID == rb.BootID || rb2.VolumeID != rb.VolumeID {
		t.Fatalf("wrong replacement boot/volume: before=%+v after=%+v", rb, rb2)
	}
	assertCurrent(t, p, c, activeB)
	assertService(t, route, "after planned reattach", migratedNote, rb2)
	assertGuestTrace(t, ctx, guest, append(slices.Clone(stoppedTrace), startEvent("resume", rb2)))
	assertMigration(t, ctx, guest)
	if buildLog != readFixtureFile(t, filepath.Join(root, "build-trace.jsonl")) || !slices.Equal(artifacts, artifactNames(t, cfg)) {
		t.Fatal("restart or reattach built or published an artifact")
	}
	if err := p.call(t, controllerCommand{Verb: "stop", Receipt: activeB}).Problem; err != nil {
		t.Fatal(err)
	}
	p.stop(t, cfg)
	assertLifecycle(t, lifecycle, 2, 2, false)

	for _, tc := range []struct {
		name, reason       string
		requests, launches int
	}{
		{"missing-disk", "volume or replacement guest unavailable", 1, 0},
		{"conflicting-receipt", "receipt or volume conflicts", 1, 1},
		{"unfinished-operation", "no unfinished operation", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			negative, err := newRuntimeVM(ctx, t, runtimeExe, mkfs)
			mustOK(t, err)
			cloneCfg, cloneArtifact := cold.clone(t, cfg, negative, artifact)
			var conflicting linuxhost.GuestReport
			switch tc.name {
			case "missing-disk":
				mustOK(t, os.Remove(negative.volume))
			case "conflicting-receipt":
				// Prepare the bad input on an isolated copy before offering it to yesi.
				mustOK(t, negative.Boot(ctx))
				_, err := negative.run(ctx, "conflict-receipt")
				mustOK(t, err)
				conflicting, err = negative.Inspect(ctx)
				mustOK(t, err)
				if conflicting.PID != 0 || conflicting.Receipt.OperationID != "conflicting-fixture-operation" {
					t.Fatalf("invalid conflict fixture: %+v", conflicting)
				}
				_, err = negative.run(ctx, "stop")
				mustOK(t, err)
				mustOK(t, negative.Close())
			case "unfinished-operation":
				seedInterruptedOperation(t, ctx, cloneCfg, c, activeB)
			}
			l := negative.serveLifecycle(t)
			child, initial := startController(t, ctx, listener, cloneCfg)
			if initial.Ready || initial.Problem == nil || initial.Problem.Reason != contract.Blocked {
				t.Fatalf("bad input was not blocked at startup: %+v", initial)
			}
			route.get(t, "/version", 503)
			problem := child.call(t, controllerCommand{Verb: "reattach", Artifact: cloneArtifact}).Problem
			if problem == nil || problem.Reason != contract.Blocked || !strings.Contains(problem.Message, tc.reason) {
				t.Fatalf("wrong recovery refusal: %v", problem)
			}
			route.get(t, "/version", 503)
			// A second deliberate request must also refuse without another boot.
			again := child.call(t, controllerCommand{Verb: "reattach", Artifact: cloneArtifact}).Problem
			if again == nil || again.Reason != contract.Blocked {
				t.Fatalf("unfinished recovery was retried: %v", again)
			}
			assertLifecycle(t, l, tc.requests, tc.launches, tc.launches == 1)
			switch tc.name {
			case "missing-disk":
				if _, err := os.Lstat(negative.volume); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("missing disk was initialized: %v", err)
				}
			case "conflicting-receipt":
				o, err := negative.Inspect(ctx)
				if err != nil || o.Ready || o.PID != 0 || o.Receipt != conflicting.Receipt || o.VolumeID != rb.VolumeID {
					t.Fatalf("conflicting disk was overwritten or started: %+v (%v)", o, err)
				}
				assertGuestTrace(t, ctx, negative, stoppedTrace)
				assertMigration(t, ctx, negative)
			case "unfinished-operation":
				assertInterruptedJob(t, ctx, child, c)
				if fixtureDigest(t, cold.volume) != fixtureDigest(t, negative.volume) {
					t.Fatal("unfinished operation touched the retained disk")
				}
			}
			child.stop(t, cloneCfg)
			if _, err := os.Stat(filepath.Join(cloneCfg.Root, "build-trace.jsonl")); !errors.Is(err, os.ErrNotExist) || !slices.Equal(artifacts, artifactNames(t, cloneCfg)) {
				t.Fatal("negative case started a build or changed published artifacts")
			}
			t.Logf("%s: blocked (%s), route 503, boot requests=%d launches=%d, no build or activation", tc.name, problem.Message, tc.requests, tc.launches)
		})
	}
	t.Log("trace verified: three builders reaped; two activations; one reattach start; all controllers released writer leases")
}

func mustOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func deployFixture(t *testing.T, p *controllerProcess, commit string, generation uint64) (contract.ArtifactManifest, contract.Receipt) {
	t.Helper()
	if err := p.call(t, controllerCommand{Verb: "enqueue", Commit: commit}).Problem; err != nil {
		t.Fatal(err)
	}
	built := p.call(t, controllerCommand{Verb: "wait-build", Commit: commit}).Reply
	if !built.OK || built.Artifact == nil || built.Artifact.Class != contract.LinuxGuest || !built.Artifact.TestsPassed || built.Artifact.Commit != commit {
		t.Fatalf("build %s: %+v", commit, built)
	}
	ready := p.call(t, controllerCommand{Verb: "wait-ready", Commit: commit}).Reply
	if !ready.OK || ready.Ready == nil || !ready.Ready.Ready {
		t.Fatalf("ready %s: %+v", commit, ready)
	}
	r := ready.Ready.Receipt
	if r.Phase != contract.Active || r.OperationID == "" || r.Commit != commit || r.Digest != built.Artifact.Digest || r.Generation != generation {
		t.Fatalf("wrong active receipt: %+v", r)
	}
	t.Logf("builder reaped, verified export %s (%s)", commit, r.Digest)
	return *built.Artifact, r
}

func inspectActive(t *testing.T, ctx context.Context, v *runtimeVM, r contract.Receipt) linuxhost.GuestReport {
	t.Helper()
	o, err := v.Inspect(ctx)
	if err != nil || o.Receipt != r || o.BootID == "" || o.VolumeID != volumeID || !o.Ready || o.PID < 1 {
		t.Fatalf("wrong live guest: %+v (%v)", o, err)
	}
	return o
}

func assertCurrent(t *testing.T, p *controllerProcess, desired string, active contract.Receipt) {
	t.Helper()
	r := p.call(t, controllerCommand{Verb: "status"}).Reply
	if r.OK && r.Status != nil {
		for _, env := range r.Status.Environments {
			if env.Env == contract.Staging && env.DesiredCommit == desired && env.Current != nil && env.Current.Ready && env.Current.Receipt == active {
				return
			}
		}
	}
	t.Fatalf("status did not show desired=%s, active=%+v: %+v", desired, active, r.Status)
}

func assertLifecycle(t *testing.T, l *vmLifecycle, requests, launched int, running bool) {
	t.Helper()
	r, n, live := l.counts()
	if r != requests || n != launched || live != running {
		t.Fatalf("lifecycle requests=%d launches=%d running=%t; want %d %d %t", r, n, live, requests, launched, running)
	}
}

func startEvent(action string, o linuxhost.GuestReport) string {
	return fmt.Sprintf("%s %s %d %s", action, o.BootID, o.PID, o.Receipt.OperationID)
}
func stopEvent(o linuxhost.GuestReport) string { return fmt.Sprintf("stop %s %d", o.BootID, o.PID) }

func assertGuestTrace(t *testing.T, ctx context.Context, v *runtimeVM, want []string) {
	t.Helper()
	b, err := v.run(ctx, "trace")
	mustOK(t, err)
	if got := strings.Split(strings.TrimSpace(string(b)), "\n"); !slices.Equal(got, want) {
		t.Fatalf("unexpected guest trace: %q; want %q", got, want)
	}
	t.Logf("guest trace: %s", strings.Join(want, "; "))
}

func assertMigration(t *testing.T, ctx context.Context, v *runtimeVM) {
	t.Helper()
	b, err := v.run(ctx, "migration-count")
	if err != nil || strings.TrimSpace(string(b)) != "1" {
		t.Fatalf("SQLite read-only count of 002.sql: %q (%v)", b, err)
	}
	t.Log("SQLite read-only check: 002.sql recorded once")
}

func artifactNames(t *testing.T, cfg controllerConfig) []string {
	t.Helper()
	entries, err := os.ReadDir(cfg.hostConfig(nil).ArtifactDir)
	mustOK(t, err)
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func assertFailedBuilder(t *testing.T, cfg controllerConfig) {
	t.Helper()
	f, err := os.Open(filepath.Join(cfg.Root, "build-trace.jsonl"))
	mustOK(t, err)
	defer f.Close()
	dec := json.NewDecoder(f)
	for i := 0; i < 6; i++ {
		var e buildTrace
		mustOK(t, dec.Decode(&e))
		if i%2 == 0 && e.Event != "builder-start" || i%2 == 1 && e.Event != "builder-reaped" {
			t.Fatalf("unexpected build trace event: %+v", e)
		}
		if i == 5 {
			if !strings.Contains(e.Detail, "VM: <nil>; export: <nil>") || !strings.Contains(e.Detail, "fixture build failure") {
				t.Fatalf("C did not exit after the intentional in-guest test failure: %s", e.Detail)
			}
			for _, line := range strings.Split(e.Detail, "\n") {
				if strings.Contains(line, "fixture build failure") {
					t.Logf("C builder reaped; exact guest test output: %s", strings.TrimSpace(line))
					break
				}
			}
		}
	}
	var extra buildTrace
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		t.Fatalf("more than three builds: %+v (%v)", extra, err)
	}
	if left, _ := filepath.Glob(filepath.Join(os.TempDir(), "yesi-build-*")); len(left) != 0 {
		t.Fatalf("builder work directories were not cleaned: %v", left)
	}
}

func assertService(t *testing.T, route loopbackRoute, step, note string, o linuxhost.GuestReport) {
	t.Helper()
	var version struct{ Commit string }
	mustOK(t, json.Unmarshal(route.get(t, "/version", 200), &version))
	var notes []string
	mustOK(t, json.Unmarshal(route.get(t, "/notes", 200), &notes))
	r := o.Receipt
	if version.Commit != r.Commit || !slices.Equal(notes, []string{note}) {
		t.Fatalf("%s: version=%s notes=%q; want %s and [%q]", step, version.Commit, notes, r.Commit, note)
	}
	t.Logf("%s: /version=%s /notes=%q boot=%s volume=%s pid=%d operation=%s digest=%s generation=%d",
		step, version.Commit, notes, o.BootID, o.VolumeID, o.PID, r.OperationID, r.Digest, r.Generation)
}

type loopbackRoute struct {
	url    string
	client *http.Client
}

func (r loopbackRoute) get(t *testing.T, path string, status int) []byte {
	t.Helper()
	return r.request(t, "GET", path, true, status)
}
func (r loopbackRoute) request(t *testing.T, method, path string, auth bool, status int) []byte {
	t.Helper()
	req, err := http.NewRequest(method, r.url+path, nil)
	mustOK(t, err)
	if auth {
		req.SetBasicAuth("fixture", "local-test-only")
	}
	res, err := r.client.Do(req)
	mustOK(t, err)
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 4096))
	mustOK(t, err)
	if res.StatusCode != status {
		t.Fatalf("%s %s returned %d (%q); want %d", method, path, res.StatusCode, body, status)
	}
	return body
}

type stoppedFixture struct{ state, db, volume string }

func snapshotStoppedFixture(t *testing.T, ctx context.Context, cfg controllerConfig, v *runtimeVM) stoppedFixture {
	t.Helper()
	dir := t.TempDir()
	s := stoppedFixture{state: filepath.Join(dir, "guest-state.json"), db: filepath.Join(dir, "control.db"), volume: filepath.Join(dir, "notes.ext4")}
	copyFixtureFile(t, filepath.Join(cfg.hostConfig(nil).Root, "guest-state.json"), s.state)
	copyFixtureFile(t, v.volume, s.volume)
	db, err := statedb.Open(filepath.Join(cfg.Root, "control.db"))
	mustOK(t, err)
	defer db.Close()
	_, err = db.ExecContext(ctx, "VACUUM INTO ?", s.db)
	mustOK(t, err)
	return s
}

func (s stoppedFixture) clone(t *testing.T, from controllerConfig, v *runtimeVM, artifact contract.Artifact) (controllerConfig, contract.Artifact) {
	t.Helper()
	cfg := controllerConfig{Root: t.TempDir(), GuestDir: v.dir, Head: from.Head}
	host := cfg.hostConfig(nil)
	mustOK(t, os.Mkdir(host.Root, 0700))
	mustOK(t, os.Mkdir(host.ArtifactDir, 0700))
	copyFixtureFile(t, s.state, filepath.Join(host.Root, "guest-state.json"))
	copyFixtureFile(t, s.db, filepath.Join(cfg.Root, "control.db"))
	copyFixtureFile(t, s.volume, v.volume)
	for _, name := range artifactNames(t, from) {
		mustOK(t, os.Link(filepath.Join(from.hostConfig(nil).ArtifactDir, name), filepath.Join(host.ArtifactDir, name)))
	}
	artifact.Location = filepath.Join(host.ArtifactDir, filepath.Base(artifact.Location))
	return cfg, artifact
}

func seedInterruptedOperation(t *testing.T, ctx context.Context, cfg controllerConfig, commit string, r contract.Receipt) {
	t.Helper()
	path := filepath.Join(cfg.hostConfig(nil).Root, "guest-state.json")
	var state map[string]json.RawMessage
	mustOK(t, json.Unmarshal([]byte(readFixtureFile(t, path)), &state))
	intent, err := json.Marshal(struct {
		Action  string           `json:"action"`
		Receipt contract.Receipt `json:"receipt"`
	}{"reattach", r})
	mustOK(t, err)
	state["intent"] = intent
	data, err := json.Marshal(state)
	mustOK(t, err)
	mustOK(t, os.WriteFile(path, data, 0600))
	db, err := statedb.Open(filepath.Join(cfg.Root, "control.db"))
	mustOK(t, err)
	defer db.Close()
	res, err := db.ExecContext(ctx, `UPDATE jobs SET state='running',operation='unfinished-fixture' WHERE commit_sha=?`, commit)
	mustOK(t, err)
	n, err := res.RowsAffected()
	if err != nil || n != 1 {
		t.Fatalf("could not seed an interrupted controller job: %d (%v)", n, err)
	}
}

func assertInterruptedJob(t *testing.T, ctx context.Context, child *controllerProcess, commit string) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		r := child.call(t, controllerCommand{Verb: "job", Commit: commit})
		if r.Problem == nil && r.Job.State == "blocked" && r.Job.Failure == "interrupted operation requires inspection" && r.Job.Operation == "unfinished-fixture" && r.Job.Location == "" {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-deadline.C:
			t.Fatalf("interrupted job was not blocked: %+v", r)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func fixtureDigest(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	mustOK(t, err)
	defer f.Close()
	h := sha256.New()
	_, err = io.Copy(h, f)
	mustOK(t, err)
	return fmt.Sprintf("%x", h.Sum(nil))
}
func readFixtureFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	mustOK(t, err)
	return string(b)
}

func copyFixtureFile(t *testing.T, src, dest string) {
	t.Helper()
	in, err := os.Open(src)
	mustOK(t, err)
	defer in.Close()
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	mustOK(t, err)
	_, copyErr := io.Copy(out, in)
	mustOK(t, errors.Join(copyErr, out.Close()))
}
