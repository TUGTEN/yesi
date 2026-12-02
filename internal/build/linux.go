package build

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/yesi-dev/yesi/internal/contract"
)

// GuestRunner must run the locked build and checks in a disposable isolated guest.
// It writes a Nix closure export to ExportPath and returns its root and entrypoint.
// It must terminate and clean up the guest before returning, including on cancellation.
type GuestRunner interface {
	Run(context.Context, GuestJob) (GuestResult, error)
}
type GuestJob struct {
	SourceDir, ExportPath, TargetSystem string
	MaxExportBytes                      int64
}
type GuestResult struct{ Root, Entrypoint string }
type LinuxConfig struct {
	Repo                                contract.Repository
	TargetSystem, ArtifactDir, Launcher string
	Runner                              GuestRunner
	MaxSourceBytes, MaxExportBytes      int64
	Timeout                             time.Duration
}
type Linux struct {
	c         LinuxConfig
	buildSlot chan struct{}
}

var _ contract.Builder = (*Linux)(nil)
var storeRoot = regexp.MustCompile(`^/nix/store/[0-9abcdfghijklmnpqrsvwxyz]{32}-[A-Za-z0-9+._?=-]+$`)
var entryName = regexp.MustCompile(`^bin/[A-Za-z0-9][A-Za-z0-9._+-]*$`)

// LinuxExportLimit is the maximum transfer size accepted by either adapter.
const LinuxExportLimit int64 = 128 << 20

func validLinuxTarget(target string) bool {
	return target == "x86_64-linux" || target == "aarch64-linux"
}

// NewLinux accepts only an operator-pinned launcher or a trusted typed runner.
func NewLinux(c LinuxConfig) (*Linux, error) {
	if c.Repo.ID <= 0 || c.Repo.InstallationID <= 0 || !contract.ValidRepoName(c.Repo.Name) || !filepath.IsAbs(c.ArtifactDir) || (c.Runner == nil && !filepath.IsAbs(c.Launcher)) || (c.Runner != nil && c.Launcher != "") {
		return nil, errors.New("invalid linux builder configuration")
	}
	if c.MaxSourceBytes == 0 {
		c.MaxSourceBytes = 256 << 20
	}
	if !validLinuxTarget(c.TargetSystem) {
		return nil, errors.New("invalid Linux target")
	}
	if c.MaxExportBytes == 0 {
		c.MaxExportBytes = LinuxExportLimit
	}
	if c.Timeout == 0 {
		c.Timeout = 30 * time.Minute
	}
	if c.MaxSourceBytes < 1 || c.MaxExportBytes < 1 || c.MaxExportBytes > LinuxExportLimit || c.Timeout < 0 {
		return nil, errors.New("invalid limits")
	}
	c.ArtifactDir = filepath.Clean(c.ArtifactDir)
	if err := os.MkdirAll(c.ArtifactDir, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(c.ArtifactDir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("artifact directory must be private")
	}
	if c.Runner == nil {
		c.Runner = executableRunner(c.Launcher)
	}
	return &Linux{c: c, buildSlot: make(chan struct{}, 1)}, nil
}

type executableRunner string

func (e executableRunner) Run(ctx context.Context, job GuestJob) (GuestResult, error) {
	// Protocol: JSON job on stdin, JSON result on stdout; no inherited environment.
	b, _ := json.Marshal(job)
	cmd := exec.CommandContext(ctx, string(e))
	cmd.Env = []string{}
	cmd.Stdin = strings.NewReader(string(b))
	out := &boundedOutput{limit: 4096}
	cmd.Stdout = out
	cmd.Stderr = io.Discard
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Run(); err != nil {
		return GuestResult{}, err
	}
	var result GuestResult
	if err := json.Unmarshal(out.buf.Bytes(), &result); err != nil {
		return result, err
	}
	return result, nil
}

func copySource(src, dst string, max int64) error {
	var total int64
	count := 0
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			if !d.IsDir() {
				return errors.New("source is not directory")
			}
			return nil
		}
		count++
		if count > 100000 || d.Name() == ".git" {
			return errors.New("source entries rejected")
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.Mkdir(target, 0700)
		}
		if !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > max-total {
			return errors.New("source size or type rejected")
		}
		total += info.Size()
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		mode := os.FileMode(0600)
		if info.Mode()&0100 != 0 {
			mode = 0700
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		if err != nil {
			return err
		}
		n, err := io.Copy(out, io.LimitReader(in, info.Size()+1))
		closeErr := out.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		if n != info.Size() {
			return errors.New("source changed")
		}
		return nil
	})
}
func boundedDigest(path string, max int64) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > max {
		return "", errors.New("file size or type rejected")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, max+1))
	if err != nil {
		return "", err
	}
	if n != info.Size() || n > max {
		return "", errors.New("file changed or too large")
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}
func (l *Linux) Build(ctx context.Context, req contract.BuildRequest, log contract.Log) (contract.Artifact, error) {
	var zero contract.Artifact
	if req.App.Repository != l.c.Repo || req.Revision.Repository != l.c.Repo || req.App.TargetSystem != l.c.TargetSystem || !contract.ValidCommit(req.Revision.Commit) {
		return zero, errors.New("identity or target rejected")
	}
	ctx, cancel := context.WithTimeout(ctx, l.c.Timeout)
	defer cancel()
	select {
	case l.buildSlot <- struct{}{}:
		defer func() { <-l.buildSlot }()
	case <-ctx.Done():
		return zero, ctx.Err()
	}
	tmp, err := os.MkdirTemp(l.c.ArtifactDir, ".job-")
	if err != nil {
		return zero, err
	}
	defer os.RemoveAll(tmp)
	src := filepath.Join(tmp, "source")
	if err = os.Mkdir(src, 0700); err != nil {
		return zero, err
	}
	if err = copySource(req.SourceDir, src, l.c.MaxSourceBytes); err != nil {
		return zero, err
	}
	lock, err := boundedDigest(filepath.Join(src, "flake.lock"), l.c.MaxSourceBytes)
	if err != nil {
		return zero, fmt.Errorf("lock: %w", err)
	}
	export := filepath.Join(tmp, "closure")
	result, err := l.c.Runner.Run(ctx, GuestJob{src, export, l.c.TargetSystem, l.c.MaxExportBytes})
	if err != nil {
		return zero, fmt.Errorf("guest build: %w", err)
	}
	if err = ctx.Err(); err != nil {
		return zero, err
	}
	if !storeRoot.MatchString(result.Root) || !entryName.MatchString(result.Entrypoint) {
		return zero, errors.New("guest result rejected")
	}
	sum, err := boundedDigest(export, l.c.MaxExportBytes)
	if err != nil {
		return zero, err
	}
	dest := filepath.Join(l.c.ArtifactDir, strings.TrimPrefix(sum, "sha256:"))
	if err = publishFile(l.c.ArtifactDir, dest, export, 0400, sum); err != nil {
		return zero, err
	}
	root := []byte(result.Root + "\n")
	rootSrc := filepath.Join(tmp, "root")
	if err = os.WriteFile(rootSrc, root, 0600); err != nil {
		return zero, err
	}
	if err = publishFile(l.c.ArtifactDir, dest+".root", rootSrc, 0400, digestBytes(root)); err != nil {
		return zero, err
	}
	manifest := contract.ArtifactManifest{Version: 1, RepoID: l.c.Repo.ID, Commit: req.Revision.Commit, TargetSystem: l.c.TargetSystem, LockDigest: lock, Digest: sum, Entrypoint: result.Entrypoint, Class: contract.LinuxGuest, TestsPassed: true, BuiltAt: time.Now().UTC()}
	record, _ := json.Marshal(struct {
		Manifest contract.ArtifactManifest
		Root     string
	}{manifest, result.Root})
	recordSrc := filepath.Join(tmp, "record")
	if err = os.WriteFile(recordSrc, record, 0600); err != nil {
		return zero, err
	}
	recordPath := filepath.Join(l.c.ArtifactDir, "linux-manifest-"+strings.TrimPrefix(digestBytes(record), "sha256:"))
	if err = publishFile(l.c.ArtifactDir, recordPath, recordSrc, 0400, digestBytes(record)); err != nil {
		return zero, err
	}
	a := contract.Artifact{Location: dest, Manifest: manifest}
	ok, err := l.Available(ctx, a)
	if err != nil {
		return zero, err
	}
	if !ok {
		return zero, errors.New("published artifact rejected")
	}
	return a, nil
}
func (l *Linux) Available(ctx context.Context, a contract.Artifact) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	_, ok := verifyLinuxArtifact(l.c.ArtifactDir, l.c.Repo.ID, l.c.TargetSystem, a, l.c.MaxExportBytes)
	return ok && ctx.Err() == nil, ctx.Err()
}

