// Package control implements the durable, single-worker development controller.
package control

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/store"
)

type Controller struct {
	db         *sql.DB
	provider   contract.Provider
	builder    contract.Builder
	host       contract.Host
	app        contract.App
	buildClass contract.BuildClass
	mu         sync.Mutex
	run        sync.Mutex
	// maint is held by the worker while a job runs, so a local operator action
	// either finds an idle queue or is refused.
	maint sync.Mutex
}

var _ contract.Control = (*Controller)(nil)

// New pins the sole permitted development enrollment. The caller owns db and adapters.
func New(db *sql.DB, provider contract.Provider, builder contract.Builder, host contract.Host, app contract.App) (*Controller, error) {
	return newController(db, provider, builder, host, app, "")
}

// NewStaging pins a single Linux guest environment. It does not authorize
// production or the development convenience of building on enrollment.
func NewStaging(db *sql.DB, provider contract.Provider, builder contract.Builder, host contract.Host, app contract.App) (*Controller, error) {
	if (app.TargetSystem != "x86_64-linux" && app.TargetSystem != "aarch64-linux") || app.ProductionURL != "" {
		return nil, errors.New("Linux staging requires a Linux target and no production route")
	}
	return newController(db, provider, builder, host, app, contract.LinuxGuest)
}

func newController(db *sql.DB, provider contract.Provider, builder contract.Builder, host contract.Host, app contract.App, class contract.BuildClass) (*Controller, error) {
	if db == nil || provider == nil || builder == nil || host == nil || !contract.ValidSlug(app.Slug) || app.Repository.ID <= 0 || app.Repository.InstallationID <= 0 || !contract.ValidRepoName(app.Repository.Name) || app.TargetSystem == "" || !validURL(app.StagingURL) || (app.ProductionURL != "" && (!validURL(app.ProductionURL) || app.StagingURL == app.ProductionURL)) {
		return nil, errors.New("invalid development configuration")
	}
	if err := store.Init(db); err != nil {
		return nil, errors.New("state initialization failed")
	}
	return &Controller{db: db, provider: provider, builder: builder, host: host, app: app, buildClass: class}, nil
}

func (c *Controller) acceptsArtifact(m contract.ArtifactManifest, commit string) bool {
	validClass := m.Class == contract.DevFixture || m.Class == contract.LinuxGuest
	return validClass && (c.buildClass == "" || m.Class == c.buildClass) &&
		m.Version == contract.ManifestVersion && m.RepoID == c.app.Repository.ID && m.Commit == commit &&
		m.TargetSystem == c.app.TargetSystem && contract.ValidDigest(m.Digest) && contract.ValidDigest(m.LockDigest) &&
		m.TestsPassed && m.Entrypoint != ""
}
func validURL(s string) bool {
	u, e := url.Parse(s)
	return e == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && u.RawQuery == "" && u.Fragment == ""
}
func (c *Controller) enrolled(ctx context.Context) bool {
	var n int
	return c.db.QueryRowContext(ctx, `SELECT count(*) FROM apps WHERE slug=? AND repo_id=? AND installation=? AND name=? AND staging_url=? AND production_url=? AND target=?`, c.app.Slug, c.app.Repository.ID, c.app.Repository.InstallationID, c.app.Repository.Name, c.app.StagingURL, c.app.ProductionURL, c.app.TargetSystem).Scan(&n) == nil && n == 1
}
func (c *Controller) enroll(ctx context.Context, r contract.Request) contract.Reply {
	if c.buildClass == contract.LinuxGuest && r.BuildNow {
		return contract.Failure(contract.Ineligible, "staging builds require a protected push")
	}
	if !strings.EqualFold(r.Repo, c.app.Repository.Name) || (r.App != "" && r.App != c.app.Slug) || (r.Installation != 0 && r.Installation != c.app.Repository.InstallationID) {
		return contract.Failure(contract.Unauthorized, "repository is not configured")
	}
	repo, err := c.provider.Enroll(ctx, c.app.Repository.Name, c.app.Repository.InstallationID)
	if err != nil || repo != c.app.Repository {
		return contract.Failure(contract.Ineligible, "repository enrollment verification failed")
	}
	_, err = c.db.ExecContext(ctx, `INSERT INTO apps(slug,repo_id,installation,name,staging_url,production_url,target) VALUES(?,?,?,?,?,?,?) ON CONFLICT(slug) DO NOTHING`, c.app.Slug, repo.ID, repo.InstallationID, repo.Name, c.app.StagingURL, c.app.ProductionURL, c.app.TargetSystem)
	if err != nil || !c.enrolled(ctx) {
		return contract.Failure(contract.Conflict, "enrollment conflicts with existing state")
	}
	if r.BuildNow {
		rev, e := c.provider.Head(ctx, repo)
		if e != nil || rev.Repository != repo || !contract.ValidCommit(rev.Commit) {
			return contract.Failure(contract.Ineligible, "head verification failed")
		}
		if e = c.Enqueue(ctx, contract.Event{DeliveryID: "build-now:" + rev.Commit, Kind: contract.Push, RepoID: repo.ID, InstallationID: repo.InstallationID, Ref: "refs/heads/main", Commit: rev.Commit}); e != nil {
			return contract.Failure(contract.InternalError, "unable to queue build")
		}
	}
	a := c.app
	return contract.Reply{Version: 1, OK: true, App: &a}
}

