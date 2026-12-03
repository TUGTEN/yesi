package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/guestruntime"
)

// retainedDBFile is the notes fixture's retained database inside the app data
// directory. resume, and a generation after the first, run a writer only on
// that exact file so a missing or replaced data directory cannot silently
// initialize a new database.
const retainedDBFile = "notes.db"

// stopApp stops the single writer unit and waits until systemd reports no main
// process. It is idempotent for an already stopped unit. A failed process
// lookup is an error: it must never be read as "no writer".
func (a *Agent) stopApp(ctx context.Context) error {
	pid, err := a.mainPID(ctx)
	if err != nil {
		return err
	}
	if err := a.run.Run(ctx, tool("systemctl"), []string{"stop", guestruntime.GuestAppUnit}, nil, nil); err != nil {
		return fmt.Errorf("app unit could not be stopped")
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		current, err := a.mainPID(ctx)
		if err != nil {
			return err
		}
		if current == 0 && (pid == 0 || !processAlive(pid)) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("app writer did not stop")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// startApp writes the activation environment, binds it to the exact receipt and
// starts the writer, waiting for a ready probe that matches the commit.
func (a *Agent) startApp(ctx context.Context, job guestruntime.Job, receipt contract.Receipt) error {
	fixture, err := a.fixtureEnvironment(job)
	if err != nil {
		return err
	}
	entry := filepath.Join(job.Root, job.Entrypoint)
	environment := renderEnvironment(fixture, entry, receipt.Commit)
	if err := writeEnvironment(a.EnvironmentFile, environment); err != nil {
		return err
	}
	if err := writeBinding(a.BindingFile, receipt); err != nil {
		return err
	}
	if err := a.run.Run(ctx, tool("systemctl"), []string{"start", guestruntime.GuestAppUnit}, nil, nil); err != nil {
		return fmt.Errorf("app unit could not be started")
	}
	pid, err := a.mainPID(ctx)
	if err != nil {
		return err
	}
	if pid <= 0 {
		return fmt.Errorf("app unit has no main process")
	}
	deadline := time.Now().Add(readyTimeout)
	for {
		ready, err := a.ready(ctx, receipt)
		if err == nil && ready {
			a.sync()
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("app writer did not become ready")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	_, err := os.Stat(filepath.Join("/proc", strconv.Itoa(pid)))
	return err == nil
}

// verifyVolumeRoot requires the mounted volume root to be a real directory, so
// no later path check walks through a symlink at the mount point.
func (a *Agent) verifyVolumeRoot() error {
	info, err := os.Lstat(a.VolumeMount)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("app volume root is not a real directory")
	}
	return nil
}

// verifyRetainedData requires the retained database on the mounted volume: real
// directories from the volume root, and a non-empty regular notes.db with no
// symlink component on that path. A writer must not start when it is missing.
func (a *Agent) verifyRetainedData() error {
	if err := a.verifyVolumeRoot(); err != nil {
		return err
	}
	info, err := statWithinRoot(a.VolumeMount, filepath.Join(guestruntime.GuestDataDir, retainedDBFile))
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
		return fmt.Errorf("retained app database is unavailable")
	}
	return nil
}

func (a *Agent) prepareDataDir() error {
	if err := a.verifyVolumeRoot(); err != nil {
		return err
	}
	if err := os.Chmod(a.VolumeMount, 0755); err != nil {
		return fmt.Errorf("volume root permissions could not be set")
	}
	uid, gid, err := a.appIDs(a.appUser)
	if err != nil {
		return fmt.Errorf("app identity is unavailable")
	}
	data := filepath.Join(a.VolumeMount, guestruntime.GuestDataDir)
	if err := os.Mkdir(data, 0700); err != nil && !os.IsExist(err) {
		return fmt.Errorf("app data directory could not be created")
	}
	if err := os.Chown(data, uid, gid); err != nil {
		return fmt.Errorf("app data directory ownership could not be set")
	}
	return nil
}
