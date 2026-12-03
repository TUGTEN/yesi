package control

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/statedb"
	"github.com/yesi-dev/yesi/internal/testfixture"
)

// maintenanceHost is a Linux guest host that records planned stops and
// reattaches. Only this seam is reachable from the local operator socket.
type maintenanceHost struct {
	mu          sync.Mutex
	receipt     contract.Receipt
	stopped     bool
	stops       int
	reattaches  int
	artifact    contract.Artifact
	stopErr     error
	reattachErr error
	currentErr  error
	active      contract.Receipt
}

func (h *maintenanceHost) Prepare(context.Context, contract.Activation, contract.Log) (contract.Receipt, error) {
	return contract.Receipt{}, errors.New("unused in maintenance tests")
}
func (h *maintenanceHost) Probe(context.Context, contract.Receipt) (contract.Observation, error) {
	return contract.Observation{}, errors.New("unused in maintenance tests")
}
func (h *maintenanceHost) Confirm(context.Context, contract.Receipt) (contract.Receipt, error) {
	return contract.Receipt{}, errors.New("unused in maintenance tests")
}
func (h *maintenanceHost) Abort(context.Context, contract.Receipt) error {
	return errors.New("unused in maintenance tests")
}
func (h *maintenanceHost) Status(context.Context, string) (contract.Receipt, error) {
	return contract.Receipt{}, errors.New("unused in maintenance tests")
}

func (h *maintenanceHost) Current(context.Context, contract.App, contract.Environment) (contract.Receipt, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.currentErr != nil {
		return contract.Receipt{}, h.currentErr
	}
	if h.stopped {
		return contract.Receipt{}, maintenanceBlocked("runtime is stopped")
	}
	if h.active != (contract.Receipt{}) {
		return h.active, nil
	}
	return h.receipt, nil
}

func (h *maintenanceHost) StoppedReceipt(context.Context) (contract.Receipt, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.stopped {
		return contract.Receipt{}, maintenanceBlocked("reattach requires a completed planned stop and no unfinished operation")
	}
	return h.receipt, nil
}

func (h *maintenanceHost) StopForReattach(_ context.Context, expected contract.Receipt) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stopErr != nil {
		return h.stopErr
	}
	if h.stopped || expected != h.receipt || expected.Phase != contract.Active {
		return maintenanceBlocked("planned stop requires the exact active guest")
	}
	h.stops++
	h.stopped = true
	return nil
}

func (h *maintenanceHost) Reattach(_ context.Context, a contract.Artifact) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.reattachErr != nil {
		return h.reattachErr
	}
	if !h.stopped || a.Manifest.Commit != h.receipt.Commit || a.Manifest.Digest != h.receipt.Digest {
		return maintenanceBlocked("reattach artifact conflicts with the stopped receipt")
	}
	h.reattaches++
	h.artifact = a
	h.stopped = false
	return nil
}

func (h *maintenanceHost) state() (stops, reattaches int, stopped bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.stops, h.reattaches, h.stopped
}

func stagingApp() contract.App {
	return contract.App{Slug: "notes", Repository: contract.Repository{ID: 1, InstallationID: 2, Name: "owner/notes"},
		StagingURL: "https://stage.example", TargetSystem: "aarch64-linux"}
}

func stagingReceipt() contract.Receipt {
	return contract.Receipt{OperationID: "job-7", App: "notes", Env: contract.Staging, Commit: sha,
		Digest: "sha256:" + strings.Repeat("d", 64), Generation: 2, Phase: contract.Active}
}

func linuxManifest(r contract.Receipt) contract.ArtifactManifest {
	return contract.ArtifactManifest{Version: contract.ManifestVersion, RepoID: 1, Commit: r.Commit,
		TargetSystem: "aarch64-linux", LockDigest: "sha256:" + strings.Repeat("e", 64), Digest: r.Digest,
		Entrypoint: "bin/notes", Class: contract.LinuxGuest, TestsPassed: true, BuiltAt: time.Unix(1, 0).UTC()}
}

func setupMaintenance(t *testing.T, host contract.Host) *Controller {
	t.Helper()
	return newStagingController(t, host, builder{})
}

func newStagingController(t *testing.T, host contract.Host, b contract.Builder) *Controller {
	t.Helper()
	db, err := statedb.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	app := stagingApp()
	c, err := NewStaging(db, &provider{repo: app.Repository, head: sha}, b, host, app)
	if err != nil {
		t.Fatal(err)
	}
	if r := c.Handle(t.Context(), contract.Admin, contract.Request{Version: 1, Verb: contract.Enroll, Repo: app.Repository.Name}); !r.OK {
		t.Fatalf("enrollment: %+v", r.Problem)
	}
	return c
}

