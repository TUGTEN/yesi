// Package devhost runs exactly one operator-approved fixture locally. It is
// not a Linux VM adapter or a security boundary for untrusted code.
package devhost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/yesi-dev/yesi/internal/contract"
)

const maxArtifactSize = 128 << 20

type Config struct {
	Root        string // private, operator-owned absolute path
	ArtifactDir string // private, operator-owned absolute path
	Slug        string
	RepoID      int64
	Password    string
}

type Host struct {
	mu         sync.Mutex
	cfg        Config
	lease      *os.File
	generation uint64
	operations map[string]*process
	active     *process
	candidate  *process
	closed     bool
}

var _ contract.Host = (*Host)(nil)

func Open(cfg Config) (*Host, error) {
	if !contract.ValidSlug(cfg.Slug) || cfg.RepoID <= 0 || cfg.Password == "" {
		return nil, fmt.Errorf("dev host requires one fixture identity and a login password")
	}
	if err := privateDirectory(cfg.Root); err != nil {
		return nil, err
	}
	if err := privateDirectory(cfg.ArtifactDir); err != nil {
		return nil, err
	}
	if err := privateDirectory(filepath.Join(cfg.Root, "data")); err != nil {
		return nil, err
	}
	artifactDirectory, err := filepath.EvalSymlinks(cfg.ArtifactDir)
	if err != nil {
		return nil, err
	}
	cfg.ArtifactDir = artifactDirectory

	lease, err := os.OpenFile(filepath.Join(cfg.Root, "writer.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lease.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = lease.Close()
		return nil, fmt.Errorf("dev fixture writer may still be running: %w", err)
	}
	gen, err := readGeneration(cfg.Root)
	if err != nil {
		_ = lease.Close()
		return nil, err
	}
	return &Host{cfg: cfg, lease: lease, generation: gen, operations: make(map[string]*process)}, nil
}

func privateDirectory(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("dev host directory must be absolute")
	}
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("dev host directory must be private and must not be a symlink")
	}
	return nil
}

func readGeneration(root string) (uint64, error) {
	value, err := os.ReadFile(filepath.Join(root, "generation"))
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(string(value), 10, 64)
}

