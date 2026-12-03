// Package supervisor implements the packaged, private yesi runtime supervisor.
// It owns the single QEMU guest and the operator-authorized app disk for one
// app/environment, and exposes only the typed guestruntime protocol on a
// private unix socket. It never initializes a volume and never accepts host
// commands or paths from callers.
package supervisor

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/guestruntime"
)

type Config struct {
	Version            int                  `json:"version"`
	StateDir           string               `json:"state_dir"`
	Socket             string               `json:"socket"`
	Image              string               `json:"image"`
	Disk               string               `json:"disk"`
	VolumeID           string               `json:"volume_id"`
	ArtifactDir        string               `json:"artifact_dir"`
	App                string               `json:"app"`
	Env                contract.Environment `json:"env"`
	RepositoryID       int64                `json:"repository_id"`
	TargetSystem       string               `json:"target_system"`
	AppEnvironmentFile string               `json:"app_environment_file,omitempty"`
	Limits             Limits               `json:"limits"`
}

type Limits struct {
	Cores                   int   `json:"cores"`
	MemoryMiB               int   `json:"memory_mib"`
	MaxDiskBytes            int64 `json:"max_disk_bytes"`
	MaxExportBytes          int64 `json:"max_export_bytes"`
	MaxForwardResponseBytes int64 `json:"max_forward_response_bytes"`
	BootTimeoutSeconds      int   `json:"boot_timeout_seconds"`
	OperationTimeoutSeconds int   `json:"operation_timeout_seconds"`
	ForwardTimeoutSeconds   int   `json:"forward_timeout_seconds"`
}

const (
	configFileLimit = 32 << 10
	imageFileLimit  = 16 << 10
	// runnerName is the pinned NixOS QEMU runner inside the image directory.
	runnerName = "run-yesi-runtime-vm"
)

