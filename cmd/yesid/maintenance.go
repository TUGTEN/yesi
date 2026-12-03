package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"time"

	"github.com/yesi-dev/yesi/internal/control"
	"github.com/yesi-dev/yesi/internal/linuxhost"
	"github.com/yesi-dev/yesi/internal/maintenance"
)

// The installed Linux composition must keep satisfying the local operator seam;
// the socket is wired by type assertion so the SSH bridges never see it.
var (
	_ maintenance.Runtime        = (*control.Controller)(nil)
	_ control.RuntimeMaintenance = (*linuxhost.Host)(nil)
)

// runMaintenanceAction performs one local operator runtime action against the
// daemon's private socket. The operator supplies only the state directory: the
// daemon resolves the confirmed receipt, artifact and operation from its own
// durable state.
func runMaintenanceAction(ctx context.Context, stateDir string, action maintenance.Action, out io.Writer) error {
	if !filepath.IsAbs(stateDir) || filepath.Clean(stateDir) != stateDir {
		return fmt.Errorf("state directory must be a clean absolute path")
	}
	ctx, cancel := context.WithTimeout(ctx, maintenance.ActionTimeout+time.Minute)
	defer cancel()
	reply, err := maintenance.Send(ctx, filepath.Join(stateDir, maintenance.SocketName), action)
	if err != nil {
		return fmt.Errorf("cannot reach the private maintenance socket: %w", err)
	}
	if !reply.OK || reply.Problem != nil || reply.Receipt == nil {
		if reply.Problem != nil {
			return fmt.Errorf("%s refused (%s): %s", action, reply.Problem.Reason, reply.Problem.Message)
		}
		return fmt.Errorf("%s refused: invalid local maintenance reply", action)
	}
	r := reply.Receipt
	_, err = fmt.Fprintf(out, "%s %s/%s commit=%s digest=%s generation=%d operation=%s\n",
		action, r.App, r.Env, r.Commit, r.Digest, r.Generation, r.OperationID)
	return err
}

// openMaintenanceListener enables the private local operator socket only for an
// installation whose host policy authorizes a guest volume. A composition
// without the guest policy or without the runtime seam keeps it disabled.
func openMaintenanceListener(cfg linuxConfig, controller devController) (*net.UnixListener, maintenance.Runtime, error) {
	if cfg.GuestVolumeID == "" {
		return nil, nil, nil
	}
	runtime, ok := controller.(maintenance.Runtime)
	if !ok {
		return nil, nil, fmt.Errorf("Linux guest maintenance requires the local runtime seam")
	}
	listener, err := maintenance.Listen(cfg.StateDir)
	if err != nil {
		return nil, nil, err
	}
	return listener, runtime, nil
}
