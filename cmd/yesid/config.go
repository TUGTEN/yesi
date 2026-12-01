package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/transport"
)

const (
	hookHost   = "yesi-dev-hooks.0kv.in"
	appHost    = "yesi-dev-notes.0kv.in"
	hookListen = "127.0.0.1:18080"
	appListen  = "127.0.0.1:18081"
)

type devConfig struct {
	StateDir              string              `json:"state_dir"`
	GitHubAppID           int64               `json:"github_app_id"`
	Repository            contract.Repository `json:"repository"`
	GitHubPrivateKeyFile  string              `json:"github_private_key_file"`
	WebhookSecretFile     string              `json:"webhook_secret_file"`
	FixturePasswordFile   string              `json:"fixture_password_file"`
	ApprovedSourceDigests []string            `json:"approved_source_digests"`
}

func loadConfig(path string) (devConfig, error) {
	var cfg devConfig
	b, err := readPrivateFile(path, 32<<10)
	if err != nil {
		return cfg, fmt.Errorf("config must be an absolute path to a private regular file")
	}
	if err := transport.Decode(bytes.NewReader(b), 32<<10, &cfg); err != nil {
		return cfg, fmt.Errorf("invalid dev configuration JSON")
	}
	if cfg.GitHubAppID <= 0 || cfg.Repository.ID <= 0 || cfg.Repository.InstallationID <= 0 ||
		!contract.ValidRepoName(cfg.Repository.Name) || !filepath.IsAbs(cfg.StateDir) ||
		!filepath.IsAbs(cfg.GitHubPrivateKeyFile) || !filepath.IsAbs(cfg.WebhookSecretFile) ||
		!filepath.IsAbs(cfg.FixturePasswordFile) {
		return cfg, fmt.Errorf("dev configuration requires GitHub IDs, repository name and absolute state/credential paths")
	}
	if len(cfg.ApprovedSourceDigests) < 1 || len(cfg.ApprovedSourceDigests) > 64 {
		return cfg, fmt.Errorf("dev configuration requires 1–64 explicitly reviewed source digests")
	}
	for _, digest := range cfg.ApprovedSourceDigests {
		if !contract.ValidDigest(digest) {
			return cfg, fmt.Errorf("dev source approval requires a sha256 digest")
		}
	}
	if len(filepath.Join(cfg.StateDir, "observer.sock")) >= 104 {
		return cfg, fmt.Errorf("state path is too long for local control sockets")
	}
	return cfg, nil
}

func readPrivateFile(path string, limit int64) ([]byte, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("private path must be absolute")
	}
	before, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() || before.Mode().Perm()&0077 != 0 || before.Size() > limit {
		return nil, fmt.Errorf("invalid private file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	after, err := f.Stat()
	if err != nil || !os.SameFile(before, after) {
		return nil, fmt.Errorf("private file changed")
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(b) == 0 || int64(len(b)) > limit {
		return nil, fmt.Errorf("invalid private file size")
	}
	return b, nil
}

func readSecretLine(path string) (string, error) {
	b, err := readPrivateFile(path, 1024)
	if err != nil {
		return "", err
	}
	value := strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
	if len(value) < 24 || strings.ContainsAny(value, "\x00\r\n") {
		return "", fmt.Errorf("secret must be one line of at least 24 bytes")
	}
	return value, nil
}

func makeStateDirectory(path string) error {
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("state directory must be private and must not be a symlink")
	}
	return nil
}
