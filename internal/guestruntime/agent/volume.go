package agent

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/yesi-dev/yesi/internal/guestruntime"
)

// mountVolume mounts the operator-provisioned filesystem by UUID and verifies
// the identity. It never creates or formats a filesystem.
func (a *Agent) mountVolume(ctx context.Context) (string, error) {
	if err := os.MkdirAll(a.VolumeMount, 0755); err != nil {
		return "", fmt.Errorf("cannot prepare the volume mount point")
	}
	if err := a.verifyVolumeRoot(); err != nil {
		return "", err
	}
	mounted, uuid, err := a.mountpoint(ctx, a.VolumeMount)
	if err != nil {
		return "", err
	}
	if mounted {
		if uuid != a.VolumeID {
			return "", fmt.Errorf("mounted volume identity does not match the authorized UUID")
		}
		return a.VolumeMount, nil
	}
	if err := a.run.Run(ctx, tool("mount"), []string{"-o", "nodev,nosuid", "-U", a.VolumeID, a.VolumeMount}, nil, nil); err != nil {
		return "", fmt.Errorf("authorized app volume could not be mounted")
	}
	mounted, uuid, err = a.mountpoint(ctx, a.VolumeMount)
	if err != nil || !mounted || uuid != a.VolumeID {
		return "", fmt.Errorf("mounted volume identity does not match the authorized UUID")
	}
	return a.VolumeMount, nil
}

func (a *Agent) unmountVolume(ctx context.Context) error {
	if err := a.run.Run(ctx, tool("umount"), []string{a.VolumeMount}, nil, nil); err != nil {
		return fmt.Errorf("authorized app volume could not be unmounted")
	}
	if mounted, _, err := a.mountpoint(ctx, a.VolumeMount); err != nil || mounted {
		return fmt.Errorf("authorized app volume is still mounted")
	}
	return nil
}

func (a *Agent) mountpoint(ctx context.Context, path string) (bool, string, error) {
	out, err := a.run.Output(ctx, tool("findmnt"), "-n", "--mountpoint", path, "-o", "UUID")
	if err != nil {
		return false, "", nil
	}
	return true, strings.TrimSpace(string(out)), nil
}

// mountHandoff mounts the supervisor's read-only 9p job directory. It carries
// only the verified export and the typed job file.
func (a *Agent) mountHandoff(ctx context.Context) (string, error) {
	if err := os.MkdirAll(a.HandoffMount, 0700); err != nil {
		return "", fmt.Errorf("cannot prepare the handoff mount point")
	}
	if info, err := os.Lstat(a.HandoffMount); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", fmt.Errorf("handoff mount point is not a real directory")
	}
	mounted, _, err := a.mountpoint(ctx, a.HandoffMount)
	if err != nil {
		return "", err
	}
	if mounted {
		return a.HandoffMount, nil
	}
	if err := a.run.Run(ctx, tool("mount"), []string{
		"-t", "9p", "-o", "trans=virtio,ro,nodev,nosuid", guestruntime.GuestHandoffTag, a.HandoffMount,
	}, nil, nil); err != nil {
		return "", fmt.Errorf("supervisor handoff could not be mounted")
	}
	mounted, _, err = a.mountpoint(ctx, a.HandoffMount)
	if err != nil || !mounted {
		return "", fmt.Errorf("supervisor handoff is not mounted")
	}
	return a.HandoffMount, nil
}
