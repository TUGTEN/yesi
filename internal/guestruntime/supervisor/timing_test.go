package supervisor

import (
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/guestruntime"
)

func doneTiming() *guestruntime.Timing {
	return &guestruntime.Timing{
		Version: guestruntime.TimingVersion, Result: guestruntime.TimingResultOK, Phase: guestruntime.TimingPhaseDone,
		BootMS: guestruntime.TimingUnmeasured, ImportMS: 400, ReadyMS: 500,
	}
}

func failedTiming() *guestruntime.Timing {
	return &guestruntime.Timing{
		Version: guestruntime.TimingVersion, Result: guestruntime.TimingResultFailed, Phase: guestruntime.TimingPhaseStart,
		BootMS: guestruntime.TimingUnmeasured, ImportMS: guestruntime.TimingUnmeasured, ReadyMS: guestruntime.TimingUnmeasured,
	}
}

func captureJournal(s *Supervisor) *[]string {
	journal := &[]string{}
	s.SetLogger(func(format string, values ...any) { *journal = append(*journal, fmt.Sprintf(format, values...)) })
	return journal
}

func findRecord(journal []string, prefix string) []string {
	var records []string
	for _, line := range journal {
		if strings.HasPrefix(line, prefix) {
			records = append(records, line)
		}
	}
	return records
}

// splitRecords separates the once-per-boot records from the app-operation ones.
func splitRecords(journal []string) (boot, operations []string) {
	for _, line := range findRecord(journal, "yesi-runtime ") {
		if strings.Contains(line, " phase=boot ") {
			boot = append(boot, line)
			continue
		}
		operations = append(operations, line)
	}
	return boot, operations
}

// bootMilliseconds reads the measured boot duration out of one record.
func bootMilliseconds(t *testing.T, record string) int64 {
	t.Helper()
	const prefix = " boot_ms="
	index := strings.Index(record, prefix)
	if index < 0 {
		t.Fatalf("boot record has no measurement: %s", record)
	}
	rest := record[index+len(prefix):]
	value, _, found := strings.Cut(rest, " ")
	if !found {
		t.Fatalf("boot record is incomplete: %s", record)
	}
	milliseconds, err := strconv.ParseInt(value, 10, 64)
	if err != nil || milliseconds < 0 || milliseconds > guestruntime.MaxTimingMilliseconds {
		t.Fatalf("boot measurement is out of bounds: %s", record)
	}
	return milliseconds
}

// TestBootWritesOneSanitizedTimingRecord proves a successful boot attempt writes
// exactly one boot line on the supervisor's own clock, and a refused repeat
// writes none.
func TestBootWritesOneSanitizedTimingRecord(t *testing.T) {
	s, fake, _, _ := newTestSupervisor(t)
	journal := captureJournal(s)
	bootFirstGuest(t, s, fake)
	boot, operations := splitRecords(*journal)
	if len(boot) != 1 || len(operations) != 0 {
		t.Fatalf("unexpected timing records: boot %q, operations %q", boot, operations)
	}
	if !strings.HasPrefix(boot[0], "yesi-runtime result=ok phase=boot boot_ms=") ||
		!strings.HasSuffix(boot[0], " import_ms=-1 ready_ms=-1") {
		t.Fatalf("unexpected boot record: %s", boot[0])
	}
	bootMilliseconds(t, boot[0])
	if code, body := call(t, s, http.MethodPost, "/v1/boot", nil); code != http.StatusConflict {
		t.Fatalf("second boot: %d %s", code, body)
	}
	if boot, _ := splitRecords(*journal); len(boot) != 1 {
		t.Fatalf("a refused boot wrote a record: %q", boot)
	}
}

// TestFailedBootRecordsTimingAndReaps proves a failed start is timed, recorded
// once, and that a confirmed reap leaves a retryable supervisor.
func TestFailedBootRecordsTimingAndReaps(t *testing.T) {
	s, fake, _, _ := newTestSupervisor(t)
	journal := captureJournal(s)
	fake.startErr = fmt.Errorf("qemu refused to start")
	if code, body := call(t, s, http.MethodPost, "/v1/boot", nil); code != http.StatusConflict || !strings.Contains(string(body), "guest did not start") || strings.Contains(string(body), fake.startErr.Error()) {
		t.Fatalf("failed start did not return a generic refusal: %d %s", code, body)
	}
	if diagnostics := findRecord(*journal, "runtime guest start failed: "); len(diagnostics) != 1 || !strings.Contains(diagnostics[0], fake.startErr.Error()) {
		t.Fatalf("start failure diagnostic not retained in the operator journal: %q", diagnostics)
	}
	boot, operations := splitRecords(*journal)
	if len(boot) != 1 || len(operations) != 0 {
		t.Fatalf("unexpected timing records: boot %q, operations %q", boot, operations)
	}
	if !strings.HasPrefix(boot[0], "yesi-runtime result=failed phase=boot boot_ms=") {
		t.Fatalf("unexpected boot record: %s", boot[0])
	}
	bootMilliseconds(t, boot[0])
	if !fake.reaped || s.vm != nil || s.disk != nil {
		t.Fatalf("reaped guest was not released: reaped=%v vm=%v disk=%v", fake.reaped, s.vm, s.disk)
	}
	if s.state.VM != "stopped" || !s.state.Clean {
		t.Fatalf("a confirmed reap changed the recorded state: %+v", s.state)
	}
}

