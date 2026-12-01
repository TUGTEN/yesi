package control

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/statedb"
	"github.com/yesi-dev/yesi/internal/testfixture"
)

const sha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const sha2 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

type provider struct {
	repo contract.Repository
	mu   sync.Mutex
	head string
}

func (p *provider) setHead(s string)    { p.mu.Lock(); defer p.mu.Unlock(); p.head = s }
func (p *provider) currentHead() string { p.mu.Lock(); defer p.mu.Unlock(); return p.head }

func (p *provider) Authenticate(http.Header, []byte) (contract.Event, error) {
	return contract.Event{}, nil
}
func (p *provider) Enroll(context.Context, string, int64) (contract.Repository, error) {
	return p.repo, nil
}
func (p *provider) Head(context.Context, contract.Repository) (contract.Revision, error) {
	return contract.Revision{Repository: p.repo, Commit: p.currentHead()}, nil
}
func (p *provider) Resolve(_ context.Context, _ contract.Repository, e contract.Event) (contract.Revision, error) {
	if e.Commit != p.currentHead() {
		return contract.Revision{}, &contract.Problem{Reason: contract.Superseded, Message: "not head"}
	}
	return contract.Revision{Repository: p.repo, Commit: e.Commit}, nil
}
func (p *provider) Fetch(context.Context, contract.Revision, string) error { return nil }

type builder struct{ fail bool }