// seedPublishedArtifact records the durable outcome of a finished deployment so
// the operator action has to resolve it instead of being told it.
func seedPublishedArtifact(t *testing.T, c *Controller, r contract.Receipt, m contract.ArtifactManifest, location string) {
	t.Helper()
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.Exec(`INSERT INTO jobs(semantic,repo_id,kind,ref,commit_sha,release_id,tag,state,operation,artifact,location,verified)
		VALUES(?,?,?,?,?,0,'','done',?,?,?,1)`, "push:1:"+r.Commit, 1, contract.Push, "refs/heads/main", r.Commit, r.OperationID, string(raw), location); err != nil {
		t.Fatal(err)
	}
}

func blockedMessage(t *testing.T, err error) string {
	t.Helper()
	var p *contract.Problem
	if !errors.As(err, &p) || p.Reason != contract.Blocked {
		t.Fatalf("expected a blocked refusal, got %v", err)
	}
	return p.Message
}

func TestPlannedStopUsesConfirmedReceipt(t *testing.T) {
	r := stagingReceipt()
	host := &maintenanceHost{receipt: r}
	c := setupMaintenance(t, host)
	got, err := c.PlannedStop(t.Context())
	if err != nil || got != r {
		t.Fatalf("planned stop: %+v (%v)", got, err)
	}
	if stops, reattaches, stopped := host.state(); stops != 1 || reattaches != 0 || !stopped {
		t.Fatalf("planned stop reached the host %d/%d stopped=%t", stops, reattaches, stopped)
	}
	// A second stop has nothing active to confirm.
	if _, err := c.PlannedStop(t.Context()); err == nil {
		t.Fatal("repeated a planned stop")
	}
	if stops, _, _ := host.state(); stops != 1 {
		t.Fatalf("repeated stop reached the host: %d", stops)
	}
}

func TestPlannedStopRefusesUnsupportedHost(t *testing.T) {
	h := testfixture.NewHost()
	t.Cleanup(h.Close)
	c := setupMaintenance(t, h)
	message := blockedMessage(t, mustErr(c.PlannedStop(t.Context())))
	if !strings.Contains(message, "does not support a planned stop") {
		t.Fatalf("wrong refusal: %s", message)
	}
}

func TestPlannedStopRefusesBusyQueue(t *testing.T) {
	r := stagingReceipt()
	host := &maintenanceHost{receipt: r}
	c := setupMaintenance(t, host)
	if err := c.Enqueue(t.Context(), event("queued", sha)); err != nil {
		t.Fatal(err)
	}
	message := blockedMessage(t, mustErr(c.PlannedStop(t.Context())))
	if !strings.Contains(message, "queue is not idle") {
		t.Fatalf("wrong refusal: %s", message)
	}
	if stops, _, _ := host.state(); stops != 0 {
		t.Fatal("a queued job did not prevent the stop")
	}
}

func TestPlannedStopRefusesBusyWorker(t *testing.T) {
	r := stagingReceipt()
	host := &maintenanceHost{receipt: r}
	c := setupMaintenance(t, host)
	c.maint.Lock()
	message := blockedMessage(t, mustErr(c.PlannedStop(t.Context())))
	c.maint.Unlock()
	if !strings.Contains(message, "worker is busy") {
		t.Fatalf("wrong refusal: %s", message)
	}
	if stops, _, _ := host.state(); stops != 0 {
		t.Fatal("a busy worker did not prevent the stop")
	}
}

func TestWorkerHoldsMaintenanceGateWhileDeploying(t *testing.T) {
	host := &maintenanceHost{receipt: stagingReceipt()}
	build := &blockingBuilder{started: make(chan struct{}), release: make(chan struct{})}
	c := newStagingController(t, host, build)
	if err := c.Enqueue(t.Context(), event("deploy", sha)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); _ = c.Run(ctx) }()
	select {
	case <-build.started:
	case <-time.After(10 * time.Second):
		cancel()
		<-done
		t.Fatal("the worker never started the build")
	}
	message := blockedMessage(t, mustErr(c.PlannedStop(t.Context())))
	if !strings.Contains(message, "worker is busy") {
		t.Fatalf("wrong refusal while deploying: %s", message)
	}
	close(build.release)
	cancel()
	<-done
	if stops, _, _ := host.state(); stops != 0 {
		t.Fatal("a deploying worker did not prevent the stop")
	}
}

