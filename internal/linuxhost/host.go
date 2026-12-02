// Package linuxhost is the fail-closed boundary for the Linux runtime guest.
// No guest launcher/controller is implemented yet; it must not be used to
// infer that a VM was started, stopped, or observed.
package linuxhost

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/yesi-dev/yesi/internal/contract"
)

type Config struct {
	Root        string
	ArtifactDir string
	App         contract.App
	// Launcher is an operator-pinned executable, not app-provided metadata.
	// It is not invoked until the trusted guest protocol is implemented.
	Launcher string
}

type Host struct {
	mu     sync.Mutex
	cfg    Config
	lease  *os.File
	closed bool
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
	if err := verifyArtifact(h.cfg, a.Artifact); err != nil {
		return contract.Receipt{}, err
	}
	return contract.Receipt{}, blocked()
}
func (h *Host) Probe(context.Context, contract.Receipt) (contract.Observation, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return contract.Observation{}, blocked()
}
func (h *Host) Confirm(context.Context, contract.Receipt) (contract.Receipt, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return contract.Receipt{}, blocked()
}
func (h *Host) Abort(context.Context, contract.Receipt) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return blocked()
}
func (h *Host) Status(context.Context, string) (contract.Receipt, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return contract.Receipt{}, blocked()
}
func (h *Host) Current(context.Context, contract.App, contract.Environment) (contract.Receipt, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return contract.Receipt{}, blocked()
}
func (h *Host) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, "runtime unavailable", http.StatusServiceUnavailable)
}
func (h *Host) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil
	}
	h.closed = true
	return h.lease.Close()
}
