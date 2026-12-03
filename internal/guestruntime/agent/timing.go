package agent

import (
	"io"
	"os"
	"time"

	"github.com/yesi-dev/yesi/internal/guestruntime"
)

// timingOut receives one operation's typed timing trailer. Tests redirect it
// to observe the record without a VM.
var timingOut io.Writer = os.Stdout

// runTiming measures the phases the operator needs for one app operation: the
// verified export import/check and the writer start to ready. It keeps the last
// completed phase so a failure identifies the phase that did not finish, and it
// emits fixed enums and durations only. Guest boot is not measured here: the
// guest's uptime spans earlier activations, so the supervisor times the boot
// and QGA handshake on its own monotonic clock.
type runTiming struct {
	out    io.Writer
	timing guestruntime.Timing
}

func newRunTiming() *runTiming {
	return newRunTimingAt(timingOut)
}

func newRunTimingAt(out io.Writer) *runTiming {
	return &runTiming{out: out, timing: guestruntime.Timing{
		Version: guestruntime.TimingVersion, Result: guestruntime.TimingResultOK,
		Phase: guestruntime.TimingPhaseStart, BootMS: guestruntime.TimingUnmeasured,
		ImportMS: guestruntime.TimingUnmeasured, ReadyMS: guestruntime.TimingUnmeasured,
	}}
}

// phase records one completed phase. A failing phase leaves the last completed
// phase in place and returns its error unchanged.
func (t *runTiming) phase(name string, fn func() error) error {
	start := time.Now()
	if err := fn(); err != nil {
		return err
	}
	switch name {
	case guestruntime.TimingPhaseImport:
		t.timing.ImportMS = guestruntime.TimingMilliseconds(time.Since(start))
	case guestruntime.TimingPhaseReady:
		t.timing.ReadyMS = guestruntime.TimingMilliseconds(time.Since(start))
	}
	t.timing.Phase = name
	return nil
}

// emit writes the reserved trailer. The result is the only failure detail: no
// error text, guest output or path is ever recorded.
func (t *runTiming) emit(err error) {
	if err != nil {
		t.timing.Result = guestruntime.TimingResultFailed
	} else {
		t.timing.Phase = guestruntime.TimingPhaseDone
	}
	line, encodeErr := guestruntime.EncodeTiming(t.timing)
	if encodeErr != nil {
		return
	}
	_, _ = t.out.Write(line)
}
