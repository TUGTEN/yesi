package linuxhost

import (
	"context"
	"errors"
	"net/http"
	"os"
	"time"

	"github.com/yesi-dev/yesi/internal/build"
	"github.com/yesi-dev/yesi/internal/contract"
)

// GuestDriver is an explicitly injected trusted adapter. The production
// executable launcher remains disabled; the local fixture uses this seam to
// exercise activation and upgrades against a real guest.
//
// Boot cannot create a missing app volume. Inspect independently observes the
// live boot, mounted volume, and exact receipt (zero before first activation).
// Prepare imports and verifies the closure entirely inside the guest.
type GuestDriver interface {
	Boot(context.Context) error
	Inspect(context.Context) (GuestReport, error)
	Prepare(context.Context, contract.Receipt, contract.Receipt, contract.Artifact, string) error
	Confirm(context.Context) error
	Abort(context.Context) error
	http.Handler
	Close() error
}

type GuestReport struct {
	BootID   string           `json:"boot_id"`
	VolumeID string           `json:"volume_id"`
	Receipt  contract.Receipt `json:"receipt"`
	Ready    bool             `json:"ready"`
	PID      int              `json:"pid"`
}

func (h *Host) inspect(ctx context.Context) (guestInspection, bool, error) {
	r, err := h.cfg.Driver.Inspect(ctx)
	if err != nil || r.BootID == "" || r.VolumeID != h.cfg.VolumeID {
		return guestInspection{}, false, blocked()
	}
	return guestInspection{
		Identity: guestIdentity{App: h.cfg.App, Env: contract.Staging, VolumeID: r.VolumeID, BootID: r.BootID},
		Receipt:  r.Receipt,
	}, r.Ready, nil
}

func (h *Host) observed(ctx context.Context) (intentState, bool, error) {
	s, err := (intentStore{h.cfg.Root}).load()
	if err != nil {
		return intentState{}, false, err
	}
	if s.Intent != nil || s.Stopped {
		return intentState{}, false, blocked()
	}
	o, ready, err := h.inspect(ctx)
	if err != nil || s.reconcile(o) != nil {
		return intentState{}, false, blocked()
	}
	return s, ready, nil
}

func (h *Host) prepareDriver(ctx context.Context, a contract.Activation) (contract.Receipt, error) {
	var zero contract.Receipt
	store := intentStore{h.cfg.Root}
	root, ok := build.VerifyLinuxArtifact(h.cfg.ArtifactDir, h.cfg.App, a.Artifact)
	if !ok {
		return zero, &contract.Problem{Reason: contract.Ineligible, Message: "invalid Linux guest artifact"}
	}
	s, err := store.load()
	var previous contract.Receipt
	switch {
	case errors.Is(err, os.ErrNotExist) && a.ExpectedGeneration == 0:
		if err := h.cfg.Driver.Boot(ctx); err != nil {
			return zero, err
		}
		o, ready, err := h.inspect(ctx)
		if err != nil || ready || o.Receipt != zero {
			return zero, blocked()
		}
		s = intentState{Version: 1, Identity: o.Identity}
	case err == nil:
		var ready bool
		s, ready, err = h.observed(ctx)
		if err != nil || !ready || s.Receipt.Phase != contract.Active || s.Receipt.Generation != a.ExpectedGeneration ||
			s.Receipt.Generation == ^uint64(0) || s.Receipt.OperationID == a.ID || s.Receipt.Commit == a.Artifact.Manifest.Commit {
			return zero, blocked()
		}
		previous = s.Receipt
	default:
		return zero, blocked()
	}
	r := contract.Receipt{OperationID: a.ID, App: a.App.Slug, Env: a.Env, Commit: a.Artifact.Manifest.Commit,
		Digest: a.Artifact.Manifest.Digest, Generation: a.ExpectedGeneration + 1, Phase: contract.Candidate}
	if previous == zero {
		s.Receipt = r
	} else {
		s.Previous = &previous
	}
	s.Intent = &guestIntent{Action: "prepare", Receipt: r}
	if err := store.save(s); err != nil {
		return zero, blocked()
	}
	if err := h.cfg.Driver.Prepare(ctx, previous, r, a.Artifact, root); err != nil {
		return zero, err
	}
	return h.finish(ctx, s)
}

func (h *Host) finish(ctx context.Context, s intentState) (contract.Receipt, error) {
	o, ready, err := h.inspect(ctx)
	s.Receipt, s.Intent = s.Intent.Receipt, nil
	if s.Receipt.Phase == contract.Active {
		s.Previous = nil
	}
	if err != nil || s.reconcile(o) != nil || (s.Receipt.Phase == contract.Active && !ready) ||
		(s.Receipt.Phase == contract.Aborted && ready) {
		return contract.Receipt{}, blocked()
	}
	if err := (intentStore{h.cfg.Root}).save(s); err != nil {
		return contract.Receipt{}, blocked()
	}
	return s.Receipt, nil
}

func (h *Host) transition(ctx context.Context, r contract.Receipt, phase contract.Phase) (contract.Receipt, error) {
	s, ready, err := h.observed(ctx)
	if h.closed || err != nil || r.Phase != contract.Candidate || r != s.Receipt || (phase == contract.Active && !ready) {
		return contract.Receipt{}, blocked()
	}
	action, apply := "confirm", h.cfg.Driver.Confirm
	if phase == contract.Aborted {
		action, apply = "abort", h.cfg.Driver.Abort
	}
	r.Phase = phase
	s.Intent = &guestIntent{Action: action, Receipt: r}
	if err := (intentStore{h.cfg.Root}).save(s); err != nil {
		return contract.Receipt{}, blocked()
	}
	if err := apply(ctx); err != nil {
		return contract.Receipt{}, err
	}
	return h.finish(ctx, s)
}

func (h *Host) probeDriver(ctx context.Context, r contract.Receipt) (contract.Observation, error) {
	s, ready, err := h.observed(ctx)
	if err != nil || r != s.Receipt {
		return contract.Observation{}, blocked()
	}
	return contract.Observation{Receipt: r, CheckedAt: time.Now(), Ready: ready}, nil
}
