package agent

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// An unexpected file on the retained volume must neither block opening a FIFO
// nor let a valid JSON prefix conceal a second receipt.
func TestReadReceiptRejectsSpecialAndTrailing(t *testing.T) {
	dir := t.TempDir()
	pipe := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(pipe, 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "receipt.json")
	if err := os.WriteFile(path, []byte(`{} {}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{pipe, path} {
		if _, _, err := readReceipt(bad); err == nil {
			t.Errorf("accepted %s", filepath.Base(bad))
		}
	}
}