// TestUnconfirmedReapKeepsGuestAndBlocksBoot proves a failed reap cannot pass as
// a clean stop: the guest and its disk stay bound, the unplanned lifetime is
// recorded, and no further boot is allowed.
func TestUnconfirmedReapKeepsGuestAndBlocksBoot(t *testing.T) {
	s, fake, cfg, _ := newTestSupervisor(t)
	journal := captureJournal(s)
	fake.startErr = fmt.Errorf("qemu refused to start")
	fake.reapErr = fmt.Errorf("qemu survived its termination sequence")
	if code, body := call(t, s, http.MethodPost, "/v1/boot", nil); code != http.StatusConflict {
		t.Fatalf("unconfirmed reap was reported as a clean failure: %d %s", code, body)
	}
	boot, _ := splitRecords(*journal)
	if len(boot) != 1 || !strings.HasPrefix(boot[0], "yesi-runtime result=failed phase=boot boot_ms=") {
		t.Fatalf("unexpected boot record: %q", boot)
	}
	if s.vm != fake || s.disk == nil {
		t.Fatalf("guest or disk was released without a confirmed reap: vm=%v disk=%v", s.vm, s.disk)
	}
	if s.state.VM != "running" || s.state.Clean {
		t.Fatalf("unplanned guest lifetime was not recorded: %+v", s.state)
	}
	recorded, err := loadState(cfg.StateDir)
	if err != nil || recorded.VM != "running" || recorded.Clean {
		t.Fatalf("unplanned guest lifetime was not persisted: %+v %v", recorded, err)
	}
	if code, body := call(t, s, http.MethodPost, "/v1/boot", nil); code != http.StatusConflict {
		t.Fatalf("boot continued after an unconfirmed reap: %d %s", code, body)
	}
	if boot, _ := splitRecords(*journal); len(boot) != 1 {
		t.Fatalf("a refused boot wrote a record: %q", boot)
	}
	assertDiskStillBound(t, cfg.Disk)
}

// TestUnconfirmedReapAfterFailedBootChecksKeepsGuest covers the discard path: a
// guest that starts but fails its identity check is kept when it cannot be
// reaped.
func TestUnconfirmedReapAfterFailedBootChecksKeepsGuest(t *testing.T) {
	s, fake, cfg, _ := newTestSupervisor(t)
	journal := captureJournal(s)
	fake.bootID = bootIDFirst
	fake.report = guestruntime.Report{Ready: true}
	fake.reapErr = fmt.Errorf("qemu survived its termination sequence")
	if code, body := call(t, s, http.MethodPost, "/v1/boot", nil); code != http.StatusConflict {
		t.Fatalf("mismatched boot was accepted: %d %s", code, body)
	}
	boot, _ := splitRecords(*journal)
	if len(boot) != 1 || !strings.HasPrefix(boot[0], "yesi-runtime result=ok phase=boot boot_ms=") {
		t.Fatalf("the completed handshake was not timed: %q", boot)
	}
	if s.vm != fake || s.disk == nil {
		t.Fatalf("guest or disk was released without a confirmed reap: vm=%v disk=%v", s.vm, s.disk)
	}
	if s.state.VM != "running" || s.state.Clean {
		t.Fatalf("unplanned guest lifetime was not recorded: %+v", s.state)
	}
	assertDiskStillBound(t, cfg.Disk)
}

// TestReapAfterFailedBootChecksLeavesRetryableSupervisor proves the same
// discard path releases everything when the reap is confirmed.
func TestReapAfterFailedBootChecksLeavesRetryableSupervisor(t *testing.T) {
	s, fake, _, _ := newTestSupervisor(t)
	journal := captureJournal(s)
	fake.bootID = bootIDFirst
	fake.report = guestruntime.Report{Ready: true}
	if code, body := call(t, s, http.MethodPost, "/v1/boot", nil); code != http.StatusConflict {
		t.Fatalf("mismatched boot was accepted: %d %s", code, body)
	}
	if boot, _ := splitRecords(*journal); len(boot) != 1 {
		t.Fatalf("unexpected boot records: %q", boot)
	}
	if !fake.reaped || s.vm != nil || s.disk != nil {
		t.Fatalf("reaped guest was not released: reaped=%v vm=%v disk=%v", fake.reaped, s.vm, s.disk)
	}
	if s.state.VM != "stopped" || !s.state.Clean {
		t.Fatalf("a confirmed reap changed the recorded state: %+v", s.state)
	}
	fake.report = guestruntime.Report{}
	bootFirstGuest(t, s, fake)
}

