package linuxhost

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/yesi-dev/yesi/internal/contract"
)

// guestIdentity is supplied by an independent inspection, not inferred from an
// action's response. A boot ID identifies one guest incarnation only.
type guestIdentity struct {
	App      contract.App         `json:"app"`
	Env      contract.Environment `json:"env"`
	VolumeID string               `json:"volume_id"`
	BootID   string               `json:"boot_id"`
}

type guestInspection struct {
	Identity guestIdentity    `json:"identity"`
	Receipt  contract.Receipt `json:"receipt"`
}

type guestIntent struct {
	Action  string           `json:"action"`
	Receipt contract.Receipt `json:"receipt"`
}

type intentState struct {
	Version  int              `json:"version"`
	Identity guestIdentity    `json:"identity"`
	Receipt  contract.Receipt `json:"receipt"`
	Intent   *guestIntent     `json:"intent,omitempty"`
}

// intentStore must only be used while holding the host writer lease and mutex.
type intentStore struct{ root string }

func validIdentity(id guestIdentity) bool {
	return contract.ValidSlug(id.App.Slug) && id.App.Repository.ID > 0 &&
		(id.App.TargetSystem == "x86_64-linux" || id.App.TargetSystem == "aarch64-linux") &&
		id.Env == contract.Staging && id.VolumeID != "" && id.BootID != ""
}

func validReceipt(r contract.Receipt, id guestIdentity) bool {
	return r.OperationID != "" && r.App == id.App.Slug && r.Env == id.Env &&
		contract.ValidCommit(r.Commit) && contract.ValidDigest(r.Digest) && r.Generation > 0 &&
		(r.Phase == contract.Candidate || r.Phase == contract.Active || r.Phase == contract.Aborted)
}

func validateIntentState(s intentState) error {
	if s.Version != 1 || !validIdentity(s.Identity) || !validReceipt(s.Receipt, s.Identity) {
		return fmt.Errorf("invalid runtime state")
	}
	if s.Intent != nil {
		switch s.Intent.Action {
		case "prepare", "confirm", "abort", "stop":
		default:
			return fmt.Errorf("invalid runtime intent")
		}
		if !validReceipt(s.Intent.Receipt, s.Identity) {
			return fmt.Errorf("invalid runtime intent receipt")
		}
	}
	return nil
}

func (s intentStore) load() (intentState, error) {
	var state intentState
	path := filepath.Join(s.root, "guest-state.json")
	info, err := os.Lstat(path)
	if err != nil {
		return state, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 64<<10 {
		return state, fmt.Errorf("unsafe runtime state file")
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return state, err
	}
	defer f.Close()
	dec := json.NewDecoder(io.LimitReader(f, 64<<10+1))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&state); err != nil {
		return state, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return state, fmt.Errorf("invalid runtime state trailing data")
	}
	if err := validateIntentState(state); err != nil {
		return state, err
	}
	return state, nil
}

// save atomically replaces the state and syncs both contents and directory.
// An error after rename remains ambiguous and callers must fail closed.
func (s intentStore) save(state intentState) error {
	if err := validateIntentState(state); err != nil {
		return err
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if len(data) > 64<<10 {
		return fmt.Errorf("runtime state too large")
	}
	f, err := os.CreateTemp(s.root, ".guest-state-*")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(name, filepath.Join(s.root, "guest-state.json")); err != nil {
		return err
	}
	dir, err := os.Open(s.root)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// reconcile never resolves an in-flight action by replaying it, nor accepts a
// receipt from another volume or boot. Callers must obtain inspection separately.
func (s intentState) reconcile(observed guestInspection) error {
	if err := validateIntentState(s); err != nil {
		return err
	}
	if s.Intent != nil {
		return fmt.Errorf("runtime action outcome is ambiguous")
	}
	if observed.Identity != s.Identity || observed.Receipt != s.Receipt {
		return fmt.Errorf("runtime observation conflicts with durable state")
	}
	return nil
}
