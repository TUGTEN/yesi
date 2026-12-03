package guestruntime

import (
	"strings"
	"testing"
	"time"
)

func validTiming() Timing {
	return Timing{
		Version: TimingVersion, Result: TimingResultOK, Phase: TimingPhaseDone,
		BootMS: TimingUnmeasured, ImportMS: 400, ReadyMS: 500,
	}
}

func TestTimingValidate(t *testing.T) {
	if err := validTiming().Validate(); err != nil {
		t.Fatalf("valid record rejected: %v", err)
	}
	cases := []struct {
		name   string
		mutate func(*Timing)
	}{
		{"version", func(t *Timing) { t.Version = 2 }},
		{"result", func(t *Timing) { t.Result = "maybe" }},
		{"phase", func(t *Timing) { t.Phase = "publish" }},
		{"negative boot", func(t *Timing) { t.BootMS = -2 }},
		{"unbounded import", func(t *Timing) { t.ImportMS = MaxTimingMilliseconds + 1 }},
		{"unbounded ready", func(t *Timing) { t.ReadyMS = MaxTimingMilliseconds + 1 }},
		{"done without import", func(t *Timing) { t.ImportMS = TimingUnmeasured }},
		{"done without writer", func(t *Timing) { t.ReadyMS = TimingUnmeasured }},
		{"import without duration", func(t *Timing) { t.Phase, t.ImportMS = TimingPhaseImport, TimingUnmeasured }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			record := validTiming()
			tc.mutate(&record)
			if err := record.Validate(); err == nil {
				t.Fatalf("invalid record accepted: %+v", record)
			}
		})
	}
}

func TestTimingRecordIsSanitized(t *testing.T) {
	record := validTiming().Record()
	if record != "yesi-runtime result=ok phase=done boot_ms=-1 import_ms=400 ready_ms=500" {
		t.Fatalf("unexpected record: %s", record)
	}
	boot := BootTiming(1500*time.Millisecond, false).Record()
	if boot != "yesi-runtime result=ok phase=boot boot_ms=1500 import_ms=-1 ready_ms=-1" {
		t.Fatalf("unexpected boot record: %s", boot)
	}
	if strings.ContainsAny(record, "/\n") || strings.Contains(record, "sha256") {
		t.Fatalf("record is not a single sanitized line: %q", record)
	}
}

func TestBootTimingValidate(t *testing.T) {
	ok := BootTiming(1500*time.Millisecond, false)
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid boot record rejected: %v", err)
	}
	failed := BootTiming(1500*time.Millisecond, true)
	if failed.Result != TimingResultFailed || failed.BootMS != 1500 {
		t.Fatalf("failed boot was not recorded: %+v", failed)
	}
	if err := failed.Validate(); err != nil {
		t.Fatalf("failed boot record rejected: %v", err)
	}
	missing := BootTiming(0, false)
	missing.BootMS = TimingUnmeasured
	if err := missing.Validate(); err == nil {
		t.Fatal("boot record without a measurement was accepted")
	}
	unmeasurable := BootTiming(48*time.Hour, false)
	if unmeasurable.BootMS != TimingUnmeasured {
		t.Fatalf("out-of-bounds boot was recorded: %+v", unmeasurable)
	}
	if err := unmeasurable.Validate(); err == nil {
		t.Fatalf("unmeasurable boot was accepted: %+v", unmeasurable)
	}
	withAppPhase := ok
	withAppPhase.ImportMS = 400
	if err := withAppPhase.Validate(); err == nil {
		t.Fatal("boot record carrying app phases was accepted")
	}
}

func TestEncodeTimingRefusesInvalidRecord(t *testing.T) {
	record := validTiming()
	record.BootMS = MaxTimingMilliseconds + 1
	if line, err := EncodeTiming(record); err == nil || len(line) != 0 {
		t.Fatalf("invalid record was encoded: %q %v", line, err)
	}
}

func TestStripTimingTrailer(t *testing.T) {
	line, err := EncodeTiming(validTiming())
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		out    string
		want   string
		timing bool
	}{
		{"trailer only", string(line), "", true},
		{"after output", "{\"boot_id\":\"x\"}\n" + string(line), "{\"boot_id\":\"x\"}\n", true},
		{"without trailer", "{\"boot_id\":\"x\"}\n", "{\"boot_id\":\"x\"}\n", false},
		{"same line as output", "{\"boot_id\":\"x\"}" + string(line), "{\"boot_id\":\"x\"}" + string(line), false},
		{"empty body", TimingPrefix + "\n", "", false},
		{"oversized body", TimingPrefix + strings.Repeat("x", MaxTimingBytes+1) + "\n", "", false},
		{"unknown field", TimingPrefix + `{"version":1,"result":"ok","phase":"done","boot_ms":1,"import_ms":1,"ready_ms":1,"note":"logs"}` + "\n", "", false},
		{"out of bounds", TimingPrefix + `{"version":1,"result":"ok","phase":"done","boot_ms":999999999,"import_ms":1,"ready_ms":1}` + "\n", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			output, timing := StripTimingTrailer([]byte(tc.out))
			if string(output) != tc.want {
				t.Fatalf("unexpected output %q, want %q", output, tc.want)
			}
			if (timing != nil) != tc.timing {
				t.Fatalf("unexpected timing %+v", timing)
			}
			if timing != nil && timing.Phase != TimingPhaseDone {
				t.Fatalf("unexpected phase: %+v", timing)
			}
		})
	}
}