func (b builder) Build(_ context.Context, r contract.BuildRequest, log contract.Log) (contract.Artifact, error) {
	if b.fail {
		return contract.Artifact{}, errors.New("secret adapter error")
	}
	d := "sha256:" + strings.Repeat("a", 64)
	return contract.Artifact{Manifest: contract.ArtifactManifest{Version: 1, RepoID: r.App.Repository.ID, Commit: r.Revision.Commit, TargetSystem: r.App.TargetSystem, Digest: d, LockDigest: d, Entrypoint: "bin/app", Class: contract.DevFixture, TestsPassed: true, BuiltAt: time.Now()}}, nil
}
func (builder) Available(context.Context, contract.Artifact) (bool, error) { return true, nil }
func setup(t *testing.T, b builder) (*Controller, *testfixture.Host) {
	t.Helper()
	db, e := statedb.Open(filepath.Join(t.TempDir(), "state.db"))
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { db.Close() })
	h := testfixture.NewHost()
	t.Cleanup(h.Close)
	app := contract.App{Slug: "notes", Repository: contract.Repository{ID: 1, InstallationID: 2, Name: "owner/notes"}, StagingURL: "https://stage.example", ProductionURL: "https://prod.example", TargetSystem: "darwin"}
	c, e := New(db, &provider{repo: app.Repository, head: sha}, b, h, app)
	if e != nil {
		t.Fatal(e)
	}
	r := c.Handle(context.Background(), contract.Admin, contract.Request{Version: 1, Verb: contract.Enroll, Repo: app.Repository.Name})
	if !r.OK {
		t.Fatal(r.Problem)
	}
	return c, h
}
func event(id, commit string) contract.Event {
	return contract.Event{DeliveryID: id, Kind: contract.Push, RepoID: 1, InstallationID: 2, Ref: "refs/heads/main", Commit: commit}
}
func run(t *testing.T, c *Controller) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = c.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
}
func wait(t *testing.T, c *Controller, verb contract.Verb, commit string) contract.Reply {
	t.Helper()
	r := contract.Request{Version: 1, Verb: verb, App: "notes", Commit: commit, TimeoutMS: 3000}
	if verb == contract.WaitReady {
		r.Env = contract.Staging
	}
	return c.Handle(context.Background(), contract.Observe, r)
}
func TestPipelineAndDeduplication(t *testing.T) {
	c, _ := setup(t, builder{})
	ctx := context.Background()
	if err := c.Enqueue(ctx, event("one", sha)); err != nil {
		t.Fatal(err)
	}
	if err := c.Enqueue(ctx, event("two", sha)); err != nil {
		t.Fatal(err)
	}
	if err := c.Enqueue(ctx, event("one", sha2)); err == nil {
		t.Fatal("delivery conflict accepted")
	}
	bad := event("bad", sha)
	bad.InstallationID = 3
	if c.Enqueue(ctx, bad) == nil {
		t.Fatal("foreign installation accepted")
	}
	run(t, c)
	if r := wait(t, c, contract.WaitBuild, sha); !r.OK {
		t.Fatal(r.Problem)
	}
	if r := wait(t, c, contract.WaitReady, sha); !r.OK {
		t.Fatal(r.Problem)
	}
	var n int
	if err := c.db.QueryRow(`SELECT count(*) FROM jobs`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("jobs %d %v", n, err)
	}
}
func TestFailureAndReleaseBlocked(t *testing.T) {
	c, _ := setup(t, builder{fail: true})
	ctx := context.Background()
	_ = c.Enqueue(ctx, event("one", sha))
	_ = c.Enqueue(ctx, contract.Event{DeliveryID: "release", Kind: contract.Release, RepoID: 1, InstallationID: 2, ReleaseID: 42, Tag: "v1"})
	run(t, c)
	r := wait(t, c, contract.WaitBuild, sha)
	if r.OK || r.Problem.Reason != contract.BuildFailed || strings.Contains(r.Problem.Message, "secret") {
		t.Fatalf("%+v", r)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		var state string
		_ = c.db.QueryRow(`SELECT state FROM jobs WHERE kind='release'`).Scan(&state)
		if state == "blocked" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("release not blocked")
}
func TestRestartBlocksUnknownOperation(t *testing.T) {
	c, _ := setup(t, builder{})
	_ = c.Enqueue(context.Background(), event("one", sha))
	_, err := c.db.Exec(`UPDATE jobs SET state='running',operation='unknown'`)
	if err != nil {
		t.Fatal(err)
	}
	run(t, c)
	r := wait(t, c, contract.WaitReady, sha)
	if r.OK || r.Problem.Reason != contract.Blocked {
		t.Fatalf("%+v", r)
	}
}
func TestSupersededBeforeActivation(t *testing.T) {
	c, _ := setup(t, builder{})
	c.provider.(*provider).setHead(sha2)
	_ = c.Enqueue(context.Background(), event("one", sha))
	_ = c.Enqueue(context.Background(), event("two", sha2))
	run(t, c)
	r := wait(t, c, contract.WaitReady, sha)
	if r.OK || r.Problem.Reason != contract.Superseded {
		t.Fatalf("%+v", r)
	}
	if r = wait(t, c, contract.WaitReady, sha2); !r.OK {
		t.Fatal(r.Problem)
	}
}

type countingBuilder struct{ count atomic.Int32 }

func (b *countingBuilder) Build(ctx context.Context, r contract.BuildRequest, l contract.Log) (contract.Artifact, error) {
	b.count.Add(1)
	return (builder{}).Build(ctx, r, l)
}
func (b *countingBuilder) Available(context.Context, contract.Artifact) (bool, error) {
	return true, nil
}
func waitActive(t *testing.T, h contract.Host, a contract.App, sha string, gen uint64) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		r, e := h.Current(context.Background(), a, contract.Staging)
		if e == nil && r.Phase == contract.Active && r.Commit == sha && r.Generation >= gen {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("activation %s generation %d missing", sha, gen)
}
func TestDesiredTransitionsAndArtifactReuse(t *testing.T) {
	c, h := setup(t, builder{})
	b := &countingBuilder{}
	c.builder = b
	ctx := context.Background()
	run(t, c)
	for i, commit := range []string{sha, sha2, sha} {
		c.provider.(*provider).setHead(commit)
		if err := c.Enqueue(ctx, event(string(rune('a'+i)), commit)); err != nil {
			t.Fatal(err)
		}
		waitActive(t, h, c.app, commit, uint64(i+1))
	}
	if n := b.count.Load(); n != 2 {
		t.Fatalf("builds %d, wanted reuse", n)
	}
	if err := c.Enqueue(ctx, event("duplicate", sha)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(250 * time.Millisecond)
	r, _ := h.Current(ctx, c.app, contract.Staging)
	if r.Generation != 3 {
		t.Fatalf("duplicate activated: %+v", r)
	}
	// Late B notification is not authority to roll back A.
	if err := c.Enqueue(ctx, event("late", sha2)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(250 * time.Millisecond)
	r, _ = h.Current(ctx, c.app, contract.Staging)
	if r.Commit != sha || r.Generation != 3 {
		t.Fatalf("late delivery activated: %+v", r)
	}
}
func TestRunningTransitionFailureStopsWorker(t *testing.T) {
	c, _ := setup(t, builder{})
	b := &countingBuilder{}
	c.builder = b
	if err := c.Enqueue(context.Background(), event("one", sha)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.Exec(`CREATE TRIGGER fail_running BEFORE UPDATE OF state ON jobs WHEN NEW.state='running' BEGIN SELECT RAISE(ABORT,'secret'); END`); err != nil {
		t.Fatal(err)
	}
	err := c.Run(context.Background())
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("unsafe error: %v", err)
	}
	if b.count.Load() != 0 {
		t.Fatal("build started without durable running state")
	}
}
func TestRestartBeforeOperationRequeues(t *testing.T) {
	c, h := setup(t, builder{})
	if err := c.Enqueue(context.Background(), event("one", sha)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.Exec(`UPDATE jobs SET state='running'`); err != nil {
		t.Fatal(err)
	}
	run(t, c)
	waitActive(t, h, c.app, sha, 1)
}

type staleHost struct{ contract.Host }

func (h staleHost) Probe(ctx context.Context, r contract.Receipt) (contract.Observation, error) {
	o, e := h.Host.Probe(ctx, r)
	o.CheckedAt = time.Now().Add(-time.Hour)
	return o, e
}
func TestStaleObservationRejected(t *testing.T) {
	c, h := setup(t, builder{})
	if err := c.Enqueue(context.Background(), event("one", sha)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = c.Run(ctx) }()
	waitActive(t, h, c.app, sha, 1)
	cancel()
	<-done
	c.host = staleHost{h}
	r := c.Handle(context.Background(), contract.Observe, contract.Request{Version: 1, Verb: contract.Status, App: "notes"})
	if !r.OK || r.Status.Environments[0].Current != nil {
		t.Fatalf("stale status %+v", r)
	}
	r = c.Handle(context.Background(), contract.Observe, contract.Request{Version: 1, Verb: contract.WaitReady, App: "notes", Env: contract.Staging, Commit: sha, TimeoutMS: 100})
	if r.OK || r.Problem.Reason != contract.Timeout {
		t.Fatalf("stale wait %+v", r)
	}
}

type delayedHost struct {
	contract.Host
	probes atomic.Int32
}

func (h *delayedHost) Probe(ctx context.Context, r contract.Receipt) (contract.Observation, error) {
	if r.Phase == contract.Candidate && h.probes.Add(1) < 3 {
		return contract.Observation{Receipt: r, CheckedAt: time.Now()}, nil
	}
	return h.Host.Probe(ctx, r)
}
func TestCandidateReadinessPolls(t *testing.T) {
	c, h := setup(t, builder{})
	dh := &delayedHost{Host: h}
	c.host = dh
	if err := c.Enqueue(context.Background(), event("one", sha)); err != nil {
		t.Fatal(err)
	}
	run(t, c)
	waitActive(t, h, c.app, sha, 1)
	if dh.probes.Load() < 4 {
		t.Fatal("candidate was not polled")
	}
}

type pausedBuilder struct {
	start   chan struct{}
	proceed chan struct{}
}

func (b *pausedBuilder) Build(ctx context.Context, r contract.BuildRequest, l contract.Log) (contract.Artifact, error) {
	close(b.start)
	select {
	case <-b.proceed:
		return (builder{}).Build(ctx, r, l)
	case <-ctx.Done():
		return contract.Artifact{}, ctx.Err()
	}
}
func (b *pausedBuilder) Available(context.Context, contract.Artifact) (bool, error) { return true, nil }
func TestHeadChangeDuringBuildPreventsActivation(t *testing.T) {
	c, h := setup(t, builder{})
	b := &pausedBuilder{start: make(chan struct{}), proceed: make(chan struct{})}
	c.builder = b
	if err := c.Enqueue(context.Background(), event("one", sha)); err != nil {
		t.Fatal(err)
	}
	run(t, c)
	select {
	case <-b.start:
	case <-time.After(3 * time.Second):
		t.Fatal("build did not start")
	}
	c.provider.(*provider).setHead(sha2)
	close(b.proceed)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		var state string
		_ = c.db.QueryRow(`SELECT state FROM jobs WHERE commit_sha=?`, sha).Scan(&state)
		if state == "superseded" {
			r, _ := h.Current(context.Background(), c.app, contract.Staging)
			if r.Phase == contract.Active {
				t.Fatalf("stale activation: %+v", r)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("job did not become superseded")
}

type unknownCompletedHost struct{ contract.Host }

func (h unknownCompletedHost) Status(context.Context, string) (contract.Receipt, error) {
	return contract.Receipt{Phase: contract.Unknown}, nil
}
func TestUnknownCompletedReceiptDoesNotBlockNewDeploy(t *testing.T) {
	c, h := setup(t, builder{})
	c.host = unknownCompletedHost{h}
	run(t, c)
	if err := c.Enqueue(context.Background(), event("one", sha)); err != nil {
		t.Fatal(err)
	}
	waitActive(t, h, c.app, sha, 1)
	c.provider.(*provider).setHead(sha2)
	if err := c.Enqueue(context.Background(), event("two", sha2)); err != nil {
		t.Fatal(err)
	}
	waitActive(t, h, c.app, sha2, 2)
}
func TestEnrollmentInputAndEnqueueErrors(t *testing.T) {
	c, _ := setup(t, builder{})
	c.app.ProductionURL = ""
	if _, err := c.db.Exec(`UPDATE apps SET production_url=''`); err != nil {
		t.Fatal(err)
	}
	if _, err := New(c.db, c.provider, c.builder, c.host, c.app); err != nil {
		t.Fatalf("empty production URL: %v", err)
	}
	r := c.Handle(context.Background(), contract.Admin, contract.Request{Version: 1, Verb: contract.Enroll, Repo: "OWNER/NOTES"})
	if !r.OK {
		t.Fatalf("case insensitive repo: %+v", r)
	}
	bad := event("foreign", sha)
	bad.InstallationID = 99
	var problem *contract.Problem
	if err := c.Enqueue(context.Background(), bad); !errors.As(err, &problem) || problem.Reason != contract.Ineligible {
		t.Fatalf("foreign error: %v", err)
	}
	if err := c.Enqueue(context.Background(), event("delivery", sha)); err != nil {
		t.Fatal(err)
	}
	if err := c.Enqueue(context.Background(), event("delivery", sha2)); !errors.As(err, &problem) || problem.Reason != contract.Conflict {
		t.Fatalf("conflict error: %v", err)
	}
}

type failFirstBuilder struct{}

func (failFirstBuilder) Build(ctx context.Context, r contract.BuildRequest, l contract.Log) (contract.Artifact, error) {
	if r.Revision.Commit == sha {
		return contract.Artifact{}, errors.New("secret")
	}
	return (builder{}).Build(ctx, r, l)
}
func (failFirstBuilder) Available(context.Context, contract.Artifact) (bool, error) { return true, nil }
func TestStatusClearsPreviousFailure(t *testing.T) {
	c, h := setup(t, builder{})
	c.builder = failFirstBuilder{}
	run(t, c)
	if err := c.Enqueue(context.Background(), event("one", sha)); err != nil {
		t.Fatal(err)
	}
	r := wait(t, c, contract.WaitBuild, sha)
	if r.OK {
		t.Fatal("expected build failure")
	}
	c.provider.(*provider).setHead(sha2)
	if err := c.Enqueue(context.Background(), event("two", sha2)); err != nil {
		t.Fatal(err)
	}
	waitActive(t, h, c.app, sha2, 1)
	r = c.Handle(context.Background(), contract.Observe, contract.Request{Version: 1, Verb: contract.Status, App: "notes"})
	if !r.OK || r.Status.BuildFailure != nil || r.Status.Environments[0].Failure != nil {
		t.Fatalf("obsolete failure: %+v", r.Status)
	}
}

type pausedProbeHost struct {
	contract.Host
	entered chan struct{}
	proceed chan struct{}
}

func (h *pausedProbeHost) Probe(ctx context.Context, r contract.Receipt) (contract.Observation, error) {
	if r.Phase == contract.Candidate {
		select {
		case <-h.entered:
		default:
			close(h.entered)
		}
		select {
		case <-h.proceed:
		case <-ctx.Done():
			return contract.Observation{}, ctx.Err()
		}
	}
	return h.Host.Probe(ctx, r)
}
func TestHeadChangeDuringProbePreventsConfirm(t *testing.T) {
	c, h := setup(t, builder{})
	ph := &pausedProbeHost{Host: h, entered: make(chan struct{}), proceed: make(chan struct{})}
	c.host = ph
	if err := c.Enqueue(context.Background(), event("one", sha)); err != nil {
		t.Fatal(err)
	}
	run(t, c)
	select {
	case <-ph.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("probe did not start")
	}
	c.provider.(*provider).setHead(sha2)
	close(ph.proceed)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		var state string
		_ = c.db.QueryRow(`SELECT state FROM jobs WHERE commit_sha=?`, sha).Scan(&state)
		if state == "superseded" {
			r, _ := h.Current(context.Background(), c.app, contract.Staging)
			if r.Phase == contract.Active {
				t.Fatalf("stale confirm: %+v", r)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("job did not become superseded")
}

type gateProvider struct {
	*provider
	calls   atomic.Int32
	reached chan struct{}
	release chan struct{}
}

func (p *gateProvider) Resolve(ctx context.Context, r contract.Repository, e contract.Event) (contract.Revision, error) {
	rev, err := p.provider.Resolve(ctx, r, e)
	if p.calls.Add(1) == 4 {
		close(p.reached)
		select {
		case <-p.release:
		case <-ctx.Done():
			return contract.Revision{}, ctx.Err()
		}
	}
	return rev, err
}
func TestAcceptedPushBeforeConfirmForcesRevalidation(t *testing.T) {
	c, h := setup(t, builder{})
	p := &gateProvider{provider: c.provider.(*provider), reached: make(chan struct{}), release: make(chan struct{})}
	c.provider = p
	if err := c.Enqueue(context.Background(), event("a", sha)); err != nil {
		t.Fatal(err)
	}
	run(t, c)
	select {
	case <-p.reached:
	case <-time.After(4 * time.Second):
		t.Fatal("final verification not reached")
	}
	p.setHead(sha2)
	if err := c.Enqueue(context.Background(), event("b", sha2)); err != nil {
		t.Fatal(err)
	}
	close(p.release)
	waitActive(t, h, c.app, sha2, 2)
	var state string
	if err := c.db.QueryRow(`SELECT state FROM jobs WHERE commit_sha=?`, sha).Scan(&state); err != nil || state != "superseded" {
		t.Fatalf("stale job: %s %v", state, err)
	}
}
func TestDuplicateDuringFinalCheckKeepsCandidate(t *testing.T) {
	c, h := setup(t, builder{})
	p := &gateProvider{provider: c.provider.(*provider), reached: make(chan struct{}), release: make(chan struct{})}
	c.provider = p
	if err := c.Enqueue(context.Background(), event("a", sha)); err != nil {
		t.Fatal(err)
	}
	run(t, c)
	select {
	case <-p.reached:
	case <-time.After(4 * time.Second):
		t.Fatal("final verification not reached")
	}
	if err := c.Enqueue(context.Background(), event("duplicate", sha)); err != nil {
		t.Fatal(err)
	}
	close(p.release)
	waitActive(t, h, c.app, sha, 1)
	time.Sleep(200 * time.Millisecond)
	r, _ := h.Current(context.Background(), c.app, contract.Staging)
	if r.Generation != 1 {
		t.Fatalf("duplicate activated: %+v", r)
	}
}
func TestReadyWaitForPendingRevisionDoesNotSupersede(t *testing.T) {
	c, h := setup(t, builder{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = c.Run(ctx) }()
	if err := c.Enqueue(context.Background(), event("a", sha)); err != nil {
		t.Fatal(err)
	}
	waitActive(t, h, c.app, sha, 1)
	cancel()
	<-done
	c.provider.(*provider).setHead(sha2)
	if err := c.Enqueue(context.Background(), event("b", sha2)); err != nil {
		t.Fatal(err)
	}
	_, finished := c.checkWait(context.Background(), contract.Request{Verb: contract.WaitReady, Commit: sha2, Env: contract.Staging})
	if finished {
		t.Fatal("pending target reported terminal")
	}
	run(t, c)
	waitActive(t, h, c.app, sha2, 2)
}

type flakyProvider struct {
	*provider
	failures atomic.Int32
	calls    atomic.Int32
}

func (p *flakyProvider) Resolve(ctx context.Context, r contract.Repository, e contract.Event) (contract.Revision, error) {
	p.calls.Add(1)
	if p.failures.Add(-1) >= 0 {
		return contract.Revision{}, errors.New("secret transient")
	}
	return p.provider.Resolve(ctx, r, e)
}
func TestTransientProviderRetriesAcrossRestart(t *testing.T) {
	c, h := setup(t, builder{})
	p := &flakyProvider{provider: c.provider.(*provider)}
	p.failures.Store(1)
	c.provider = p
	if err := c.Enqueue(context.Background(), event("a", sha)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = c.Run(ctx) }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		var state string
		var count int
		var next int64
		if err := c.db.QueryRow(`SELECT state,retry_count,retry_at FROM jobs`).Scan(&state, &count, &next); err != nil {
			t.Fatal(err)
		}
		if state == "retry_wait" {
			if count != 1 || next < time.Now().UnixMilli()+400 {
				t.Fatalf("missing backoff %d %d", count, next)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("retry not persisted")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	var seq int
	var name, path string
	if err := c.db.QueryRow(`PRAGMA database_list`).Scan(&seq, &name, &path); err != nil {
		t.Fatal(err)
	}
	if err := c.db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := statedb.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reopened.Close() })
	restarted, err := New(reopened, p, c.builder, c.host, c.app)
	if err != nil {
		t.Fatal(err)
	}
	run(t, restarted)
	waitActive(t, h, c.app, sha, 1)
}

type postStartFailureProvider struct {
	*provider
	calls atomic.Int32
}

func (p *postStartFailureProvider) Resolve(ctx context.Context, r contract.Repository, e contract.Event) (contract.Revision, error) {
	if p.calls.Add(1) >= 4 {
		return contract.Revision{}, errors.New("secret unavailable")
	}
	return p.provider.Resolve(ctx, r, e)
}
func TestPostStartProviderFailureAbortsAndIsNotReplayed(t *testing.T) {
	c, h := setup(t, builder{})
	p := &postStartFailureProvider{provider: c.provider.(*provider)}
	c.provider = p
	e := event("a", sha)
	if err := c.Enqueue(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	run(t, c)
	deadline := time.Now().Add(4 * time.Second)
	var state, operation string
	for {
		if err := c.db.QueryRow(`SELECT state,operation FROM jobs`).Scan(&state, &operation); err != nil {
			t.Fatal(err)
		}
		if state == "blocked" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("post-start failure not blocked")
		}
		time.Sleep(10 * time.Millisecond)
	}
	receipt, err := h.Status(context.Background(), operation)
	if err != nil || receipt.Phase != contract.Aborted {
		t.Fatalf("candidate not aborted: %+v %v", receipt, err)
	}
	if err = c.Enqueue(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if err = c.db.QueryRow(`SELECT state,operation FROM jobs`).Scan(&state, &operation); err != nil || state != "blocked" || operation == "" {
		t.Fatalf("operation replayed: %s %s %v", state, operation, err)
	}
}

type failSecondBuilder struct{}

func (failSecondBuilder) Build(ctx context.Context, r contract.BuildRequest, l contract.Log) (contract.Artifact, error) {
	if r.Revision.Commit == sha2 {
		return contract.Artifact{}, errors.New("failure")
	}
	return (builder{}).Build(ctx, r, l)
}
func (failSecondBuilder) Available(context.Context, contract.Artifact) (bool, error) {
	return true, nil
}

type probeCounter struct {
	contract.Host
	probes atomic.Int32
}

func (h *probeCounter) Probe(ctx context.Context, r contract.Receipt) (contract.Observation, error) {
	h.probes.Add(1)
	return h.Host.Probe(ctx, r)
}
func TestWaitReadyDelayedPendingOldRevisionCannotSucceed(t *testing.T) {
	c, h := setup(t, builder{})
	c.builder = failSecondBuilder{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = c.Run(ctx) }()
	if err := c.Enqueue(context.Background(), event("first", sha)); err != nil {
		t.Fatal(err)
	}
	waitActive(t, h, c.app, sha, 1)
	c.provider.(*provider).setHead(sha2)
	if err := c.Enqueue(context.Background(), event("second", sha2)); err != nil {
		t.Fatal(err)
	}
	r := wait(t, c, contract.WaitBuild, sha2)
	if r.OK || r.Problem.Reason != contract.BuildFailed {
		t.Fatalf("expected B build failure: %+v", r)
	}
	cancel()
	<-done
	if err := c.Enqueue(context.Background(), event("delayed-a", sha)); err != nil {
		t.Fatal(err)
	}
	spy := &probeCounter{Host: h}
	c.host = spy
	result, finished := c.checkWait(context.Background(), contract.Request{Verb: contract.WaitReady, Commit: sha, Env: contract.Staging})
	if finished || result.OK || spy.probes.Load() != 0 {
		t.Fatalf("old pending target reported ready: %+v probes=%d", result, spy.probes.Load())
	}
}

type afterProbeHost struct {
	contract.Host
	after func()
}

func (h afterProbeHost) Probe(ctx context.Context, r contract.Receipt) (contract.Observation, error) {
	o, err := h.Host.Probe(ctx, r)
	h.after()
	return o, err
}

func TestWaitReadyRechecksDesiredAfterProbe(t *testing.T) {
	c, h := setup(t, builder{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); _ = c.Run(ctx) }()
	if err := c.Enqueue(ctx, event("first", sha)); err != nil {
		t.Fatal(err)
	}
	waitActive(t, h, c.app, sha, 1)
	cancel()
	<-done

	c.host = afterProbeHost{Host: h, after: func() {
		if _, err := c.db.Exec(`UPDATE apps SET desired=? WHERE slug=?`, sha2, c.app.Slug); err != nil {
			t.Fatal(err)
		}
	}}
	req := contract.Request{Verb: contract.WaitReady, Commit: sha, Env: contract.Staging}
	if reply, done := c.checkWait(context.Background(), req); reply.OK || done {
		t.Fatalf("reported obsolete ready result: %+v", reply)
	}
	if reply, done := c.checkWait(context.Background(), req); !done || reply.Problem == nil || reply.Problem.Reason != contract.Superseded {
		t.Fatalf("wanted superseded, got %+v", reply)
	}
}

type oneCommitOfflineProvider struct{ *provider }

func (p *oneCommitOfflineProvider) Resolve(ctx context.Context, r contract.Repository, e contract.Event) (contract.Revision, error) {
	if e.Commit == sha {
		return contract.Revision{}, errors.New("offline")
	}
	return p.provider.Resolve(ctx, r, e)
}
func TestRetryBackoffDoesNotStarveNewerPush(t *testing.T) {
	c, h := setup(t, builder{})
	p := &oneCommitOfflineProvider{c.provider.(*provider)}
	c.provider = p
	run(t, c)
	if err := c.Enqueue(context.Background(), event("a", sha)); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		var state string
		_ = c.db.QueryRow(`SELECT state FROM jobs WHERE commit_sha=?`, sha).Scan(&state)
		if state == "retry_wait" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("A not scheduled for retry")
		}
		time.Sleep(5 * time.Millisecond)
	}
	p.setHead(sha2)
	start := time.Now()
	if err := c.Enqueue(context.Background(), event("b", sha2)); err != nil {
		t.Fatal(err)
	}
	waitActive(t, h, c.app, sha2, 1)
	if time.Since(start) > 900*time.Millisecond {
		t.Fatal("new push waited for A backoff")
	}
}

type flakyFetchProvider struct {
	*provider
	calls atomic.Int32
}

func (p *flakyFetchProvider) Fetch(context.Context, contract.Revision, string) error {
	if p.calls.Add(1) == 1 {
		return errors.New("temporary fetch outage")
	}
	return nil
}
func TestFetchRetriesWithoutRedelivery(t *testing.T) {
	c, h := setup(t, builder{})
	p := &flakyFetchProvider{provider: c.provider.(*provider)}
	c.provider = p
	if err := c.Enqueue(context.Background(), event("a", sha)); err != nil {
		t.Fatal(err)
	}
	run(t, c)
	waitActive(t, h, c.app, sha, 1)
	if p.calls.Load() != 2 {
		t.Fatalf("fetch calls=%d", p.calls.Load())
	}
}
