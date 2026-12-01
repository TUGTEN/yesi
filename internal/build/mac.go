// Package build provides the explicitly trusted local fixture builder, not a sandbox.
package build

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/yesi-dev/yesi/internal/contract"
)

// Mac builds only explicitly reviewed source snapshots for one repository.
// The artifact directory must be private to the operator, not writable by sources.
type Mac struct {
	repo     contract.Repository
	approved map[string]bool
	dir      string
}

var _ contract.Builder = (*Mac)(nil)

func NewMac(repo contract.Repository, approved []string, artifactDir string) (*Mac, error) {
	if repo.ID <= 0 || repo.InstallationID <= 0 || !contract.ValidRepoName(repo.Name) || len(approved) == 0 || !filepath.IsAbs(artifactDir) {
		return nil, errors.New("invalid fixture builder configuration")
	}
	m := &Mac{repo: repo, approved: map[string]bool{}, dir: filepath.Clean(artifactDir)}
	for _, d := range approved {
		if !contract.ValidDigest(d) {
			return nil, errors.New("invalid approved digest")
		}
		m.approved[d] = true
	}
	if err := os.MkdirAll(m.dir, 0700); err != nil {
		return nil, err
	}
	return m, nil
}

// TreeDigest hashes sorted regular file paths, executable bits, lengths and bytes.
// Symlinks, special files, and Git metadata are rejected.
func TreeDigest(dir string) (string, error) { return tree(dir, "") }
func tree(dir, copyTo string) (string, error) {
	h := sha256.New()
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if d.Name() == ".git" {
			return errors.New("git metadata forbidden")
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			if copyTo != "" {
				return os.MkdirAll(filepath.Join(copyTo, rel), 0700)
			}
			return nil
		}
		if !info.Mode().IsRegular() {
			return errors.New("non-regular source file")
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		name := filepath.ToSlash(rel)
		fmt.Fprintf(h, "%d:%s:%d:", len(name), name, info.Mode().Perm()&0111)
		binary.Write(h, binary.BigEndian, uint64(info.Size()))
		var w io.Writer = h
		var out *os.File
		if copyTo != "" {
			out, err = os.OpenFile(filepath.Join(copyTo, rel), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600|info.Mode().Perm()&0111)
			if err != nil {
				return err
			}
			defer out.Close()
			w = io.MultiWriter(h, out)
		}
		n, err := io.Copy(w, f)
		if err != nil {
			return err
		}
		if n != info.Size() {
			return errors.New("source changed while reading")
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}
func fileDigest(path string) (string, error) {
	f, e := os.Open(path)
	if e != nil {
		return "", e
	}
	defer f.Close()
	h := sha256.New()
	if _, e = io.Copy(h, f); e != nil {
		return "", e
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}
func (m *Mac) Build(ctx context.Context, req contract.BuildRequest, log contract.Log) (contract.Artifact, error) {
	var zero contract.Artifact
	if runtime.GOOS != "darwin" || req.App.Repository != m.repo || req.Revision.Repository != m.repo || !contract.ValidCommit(req.Revision.Commit) || !(runtime.GOARCH == "arm64" && req.App.TargetSystem == "aarch64-darwin") && !(runtime.GOARCH == "amd64" && req.App.TargetSystem == "x86_64-darwin") {
		return zero, errors.New("fixture identity or target rejected")
	}
	tmp, err := os.MkdirTemp("", "yesi-fixture-")
	if err != nil {
		return zero, err
	}
	defer os.RemoveAll(tmp)
	src := filepath.Join(tmp, "src")
	if err = os.Mkdir(src, 0700); err != nil {
		return zero, err
	}
	digest, err := tree(req.SourceDir, src)
	if err != nil {
		return zero, err
	}
	if !m.approved[digest] {
		return zero, errors.New("unapproved fixture source digest")
	}
	lock, err := fileDigest(filepath.Join(src, "flake.lock"))
	if err != nil {
		return zero, err
	}
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + tmp, "TMPDIR=" + tmp, "GOCACHE=" + filepath.Join(tmp, "cache"), "GOMODCACHE=" + filepath.Join(tmp, "modcache"), "GOPROXY=off", "GOSUMDB=off", "GOTOOLCHAIN=local", "GOFLAGS=-mod=vendor", "CGO_ENABLED=1"}
	run := func(args ...string) error {
		c := exec.CommandContext(ctx, "go", args...)
		c.Dir = src
		c.Env = env
		out, e := c.CombinedOutput()
		if len(out) > 8192 {
			out = out[:8192]
		}
		if log != nil && len(out) > 0 {
			log(strings.ToValidUTF8(string(out), "?"))
		}
		return e
	}
	if err = run("test", "./..."); err != nil {
		return zero, fmt.Errorf("fixture tests failed: %w", err)
	}
	binaryPath := filepath.Join(tmp, "notes")
	if err = run("build", "-trimpath", "-buildvcs=false", "-o", binaryPath, "./cmd/notes"); err != nil {
		return zero, fmt.Errorf("fixture build failed: %w", err)
	}
	sum, err := fileDigest(binaryPath)
	if err != nil {
		return zero, err
	}
	dest := filepath.Join(m.dir, strings.TrimPrefix(sum, "sha256:"))
	data, err := os.ReadFile(binaryPath)
	if err != nil {
		return zero, err
	}
	f, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0500)
	if os.IsExist(err) {
		existing, e := fileDigest(dest)
		if e != nil || existing != sum {
			return zero, errors.New("artifact collision")
		}
	} else if err != nil {
		return zero, err
	} else {
		_, err = f.Write(data)
		if err == nil {
			err = f.Sync()
		}
		closeErr := f.Close()
		if err == nil {
			err = closeErr
		}
		if err != nil {
			os.Remove(dest)
			return zero, err
		}
	}
	return contract.Artifact{Location: dest, Manifest: contract.ArtifactManifest{Version: 1, RepoID: m.repo.ID, Commit: req.Revision.Commit, TargetSystem: req.App.TargetSystem, LockDigest: lock, Digest: sum, Entrypoint: "bin/notes", Class: contract.DevFixture, TestsPassed: true, BuiltAt: time.Now().UTC()}}, nil
}
func (m *Mac) Available(ctx context.Context, a contract.Artifact) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if a.Manifest.Version != 1 || a.Manifest.Class != contract.DevFixture || a.Manifest.RepoID != m.repo.ID || !a.Manifest.TestsPassed || !contract.ValidDigest(a.Manifest.Digest) || a.Location != filepath.Join(m.dir, strings.TrimPrefix(a.Manifest.Digest, "sha256:")) {
		return false, nil
	}
	info, err := os.Lstat(a.Location)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, nil
	}
	sum, err := fileDigest(a.Location)
	return sum == a.Manifest.Digest, err
}
