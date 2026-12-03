package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/yesi-dev/yesi/internal/build"
	"github.com/yesi-dev/yesi/internal/buildinfo"
	"github.com/yesi-dev/yesi/internal/maintenance"
	"github.com/yesi-dev/yesi/internal/transport"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "yesid:", err)
		stop()
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 1 && args[0] == "--version" {
		_, err := fmt.Fprint(out, buildinfo.String("yesid"))
		return err
	}
	if len(args) == 2 && args[0] == "source-digest" {
		digest, err := build.TreeDigest(args[1])
		if err != nil {
			return fmt.Errorf("cannot hash the reviewed fixture source tree: %w", err)
		}
		_, err = fmt.Fprintln(out, digest)
		return err
	}
	if len(args) > 0 && args[0] == "control" {
		flags := flag.NewFlagSet("control", flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		socket := flags.String("socket", "", "private control socket")
		if flags.Parse(args[1:]) != nil || *socket == "" || flags.NArg() != 0 {
			return fmt.Errorf("usage: yesid control --socket /absolute/control.sock")
		}
		return transport.Bridge(ctx, *socket, os.Stdin, out)
	}
	if len(args) > 0 && (args[0] == "runtime-stop" || args[0] == "runtime-reattach") {
		flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		state := flags.String("state-dir", "", "required state directory (host policy)")
		if flags.Parse(args[1:]) != nil || *state == "" || flags.NArg() != 0 {
			return fmt.Errorf("usage: yesid %s --state-dir /absolute/state", args[0])
		}
		action := maintenance.Stop
		if args[0] == "runtime-reattach" {
			action = maintenance.Reattach
		}
		return runMaintenanceAction(ctx, *state, action, out)
	}
	if len(args) > 0 && args[0] == "serve-linux" {
		flags := flag.NewFlagSet("serve-linux", flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		path := flags.String("config", "", "private staging configuration file")
		state := flags.String("state-dir", "", "required state directory (host policy)")
		if flags.Parse(args[1:]) != nil || *path == "" || flags.NArg() != 0 {
			return fmt.Errorf("usage: yesid serve-linux --config /absolute/config.json [--state-dir /absolute/state]")
		}
		cfg, err := loadLinuxConfig(*path)
		if err != nil {
			return err
		}
		if *state != "" && cfg.StateDir != *state {
			return fmt.Errorf("state_dir does not match host policy")
		}
		return serveLinux(ctx, cfg, composeLinux)
	}
	if len(args) > 0 && args[0] == "serve-dev" {
		flags := flag.NewFlagSet("serve-dev", flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		path := flags.String("config", "", "private dev configuration file")
		if flags.Parse(args[1:]) != nil || *path == "" || flags.NArg() != 0 {
			return fmt.Errorf("usage: yesid serve-dev --config /absolute/config.json")
		}
		cfg, err := loadConfig(*path)
		if err != nil {
			return err
		}
		return serveDev(ctx, cfg)
	}
	return fmt.Errorf("expected serve-linux --config, serve-dev --config, control, runtime-stop, runtime-reattach, source-digest DIR, or --version")
}