func (h *Host) reserveGeneration() error {
	if h.generation == ^uint64(0) {
		return fmt.Errorf("dev host generation exhausted")
	}
	f, err := os.CreateTemp(h.cfg.Root, ".generation-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := fmt.Fprint(f, h.generation+1)
	syncErr := f.Sync()
	closeErr := f.Close()
	for _, err := range []error{writeErr, syncErr, closeErr} {
		if err != nil {
			return err
		}
	}
	if err := os.Rename(f.Name(), filepath.Join(h.cfg.Root, "generation")); err != nil {
		return err
	}
	h.generation++
	dir, err := os.Open(h.cfg.Root)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func (h *Host) matches(app contract.App, env contract.Environment) bool {
	return env == contract.Staging && app.Slug == h.cfg.Slug && app.Repository.ID == h.cfg.RepoID
}

func problem(reason contract.Reason, message string) error {
	return &contract.Problem{Reason: reason, Message: message}
}

func targetSystem() string {
	arch := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[runtime.GOARCH]
	return arch + "-" + runtime.GOOS
}

func (h *Host) verifyArtifact(artifact contract.Artifact) (string, error) {
	manifest := artifact.Manifest
	bad := problem(contract.Ineligible, "artifact is not a verified dev fixture for this host")
	if manifest.Version != contract.ManifestVersion || manifest.Class != contract.DevFixture ||
		manifest.RepoID != h.cfg.RepoID || !manifest.TestsPassed || manifest.TargetSystem != targetSystem() ||
		!contract.ValidCommit(manifest.Commit) || !contract.ValidDigest(manifest.Digest) ||
		!filepath.IsAbs(artifact.Location) {
		return "", bad
	}
	resolved, err := filepath.EvalSymlinks(artifact.Location)
	if err != nil {
		return "", bad
	}
	relative, err := filepath.Rel(h.cfg.ArtifactDir, resolved)
	if err != nil || relative == "." || !filepath.IsLocal(relative) {
		return "", bad
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0100 == 0 ||
		info.Mode().Perm()&0222 != 0 || info.Size() < 1 || info.Size() > maxArtifactSize {
		return "", bad
	}
	f, err := os.Open(resolved)
	if err != nil {
		return "", bad
	}
	defer f.Close()
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(f, maxArtifactSize+1))
	if err != nil || n != info.Size() || "sha256:"+hex.EncodeToString(hash.Sum(nil)) != manifest.Digest {
		return "", bad
	}
	return resolved, nil
}

func (h *Host) Prepare(ctx context.Context, req contract.Activation, log contract.Log) (contract.Receipt, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || !h.matches(req.App, req.Env) {
		return contract.Receipt{}, problem(contract.Ineligible, "only the registered staging fixture may be activated")
	}
	if req.ID == "" || h.operations[req.ID] != nil || h.candidate != nil || req.ExpectedGeneration != h.generation {
		return contract.Receipt{}, problem(contract.Conflict, "dev fixture operation or generation conflicts")
	}
	if err := ctx.Err(); err != nil {
		return contract.Receipt{}, err
	}
	exe, err := h.verifyArtifact(req.Artifact)
	if err != nil {
		return contract.Receipt{}, err
	}
	if err := h.reserveGeneration(); err != nil {
		return contract.Receipt{}, problem(contract.Blocked, "unable to persist fixture generation")
	}
	receipt := contract.Receipt{
		OperationID: req.ID, App: req.App.Slug, Env: req.Env,
		Commit: req.Artifact.Manifest.Commit, Digest: req.Artifact.Manifest.Digest,
		Generation: h.generation, Phase: contract.Candidate,
	}
	if h.active != nil {
		if err := h.active.stop(); err != nil {
			// Keep the old process reference so no future writer can start
			// until it has definitely exited; its route is closed by stop.
			return contract.Receipt{}, err
		}
		h.active = nil
	}
	p, err := h.start(exe, receipt)
	if err != nil {
		receipt.Phase = contract.Aborted
		h.operations[req.ID] = &process{receipt: receipt}
		return receipt, err
	}
	h.candidate = p
	h.operations[req.ID] = p
	if log != nil {
		log("fixture candidate started privately")
	}
	return receipt, nil
}

func (h *Host) Probe(ctx context.Context, receipt contract.Receipt) (contract.Observation, error) {
	result := contract.Observation{Receipt: receipt, CheckedAt: time.Now().UTC()}
	h.mu.Lock()
	p := h.operations[receipt.OperationID]
	canProbe := !h.closed && p != nil && p.receipt == receipt && p.running() &&
		(p == h.active || p == h.candidate) && !p.stopping
	h.mu.Unlock()
	if !canProbe {
		return result, nil
	}
	healthy := p.ready(ctx, receipt.Commit)
	h.mu.Lock()
	defer h.mu.Unlock()
	result.CheckedAt = time.Now().UTC()
	result.Ready = healthy && !h.closed && p.receipt == receipt && p.running() && !p.stopping
	if result.Ready {
		p.lastProbe = result.CheckedAt
	} else {
		p.lastProbe = time.Time{}
	}
	return result, nil
}

func (h *Host) Confirm(_ context.Context, receipt contract.Receipt) (contract.Receipt, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	p := h.candidate
	if h.closed || p == nil || p.receipt != receipt || !p.running() || p.stopping ||
		p.lastProbe.IsZero() || time.Since(p.lastProbe) > 10*time.Second {
		return contract.Receipt{}, problem(contract.Conflict, "dev fixture lacks a fresh exact candidate probe")
	}
	p.receipt.Phase = contract.Active
	h.candidate = nil
	h.active = p
	return p.receipt, nil
}

func (h *Host) Abort(_ context.Context, receipt contract.Receipt) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if p := h.candidate; p != nil && p.receipt == receipt {
		if err := p.stop(); err != nil {
			return err
		}
		h.candidate = nil
	}
	return nil
}

func (h *Host) Status(_ context.Context, id string) (contract.Receipt, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if p := h.operations[id]; p != nil {
		receipt := p.receipt
		if (receipt.Phase == contract.Candidate || receipt.Phase == contract.Active) && !p.running() {
			receipt.Phase = contract.Aborted
		}
		return receipt, nil
	}
	return contract.Receipt{OperationID: id, Phase: contract.Unknown}, nil
}

func (h *Host) Current(_ context.Context, app contract.App, env contract.Environment) (contract.Receipt, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.matches(app, env) {
		return contract.Receipt{App: app.Slug, Env: env, Phase: contract.Unknown}, nil
	}
	if p := h.active; !h.closed && p != nil && p.running() && !p.stopping {
		return p.receipt, nil
	}
	return contract.Receipt{App: app.Slug, Env: env, Generation: h.generation, Phase: contract.Unknown}, nil
}

func (h *Host) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	var handler http.Handler
	if p := h.active; !h.closed && p != nil && p.running() && !p.stopping {
		handler = p.proxy
	}
	h.mu.Unlock()
	if handler == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	handler.ServeHTTP(w, r)
}

func (h *Host) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil
	}
	h.closed = true
	var stopErr error
	for _, p := range []*process{h.candidate, h.active} {
		if p != nil {
			if err := p.stop(); err != nil {
				stopErr = err
			}
		}
	}
	// Do not explicitly unlock. The child's inherited file descriptor
	// holds this same lock if an orphan is still alive.
	closeErr := h.lease.Close()
	if stopErr != nil {
		return stopErr
	}
	return closeErr
}
