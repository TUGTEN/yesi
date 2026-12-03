package control

import (
	"context"
	"encoding/json"

	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/maintenance"
)

// RuntimeMaintenance is implemented only by the installed Linux guest host. It
// is deliberately absent from contract.Host, so the SSH control bridge, the
// dashboard and the development fixture cannot reach a planned stop.
type RuntimeMaintenance interface {
	// StoppedReceipt reports the confirmed receipt of a completed planned stop.
	StoppedReceipt(context.Context) (contract.Receipt, error)
	StopForReattach(context.Context, contract.Receipt) error
	Reattach(context.Context, contract.Artifact) error
}

var _ maintenance.Runtime = (*Controller)(nil)

// PlannedStop takes the confirmed staging guest offline for a deliberate
// operator replacement. The receipt comes from the host's durable state, the
// queue must be idle and the worker must not be running a job; nothing is
// replayed or repaired.
func (c *Controller) PlannedStop(ctx context.Context) (contract.Receipt, error) {
	var confirmed contract.Receipt
	err := c.maintenanceAction(ctx, func(ctx context.Context) error {
		runtime, err := c.runtimeMaintenance()
		if err != nil {
			return err
		}
		current, err := c.host.Current(ctx, c.app, contract.Staging)
		if err != nil || current.Phase != contract.Active || current.App != c.app.Slug ||
			current.Env != contract.Staging || current.Generation == 0 {
			return maintenanceBlocked("no confirmed active staging receipt")
		}
		if err := runtime.StopForReattach(ctx, current); err != nil {
			return err
		}
		stopped, err := runtime.StoppedReceipt(ctx)
		if err != nil || stopped != current {
			return maintenanceBlocked("planned stop could not be confirmed")
		}
		confirmed = stopped
		return nil
	})
	if err != nil {
		return contract.Receipt{}, err
	}
	return confirmed, nil
}

// PlannedReattach boots the replacement guest for a completed planned stop and
// requires the same confirmed generation to serve again. The artifact is
// resolved from durable controller state; a caller cannot supply one.
func (c *Controller) PlannedReattach(ctx context.Context) (contract.Receipt, error) {
	var confirmed contract.Receipt
	err := c.maintenanceAction(ctx, func(ctx context.Context) error {
		runtime, err := c.runtimeMaintenance()
		if err != nil {
			return err
		}
		stopped, err := runtime.StoppedReceipt(ctx)
		if err != nil {
			return err
		}
		artifact, err := c.publishedArtifact(ctx, stopped)
		if err != nil {
			return err
		}
		if err := runtime.Reattach(ctx, artifact); err != nil {
			return err
		}
		active, err := c.host.Current(ctx, c.app, contract.Staging)
		if err != nil || active != stopped || active.Phase != contract.Active {
			return maintenanceBlocked("reattach outcome requires inspection")
		}
		confirmed = active
		return nil
	})
	if err != nil {
		return contract.Receipt{}, err
	}
	return confirmed, nil
}

// maintenanceAction serializes one operator action with the single deployment
// worker and requires an idle queue. A busy worker, a queued or retrying job,
// or an unreadable queue is refused instead of waited on.
func (c *Controller) maintenanceAction(ctx context.Context, action func(context.Context) error) error {
	if !c.maint.TryLock() {
		return maintenanceBlocked("the deployment worker is busy")
	}
	defer c.maint.Unlock()
	var busy int
	if err := c.db.QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE state IN ('pending','running','retry_wait','blocked')`).Scan(&busy); err != nil {
		return maintenanceBlocked("the deployment queue is unavailable")
	}
	if busy != 0 {
		return maintenanceBlocked("the deployment queue is not idle")
	}
	return action(ctx)
}

func (c *Controller) runtimeMaintenance() (RuntimeMaintenance, error) {
	runtime, ok := c.host.(RuntimeMaintenance)
	if !ok {
		return nil, maintenanceBlocked("the runtime host does not support a planned stop")
	}
	return runtime, nil
}

// publishedArtifact resolves the immutable export that produced a confirmed
// receipt from durable controller state. An absent or conflicting artifact
// fails closed rather than falling back to another build of the commit.
func (c *Controller) publishedArtifact(ctx context.Context, r contract.Receipt) (contract.Artifact, error) {
	var raw, location string
	var m contract.ArtifactManifest
	err := c.db.QueryRowContext(ctx, `SELECT artifact,location FROM jobs
		WHERE repo_id=? AND kind='push' AND verified=1 AND state='done' AND operation=? AND commit_sha=?`,
		c.app.Repository.ID, r.OperationID, r.Commit).Scan(&raw, &location)
	if err != nil || json.Unmarshal([]byte(raw), &m) != nil || !c.acceptsArtifact(m, r.Commit) || m.Digest != r.Digest {
		return contract.Artifact{}, maintenanceBlocked("no published artifact matches the confirmed receipt")
	}
	return contract.Artifact{Manifest: m, Location: location}, nil
}

func maintenanceBlocked(message string) error {
	return &contract.Problem{Reason: contract.Blocked, Message: message}
}