// assertDiskStillBound proves the operator disk remains locked against another
// supervisor while an unconfirmed guest may still write to it.
func assertDiskStillBound(t *testing.T, path string) {
	t.Helper()
	other, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := syscall.Flock(int(other.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
		_ = syscall.Flock(int(other.Fd()), syscall.LOCK_UN)
		t.Fatal("disk lock was released after an unconfirmed reap")
	}
}

// TestActivationWritesSanitizedTiming proves the operator journal receives the
// verified import and writer-start durations for one activation, with no app
// output, receipt values or paths.
func TestActivationWritesSanitizedTiming(t *testing.T) {
	s, fake, cfg, artifact := newTestSupervisor(t)
	journal := captureJournal(s)
	fake.timing = doneTiming()
	activate(t, s, fake, cfg, artifact)
	boot, operations := splitRecords(*journal)
	if len(boot) != 1 || len(operations) != 1 {
		t.Fatalf("unexpected timing records: boot %q, operations %q", boot, operations)
	}
	want := "yesi-runtime result=ok phase=done boot_ms=-1 import_ms=400 ready_ms=500"
	if operations[0] != want {
		t.Fatalf("unexpected record %q, want %q", operations[0], want)
	}
	for _, leaked := range []string{artifact.Location, artifact.Manifest.Commit, guestruntime.GuestVolumeMount, "notes"} {
		if strings.Contains(operations[0], leaked) {
			t.Fatalf("record leaks %q: %s", leaked, operations[0])
		}
	}
}

// TestFailedActivationRecordsLastCompletedPhase proves a refused guest
// operation still reports the phase that completed, while the refusal stays
// generic and no guest text reaches the journal.
func TestFailedActivationRecordsLastCompletedPhase(t *testing.T) {
	s, fake, cfg, artifact := newTestSupervisor(t)
	journal := captureJournal(s)
	bootFirstGuest(t, s, fake)
	receipt := candidate(1, artifact)
	fake.onExec = func(op string) {
		if op == "prepare" {
			fake.timing = failedTiming()
			fake.failOp, fake.execFailure = "prepare", fmt.Errorf("guest refused")
		}
	}
	request := guestruntime.PrepareRequest{
		Receipt: receipt,
		Artifact: guestruntime.Artifact{
			Manifest: artifact.Manifest, Location: artifact.Location, Root: artifactRoot(t, cfg, artifact),
		},
	}
	if code, body := call(t, s, http.MethodPost, "/v1/prepare", request); code != http.StatusConflict {
		t.Fatalf("failed guest preparation was accepted: %d %s", code, body)
	}
	boot, operations := splitRecords(*journal)
	if len(boot) != 1 || len(operations) != 1 {
		t.Fatalf("unexpected timing records: boot %q, operations %q", boot, operations)
	}
	want := "yesi-runtime result=failed phase=start boot_ms=-1 import_ms=-1 ready_ms=-1"
	if operations[0] != want {
		t.Fatalf("unexpected record %q, want %q", operations[0], want)
	}
	if got := s.state.Receipt; got != (contract.Receipt{}) {
		t.Fatalf("failed preparation recorded a receipt: %+v", got)
	}
	if strings.Contains(strings.Join(*journal, "\n"), "guest refused") {
		t.Fatalf("guest text reached the journal: %q", *journal)
	}
}

// TestInspectAndForwardNeverWriteTiming keeps the record on the activation
// path: observation and relay replies carry no phase record.
func TestInspectAndForwardNeverWriteTiming(t *testing.T) {
	s, fake, cfg, artifact := newTestSupervisor(t)
	journal := captureJournal(s)
	fake.timing = doneTiming()
	active := activate(t, s, fake, cfg, artifact)
	*journal = nil
	if code, body := call(t, s, http.MethodPost, "/v1/inspect", nil); code != http.StatusOK {
		t.Fatalf("inspect: %d %s", code, body)
	}
	fake.forward = guestruntime.ForwardResponse{Status: http.StatusOK, Body: []byte(`{"commit":"` + active.Commit + `"}`),
		Headers: map[string][]string{"Content-Type": {"application/json"}}}
	request := guestruntime.ForwardRequest{
		BootID: bootIDFirst, VolumeID: testVolume, Receipt: active, Method: http.MethodGet, Path: "/version",
	}
	if code, body := call(t, s, http.MethodPost, "/v1/forward", request); code != http.StatusOK {
		t.Fatalf("forward: %d %s", code, body)
	}
	if records := findRecord(*journal, "yesi-runtime "); len(records) != 0 {
		t.Fatalf("observation wrote timing records: %q", records)
	}
}