// Enqueue persists a normalized wake-up without provider network calls.
func (c *Controller) Enqueue(ctx context.Context, e contract.Event) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e.RepoID != c.app.Repository.ID || e.InstallationID != c.app.Repository.InstallationID {
		return &contract.Problem{Reason: contract.Ineligible, Message: "repository is not enrolled"}
	}
	var enrolled int
	err := c.db.QueryRowContext(ctx, `SELECT count(*) FROM apps WHERE slug=? AND repo_id=? AND installation=? AND name=? AND staging_url=? AND production_url=? AND target=?`, c.app.Slug, c.app.Repository.ID, c.app.Repository.InstallationID, c.app.Repository.Name, c.app.StagingURL, c.app.ProductionURL, c.app.TargetSystem).Scan(&enrolled)
	if err != nil {
		return errors.New("state unavailable")
	}
	if enrolled != 1 {
		return &contract.Problem{Reason: contract.Ineligible, Message: "repository is not enrolled"}
	}
	if e.DeliveryID == "" || len(e.DeliveryID) > 200 {
		return &contract.Problem{Reason: contract.InvalidRequest, Message: "invalid delivery"}
	}
	var key string
	switch e.Kind {
	case contract.Push:
		if e.Ref != "refs/heads/main" || !contract.ValidCommit(e.Commit) {
			return &contract.Problem{Reason: contract.Ineligible, Message: "invalid push"}
		}
		key = fmt.Sprintf("push:%d:%s", e.RepoID, e.Commit)
	case contract.Release:
		if e.ReleaseID <= 0 || e.Tag == "" || len(e.Tag) > 200 {
			return &contract.Problem{Reason: contract.InvalidRequest, Message: "invalid release"}
		}
		key = fmt.Sprintf("release:%d:%d", e.RepoID, e.ReleaseID)
	default:
		return &contract.Problem{Reason: contract.InvalidRequest, Message: "invalid event"}
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return errors.New("state unavailable")
	}
	defer tx.Rollback()
	var old string
	err = tx.QueryRowContext(ctx, `SELECT semantic FROM deliveries WHERE id=?`, e.DeliveryID).Scan(&old)
	if err == nil {
		if old != key {
			return &contract.Problem{Reason: contract.Conflict, Message: "delivery conflict"}
		}
		return nil
	}
	if err != sql.ErrNoRows {
		return errors.New("state unavailable")
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO deliveries VALUES(?,?,?)`, e.DeliveryID, key, e.RepoID); err != nil {
		return errors.New("state unavailable")
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO jobs(semantic,repo_id,kind,ref,commit_sha,release_id,tag,state) VALUES(?,?,?,?,?,?,?,'pending')`, key, e.RepoID, e.Kind, e.Ref, e.Commit, e.ReleaseID, e.Tag); err != nil {
		return errors.New("state unavailable")
	}
	if tx.Commit() != nil {
		return errors.New("state unavailable")
	}
	return nil
}
func (c *Controller) log(ctx context.Context, msg string) error {
	_, err := c.db.ExecContext(ctx, `INSERT INTO logs(slug,env,at,message) VALUES(?,?,?,?)`, c.app.Slug, contract.Staging, time.Now().UTC().Format(time.RFC3339Nano), msg)
	if err != nil {
		return errors.New("state unavailable")
	}
	return nil
}
func (c *Controller) set(ctx context.Context, id int64, state, reason string) error {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return errors.New("state unavailable")
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `UPDATE jobs SET state=?,failure=? WHERE id=?`, state, reason, id); err != nil {
		return errors.New("state unavailable")
	}
	if reason != "" {
		if _, err = tx.ExecContext(ctx, `INSERT INTO logs(slug,env,at,message) VALUES(?,?,?,?)`, c.app.Slug, contract.Staging, time.Now().UTC().Format(time.RFC3339Nano), reason); err != nil {
			return errors.New("state unavailable")
		}
	}
	if tx.Commit() != nil {
		return errors.New("state unavailable")
	}
	return nil
}
func (c *Controller) desired(ctx context.Context, sha string) (bool, error) {
	var s string
	err := c.db.QueryRowContext(ctx, `SELECT desired FROM apps WHERE slug=?`, c.app.Slug).Scan(&s)
	if err != nil {
		return false, errors.New("state unavailable")
	}
	return s == sha, nil
}

