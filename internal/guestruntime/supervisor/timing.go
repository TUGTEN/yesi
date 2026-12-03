package supervisor

import (
	"time"

	"github.com/yesi-dev/yesi/internal/guestruntime"
)

// logTiming writes the single sanitized operator record for one app operation
// inside a booted guest. The record carries the verified import/check and the
// writer-start-to-ready durations with the last completed phase, and never
// guest console text, application output, receipts or paths. An unreadable
// record is dropped rather than logged.
func (s *Supervisor) logTiming(t *guestruntime.Timing) {
	if t == nil {
		return
	}
	s.logRecord(*t)
}

// logBoot writes the one sanitized record for a guest boot attempt, timed on
// this process's monotonic clock from QEMU start to the QGA handshake or to the
// failure. It is written once per attempt, including failed ones, and carries
// no guest console text.
func (s *Supervisor) logBoot(elapsed time.Duration, failure bool) {
	s.logRecord(guestruntime.BootTiming(elapsed, failure))
}

func (s *Supervisor) logRecord(t guestruntime.Timing) {
	if t.Validate() != nil {
		return
	}
	s.log("%s", t.Record())
}