// VerifyLinuxArtifact checks the exact, immutable export and its private root
// binding at the adapter boundary. It does not parse Nix exports on the host.
func VerifyLinuxArtifact(dir string, app contract.App, a contract.Artifact) (string, bool) {
	return verifyLinuxArtifact(dir, app.Repository.ID, app.TargetSystem, a, LinuxExportLimit)
}

func verifyLinuxArtifact(dir string, repoID int64, target string, a contract.Artifact, max int64) (string, bool) {
	m := a.Manifest
	if !filepath.IsAbs(dir) || repoID <= 0 || !validLinuxTarget(target) || m.Version != contract.ManifestVersion ||
		m.RepoID != repoID || m.TargetSystem != target || m.Class != contract.LinuxGuest || !m.TestsPassed ||
		!contract.ValidCommit(m.Commit) || !contract.ValidDigest(m.LockDigest) || !contract.ValidDigest(m.Digest) ||
		!entryName.MatchString(m.Entrypoint) || a.Location != filepath.Join(dir, strings.TrimPrefix(m.Digest, "sha256:")) {
		return "", false
	}
	if sum, err := publishedDigest(a.Location, max); err != nil || sum != m.Digest {
		return "", false
	}
	rootPath := a.Location + ".root"
	if !immutableFile(rootPath, 256) {
		return "", false
	}
	f, err := os.Open(rootPath)
	if err != nil {
		return "", false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 257))
	root, newline := strings.CutSuffix(string(data), "\n")
	if err != nil || len(data) > 256 || !newline || !storeRoot.MatchString(root) {
		return "", false
	}
	record, _ := json.Marshal(struct {
		Manifest contract.ArtifactManifest
		Root     string
	}{m, root})
	sum := digestBytes(record)
	path := filepath.Join(dir, "linux-manifest-"+strings.TrimPrefix(sum, "sha256:"))
	if got, err := publishedDigest(path, int64(len(record))); err != nil || got != sum {
		return "", false
	}
	return root, true
}

func publishedDigest(path string, max int64) (string, error) {
	if !immutableFile(path, max) {
		return "", errors.New("published file is not immutable or exceeded its bound")
	}
	return boundedDigest(path, max)
}

func immutableFile(path string, max int64) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0222 == 0 && info.Size() > 0 && info.Size() <= max
}
