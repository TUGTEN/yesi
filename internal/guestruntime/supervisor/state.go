package supervisor

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/yesi-dev/yesi/internal/contract"
)

const (
	stateFile = "state.json"
	lockFile  = "supervisor.lock"
	handoff   = "handoff"
	tmpDir    = "tmp"
	agentSock = "agent.sock"
)

// state is the supervisor's durable record. It is written atomically before a
// lifecycle result is reported, so a supervisor restart never guesses whether
// a guest was running or which receipt the disk should carry.
type state struct {
	Version  int              `json:"version"`
	VM       string           `json:"vm"` // "running" or "stopped"
	BootID   string           `json:"boot_id"`
	VolumeID string           `json:"volume_id"`
	Receipt  contract.Receipt `json:"receipt"`
	Clean    bool             `json:"clean"`
	// Disk identity beyond the guest filesystem UUID: a replaced file (even
	// with a cloned UUID and receipt) or an unlinked active disk must block.
	DiskDevice uint64 `json:"disk_device"`
	DiskInode  uint64 `json:"disk_inode"`
	DiskSize   int64  `json:"disk_size"`
}

func loadState(dir string) (state, error) {
	st := state{Version: 1, VM: "stopped", Clean: true}
	b, err := os.ReadFile(filepath.Join(dir, stateFile))
	if err != nil {
		if os.IsNotExist(err) {
			return st, nil
		}
		return st, err
	}
	if len(b) > 32<<10 {
		return st, fmt.Errorf("runtime state is too large")
	}
	decoder := json.NewDecoder(bytes.NewReader(b))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&st); err != nil {
		return state{}, fmt.Errorf("runtime state is corrupt")
	}
	if st.Version != 1 || (st.VM != "running" && st.VM != "stopped") {
		return state{}, fmt.Errorf("runtime state is not compatible")
	}
	return st, nil
}

func saveState(dir string, st state) error {
	st.Version = 1
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".state-")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, filepath.Join(dir, stateFile)); err != nil {
		return err
	}
	dirFile, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer dirFile.Close()
	return dirFile.Sync()
}
