// Package linuxhost is the fail-closed boundary for the Linux runtime guest.
// Lifecycle and routing stay disabled unless a trusted driver is injected.
package linuxhost

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/yesi-dev/yesi/internal/contract"
)

type Config struct {
	Root        string
	ArtifactDir string
	App         contract.App
	// Launcher is a legacy, disabled configuration. A path alone is never
	// authority to operate a guest; enabled installations supply a driver
	// connected to the operator's independent runtime supervisor instead.
	Launcher string
	Driver   GuestDriver
	VolumeID string
}

type Host struct {
	mu        sync.Mutex
	cfg       Config
	switching atomic.Bool
	lease     *os.File
	closed    bool
}

var _ contract.Host = (*Host)(nil)
var _ http.Handler = (*Host)(nil)

func Open(cfg Config) (*Host, error) {
	if !contract.ValidSlug(cfg.App.Slug) || cfg.App.Repository.ID <= 0 || (cfg.App.TargetSystem != "x86_64-linux" && cfg.App.TargetSystem != "aarch64-linux") {
		return nil, fmt.Errorf("invalid Linux staging app")
	}
	for _, p := range []string{cfg.Root, cfg.ArtifactDir} {
		if !filepath.IsAbs(p) {
			return nil, fmt.Errorf("runtime directories must be absolute")
		}
		info, err := os.Lstat(p)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
			return nil, fmt.Errorf("runtime directories must be private directories")
		}
		real, err := filepath.EvalSymlinks(p)
		if err != nil || real != filepath.Clean(p) {
			return nil, fmt.Errorf("runtime directories must not contain symlinks")
		}
	}
	if cfg.Launcher != "" && !filepath.IsAbs(cfg.Launcher) {
		return nil, fmt.Errorf("launcher must be an absolute pinned path")
	}
	if cfg.Driver != nil && (cfg.Launcher != "" || cfg.VolumeID == "") {
		return nil, fmt.Errorf("guest driver requires an explicit volume and no executable launcher")
	}
	lease, err := os.OpenFile(filepath.Join(cfg.Root, "writer.lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(lease.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lease.Close()
		return nil, fmt.Errorf("runtime writer already held: %w", err)
	}
	return &Host{cfg: cfg, lease: lease}, nil
}

func blocked() error {
	return &contract.Problem{Reason: contract.Blocked, Message: "Linux guest controller and launcher protocol are unavailable"}
}
func (h *Host) Prepare(ctx context.Context, a contract.Activation, _ contract.Log) (contract.Receipt, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return contract.Receipt{}, err
	}
	if h.closed {
		return contract.Receipt{}, blocked()
	}
	if a.App != h.cfg.App || a.Env != contract.Staging || a.ID == "" {
		return contract.Receipt{}, &contract.Problem{Reason: contract.Ineligible, Message: "unregistered staging activation"}
	}
	if h.cfg.Driver != nil {
		h.switching.Store(true)
		defer h.switching.Store(false)
		return h.prepareDriver(ctx, a)
	}
	if err := verifyArtifact(h.cfg, a.Artifact); err != nil {
		return contract.Receipt{}, err
	}
	return contract.Receipt{}, blocked()
}
func (h *Host) Probe(ctx context.Context, receipt contract.Receipt) (contract.Observation, error) {
	if h.switching.Load() {
		return contract.Observation{}, blocked()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.cfg.Driver == nil {
		return contract.Observation{}, blocked()
	}
	return h.probeDriver(ctx, receipt)
}
func (h *Host) Confirm(ctx context.Context, r contract.Receipt) (contract.Receipt, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.cfg.Driver == nil {
		return contract.Receipt{}, blocked()
	}
	return h.transition(ctx, r, contract.Active)
}
func (h *Host) Abort(ctx context.Context, r contract.Receipt) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.cfg.Driver == nil {
		return blocked()
	}
	_, err := h.transition(ctx, r, contract.Aborted)
	return err
}
func (h *Host) Status(ctx context.Context, id string) (contract.Receipt, error) {
	if h.switching.Load() {
		return contract.Receipt{}, blocked()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.cfg.Driver == nil {
		return contract.Receipt{}, blocked()
	}
	s, _, err := h.observed(ctx)
	if err != nil || s.Receipt.OperationID != id {
		return contract.Receipt{}, blocked()
	}
	return s.Receipt, nil
}
func (h *Host) Current(ctx context.Context, app contract.App, env contract.Environment) (contract.Receipt, error) {
	if h.switching.Load() {
		return contract.Receipt{}, blocked()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.cfg.Driver == nil || app != h.cfg.App || env != contract.Staging {
		return contract.Receipt{}, blocked()
	}
	s, _, err := h.observed(ctx)
	if errors.Is(err, os.ErrNotExist) {
		return contract.Receipt{Phase: contract.Unknown}, nil
	}
	if err != nil {
		return contract.Receipt{}, blocked()
	}
	return s.Receipt, nil
}
func (h *Host) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.switching.Load() {
		http.Error(w, "runtime unavailable", http.StatusServiceUnavailable)
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.closed && h.cfg.Driver != nil {
		s, ready, err := h.observed(r.Context())
		if err == nil && ready && s.Receipt.Phase == contract.Active {
			h.cfg.Driver.ServeHTTP(w, r)
			return
		}
	}
	http.Error(w, "runtime unavailable", http.StatusServiceUnavailable)
}
func (h *Host) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil
	}
	h.closed = true
	var err error
	if h.cfg.Driver != nil {
		err = h.cfg.Driver.Close()
	}
	return errors.Join(err, h.lease.Close())
}
