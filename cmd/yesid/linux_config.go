package main

import (
	"bytes"
	"fmt"
	"net"
	"path/filepath"
	"strings"

	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/transport"
)

// linuxConfig contains host-owned policy and paths, never secret values.
type linuxConfig struct {
	StateDir             string              `json:"state_dir"`
	GitHubAppID          int64               `json:"github_app_id"`
	Repository           contract.Repository `json:"repository"`
	GitHubPrivateKeyFile string              `json:"github_private_key_file"`
	WebhookSecretFile    string              `json:"webhook_secret_file"`
	BuilderLauncher      string              `json:"builder_launcher"`
	RuntimeLauncher      string              `json:"runtime_launcher"`
	TargetSystem         string              `json:"target_system"`
	HookHost             string              `json:"hook_host"`
	AppHost              string              `json:"app_host"`
	HookListen           string              `json:"hook_listen"`
	AppListen            string              `json:"app_listen"`
}

func loadLinuxConfig(path string) (linuxConfig, error) {
	var cfg linuxConfig
	if !runtimeOnlyPath(path) {
		return cfg, fmt.Errorf("config path must be outside the Nix store")
	}
	b, err := readPrivateFile(path, 32<<10)
	if err != nil {
		return cfg, fmt.Errorf("config must be an absolute path to a private regular file")
	}
	if transport.Decode(bytes.NewReader(b), 32<<10, &cfg) != nil {
		return cfg, fmt.Errorf("invalid Linux configuration JSON")
	}
	if cfg.GitHubAppID <= 0 || cfg.Repository.ID <= 0 || cfg.Repository.InstallationID <= 0 || !contract.ValidRepoName(cfg.Repository.Name) {
		return cfg, fmt.Errorf("invalid GitHub repository configuration")
	}
	for _, p := range []string{cfg.StateDir, cfg.GitHubPrivateKeyFile, cfg.WebhookSecretFile, cfg.BuilderLauncher, cfg.RuntimeLauncher} {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p {
			return cfg, fmt.Errorf("Linux paths must be clean absolute paths")
		}
	}
	for _, p := range []string{cfg.GitHubPrivateKeyFile, cfg.WebhookSecretFile} {
		if !runtimeOnlyPath(p) {
			return cfg, fmt.Errorf("credential paths must be outside the Nix store")
		}
	}
	if len(filepath.Join(cfg.StateDir, "observer.sock")) >= 104 {
		return cfg, fmt.Errorf("state path is too long for local control sockets")
	}
	if cfg.TargetSystem != "x86_64-linux" && cfg.TargetSystem != "aarch64-linux" {
		return cfg, fmt.Errorf("unsupported Linux target")
	}
	validHost := func(h string) bool {
		if h == "" || len(h) > 253 || h != strings.ToLower(h) {
			return false
		}
		for _, label := range strings.Split(h, ".") {
			if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
				return false
			}
			for _, c := range label {
				if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
					return false
				}
			}
		}
		return true
	}
	validListen := func(s string) bool {
		h, p, e := net.SplitHostPort(s)
		if e != nil || h != "127.0.0.1" {
			return false
		}
		n, e := net.LookupPort("tcp", p)
		return e == nil && n > 0 && p == fmt.Sprint(n)
	}
	if !validHost(cfg.HookHost) || !validHost(cfg.AppHost) || cfg.HookHost == cfg.AppHost || !validListen(cfg.HookListen) || !validListen(cfg.AppListen) || cfg.HookListen == cfg.AppListen {
		return cfg, fmt.Errorf("invalid explicit loopback routes")
	}
	return cfg, nil
}

func runtimeOnlyPath(path string) bool {
	inStore := func(p string) bool { return p == "/nix/store" || strings.HasPrefix(p, "/nix/store/") }
	if !filepath.IsAbs(path) || inStore(filepath.Clean(path)) {
		return false
	}
	resolved, err := filepath.EvalSymlinks(path)
	// A missing file is reported by the bounded private-file reader.
	return err != nil || !inStore(resolved)
}
