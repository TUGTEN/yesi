package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/yesi-dev/yesi/internal/build"
	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/control"
	"github.com/yesi-dev/yesi/internal/devhost"
	"github.com/yesi-dev/yesi/internal/source/github"
	"github.com/yesi-dev/yesi/internal/statedb"
	"github.com/yesi-dev/yesi/internal/transport"
	"github.com/yesi-dev/yesi/internal/webhook"
)

func serveDev(ctx context.Context, cfg devConfig) error {
	if os.Geteuid() == 0 {
		return fmt.Errorf("serve-dev refuses to execute fixture code as root")
	}
	arch := map[string]string{"arm64": "aarch64", "amd64": "x86_64"}[runtime.GOARCH]
	if runtime.GOOS != "darwin" || arch == "" {
		return fmt.Errorf("serve-dev is a trusted Mac fixture service, not a Linux deployment mode")
	}
	if err := makeStateDirectory(cfg.StateDir); err != nil {
		return err
	}
	key, err := readPrivateFile(cfg.GitHubPrivateKeyFile, 16<<10)
	if err != nil {
		return fmt.Errorf("cannot read private GitHub App key file")
	}
	secret, err := readSecretLine(cfg.WebhookSecretFile)
	if err != nil {
		return fmt.Errorf("cannot read private GitHub webhook secret file")
	}
	password, err := readSecretLine(cfg.FixturePasswordFile)
	if err != nil {
		return fmt.Errorf("cannot read private fixture password file")
	}
	if secret == password {
		return fmt.Errorf("GitHub webhook and fixture login secrets must differ")
	}
	httpTransport := http.DefaultTransport.(*http.Transport).Clone()
	httpTransport.Proxy = nil // no ambient proxy configuration for App credentials
	defer httpTransport.CloseIdleConnections()
	provider, err := github.New(github.Config{
		AppID: cfg.GitHubAppID, PrivateKeyPEM: key, WebhookSecret: []byte(secret), Transport: httpTransport,
	})
	if err != nil {
		return fmt.Errorf("cannot initialize dev GitHub App")
	}

	app := contract.App{
		Slug: "notes", Repository: cfg.Repository,
		StagingURL: "https://" + appHost, TargetSystem: arch + "-darwin",
	}
	artifacts := filepath.Join(cfg.StateDir, "artifacts")
	host, err := devhost.Open(devhost.Config{
		Root: filepath.Join(cfg.StateDir, "runtime"), ArtifactDir: artifacts,
		Slug: app.Slug, RepoID: cfg.Repository.ID, Password: password,
	})
	if err != nil {
		return fmt.Errorf("open trusted fixture runtime: %w", err)
	}
	defer host.Close()
	builder, err := build.NewMac(cfg.Repository, cfg.ApprovedSourceDigests, artifacts)
	if err != nil {
		return fmt.Errorf("initialize trusted fixture builder")
	}

	db, err := statedb.Open(filepath.Join(cfg.StateDir, "control.db"))
	if err != nil {
		return fmt.Errorf("cannot open the private control database")
	}
	defer db.Close()
	controller, err := control.New(db, provider, builder, host, app)
	if err != nil {
		return err
	}
	return serve(ctx, cfg.StateDir, hookListen, appListen, provider, controller, host)
}

type devController interface {
	contract.Control
	Run(context.Context) error
	Enqueue(context.Context, contract.Event) error
}

// serve keeps each public HTTP listener separate and makes no control listener
// reachable from Cloudflare. Its default callers supply literal loopback addresses.
func serve(ctx context.Context, state, hooksAddress, appAddress string, provider contract.Provider, controller devController, app http.Handler) error {
	hooks, err := net.Listen("tcp4", hooksAddress)
	if err != nil {
		return fmt.Errorf("listen on loopback webhook port: %w", err)
	}
	defer hooks.Close()
	fixture, err := net.Listen("tcp4", appAddress)
	if err != nil {
		return fmt.Errorf("listen on loopback fixture port: %w", err)
	}
	defer fixture.Close()
	admin, err := listenControl(filepath.Join(state, "admin.sock"))
	if err != nil {
		return err
	}
	defer admin.Close()
	observer, err := listenControl(filepath.Join(state, "observer.sock"))
	if err != nil {
		return err
	}
	defer observer.Close()

	hooksServer := server(onlyHost(hookHost, webhook.New(provider.Authenticate, controller.Enqueue)))
	appServer := server(onlyHost(appHost, app))
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	errs := make(chan error, 5)
	start := func(run func() error) {
		wg.Go(func() { errs <- run() })
	}
	start(func() error { return hooksServer.Serve(hooks) })
	start(func() error { return appServer.Serve(fixture) })
	start(func() error { return transport.Serve(ctx, admin, contract.Admin, controller) })
	start(func() error { return transport.Serve(ctx, observer, contract.Observe, controller) })
	start(func() error { return controller.Run(ctx) })

	var serveErr error
	select {
	case <-ctx.Done():
	case serveErr = <-errs:
		if ctx.Err() != nil {
			serveErr = nil
		} else if serveErr == nil {
			serveErr = fmt.Errorf("dev daemon service exited unexpectedly")
		}
	}
	cancel()
	_ = hooksServer.Close()
	_ = appServer.Close()
	wg.Wait()
	return serveErr
}

func onlyHost(host string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !strings.EqualFold(r.Host, host) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func server(handler http.Handler) *http.Server {
	return &http.Server{
		Handler: handler, ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 12 * time.Second, WriteTimeout: 20 * time.Second,
		IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10,
	}
}

func listenControl(path string) (*net.UnixListener, error) {
	// The caller holds the single-daemon lease and owns the parent
	// directory. Only a stale socket may be removed.
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("refusing to replace a non-socket control path")
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0600); err != nil {
		_ = listener.Close()
		return nil, err
	}
	return listener, nil
}
