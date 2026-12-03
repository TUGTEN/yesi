package agent

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/yesi-dev/yesi/internal/guestruntime"
)

// captureTiming redirects one operation's timing trailer into a buffer.
func captureTiming(t *testing.T) *bytes.Buffer {
	t.Helper()
	out := &bytes.Buffer{}
	previous := timingOut
	timingOut = out
	t.Cleanup(func() { timingOut = previous })
	return out
}

// parseTiming reads the trailer and fails if it is missing or mixed with
// operation output.
func parseTiming(t *testing.T, out *bytes.Buffer) guestruntime.Timing {
	t.Helper()
	output, timing := guestruntime.StripTimingTrailer(out.Bytes())
	if timing == nil {
		t.Fatalf("no timing trailer: %q", out.String())
	}
	if len(output) != 0 {
		t.Fatalf("timing trailer was mixed with operation output: %q", output)
	}
	return *timing
}

func TestRunTimingMeasuresImportAndWriter(t *testing.T) {
	out := &bytes.Buffer{}
	timing := newRunTimingAt(out)
	if err := timing.phase(guestruntime.TimingPhaseImport, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := timing.phase(guestruntime.TimingPhaseReady, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	timing.emit(nil)
	record := parseTiming(t, out)
	if record.Result != guestruntime.TimingResultOK || record.Phase != guestruntime.TimingPhaseDone {
		t.Fatalf("unexpected result: %+v", record)
	}
	// Guest boot belongs to the supervisor's own boot record: guest uptime is
	// not a boot duration.
	if record.BootMS != guestruntime.TimingUnmeasured {
		t.Fatalf("guest reported a boot duration: %+v", record)
	}
	if record.ImportMS < 0 || record.ReadyMS < 0 {
		t.Fatalf("measured phases were dropped: %+v", record)
	}
}

func TestRunTimingRecordsLastCompletedPhaseOnFailure(t *testing.T) {
	cases := []struct {
		name       string
		failAt     string
		doneBefore string
		wantPhase  string
		imported   bool
	}{
		{"verified import", guestruntime.TimingPhaseImport, "", guestruntime.TimingPhaseStart, false},
		{"writer start", guestruntime.TimingPhaseReady, guestruntime.TimingPhaseImport, guestruntime.TimingPhaseImport, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := &bytes.Buffer{}
			timing := newRunTimingAt(out)
			if tc.doneBefore != "" {
				if err := timing.phase(tc.doneBefore, func() error { return nil }); err != nil {
					t.Fatal(err)
				}
			}
			guestErr := fmt.Errorf("nix-store: import failed for /nix/store/secret")
			err := timing.phase(tc.failAt, func() error { return guestErr })
			if err != guestErr {
				t.Fatalf("phase changed the error: %v", err)
			}
			timing.emit(err)
			record := parseTiming(t, out)
			if record.Result != guestruntime.TimingResultFailed || record.Phase != tc.wantPhase {
				t.Fatalf("unexpected record: %+v", record)
			}
			if (record.ImportMS >= 0) != tc.imported {
				t.Fatalf("unexpected import measurement: %+v", record)
			}
			if record.ReadyMS != guestruntime.TimingUnmeasured {
				t.Fatalf("failed writer phase was measured: %+v", record)
			}
			if strings.Contains(out.String(), "secret") || strings.Contains(out.String(), "nix-store") {
				t.Fatalf("guest diagnostics leaked into the record: %q", out.String())
			}
		})
	}
}

func TestRunTimingLeavesGuestBootUnmeasured(t *testing.T) {
	out := &bytes.Buffer{}
	timing := newRunTimingAt(out)
	if err := timing.phase(guestruntime.TimingPhaseImport, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := timing.phase(guestruntime.TimingPhaseReady, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	timing.emit(nil)
	record := parseTiming(t, out)
	if record.Result != guestruntime.TimingResultOK || record.Phase != guestruntime.TimingPhaseDone {
		t.Fatalf("unexpected record: %+v", record)
	}
	if record.BootMS != guestruntime.TimingUnmeasured {
		t.Fatalf("guest reported a boot duration: %+v", record)
	}
}

// TestPrepareFailureReportsLastCompletedPhase drives the packaged prepare path
// with a staged job and no export, so the real verified import fails.
func TestPrepareFailureReportsLastCompletedPhase(t *testing.T) {
	out := captureTiming(t)
	a := testAgent(t)
	writeJobFile(t, a)
	err := a.prepare(context.Background())
	if err == nil {
		t.Fatal("prepare accepted a missing export")
	}
	record := parseTiming(t, out)
	if record.Result != guestruntime.TimingResultFailed || record.Phase != guestruntime.TimingPhaseStart {
		t.Fatalf("unexpected record: %+v", record)
	}
	if record.BootMS != guestruntime.TimingUnmeasured {
		t.Fatalf("guest reported a boot duration: %+v", record)
	}
	for _, leaked := range []string{"export is missing", "/nix", a.VolumeMount, a.HandoffMount} {
		if strings.Contains(out.String(), leaked) {
			t.Fatalf("record leaks %q: %q", leaked, out.String())
		}
	}
}

// TestObservingOperationsWriteNoTiming keeps the record on the activation path.
func TestObservingOperationsWriteNoTiming(t *testing.T) {
	out := captureTiming(t)
	a := testAgent(t)
	if _, err := a.inspect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := a.confirm(context.Background()); err == nil {
		t.Fatal("confirm accepted a missing candidate")
	}
	if out.Len() != 0 {
		t.Fatalf("observation wrote a timing record: %q", out.String())
	}
}