type blockingBuilder struct {
	once    sync.Once
	started chan struct{}
	release chan struct{}
}

func (b *blockingBuilder) Build(_ context.Context, r contract.BuildRequest, _ contract.Log) (contract.Artifact, error) {
	b.once.Do(func() { close(b.started) })
	<-b.release
	d := "sha256:" + strings.Repeat("f", 64)
	return contract.Artifact{Manifest: contract.ArtifactManifest{Version: contract.ManifestVersion, RepoID: r.App.Repository.ID,
		Commit: r.Revision.Commit, TargetSystem: r.App.TargetSystem, LockDigest: d, Digest: d, Entrypoint: "bin/notes",
		Class: contract.LinuxGuest, TestsPassed: true, BuiltAt: time.Unix(1, 0).UTC()}}, nil
}
func (*blockingBuilder) Available(context.Context, contract.Artifact) (bool, error) { return true, nil }

func TestPlannedReattachUsesPublishedArtifact(t *testing.T) {
	r := stagingReceipt()
	m := linuxManifest(r)
	location := filepath.Join(t.TempDir(), strings.TrimPrefix(r.Digest, "sha256:"))
	host := &maintenanceHost{receipt: r, stopped: true}
	c := setupMaintenance(t, host)
	seedPublishedArtifact(t, c, r, m, location)
	got, err := c.PlannedReattach(t.Context())
	if err != nil || got != r {
		t.Fatalf("planned reattach: %+v (%v)", got, err)
	}
	stops, reattaches, stopped := host.state()
	if reattaches != 1 || stops != 0 || stopped {
		t.Fatalf("reattach reached the host %d/%d stopped=%t", stops, reattaches, stopped)
	}
	if host.artifact.Manifest != m || host.artifact.Location != location {
		t.Fatalf("reattach used a substituted artifact: %+v", host.artifact)
	}
}

func TestPlannedReattachRefusesWithoutPublishedArtifact(t *testing.T) {
	r := stagingReceipt()
	host := &maintenanceHost{receipt: r, stopped: true}
	c := setupMaintenance(t, host)
	message := blockedMessage(t, mustErr(c.PlannedReattach(t.Context())))
	if !strings.Contains(message, "no published artifact") {
		t.Fatalf("wrong refusal: %s", message)
	}
	if _, reattaches, _ := host.state(); reattaches != 0 {
		t.Fatal("reattach ran without a verified artifact")
	}
}

func TestPlannedReattachRefusesConflictingArtifact(t *testing.T) {
	r := stagingReceipt()
	other := r
	other.Digest = "sha256:" + strings.Repeat("a", 64)
	host := &maintenanceHost{receipt: r, stopped: true}
	c := setupMaintenance(t, host)
	seedPublishedArtifact(t, c, r, linuxManifest(other), filepath.Join(t.TempDir(), strings.TrimPrefix(other.Digest, "sha256:")))
	message := blockedMessage(t, mustErr(c.PlannedReattach(t.Context())))
	if !strings.Contains(message, "no published artifact") {
		t.Fatalf("wrong refusal: %s", message)
	}
	if _, reattaches, _ := host.state(); reattaches != 0 {
		t.Fatal("reattach ran with a conflicting artifact")
	}
}

func TestPlannedReattachRefusesWithoutPlannedStop(t *testing.T) {
	host := &maintenanceHost{receipt: stagingReceipt()}
	c := setupMaintenance(t, host)
	message := blockedMessage(t, mustErr(c.PlannedReattach(t.Context())))
	if !strings.Contains(message, "completed planned stop") {
		t.Fatalf("wrong refusal: %s", message)
	}
	if _, reattaches, _ := host.state(); reattaches != 0 {
		t.Fatal("reattach ran without a planned stop")
	}
}

func TestPlannedReattachFailsClosedWhenConfirmationDiffers(t *testing.T) {
	r := stagingReceipt()
	other := r
	other.Generation = 3
	host := &maintenanceHost{receipt: r, stopped: true, active: other}
	c := setupMaintenance(t, host)
	seedPublishedArtifact(t, c, r, linuxManifest(r), filepath.Join(t.TempDir(), strings.TrimPrefix(r.Digest, "sha256:")))
	message := blockedMessage(t, mustErr(c.PlannedReattach(t.Context())))
	if !strings.Contains(message, "requires inspection") {
		t.Fatalf("wrong refusal: %s", message)
	}
	if _, reattaches, _ := host.state(); reattaches != 1 {
		t.Fatal("an unconfirmed reattach was replayed or skipped")
	}
}

func mustErr(_ contract.Receipt, err error) error { return err }
