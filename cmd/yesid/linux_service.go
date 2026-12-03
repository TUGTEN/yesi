package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"

	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/maintenance"
	"github.com/yesi-dev/yesi/internal/transport"
	"github.com/yesi-dev/yesi/internal/webhook"
)

// linuxServiceFactory owns provider, builder, host and controller composition.
// The integrator must enforce linux_guest at the controller seam.
type linuxServiceFactory func(linuxConfig) (contract.Provider, devController, http.Handler, func(), error)

func serveLinux(ctx context.Context, cfg linuxConfig, factory linuxServiceFactory) error {
	if runtime.GOOS != "linux" || os.Geteuid() == 0 {
		return fmt.Errorf("serve-linux requires Linux and a non-root service identity")
	}
	if factory == nil {
		return fmt.Errorf("Linux guest adapters are not configured")
	}
	if err := makeStateDirectory(cfg.StateDir); err != nil {
		return err
	}
	release, err := lockLinuxState(cfg.StateDir)
	if err != nil {
		return err
	}
	defer release()
	provider, controller, app, closeService, err := factory(cfg)
	if err != nil {
		return err
	}
	if closeService != nil {
		defer closeService()
	}
	if provider == nil || controller == nil || app == nil {
		return fmt.Errorf("incomplete Linux service composition")
	}
	hooks, err := net.Listen("tcp4", cfg.HookListen)
	if err != nil {
		return err
	}
	defer hooks.Close()
	apps, err := net.Listen("tcp4", cfg.AppListen)
	if err != nil {
		return err
	}
	defer apps.Close()
	admin, err := listenControl(filepath.Join(cfg.StateDir, "admin.sock"))
	if err != nil {
		return err
	}
	defer admin.Close()
	observer, err := listenControl(filepath.Join(cfg.StateDir, "observer.sock"))
	if err != nil {
		return err
	}
	defer observer.Close()
	// The local operator socket is separate from the SSH-reachable admin and
	// observer bridges: a different path, protocol and grant.
	operator, maintenanceRuntime, err := openMaintenanceListener(cfg, controller)
	if err != nil {
		return err
	}
	if operator != nil {
		defer operator.Close()
	}
	hs := server(onlyHost(cfg.HookHost, webhook.New(provider.Authenticate, controller.Enqueue)))
	as := server(onlyHost(cfg.AppHost, app))
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	errs := make(chan error, 6)
	start := func(f func() error) { wg.Go(func() { errs <- f() }) }
	start(func() error { return hs.Serve(hooks) })
	start(func() error { return as.Serve(apps) })
	start(func() error { return transport.Serve(ctx, admin, contract.Admin, controller) })
	start(func() error { return transport.Serve(ctx, observer, contract.Observe, controller) })
	start(func() error { return controller.Run(ctx) })
	if operator != nil {
		start(func() error { return maintenance.Serve(ctx, operator, maintenanceRuntime) })
	}
	var result error
	select {
	case <-ctx.Done():
	case result = <-errs:
		if ctx.Err() != nil {
			result = nil
		} else if result == nil {
			result = fmt.Errorf("Linux daemon service exited unexpectedly")
		}
	}
	cancel()
	_ = hs.Close()
	_ = as.Close()
	wg.Wait()
	return result
}
