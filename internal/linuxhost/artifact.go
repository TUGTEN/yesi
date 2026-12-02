package linuxhost

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/yesi-dev/yesi/internal/contract"
)

const maxExportSize = 128 << 20

var storeRoot = regexp.MustCompile(`^/nix/store/[0-9abcdfghijklmnpqrsvwxyz]{32}-[A-Za-z0-9+._?=-]+\n$`)
var entrypoint = regexp.MustCompile(`^bin/[A-Za-z0-9+._-]+$`)

func verifyArtifact(cfg Config, a contract.Artifact) error {
	bad := &contract.Problem{Reason: contract.Ineligible, Message: "invalid Linux guest artifact"}
	m := a.Manifest
	if m.Version != contract.ManifestVersion || m.Class != contract.LinuxGuest || !m.TestsPassed || m.RepoID != cfg.App.Repository.ID || m.TargetSystem != cfg.App.TargetSystem || !contract.ValidCommit(m.Commit) || !contract.ValidDigest(m.Digest) || !contract.ValidDigest(m.LockDigest) || (!entrypoint.MatchString(m.Entrypoint) || filepath.Base(m.Entrypoint) == "." || filepath.Base(m.Entrypoint) == "..") || !filepath.IsAbs(a.Location) {
		return bad
	}
	// Resolve every parent as well as the final component and require exact paths.
	resolved, err := filepath.EvalSymlinks(a.Location)
	if err != nil || resolved != filepath.Clean(a.Location) {
		return bad
	}
	rel, err := filepath.Rel(cfg.ArtifactDir, resolved)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return bad
	}
	f, err := os.Open(a.Location)
	if err != nil {
		return bad
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0222 != 0 || info.Size() < 1 || info.Size() > maxExportSize {
		return bad
	}
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(f, maxExportSize+1))
	if err != nil || n != info.Size() || "sha256:"+hex.EncodeToString(hash.Sum(nil)) != m.Digest {
		return bad
	}
	side := a.Location + ".root"
	real, err := filepath.EvalSymlinks(side)
	if err != nil || real != side {
		return bad
	}
	sf, err := os.Open(side)
	if err != nil {
		return bad
	}
	defer sf.Close()
	si, err := sf.Stat()
	if err != nil || !si.Mode().IsRegular() || si.Mode().Perm()&0222 != 0 || si.Size() < 1 || si.Size() > 256 {
		return bad
	}
	root, err := io.ReadAll(io.LimitReader(sf, 257))
	if err != nil || int64(len(root)) != si.Size() || !storeRoot.Match(root) || strings.Contains(string(root), "/../") {
		return bad
	}
	return nil
}
