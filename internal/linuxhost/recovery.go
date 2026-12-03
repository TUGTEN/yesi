package linuxhost

import (
	"context"
	"time"

	"github.com/yesi-dev/yesi/internal/build"
	"github.com/yesi-dev/yesi/internal/contract"
)

// ReattachDriver supports deliberate VM replacement. Stop must stop
// the writer, detach the volume, and reap the VM before reporting success.
// Resume must independently compare the retained receipt and verify the exact
// export before starting the writer, without writing a new receipt.
type ReattachDriver interface {
	GuestDriver
	Stop(context.Context) error
	Resume(context.Context, contract.Receipt, contract.Artifact, string) error
}

// StoppedReceipt reports the confirmed receipt recorded by a completed planned
// stop. It is read-only: it never resolves an intent or boots a guest, so an
// operator action can resolve the exact generation without naming it.
func (h *Host) StoppedReceipt(ctx context.Context) (contract.Receipt, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.cfg.Driver.(ReattachDriver)
	if h.closed || !ok || ctx.Err() != nil {
		return contract.Receipt{}, blocked()
	}
	s, err := (intentStore{h.cfg.Root}).load()
	if err != nil || !s.Stopped || s.Intent != nil || s.Identity.App != h.cfg.App || s.Identity.VolumeID != h.cfg.VolumeID {
		return contract.Receipt{}, recoveryBlocked("reattach requires a completed planned stop and no unfinished operation")
	}
	return s.Receipt, nil
}

// StopForReattach deliberately takes the confirmed guest offline. An unknown
// stop outcome is not permission to boot another guest with the same volume.
func (h *Host) StopForReattach(ctx context.Context, expected contract.Receipt) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	d, ok := h.cfg.Driver.(ReattachDriver)
	if h.closed || !ok || ctx.Err() != nil {
		return blocked()
	}
	s, live, err := h.observed(ctx)
	if err != nil || !live || s.Receipt != expected || expected.Phase != contract.Active {
		return recoveryBlocked("planned stop requires the exact active guest")
	}
	h.switching.Store(true)
	defer h.switching.Store(false)
	store := intentStore{h.cfg.Root}
	s.Intent = &guestIntent{Action: "stop", Receipt: s.Receipt}
	if err := store.save(s); err != nil {
		return recoveryBlocked("could not persist planned stop")
	}
	if err := d.Stop(ctx); err != nil {
		return recoveryBlocked("guest stop could not be confirmed")
	}
	s.Stopped, s.Intent = true, nil
	if err := store.save(s); err != nil {
		return recoveryBlocked("could not record that the guest stopped")
	}
	return nil
}

// Reattach authorizes a new boot only after a known planned stop. It never
// resolves a pending intent, restores data, or changes the active generation.
func (h *Host) Reattach(ctx context.Context, a contract.Artifact) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	d, ok := h.cfg.Driver.(ReattachDriver)
	if h.closed || !ok || ctx.Err() != nil {
		return blocked()
	}
	store := intentStore{h.cfg.Root}
	s, err := store.load()
	if err != nil || s.Intent != nil || !s.Stopped || s.Identity.App != h.cfg.App || s.Identity.VolumeID != h.cfg.VolumeID {
		return recoveryBlocked("reattach requires a completed planned stop and no unfinished operation")
	}
	if s.Receipt.Commit != a.Manifest.Commit || s.Receipt.Digest != a.Manifest.Digest {
		return recoveryBlocked("reattach artifact conflicts with the stopped receipt")
	}
	root, ok := build.VerifyLinuxArtifact(h.cfg.ArtifactDir, h.cfg.App, a)
	if !ok {
		return recoveryBlocked("reattach export could not be verified")
	}
	h.switching.Store(true)
	defer h.switching.Store(false)
	s.Intent = &guestIntent{Action: "reattach", Receipt: s.Receipt}
	if err := store.save(s); err != nil {
		return recoveryBlocked("could not persist reattach intent")
	}
	if err := d.Boot(ctx); err != nil {
		return recoveryBlocked("authorized volume or replacement guest unavailable")
	}
	o, ready, err := h.inspect(ctx)
	if err != nil || ready || o.Identity.BootID == s.Identity.BootID || o.Receipt != s.Receipt {
		return recoveryBlocked("replacement guest receipt or volume conflicts with the planned reattach")
	}
	if err := d.Resume(ctx, s.Receipt, a, root); err != nil {
		return recoveryBlocked("replacement guest could not resume the exact export")
	}
	probe, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for {
		live, ready, err := h.inspect(probe)
		if err != nil || live != o {
			return recoveryBlocked("replacement guest identity or receipt changed during reattach")
		}
		if ready {
			break
		}
		select {
		case <-probe.Done():
			return recoveryBlocked("replacement writer did not become ready")
		case <-time.After(100 * time.Millisecond):
		}
	}
	s.Identity, s.Stopped, s.Intent = o.Identity, false, nil
	if err := store.save(s); err != nil {
		return recoveryBlocked("could not record the replacement boot")
	}
	return nil
}

func recoveryBlocked(message string) error {
	return &contract.Problem{Reason: contract.Blocked, Message: message}
}
