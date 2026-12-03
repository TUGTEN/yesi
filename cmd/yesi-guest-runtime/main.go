// Command yesi-guest-runtime is the packaged yesi runtime supervisor and guest
// agent. `serve` runs on the Linux host in the separate yesi-runtime.service,
// owns QEMU and the operator-authorized app disk, and exposes the typed
// guestruntime RPC on a private unix socket. `agent` runs only inside the
// pinned guest image and is invoked by the restricted qemu-guest-agent.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/yesi-dev/yesi/internal/guestruntime/agent"
	"github.com/yesi-dev/yesi/internal/guestruntime/supervisor"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	code := run(ctx, os.Args[1:])
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string) int {
	if len(args) == 0 {
		usage()
		return 2
	}
	switch args[0] {
	case "serve":
		flags := flag.NewFlagSet("serve", flag.ContinueOnError)
		config := flags.String("config", "", "private runtime configuration file")
		if err := flags.Parse(args[1:]); err != nil || *config == "" || flags.NArg() != 0 {
			usage()
			return 2
		}
		cfg, err := supervisor.LoadConfig(*config)
		if err != nil {
			log.Printf("yesi-guest-runtime: %v", err)
			return 1
		}
		instance, err := supervisor.New(cfg)
		if err != nil {
			log.Printf("yesi-guest-runtime: %v", err)
			return 1
		}
		instance.SetLogger(func(format string, values ...any) { log.Printf(format, values...) })
		if err := instance.Serve(ctx); err != nil {
			log.Printf("yesi-guest-runtime: %v", err)
			return 1
		}
		return 0
	case "agent":
		return agent.Main(ctx, args[1:])
	default:
		usage()
		return 2
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: yesi-guest-runtime serve --config <private file> | agent <operation> <volume-uuid>")
}
