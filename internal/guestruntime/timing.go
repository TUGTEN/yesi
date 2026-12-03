package guestruntime

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"
)

// Fixed enums and bounds for the sanitized phase record. The record carries
// durations only, so the operator journal can report where one activation
// spent its time without relaying guest console text, application output,
// receipts or paths.
const (
	TimingVersion = 1
	// TimingPrefix reserves the last stdout line of one agent operation for the
	// typed timing record. Operations that return output, such as inspect and
	// forward, never emit the record.
	TimingPrefix = "yesi-timing "
	// MaxTimingBytes bounds one timing record.
	MaxTimingBytes = 512
	// MaxTimingMilliseconds bounds every reported phase. A value outside the
	// bound is discarded, never logged.
	MaxTimingMilliseconds int64 = 24 * 60 * 60 * 1000
	// TimingUnmeasured marks a phase that did not run.
	TimingUnmeasured int64 = -1

	TimingResultOK     = "ok"
	TimingResultFailed = "failed"

	// TimingPhaseBoot is the supervisor's own measurement of one guest boot and
	// QGA handshake. It is the only record that reports BootMS.
	TimingPhaseBoot = "boot"
	// TimingPhaseStart is the last completed phase when the operation reached
	// the guest but the verified import did not finish.
	TimingPhaseStart = "start"
	// TimingPhaseImport covers the verified export import and closure check.
	TimingPhaseImport = "import"
	// TimingPhaseReady is the writer start to ready.
	TimingPhaseReady = "ready"
	// TimingPhaseDone means the whole operation completed.
	TimingPhaseDone = "done"
)

// Timing is one sanitized phase record: either the supervisor's boot attempt
// or one app operation inside a booted guest.
type Timing struct {
	Version int    `json:"version"`
	Result  string `json:"result"`
	Phase   string `json:"phase"`
	// BootMS is the supervisor's monotonic measurement of one boot attempt and
	// its QGA handshake. The guest leaves it unmeasured: guest uptime spans
	// earlier activations of the same boot, so it is not a boot duration.
	BootMS   int64 `json:"boot_ms"`
	ImportMS int64 `json:"import_ms"`
	ReadyMS  int64 `json:"ready_ms"`
}

// Validate rejects a record that is not one of the fixed shapes, so an
// unexpected value can never reach the operator journal.
func (t Timing) Validate() error {
	if t.Version != TimingVersion {
		return fmt.Errorf("timing version rejected")
	}
	switch t.Result {
	case TimingResultOK, TimingResultFailed:
	default:
		return fmt.Errorf("timing result rejected")
	}
	switch t.Phase {
	case TimingPhaseBoot, TimingPhaseStart, TimingPhaseImport, TimingPhaseReady, TimingPhaseDone:
	default:
		return fmt.Errorf("timing phase rejected")
	}
	for _, milliseconds := range []int64{t.BootMS, t.ImportMS, t.ReadyMS} {
		if milliseconds < TimingUnmeasured || milliseconds > MaxTimingMilliseconds {
			return fmt.Errorf("timing duration rejected")
		}
	}
	if t.Phase == TimingPhaseBoot {
		if t.BootMS < 0 {
			return fmt.Errorf("timing omits the boot measurement")
		}
		if t.ImportMS >= 0 || t.ReadyMS >= 0 {
			return fmt.Errorf("boot timing carries app phases")
		}
		return nil
	}
	if (t.Phase == TimingPhaseImport || t.Phase == TimingPhaseDone) && t.ImportMS < 0 {
		return fmt.Errorf("timing omits the completed import")
	}
	if t.Phase == TimingPhaseDone && t.ReadyMS < 0 {
		return fmt.Errorf("timing omits the completed writer start")
	}
	return nil
}

// TimingMilliseconds converts one measured duration into the bounded record
// value, or TimingUnmeasured when it is negative or beyond the bound.
func TimingMilliseconds(d time.Duration) int64 {
	if d < 0 || d > time.Duration(MaxTimingMilliseconds)*time.Millisecond {
		return TimingUnmeasured
	}
	return d.Milliseconds()
}

// BootTiming renders the single record for one guest boot attempt, measured by
// the supervisor from QEMU start to the QGA handshake (or to the failure).
func BootTiming(elapsed time.Duration, failure bool) Timing {
	result := TimingResultOK
	if failure {
		result = TimingResultFailed
	}
	return Timing{
		Version: TimingVersion, Result: result, Phase: TimingPhaseBoot,
		BootMS: TimingMilliseconds(elapsed), ImportMS: TimingUnmeasured, ReadyMS: TimingUnmeasured,
	}
}

// Record renders the single sanitized operator journal line. It contains fixed
// enums and durations only.
func (t Timing) Record() string {
	return fmt.Sprintf("yesi-runtime result=%s phase=%s boot_ms=%d import_ms=%d ready_ms=%d",
		t.Result, t.Phase, t.BootMS, t.ImportMS, t.ReadyMS)
}

// EncodeTiming renders the reserved trailer an agent operation appends to its
// stdout. It refuses to emit a record that violates the bounds.
func EncodeTiming(t Timing) ([]byte, error) {
	if err := t.Validate(); err != nil {
		return nil, err
	}
	body, err := json.Marshal(t)
	if err != nil {
		return nil, err
	}
	line := make([]byte, 0, len(TimingPrefix)+len(body)+1)
	line = append(line, TimingPrefix...)
	line = append(line, body...)
	return append(line, '\n'), nil
}

// StripTimingTrailer removes the reserved trailer from one agent reply and
// returns the validated record. The reserved line is never relayed to a
// caller, and an unreadable record yields no timing at all rather than guest
// bytes in a log or error.
func StripTimingTrailer(out []byte) ([]byte, *Timing) {
	trimmed := bytes.TrimRight(out, "\n")
	index := bytes.LastIndexByte(trimmed, '\n') + 1
	line := trimmed[index:]
	if !bytes.HasPrefix(line, []byte(TimingPrefix)) {
		return out, nil
	}
	body := line[len(TimingPrefix):]
	if len(body) == 0 || len(body) > MaxTimingBytes {
		return trimmed[:index], nil
	}
	var timing Timing
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&timing); err != nil || decoder.More() {
		return trimmed[:index], nil
	}
	if err := timing.Validate(); err != nil {
		return trimmed[:index], nil
	}
	return trimmed[:index], &timing
}