// verifyHead relies on Resolve's exact protected-main eligibility contract.
// Adapter error details never cross the controller boundary.
func (c *Controller) verifyHead(ctx context.Context, e contract.Event) (bool, error) {
	rev, err := c.provider.Resolve(ctx, c.app.Repository, e)
	if err == nil {
		return rev.Repository == c.app.Repository && rev.Commit == e.Commit, nil
	}
	var p *contract.Problem
	if errors.As(err, &p) && (p.Reason == contract.Ineligible || p.Reason == contract.Superseded) {
		return false, nil
	}
	return false, errors.New("provider temporarily unavailable")
}

// retry persists a capped exponential delay without holding the worker or losing
// the accepted wake-up. Only pre-operation jobs may enter this state.
func (c *Controller) retry(ctx context.Context, id int64) error {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return errors.New("state unavailable")
	}
	defer tx.Rollback()
	var count int
	if err = tx.QueryRowContext(ctx, `SELECT retry_count FROM jobs WHERE id=? AND state='running' AND operation=''`, id).Scan(&count); err != nil {
		return errors.New("state unavailable")
	}
	shift := count
	if shift > 6 {
		shift = 6
	}
	next := time.Now().Add(time.Second * time.Duration(1<<shift)).UnixMilli()
	if _, err = tx.ExecContext(ctx, `UPDATE jobs SET state='retry_wait',failure='',retry_count=MIN(retry_count+1,7),retry_at=? WHERE id=?`, next, id); err != nil {
		return errors.New("state unavailable")
	}
	if tx.Commit() != nil {
		return errors.New("state unavailable")
	}
	return nil
}
func (c *Controller) pushWatermark(ctx context.Context, commit string) (int64, error) {
	var mark int64
	err := c.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0) FROM jobs WHERE kind='push' AND commit_sha!=?`, commit).Scan(&mark)
	return mark, err
}
func exact(r contract.Receipt, a contract.Activation, phase contract.Phase) bool {
	return r.OperationID == a.ID && r.App == a.App.Slug && r.Env == a.Env && r.Commit == a.Artifact.Manifest.Commit && r.Digest == a.Artifact.Manifest.Digest && r.Generation > a.ExpectedGeneration && r.Phase == phase
}

// Run processes jobs serially until cancellation. Interrupted host operations are never replayed.
func (c *Controller) Run(ctx context.Context) error {
	if !c.run.TryLock() {
		return errors.New("worker already running")
	}
	defer c.run.Unlock()
	rows, err := c.db.QueryContext(ctx, `SELECT id,operation,artifact,commit_sha FROM jobs WHERE state='running'`)
	if err != nil {
		return errors.New("state unavailable")
	}
	type pending struct {
		id                   int64
		op, artifact, commit string
	}
	var interrupted []pending
	for rows.Next() {
		var p pending
		if err = rows.Scan(&p.id, &p.op, &p.artifact, &p.commit); err != nil {
			rows.Close()
			return errors.New("state unavailable")
		}
		interrupted = append(interrupted, p)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return errors.New("state unavailable")
	}
	for _, p := range interrupted {
		if p.op == "" {
			if err = c.set(ctx, p.id, "pending", ""); err != nil {
				return err
			}
			continue
		}
		r, e := c.host.Status(ctx, p.op)
		var m contract.ArtifactManifest
		if e == nil && json.Unmarshal([]byte(p.artifact), &m) == nil && c.acceptsArtifact(m, p.commit) && r.OperationID == p.op && r.App == c.app.Slug && r.Env == contract.Staging && r.Commit == m.Commit && r.Digest == m.Digest && r.Generation > 0 && r.Phase == contract.Active {
			started := time.Now()
			o, probeErr := c.host.Probe(ctx, r)
			if probeErr == nil && o.Receipt == r && o.Ready && !o.CheckedAt.Before(started) {
				if err = c.set(ctx, p.id, "done", ""); err != nil {
					return err
				}
				if err = c.log(ctx, "active operation reconciled"); err != nil {
					return err
				}
				continue
			}
		}
		if err = c.set(ctx, p.id, "blocked", "interrupted operation requires inspection"); err != nil {
			return err
		}
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return nil
		}
		var id int64
		var e contract.Event
		err = c.db.QueryRowContext(ctx, `SELECT id,kind,ref,commit_sha,release_id,tag FROM jobs WHERE state='pending' OR (state='retry_wait' AND retry_at<=?) ORDER BY CASE WHEN state='pending' THEN 0 ELSE 1 END,id LIMIT 1`, time.Now().UnixMilli()).Scan(&id, &e.Kind, &e.Ref, &e.Commit, &e.ReleaseID, &e.Tag)
		if err == sql.ErrNoRows {
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
				continue
			}
		}
		if err != nil {
			return errors.New("state unavailable")
		}
		e.RepoID = c.app.Repository.ID
		e.InstallationID = c.app.Repository.InstallationID
		c.maint.Lock()
		err = c.process(ctx, id, e)
		c.maint.Unlock()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return errors.New("state unavailable")
		}
	}
}
func (c *Controller) process(ctx context.Context, id int64, e contract.Event) error {
	if err := c.set(ctx, id, "running", ""); err != nil {
		return err
	}
	if e.Kind == contract.Release {
		return c.set(ctx, id, "blocked", "production release blocked in development mode")
	}
	verifiedHead, verifyErr := c.verifyHead(ctx, e)
	if verifyErr != nil {
		return c.retry(ctx, id)
	}
	if !verifiedHead {
		return c.set(ctx, id, "superseded", "revision is not protected main head")
	}
	// Persist desired only after independent verification. A repeated wake-up for the
	// same desired revision is not another deployment; a verified interrupted job resumes.
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	var desired string
	var verified int
	if err = tx.QueryRowContext(ctx, `SELECT desired FROM apps WHERE slug=?`, c.app.Slug).Scan(&desired); err == nil {
		err = tx.QueryRowContext(ctx, `SELECT verified FROM jobs WHERE id=?`, id).Scan(&verified)
	}
	if err == nil && desired != e.Commit {
		_, err = tx.ExecContext(ctx, `UPDATE apps SET desired=? WHERE slug=?`, e.Commit, c.app.Slug)
	}
	if err == nil {
		_, err = tx.ExecContext(ctx, `UPDATE jobs SET verified=1 WHERE id=?`, id)
	}
	if err != nil {
		tx.Rollback()
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if desired == e.Commit && verified == 0 {
		return c.set(ctx, id, "duplicate", "")
	}
	// Reuse only a still-available immutable artifact from a previous build.
	var artifact contract.Artifact
	var raw, location string
	err = c.db.QueryRowContext(ctx, `SELECT artifact,location FROM jobs WHERE commit_sha=? AND artifact!='' ORDER BY id DESC LIMIT 1`, e.Commit).Scan(&raw, &location)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if err == nil && json.Unmarshal([]byte(raw), &artifact.Manifest) == nil && c.acceptsArtifact(artifact.Manifest, e.Commit) {
		artifact.Location = location
		ok, e2 := c.builder.Available(ctx, artifact)
		if e2 != nil || !ok {
			artifact = contract.Artifact{}
		}
	} else {
		artifact = contract.Artifact{}
	}
	if artifact.Manifest.Version == 0 {
		if _, err = c.db.ExecContext(ctx, `UPDATE jobs SET artifact='',location='' WHERE id=? AND artifact!=''`, id); err != nil {
			return err
		}
		dir, e2 := os.MkdirTemp("", "yesi-source-")
		if e2 != nil {
			return c.set(ctx, id, "failed", "source preparation failed")
		}
		defer os.RemoveAll(dir)
		rev := contract.Revision{Repository: c.app.Repository, Commit: e.Commit}
		if fetchErr := c.provider.Fetch(ctx, rev, dir); fetchErr != nil {
			var problem *contract.Problem
			if errors.As(fetchErr, &problem) && (problem.Reason == contract.Ineligible || problem.Reason == contract.Superseded) {
				return c.set(ctx, id, "superseded", "revision is not eligible")
			}
			return c.retry(ctx, id)
		}
		artifact, e2 = c.builder.Build(ctx, contract.BuildRequest{App: c.app, Revision: rev, SourceDir: dir}, func(string) {})
		if e2 != nil || !c.acceptsArtifact(artifact.Manifest, rev.Commit) {
			return c.set(ctx, id, "failed", "build failed")
		}
	}
	data, err := json.Marshal(artifact.Manifest)
	if err != nil {
		return err
	}
	if _, err = c.db.ExecContext(ctx, `UPDATE jobs SET artifact=?,location=? WHERE id=?`, string(data), artifact.Location, id); err != nil {
		return err
	}
	if err = c.log(ctx, "build succeeded"); err != nil {
		return err
	}
	verifiedHead, verifyErr = c.verifyHead(ctx, e)
	if verifyErr != nil {
		return c.retry(ctx, id)
	}
	if !verifiedHead {
		return c.set(ctx, id, "superseded", "revision is not protected main head")
	}
	ok, err := c.desired(ctx, e.Commit)
	if err != nil {
		return err
	}
	if !ok {
		return c.set(ctx, id, "superseded", "deployment superseded")
	}
	current, err := c.host.Current(ctx, c.app, contract.Staging)
	if err != nil {
		return c.set(ctx, id, "blocked", "host state unavailable")
	}
	rows, err := c.db.QueryContext(ctx, `SELECT operation,state FROM jobs WHERE operation != ''`)
	if err != nil {
		return err
	}
	type operation struct{ id, state string }
	var ops []operation
	for rows.Next() {
		var op operation
		if err = rows.Scan(&op.id, &op.state); err != nil {
			rows.Close()
			return err
		}
		ops = append(ops, op)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, op := range ops {
		r, x := c.host.Status(ctx, op.id)
		if x != nil || r.Phase == contract.Unknown {
			if op.state == "blocked" || op.state == "running" {
				return c.set(ctx, id, "blocked", "host operation requires inspection")
			}
			continue
		}
		if r.App == c.app.Slug && r.Env == contract.Staging && r.Generation > current.Generation {
			current.Generation = r.Generation
		}
	}
	verifiedHead, verifyErr = c.verifyHead(ctx, e)
	if verifyErr != nil {
		return c.retry(ctx, id)
	}
	if !verifiedHead {
		return c.set(ctx, id, "superseded", "revision is not protected main head")
	}
	a := contract.Activation{ID: fmt.Sprintf("job-%d", id), App: c.app, Env: contract.Staging, Artifact: artifact, ExpectedGeneration: current.Generation}
	if _, err = c.db.ExecContext(ctx, `UPDATE jobs SET operation=? WHERE id=?`, a.ID, id); err != nil {
		return err
	}
	r, err := c.host.Prepare(ctx, a, func(string) {})
	if err != nil || !exact(r, a, contract.Candidate) {
		return c.set(ctx, id, "blocked", "candidate outcome requires inspection")
	}
	// Candidate process startup and migrations are asynchronous.
	probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	ready := false
	for {
		started := time.Now()
		obs, probeErr := c.host.Probe(probeCtx, r)
		if probeErr == nil && obs.Receipt == r && obs.Ready && !obs.CheckedAt.Before(started) {
			ready = true
			break
		}
		status, statusErr := c.host.Status(probeCtx, a.ID)
		if statusErr == nil && status.Phase == contract.Aborted {
			break
		}
		select {
		case <-probeCtx.Done():
			goto probed
		case <-time.After(100 * time.Millisecond):
		}
	}
probed:
	if !ready {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := c.host.Abort(ctx, r); err != nil {
			return c.set(ctx, id, "blocked", "candidate outcome requires inspection")
		}
		return c.set(ctx, id, "failed", "candidate readiness failed")
	}
	// A distinct accepted push can arrive while provider checks or the fresh
	// probe are in flight. Revalidate rather than aborting a healthy candidate.
	for {
		c.mu.Lock()
		watermark, markErr := c.pushWatermark(ctx, e.Commit)
		c.mu.Unlock()
		if markErr != nil {
			return markErr
		}
		verifiedHead, verifyErr = c.verifyHead(ctx, e)
		if verifyErr != nil || !verifiedHead {
			if abortErr := c.host.Abort(ctx, r); abortErr != nil {
				return c.set(ctx, id, "blocked", "candidate outcome requires inspection")
			}
			status, statusErr := c.host.Status(ctx, r.OperationID)
			if statusErr != nil || status.Phase != contract.Aborted || status.OperationID != r.OperationID {
				return c.set(ctx, id, "blocked", "candidate outcome requires inspection")
			}
			if verifyErr != nil {
				return c.set(ctx, id, "blocked", "provider temporarily unavailable")
			}
			return c.set(ctx, id, "superseded", "revision is not protected main head")
		}
		started := time.Now()
		obs, probeErr := c.host.Probe(ctx, r)
		if probeErr != nil || obs.Receipt != r || !obs.Ready || obs.CheckedAt.Before(started) {
			if abortErr := c.host.Abort(ctx, r); abortErr != nil {
				return c.set(ctx, id, "blocked", "candidate outcome requires inspection")
			}
			return c.set(ctx, id, "failed", "candidate readiness failed")
		}
		c.mu.Lock()
		latest, markErr := c.pushWatermark(ctx, e.Commit)
		if markErr != nil {
			c.mu.Unlock()
			return markErr
		}
		if latest != watermark {
			c.mu.Unlock()
			continue
		}
		ok, err = c.desired(ctx, e.Commit)
		if err != nil {
			c.mu.Unlock()
			return err
		}
		if !ok {
			c.mu.Unlock()
			if abortErr := c.host.Abort(ctx, r); abortErr != nil {
				return c.set(ctx, id, "blocked", "candidate outcome requires inspection")
			}
			return c.set(ctx, id, "superseded", "deployment superseded")
		}
		active, confirmErr := c.host.Confirm(ctx, r)
		c.mu.Unlock()
		if confirmErr != nil || !exact(active, a, contract.Active) || active.Generation != r.Generation {
			return c.set(ctx, id, "blocked", "activation outcome requires inspection")
		}
		break
	}
	if err = c.set(ctx, id, "done", ""); err != nil {
		return err
	}
	return c.log(ctx, "staging activated")
}

// Handle implements the bounded v1 control protocol.
func (c *Controller) Handle(ctx context.Context, grant contract.Grant, r contract.Request) contract.Reply {
	if p := r.Validate(); p != nil {
		return contract.Failure(p.Reason, p.Message)
	}
	if !grant.Allows(r.Verb) {
		return contract.Failure(contract.Unauthorized, "permission denied")
	}
	if r.Verb == contract.Enroll {
		return c.enroll(ctx, r)
	}
	if !c.enrolled(ctx) || (r.App != "" && r.App != c.app.Slug) || (r.Repo != "" && !strings.EqualFold(r.Repo, c.app.Repository.Name)) {
		return contract.Failure(contract.NotFound, "app not found")
	}
	switch r.Verb {
	case contract.Logs:
		rows, err := c.db.QueryContext(ctx, `SELECT id,at,message FROM logs WHERE slug=? AND env=? AND id>? ORDER BY id LIMIT 200`, c.app.Slug, r.Env, r.AfterLog)
		if err != nil {
			return contract.Failure(contract.InternalError, "logs unavailable")
		}
		defer rows.Close()
		logs := []contract.LogEntry{}
		for rows.Next() {
			var l contract.LogEntry
			var at string
			if rows.Scan(&l.Sequence, &at, &l.Message) != nil {
				return contract.Failure(contract.InternalError, "logs unavailable")
			}
			l.At, _ = time.Parse(time.RFC3339Nano, at)
			logs = append(logs, l)
		}
		if rows.Err() != nil {
			return contract.Failure(contract.InternalError, "logs unavailable")
		}
		return contract.Reply{Version: 1, OK: true, Logs: logs}
	case contract.Status:
		s := contract.AppStatus{App: c.app}
		// Read desired and its failure from one database snapshot. Host probes may
		// take time while a worker advances desired to a different commit.
		var desired, failure, state, artifact string
		err := c.db.QueryRowContext(ctx, `SELECT a.desired, COALESCE(j.failure,''), COALESCE(j.state,''), COALESCE(j.artifact,'')
			FROM apps a LEFT JOIN jobs j ON j.id=(SELECT id FROM jobs WHERE kind='push'
			AND commit_sha=a.desired AND verified=1 AND state!='duplicate' ORDER BY id DESC LIMIT 1)
			WHERE a.slug=?`, c.app.Slug).Scan(&desired, &failure, &state, &artifact)
		if err != nil {
			return contract.Failure(contract.InternalError, "status unavailable")
		}
		for _, env := range []contract.Environment{contract.Staging, contract.Production} {
			es := contract.EnvironmentStatus{Env: env}
			if env == contract.Staging {
				es.DesiredCommit = desired
				if failure != "" {
					es.Failure = &contract.Problem{Reason: contract.DeployFailed, Message: failure}
					es.FailedCommit = desired
					if state == "failed" && artifact == "" {
						s.BuildFailure = &contract.Problem{Reason: contract.BuildFailed, Message: failure}
					}
				}
			}
			rec, err := c.host.Current(ctx, c.app, env)
			if err == nil && rec.Phase == contract.Active && rec.App == c.app.Slug && rec.Env == env {
				started := time.Now()
				o, err := c.host.Probe(ctx, rec)
				if err == nil && o.Receipt == rec && !o.CheckedAt.Before(started) {
					es.Current = &o
				}
			}
			s.Environments = append(s.Environments, es)
		}
		return contract.Reply{Version: 1, OK: true, Status: &s}
	case contract.WaitBuild, contract.WaitReady:
		deadline := time.NewTimer(time.Duration(r.TimeoutMS) * time.Millisecond)
		defer deadline.Stop()
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			if reply, done := c.checkWait(ctx, r); done {
				return reply
			}
			select {
			case <-ctx.Done():
				return contract.Failure(contract.TransportError, "wait cancelled")
			case <-deadline.C:
				return contract.Failure(contract.Timeout, "wait timed out")
			case <-tick.C:
			}
		}
	}
	return contract.Failure(contract.InvalidRequest, "unknown verb")
}
func (c *Controller) checkWait(ctx context.Context, r contract.Request) (contract.Reply, bool) {
	var state, raw, location, failure string
	err := c.db.QueryRowContext(ctx, `SELECT state,artifact,location,failure FROM jobs WHERE kind='push' AND commit_sha=? AND state!='duplicate' ORDER BY id DESC LIMIT 1`, r.Commit).Scan(&state, &raw, &location, &failure)
	if err != nil && err != sql.ErrNoRows {
		return contract.Failure(contract.InternalError, "state unavailable"), true
	}
	if r.Verb == contract.WaitBuild && raw == "" {
		var oldRaw, oldLocation string
		e := c.db.QueryRowContext(ctx, `SELECT artifact,location FROM jobs WHERE kind='push' AND commit_sha=? AND artifact!='' ORDER BY id DESC LIMIT 1`, r.Commit).Scan(&oldRaw, &oldLocation)
		if e == nil {
			raw, location = oldRaw, oldLocation
		} else if e != sql.ErrNoRows {
			return contract.Failure(contract.InternalError, "state unavailable"), true
		}
	}
	if r.Verb == contract.WaitBuild && raw != "" {
		var m contract.ArtifactManifest
		if json.Unmarshal([]byte(raw), &m) != nil || !c.acceptsArtifact(m, r.Commit) {
			return contract.Failure(contract.InternalError, "artifact unavailable"), true
		}
		ok, err := c.builder.Available(ctx, contract.Artifact{Manifest: m, Location: location})
		if err != nil || !ok {
			return contract.Failure(contract.Unavailable, "artifact unavailable"), true
		}
		return contract.Reply{Version: 1, OK: true, Artifact: &m}, true
	}
	if r.Verb == contract.WaitReady {
		matches, desiredErr := c.desired(ctx, r.Commit)
		if desiredErr != nil {
			return contract.Failure(contract.InternalError, "state unavailable"), true
		}
		if !matches {
			if state == "pending" || state == "running" || state == "retry_wait" {
				return contract.Reply{}, false
			}
			var desired string
			if err := c.db.QueryRowContext(ctx, `SELECT desired FROM apps WHERE slug=?`, c.app.Slug).Scan(&desired); err != nil {
				return contract.Failure(contract.InternalError, "state unavailable"), true
			}
			if desired != "" {
				return contract.Failure(contract.Superseded, "target superseded"), true
			}
			goto terminal
		}
		rec, e := c.host.Current(ctx, c.app, r.Env)
		if e == nil && rec.Phase == contract.Active && rec.App == c.app.Slug && rec.Env == r.Env && rec.Commit == r.Commit {
			started := time.Now()
			o, e := c.host.Probe(ctx, rec)
			if e == nil && o.Receipt == rec && o.Ready && !o.CheckedAt.Before(started) {
				// The worker can advance desired while this private HTTP probe is in flight.
				stillDesired, err := c.desired(ctx, r.Commit)
				if err != nil {
					return contract.Failure(contract.InternalError, "state unavailable"), true
				}
				if !stillDesired {
					return contract.Reply{}, false
				}
				return contract.Reply{Version: 1, OK: true, Ready: &o}, true
			}
		}
	}
terminal:
	if state == "failed" && (r.Verb == contract.WaitReady || raw == "") {
		reason := contract.BuildFailed
		if raw != "" {
			reason = contract.DeployFailed
		}
		return contract.Failure(reason, failure), true
	}
	if state == "blocked" && (r.Verb == contract.WaitReady || raw == "") {
		return contract.Failure(contract.Blocked, failure), true
	}
	if state == "superseded" && r.Verb == contract.WaitReady {
		return contract.Failure(contract.Superseded, "target superseded"), true
	}
	return contract.Reply{}, false
}
