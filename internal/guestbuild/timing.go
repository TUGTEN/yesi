package guestbuild

import (
	"fmt"
	"net"
	"time"
)

// Failure phases reported with the timing record. They identify the stage
// without exposing guest output or host paths.
const (
	phaseRequest  = "request"
	phaseGuest    = "guest"
	phaseStream   = "stream"
	phaseTeardown = "teardown"
	phasePublish  = "publish"
	phaseDone     = "done"
)

// timings holds the sanitized phase measurements for one build attempt.
type timings struct {
	start        time.Time
	marks        map[string]time.Time
	export       time.Duration
	teardown     time.Duration
	haveExport   bool
	haveTeardown bool
	phase        string
}

func (t *timings) boot() (time.Duration, bool) {
	ready, ok := t.marks[markGuestReady]
	if !ok {
		return 0, false
	}
	return ready.Sub(t.start), true
}

func (t *timings) check() (time.Duration, bool) {
	start, started := t.marks[markCheckStart]
	done, finished := t.marks[markCheckDone]
	if !started || !finished {
		return 0, false
	}
	return done.Sub(start), true
}

func milliseconds(d time.Duration, ok bool) int64 {
	if !ok {
		return -1
	}
	return d.Milliseconds()
}

// emit writes one fixed-format timing record. Values are numbers or fixed
// enums only: no app output, guest console text, store paths or error strings.
func (l *Launcher) emit(t *timings, err error) {
	result := "ok"
	if err != nil {
		result = "failed"
	}
	boot, booted := t.boot()
	check, checked := t.check()
	line := fmt.Sprintf("yesi-builder result=%s target=%s phase=%s boot_ms=%d check_ms=%d export_ms=%d teardown_ms=%d",
		result, l.manifest.TargetSystem, t.phase,
		milliseconds(boot, booted), milliseconds(check, checked),
		milliseconds(t.export, t.haveExport), milliseconds(t.teardown, t.haveTeardown))
	if l.journalPath != "" {
		payload := "MESSAGE=" + line + "\nPRIORITY=6\nSYSLOG_IDENTIFIER=yesi-builder\n"
		if conn, dialErr := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: l.journalPath, Net: "unixgram"}); dialErr == nil {
			_, writeErr := conn.Write([]byte(payload))
			conn.Close()
			if writeErr == nil {
				return
			}
		}
	}
	fmt.Fprintln(l.stderr, line)
}