// LoadConfig reads a host-owned policy file. The packaged unit passes a
// LoadCredential path (read-only, 0400, outside the Nix store); any private
// regular file with the same restrictions is accepted.
func LoadConfig(path string) (Config, error) {
	var cfg Config
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || inStore(path) {
		return cfg, fmt.Errorf("runtime config must be a clean absolute path outside the Nix store")
	}
	b, err := readPrivateFile(path, configFileLimit)
	if err != nil {
		return cfg, fmt.Errorf("runtime config: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(b))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		return cfg, fmt.Errorf("invalid runtime configuration")
	}
	if decoder.More() {
		return cfg, fmt.Errorf("invalid runtime configuration")
	}
	if err := cfg.validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func (c *Config) validate() error {
	if c.Version != guestruntime.ProtocolVersion {
		return fmt.Errorf("unsupported runtime configuration version")
	}
	for _, p := range []string{c.StateDir, c.Socket, c.Image, c.Disk, c.ArtifactDir} {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p {
			return fmt.Errorf("runtime paths must be clean absolute paths")
		}
	}
	if len(c.Socket) >= 104 {
		return fmt.Errorf("runtime socket path is too long")
	}
	if !guestruntime.ValidVolumeID(c.VolumeID) {
		return fmt.Errorf("runtime volume identity must be a lowercase UUID")
	}
	if !contract.ValidSlug(c.App) || c.Env != contract.Staging || c.RepositoryID <= 0 {
		return fmt.Errorf("runtime must bind one authorized staging app")
	}
	if c.TargetSystem != "x86_64-linux" && c.TargetSystem != "aarch64-linux" {
		return fmt.Errorf("unsupported Linux target")
	}
	// The packaged supervisor only runs on Linux. Unit tests exercise the policy
	// on a developer host, so the native-architecture check is skipped there.
	if runtime.GOOS == "linux" {
		native := map[string]string{"arm64": "aarch64-linux", "amd64": "x86_64-linux"}[runtime.GOARCH]
		if native == "" || c.TargetSystem != native {
			return fmt.Errorf("guest runtime requires a native Linux target")
		}
	}
	if c.AppEnvironmentFile != "" {
		if !filepath.IsAbs(c.AppEnvironmentFile) || filepath.Clean(c.AppEnvironmentFile) != c.AppEnvironmentFile || inStore(c.AppEnvironmentFile) {
			return fmt.Errorf("app environment file must be a private path outside the Nix store")
		}
	}
	l := c.Limits
	if l.Cores < 1 || l.Cores > 64 || l.MemoryMiB < 128 || l.MemoryMiB > 65536 {
		return fmt.Errorf("runtime CPU or memory limit rejected")
	}
	if l.MaxDiskBytes < 1<<20 || l.MaxDiskBytes > 1<<40 {
		return fmt.Errorf("runtime disk limit rejected")
	}
	if l.MaxExportBytes < 1 || l.MaxExportBytes > guestruntime.MaxExportBytes {
		return fmt.Errorf("runtime export limit rejected")
	}
	if l.MaxForwardResponseBytes == 0 {
		l.MaxForwardResponseBytes = 256 << 10
	}
	if l.MaxForwardResponseBytes < 1 || l.MaxForwardResponseBytes > guestruntime.MaxForwardBytes {
		return fmt.Errorf("runtime forward limit rejected")
	}
	if l.BootTimeoutSeconds == 0 {
		l.BootTimeoutSeconds = 180
	}
	if l.OperationTimeoutSeconds == 0 {
		l.OperationTimeoutSeconds = 360
	}
	if l.ForwardTimeoutSeconds == 0 {
		l.ForwardTimeoutSeconds = 15
	}
	if l.BootTimeoutSeconds < 30 || l.BootTimeoutSeconds > 900 ||
		l.OperationTimeoutSeconds < 30 || l.OperationTimeoutSeconds > 1800 ||
		l.ForwardTimeoutSeconds < 1 || l.ForwardTimeoutSeconds > 60 {
		return fmt.Errorf("runtime timeout rejected")
	}
	c.Limits = l
	return nil
}

// imageMeta is the pinned image's self-description. Cores and memory must equal
// the operator ceiling: the supervisor refuses a guest built larger than the
// policy it was asked to enforce.
type imageMeta struct {
	Version       int    `json:"version"`
	System        string `json:"system"`
	Cores         int    `json:"cores"`
	MemoryMiB     int    `json:"memory_mib"`
	SystemDiskMiB int    `json:"system_disk_mib"`
	VolumeMount   string `json:"volume_mount"`
	Agent         string `json:"agent"`
	AgentVersion  int    `json:"agent_version"`
}

func loadImage(dir string, limits Limits) (imageMeta, error) {
	var meta imageMeta
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return meta, fmt.Errorf("runtime image directory is unavailable")
	}
	target, err := filepath.EvalSymlinks(dir)
	if err != nil || target != filepath.Clean(dir) {
		return meta, fmt.Errorf("runtime image directory must not contain symlinks")
	}
	b, err := os.ReadFile(filepath.Join(dir, "image.json"))
	if err != nil || len(b) == 0 || len(b) > imageFileLimit {
		return meta, fmt.Errorf("runtime image metadata is unavailable")
	}
	decoder := json.NewDecoder(bytes.NewReader(b))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&meta); err != nil {
		return meta, fmt.Errorf("invalid runtime image metadata")
	}
	if meta.Version != 1 || meta.Cores != limits.Cores || meta.MemoryMiB != limits.MemoryMiB ||
		meta.SystemDiskMiB < 512 || meta.VolumeMount != guestruntime.GuestVolumeMount ||
		meta.Agent != guestruntime.GuestAgentPath || meta.AgentVersion != guestruntime.GuestAgentVersion {
		return meta, fmt.Errorf("runtime image does not match the operator limits or agent contract")
	}
	runner := filepath.Join(dir, "bin", runnerName)
	runnerInfo, err := os.Stat(runner)
	if err != nil || !runnerInfo.Mode().IsRegular() || runnerInfo.Mode().Perm()&0111 == 0 || runnerInfo.Mode().Perm()&0022 != 0 {
		return meta, fmt.Errorf("runtime image runner is not a pinned executable")
	}
	return meta, nil
}

// loadEnvironment reads the optional LoadCredential-provided fixture keys. The
// guest agent supplies DATA_DIR, LISTEN_ADDR, YESI_COMMIT and YESI_APP_ENTRY.
func loadEnvironment(path string) ([]string, error) {
	if path == "" {
		return nil, nil
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("app environment: %w", err)
	}
	if info.Mode().IsRegular() && info.Size() == 0 {
		return nil, nil
	}
	b, err := readPrivateFile(path, guestruntime.MaxEnvironmentBytes+1)
	if err != nil {
		return nil, fmt.Errorf("app environment: %w", err)
	}
	var entries []string
	for _, line := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n") {
		if line == "" {
			continue
		}
		entries = append(entries, line)
	}
	if err := guestruntime.ValidateEnvironment(entries); err != nil {
		return nil, err
	}
	return entries, nil
}

func readPrivateFile(path string, max int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() <= 0 || info.Size() > max {
		return nil, fmt.Errorf("expected a private regular file of at most %d bytes", max)
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && int(stat.Uid) != 0 && int(stat.Uid) != os.Geteuid() {
		return nil, fmt.Errorf("file must be owned by root or the runtime user")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b := make([]byte, info.Size())
	if _, err := io.ReadFull(f, b); err != nil {
		return nil, err
	}
	return b, nil
}

func inStore(path string) bool {
	clean := filepath.Clean(path)
	return clean == "/nix/store" || strings.HasPrefix(clean, "/nix/store/")
}
