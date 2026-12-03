package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/guestruntime"
)

// storeRoot is a store-shaped root for jobs that stop before the store import.
func storeRoot() string {
	return "/nix/store/" + strings.Repeat("0", 32) + "-notes"
}

func resumeJob(receipt contract.Receipt) guestruntime.Job {
	return guestruntime.Job{
		Version: guestruntime.ProtocolVersion, Op: "resume", VolumeID: testVolumeID,
		App: "notes", Env: contract.Staging, Root: storeRoot(), Entrypoint: "bin/notes",
		Digest: "sha256:" + strings.Repeat("b", 64), MaxExportBytes: 4096,
		Receipt: receipt,
	}
}

func writeRetainedDatabase(t *testing.T, volume string) {
	t.Helper()
	data := filepath.Join(volume, guestruntime.GuestDataDir)
	if err := os.Mkdir(data, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, retainedDBFile), []byte("sqlite"), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyRetainedDataRequiresRealDatabase(t *testing.T) {
	for _, tc := range []struct {
		name  string
		build func(t *testing.T, volume string)
		ok    bool
	}{
		{"missing-data-directory", func(*testing.T, string) {}, false},
		{"missing-database", func(t *testing.T, volume string) {
			if err := os.Mkdir(filepath.Join(volume, guestruntime.GuestDataDir), 0700); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"empty-database", func(t *testing.T, volume string) {
			data := filepath.Join(volume, guestruntime.GuestDataDir)
			if err := os.Mkdir(data, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(data, retainedDBFile), nil, 0600); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"database-directory", func(t *testing.T, volume string) {
			if err := os.MkdirAll(filepath.Join(volume, guestruntime.GuestDataDir, retainedDBFile), 0700); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"symlinked-data-directory", func(t *testing.T, volume string) {
			outside := t.TempDir()
			writeRetainedDatabase(t, outside)
			if err := os.Symlink(filepath.Join(outside, guestruntime.GuestDataDir), filepath.Join(volume, guestruntime.GuestDataDir)); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"symlinked-database", func(t *testing.T, volume string) {
			outside := t.TempDir()
			writeRetainedDatabase(t, outside)
			if err := os.Mkdir(filepath.Join(volume, guestruntime.GuestDataDir), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(outside, guestruntime.GuestDataDir, retainedDBFile),
				filepath.Join(volume, guestruntime.GuestDataDir, retainedDBFile)); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"retained-database", writeRetainedDatabase, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := testAgent(t)
			tc.build(t, a.VolumeMount)
			err := a.verifyRetainedData()
			if tc.ok && err != nil {
				t.Fatalf("rejected the retained database: %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("accepted a volume without the retained database")
			}
		})
	}
}

func TestResumeRefusesWithoutRetainedDatabase(t *testing.T) {
	for _, tc := range []struct {
		name    string
		build   func(t *testing.T, volume string)
		wantErr string
	}{
		{"missing-database", func(*testing.T, string) {}, "retained app database"},
		{"empty-database", func(t *testing.T, volume string) {
			data := filepath.Join(volume, guestruntime.GuestDataDir)
			if err := os.Mkdir(data, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(data, retainedDBFile), nil, 0600); err != nil {
				t.Fatal(err)
			}
		}, "retained app database"},
		{"retained-database", writeRetainedDatabase, "export"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := testAgent(t)
			receipt := testReceipt(contract.Active, 1)
			if err := writeReceipt(a.VolumeMount, guestruntime.GuestReceiptFile, receipt); err != nil {
				t.Fatal(err)
			}
			tc.build(t, a.VolumeMount)
			writeStagedJob(t, a, resumeJob(receipt))
			err := a.resume(context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("resume: %v", err)
			}
			if strings.Contains(strings.Join(a.run.(*fakeRunner).runs, "\n"), "systemctl start") {
				t.Fatal("a writer was started without the retained database")
			}
		})
	}
}

func TestPrepareUpgradeRefusesWithoutRetainedDatabase(t *testing.T) {
	a := testAgent(t)
	previous := testReceipt(contract.Active, 2)
	if err := writeReceipt(a.VolumeMount, guestruntime.GuestReceiptFile, previous); err != nil {
		t.Fatal(err)
	}
	next := testReceipt(contract.Candidate, 3)
	next.OperationID = "operation-0002"
	next.Commit = strings.Repeat("c", 40)
	job := guestruntime.Job{
		Version: guestruntime.ProtocolVersion, Op: "prepare", VolumeID: testVolumeID,
		App: "notes", Env: contract.Staging, Root: storeRoot(), Entrypoint: "bin/notes",
		Digest: next.Digest, MaxExportBytes: 4096, Receipt: next, Previous: &previous,
	}
	writeStagedJob(t, a, job)
	err := a.prepare(context.Background())
	if err == nil || !strings.Contains(err.Error(), "retained app database") {
		t.Fatalf("prepare: %v", err)
	}
	if strings.Contains(strings.Join(a.run.(*fakeRunner).runs, "\n"), "systemctl start") {
		t.Fatal("an upgrade writer was started without the retained database")
	}
}

func TestMainPIDLookupFailureIsNeverNoWriter(t *testing.T) {
	failure := errors.New("unit lookup failed")
	stopped := func(a *Agent) {
		a.run = &fakeRunner{errs: map[string]error{mainPIDKey(): failure}}
	}
	t.Run("inspect", func(t *testing.T) {
		a := testAgent(t)
		stopped(a)
		if _, err := a.inspect(context.Background()); err == nil {
			t.Fatal("inspect reported a stopped writer after a failed lookup")
		}
	})
	t.Run("resume", func(t *testing.T) {
		a := testAgent(t)
		receipt := testReceipt(contract.Active, 1)
		if err := writeReceipt(a.VolumeMount, guestruntime.GuestReceiptFile, receipt); err != nil {
			t.Fatal(err)
		}
		writeRetainedDatabase(t, a.VolumeMount)
		writeStagedJob(t, a, resumeJob(receipt))
		stopped(a)
		if err := a.resume(context.Background()); err == nil {
			t.Fatal("resume treated a failed lookup as a stopped writer")
		}
		if strings.Contains(strings.Join(a.run.(*fakeRunner).runs, "\n"), "systemctl start") {
			t.Fatal("a second writer was started after a failed lookup")
		}
	})
	t.Run("stop", func(t *testing.T) {
		a := testAgent(t)
		stopped(a)
		if err := a.stopApp(context.Background()); err == nil {
			t.Fatal("stop treated a failed lookup as a stopped writer")
		}
	})
}
