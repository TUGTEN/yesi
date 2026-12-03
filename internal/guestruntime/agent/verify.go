package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/yesi-dev/yesi/internal/guestruntime"
)

// verifyExport hashes and imports the same bytes: the handoff export is copied
// once into a guest-private file while its digest is computed, and
// nix-store --import reads only that private copy. It then verifies every
// imported path and requires the declared entrypoint to be a real executable
// reached from the declared root without any symlink component.
func (a *Agent) verifyExport(ctx context.Context, path string, job guestruntime.Job) error {
	private, digest, err := a.stageExport(path, job.MaxExportBytes)
	if err != nil {
		return err
	}
	defer os.Remove(private)
	if digest != job.Digest {
		return fmt.Errorf("export digest does not match the activation")
	}
	export, err := os.Open(private)
	if err != nil {
		return fmt.Errorf("verified export could not be reopened")
	}
	defer export.Close()
	var imported strings.Builder
	if err := a.run.Run(ctx, tool("nix-store"), []string{"--import"}, export, &imported); err != nil {
		return fmt.Errorf("export could not be imported")
	}
	found := false
	for _, line := range strings.Split(imported.String(), "\n") {
		if line == job.Root {
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("imported closure does not contain the declared root")
	}
	requisites, err := a.run.Output(ctx, tool("nix-store"), "--query", "--requisites", job.Root)
	if err != nil {
		return fmt.Errorf("closure could not be queried")
	}
	paths := strings.Fields(strings.TrimSpace(string(requisites)))
	if len(paths) == 0 || len(paths) > maxClosure {
		return fmt.Errorf("closure size rejected")
	}
	total := 0
	for _, p := range paths {
		if !guestruntime.ValidStoreRoot(p) {
			return fmt.Errorf("closure contains an invalid store path")
		}
		total += len(p)
	}
	if total > 1<<20 {
		return fmt.Errorf("closure path list is too large")
	}
	verify := append([]string{"--verify-path"}, paths...)
	if err := a.run.Run(ctx, tool("nix-store"), verify, nil, nil); err != nil {
		return fmt.Errorf("closure failed store verification")
	}
	return checkEntrypoint(job.Root, job.Entrypoint)
}

// stageExport copies the bounded handoff export into a root-only file under the
// guest state directory and hashes the bytes it writes, so the digest describes
// exactly the bytes that are later imported. The caller removes the returned
// path.
func (a *Agent) stageExport(path string, max int64) (string, string, error) {
	source, err := os.Open(path)
	if err != nil {
		return "", "", fmt.Errorf("export is missing or exceeds the activation limit")
	}
	defer source.Close()
	info, err := source.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > max {
		return "", "", fmt.Errorf("export is missing or exceeds the activation limit")
	}
	private, err := os.CreateTemp(a.StateDir, "yesi-export-")
	if err != nil {
		return "", "", fmt.Errorf("export could not be staged for verification")
	}
	name := private.Name()
	failed := func(reason error) (string, string, error) {
		private.Close()
		os.Remove(name)
		return "", "", reason
	}
	digest := sha256.New()
	n, err := io.Copy(io.MultiWriter(private, digest), io.LimitReader(source, max+1))
	if err != nil {
		return failed(fmt.Errorf("export could not be staged for verification"))
	}
	switch {
	case n > max:
		return failed(fmt.Errorf("export exceeds the activation limit"))
	case n == 0:
		return failed(fmt.Errorf("export is empty"))
	}
	if err := private.Sync(); err != nil {
		return failed(fmt.Errorf("export could not be staged for verification"))
	}
	if err := private.Close(); err != nil {
		os.Remove(name)
		return "", "", fmt.Errorf("export could not be staged for verification")
	}
	return name, "sha256:" + hex.EncodeToString(digest.Sum(nil)), nil
}

// checkEntrypoint requires the declared root to be a real directory and the
// entrypoint a regular executable file reached from it without following any
// symlink.
func checkEntrypoint(root, entry string) error {
	rootInfo, err := os.Lstat(root)
	if err != nil || rootInfo.Mode()&os.ModeSymlink != 0 || !rootInfo.IsDir() {
		return fmt.Errorf("entrypoint is not an executable inside the declared root")
	}
	info, err := statWithinRoot(root, entry)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return fmt.Errorf("entrypoint is not an executable inside the declared root")
	}
	return nil
}

// statWithinRoot walks root/rel one component at a time, rejecting any symlink
// component or non-directory parent, and returns the leaf information only when
// the constructed path stays below root.
func statWithinRoot(root, rel string) (os.FileInfo, error) {
	clean := filepath.Clean(rel)
	if !filepath.IsAbs(root) || clean != rel || clean == "." || filepath.IsAbs(clean) ||
		clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return nil, fmt.Errorf("path is not a clean relative path inside the root")
	}
	path := root
	parts := strings.Split(clean, string(filepath.Separator))
	for i, part := range parts {
		path = filepath.Join(path, part)
		if i == len(parts)-1 && !strings.HasPrefix(path, root+string(filepath.Separator)) {
			return nil, fmt.Errorf("path escaped the root")
		}
		info, err := os.Lstat(path)
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("path component is a symlink")
		}
		if i < len(parts)-1 {
			if !info.IsDir() {
				return nil, fmt.Errorf("path component is not a directory")
			}
			continue
		}
		return info, nil
	}
	return nil, fmt.Errorf("path is empty")
}
