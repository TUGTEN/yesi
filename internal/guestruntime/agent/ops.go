package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/guestruntime"
)

func (a *Agent) handoffPath(ctx context.Context) (string, error) {
	return a.mountPoints(ctx)
}

func (a *Agent) readJob(ctx context.Context, op string) (guestruntime.Job, error) {
	if _, err := a.handoffPath(ctx); err != nil {
		return guestruntime.Job{}, err
	}
	b, err := os.ReadFile(filepath.Join(a.HandoffMount, guestruntime.GuestJobFile))
	if err != nil || len(b) == 0 || len(b) > 32<<10 {
		return guestruntime.Job{}, fmt.Errorf("activation job is unavailable")
	}
	var job guestruntime.Job
	decoder := json.NewDecoder(bytes.NewReader(b))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&job); err != nil {
		return guestruntime.Job{}, fmt.Errorf("activation job is invalid")
	}
	if job.Op != op {
		return guestruntime.Job{}, fmt.Errorf("activation job does not match the requested operation")
	}
	if err := guestruntime.ValidateJob(job, a.VolumeID); err != nil {
		return guestruntime.Job{}, err
	}
	return job, nil
}

func (a *Agent) prepare(ctx context.Context) (err error) {
	timing := newRunTiming()
	defer func() { timing.emit(err) }()
	if _, err := a.ensure(ctx); err != nil {
		return err
	}
	if _, err := a.handoffPath(ctx); err != nil {
		return err
	}
	job, err := a.readJob(ctx, "prepare")
	if err != nil {
		return err
	}
	receiptPath, candidatePath := a.statePaths()
	receipt, receiptExists, err := readReceipt(receiptPath)
	if err != nil {
		return err
	}
	if _, candidateExists, err := readReceipt(candidatePath); err != nil || candidateExists {
		return fmt.Errorf("an activation candidate is already recorded")
	}
	pid, err := a.mainPID(ctx)
	if err != nil {
		return err
	}
	if job.Previous == nil {
		if receiptExists || pid != 0 {
			return fmt.Errorf("first activation requires an empty, stopped volume")
		}
		if _, err := os.Lstat(filepath.Join(a.VolumeMount, guestruntime.GuestDataDir)); err == nil {
			return fmt.Errorf("first activation refuses existing app data")
		}
	} else {
		if !receiptExists || receipt.Phase != contract.Active || receipt != *job.Previous {
			return fmt.Errorf("previous active receipt does not match the volume")
		}
		if ready, _ := a.ready(ctx, receipt); !ready {
			return fmt.Errorf("previous writer is not ready")
		}
		if err := a.verifyRetainedData(); err != nil {
			return err
		}
	}
	if err := timing.phase(guestruntime.TimingPhaseImport, func() error {
		return a.verifyExport(ctx, filepath.Join(a.HandoffMount, "export"), job)
	}); err != nil {
		return err
	}
	if job.Previous == nil {
		if err := a.prepareDataDir(); err != nil {
			return err
		}
	} else if err := a.stopApp(ctx); err != nil {
		return err
	}
	if err := writeReceipt(a.VolumeMount, guestruntime.GuestCandidateFile, job.Receipt); err != nil {
		return err
	}
	return timing.phase(guestruntime.TimingPhaseReady, func() error {
		return a.startApp(ctx, job, job.Receipt)
	})
}

func (a *Agent) confirm(ctx context.Context) error {
	if _, err := a.ensure(ctx); err != nil {
		return err
	}
	_, candidatePath := a.statePaths()
	candidate, exists, err := readReceipt(candidatePath)
	if err != nil || !exists || candidate.Phase != contract.Candidate {
		return fmt.Errorf("confirm requires the recorded candidate")
	}
	if ready, _ := a.ready(ctx, candidate); !ready {
		return fmt.Errorf("confirm requires a ready candidate")
	}
	active := candidate
	active.Phase = contract.Active
	if err := writeReceipt(a.VolumeMount, guestruntime.GuestReceiptFile, active); err != nil {
		return err
	}
	if err := os.Remove(candidatePath); err != nil {
		return err
	}
	if err := syncDir(a.VolumeMount); err != nil {
		return err
	}
	a.sync()
	return nil
}

func (a *Agent) abort(ctx context.Context) error {
	if _, err := a.ensure(ctx); err != nil {
		return err
	}
	_, candidatePath := a.statePaths()
	candidate, exists, err := readReceipt(candidatePath)
	if err != nil || !exists || candidate.Phase != contract.Candidate {
		return fmt.Errorf("abort requires the recorded candidate")
	}
	if err := a.stopApp(ctx); err != nil {
		return err
	}
	aborted := candidate
	aborted.Phase = contract.Aborted
	if err := writeReceipt(a.VolumeMount, guestruntime.GuestCandidateFile, aborted); err != nil {
		return err
	}
	a.sync()
	return nil
}

func (a *Agent) stop(ctx context.Context) error {
	if _, err := a.ensure(ctx); err != nil {
		return err
	}
	receiptPath, candidatePath := a.statePaths()
	receipt, exists, err := readReceipt(receiptPath)
	if err != nil {
		return err
	}
	if !exists || receipt.Phase != contract.Active {
		return fmt.Errorf("stop requires the exact active receipt")
	}
	if _, candidateExists, err := readReceipt(candidatePath); err != nil || candidateExists {
		return fmt.Errorf("stop refuses an unfinished activation")
	}
	if err := a.stopApp(ctx); err != nil {
		return err
	}
	a.sync()
	return a.unmountVolume(ctx)
}

func (a *Agent) resume(ctx context.Context) (err error) {
	timing := newRunTiming()
	defer func() { timing.emit(err) }()
	if _, err := a.ensure(ctx); err != nil {
		return err
	}
	if _, err := a.handoffPath(ctx); err != nil {
		return err
	}
	job, err := a.readJob(ctx, "resume")
	if err != nil {
		return err
	}
	receiptPath, candidatePath := a.statePaths()
	receipt, exists, err := readReceipt(receiptPath)
	if err != nil {
		return err
	}
	if !exists || receipt.Phase != contract.Active || receipt != job.Receipt {
		return fmt.Errorf("resume requires the exact active receipt")
	}
	if _, candidateExists, err := readReceipt(candidatePath); err != nil || candidateExists {
		return fmt.Errorf("resume refuses an unfinished activation")
	}
	pid, err := a.mainPID(ctx)
	if err != nil {
		return err
	}
	if pid != 0 {
		return fmt.Errorf("resume requires a stopped writer")
	}
	if err := a.verifyRetainedData(); err != nil {
		return err
	}
	if err := timing.phase(guestruntime.TimingPhaseImport, func() error {
		return a.verifyExport(ctx, filepath.Join(a.HandoffMount, "export"), job)
	}); err != nil {
		return err
	}
	return timing.phase(guestruntime.TimingPhaseReady, func() error {
		return a.startApp(ctx, job, job.Receipt)
	})
}
