package main

import (
	"fmt"
	"net/http"
	"path/filepath"
	"runtime"

	"github.com/yesi-dev/yesi/internal/build"
	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/control"
	"github.com/yesi-dev/yesi/internal/linuxhost"
	"github.com/yesi-dev/yesi/internal/source/github"
	"github.com/yesi-dev/yesi/internal/statedb"
)

func composeLinux(cfg linuxConfig) (contract.Provider, devController, http.Handler, func(), error) {
	components, err := openLinux(cfg)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	return components.provider, components.controller, components.host, components.close, nil
}

type linuxComponents struct {
	provider   contract.Provider
	controller *control.Controller
	host       *linuxhost.Host
	close      func()
}

func openLinux(cfg linuxConfig) (linuxComponents, error) {
	var zero linuxComponents
	target := map[string]string{"arm64": "aarch64-linux", "amd64": "x86_64-linux"}[runtime.GOARCH]
	if target == "" || cfg.TargetSystem != target {
		return zero, fmt.Errorf("Linux staging requires a native target")
	}
	key, err := readPrivateFile(cfg.GitHubPrivateKeyFile, 16<<10)
	if err != nil {
		return zero, fmt.Errorf("cannot read private GitHub App key")
	}
	secret, err := readSecretLine(cfg.WebhookSecretFile)
	if err != nil {
		return zero, fmt.Errorf("cannot read private webhook secret")
	}
	// Use no ambient proxy or credentials for the GitHub App.
	transport := &http.Transport{}
	provider, err := github.New(github.Config{
		AppID: cfg.GitHubAppID, PrivateKeyPEM: key, WebhookSecret: []byte(secret), Transport: transport,
	})
	if err != nil {
		return zero, fmt.Errorf("cannot initialize staging GitHub App")
	}
	app := contract.App{
		Slug: "notes", Repository: cfg.Repository,
		StagingURL: "https://" + cfg.AppHost, TargetSystem: cfg.TargetSystem,
	}
	artifactDir := filepath.Join(cfg.StateDir, "artifacts")
	builder, err := build.NewLinux(build.LinuxConfig{
		Repo: app.Repository, TargetSystem: app.TargetSystem, ArtifactDir: artifactDir,
		Launcher: cfg.BuilderLauncher, MaxExportBytes: 128 << 20,
	})
	if err != nil {
		return zero, fmt.Errorf("cannot initialize Linux guest builder: %w", err)
	}
	root := filepath.Join(cfg.StateDir, "runtime")
	if err := makeStateDirectory(root); err != nil {
		return zero, err
	}
	hostConfig := linuxhost.Config{Root: root, ArtifactDir: artifactDir, App: app, Launcher: cfg.RuntimeLauncher}
	if cfg.GuestVolumeID != "" {
		hostConfig.VolumeID = cfg.GuestVolumeID
		hostConfig.Driver = linuxhost.NewSupervisorDriver("/run/yesi-runtime/control.sock")
	}
	host, err := linuxhost.Open(hostConfig)
	if err != nil {
		return zero, fmt.Errorf("cannot initialize Linux guest host: %w", err)
	}
	db, err := statedb.Open(filepath.Join(cfg.StateDir, "control.db"))
	if err != nil {
		_ = host.Close()
		return zero, fmt.Errorf("cannot open the private control database")
	}
	closeAll := func() {
		_ = db.Close()
		_ = host.Close()
		transport.CloseIdleConnections()
	}
	controller, err := control.NewStaging(db, provider, builder, host, app)
	if err != nil {
		closeAll()
		return zero, err
	}
	return linuxComponents{provider: provider, controller: controller, host: host, close: closeAll}, nil
}
