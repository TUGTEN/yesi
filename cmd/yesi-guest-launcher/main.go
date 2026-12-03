// yesi-guest-launcher is the trusted executable builder behind
// services.yesi's configured builder_launcher.
//
// It reads exactly one JSON GuestJob on stdin, runs one pinned disposable
// guest, and writes one JSON GuestResult on stdout only after the guest
// finished its locked build and was torn down. Diagnostics and one sanitized
// timing record go to stderr. It inherits no environment.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/yesi-dev/yesi/internal/build"
	"github.com/yesi-dev/yesi/internal/guestbuild"
)

const maxRequestBytes int64 = 16 << 10

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("yesi-guest-launcher", flag.ContinueOnError)
	flags.SetOutput(stderr)
	manifest := flags.String("manifest", "", "absolute path to the pinned guest image manifest")
	workDir := flags.String("work-dir", "", "private absolute directory for guest workspaces")
	journal := flags.String("journal", "/run/systemd/journal/socket", "systemd journal socket for sanitized timings")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *manifest == "" || *workDir == "" || flags.NArg() != 0 {
		fmt.Fprintln(stderr, "usage: yesi-guest-launcher --manifest PATH --work-dir PATH [--journal PATH]")
		return 2
	}
	job, err := decodeJob(stdin)
	if err != nil {
		fmt.Fprintln(stderr, "yesi-guest-launcher:", err)
		return 1
	}
	launcher, err := guestbuild.Open(guestbuild.Config{ManifestPath: *manifest, WorkDir: *workDir, JournalPath: *journal, Stderr: stderr})
	if err != nil {
		fmt.Fprintln(stderr, "yesi-guest-launcher:", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	result, err := launcher.Run(ctx, job)
	if err != nil {
		fmt.Fprintln(stderr, "yesi-guest-launcher:", err)
		return 1
	}
	if err := json.NewEncoder(stdout).Encode(result); err != nil {
		fmt.Fprintln(stderr, "yesi-guest-launcher: cannot report the guest result")
		return 1
	}
	return 0
}

func decodeJob(r io.Reader) (build.GuestJob, error) {
	var job build.GuestJob
	decoder := json.NewDecoder(io.LimitReader(r, maxRequestBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&job); err != nil {
		return job, errors.New("invalid builder job")
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); err != io.EOF {
		return job, errors.New("builder job must be one JSON object")
	}
	return job, nil
}
