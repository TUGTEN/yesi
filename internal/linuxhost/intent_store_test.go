package linuxhost

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yesi-dev/yesi/internal/contract"
)

func TestIntentStoreRestartAndInspection(t *testing.T) {
	cfg, a := fixture(t)
	state := intentState{Version: 1, Identity: guestIdentity{App: cfg.App, Env: contract.Staging, VolumeID: "volume-1", BootID: "boot-1"}, Receipt: contract.Receipt{OperationID: a.ID, App: cfg.App.Slug, Env: a.Env, Commit: a.Artifact.Manifest.Commit, Digest: a.Artifact.Manifest.Digest, Generation: 1, Phase: contract.Active}}
	store := intentStore{root: cfg.Root}
	if err := store.save(state); err != nil {
		t.Fatal(err)
	}
	got, err := (intentStore{root: cfg.Root}).load()
	if err != nil {
		t.Fatal(err)
	}
	obs := guestInspection{Identity: state.Identity, Receipt: state.Receipt}
	if err := got.reconcile(obs); err != nil {
		t.Fatal(err)
	}
	tests := map[string]func(*guestInspection){
		"volume":         func(o *guestInspection) { o.Identity.VolumeID = "other" },
		"missing volume": func(o *guestInspection) { o.Identity.VolumeID = "" },
		"new boot":       func(o *guestInspection) { o.Identity.BootID = "boot-2" },
		"app":            func(o *guestInspection) { o.Identity.App.Repository.ID++ },
		"stage":          func(o *guestInspection) { o.Identity.Env = contract.Production },
		"generation":     func(o *guestInspection) { o.Receipt.Generation++ },
		"receipt":        func(o *guestInspection) { o.Receipt.BackupID = "different" },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			bad := obs
			mutate(&bad)
			if got.reconcile(bad) == nil {
				t.Fatal("accepted conflicting observation")
			}
		})
	}
	for _, action := range []string{"prepare", "confirm", "abort", "stop"} {
		t.Run(action, func(t *testing.T) {
			pending := state
			pending.Intent = &guestIntent{Action: action, Receipt: state.Receipt}
			if err := store.save(pending); err != nil {
				t.Fatal(err)
			}
			restarted, err := store.load()
			if err != nil {
				t.Fatal(err)
			}
			if restarted.reconcile(obs) == nil {
				t.Fatal("accepted ambiguous action")
			}
		})
	}
}

func TestIntentStoreRejectsUnsafeState(t *testing.T) {
	cfg, _ := fixture(t)
	store := intentStore{root: cfg.Root}
	path := filepath.Join(cfg.Root, "guest-state.json")
	for _, tc := range []struct {
		name, data string
		mode       os.FileMode
	}{
		{"unknown fields", `{"version":1,"extra":true}`, 0600},
		{"trailing", `{} {}`, 0600},
		{"oversized", strings.Repeat(" ", (64<<10)+1), 0600},
		{"permissions", `{}`, 0644},
	} {
		t.Run(tc.name, func(t *testing.T) {
			os.Remove(path)
			if err := os.WriteFile(path, []byte(tc.data), tc.mode); err != nil {
				t.Fatal(err)
			}
			if _, err := store.load(); err == nil {
				t.Fatal("accepted unsafe state")
			}
		})
	}
	os.Remove(path)
	target := filepath.Join(cfg.Root, "target")
	if err := os.WriteFile(target, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if _, err := store.load(); err == nil {
		t.Fatal("accepted symlink")
	}
}
