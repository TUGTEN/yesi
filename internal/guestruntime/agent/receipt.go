package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/yesi-dev/yesi/internal/contract"
)

// binding is the receipt without its lifecycle phase, so a running writer can
// be compared with the activation that started it.
func binding(r contract.Receipt) contract.Receipt {
	r.Phase = ""
	return r
}

// maxReceiptBytes bounds the recorded receipt file and its decoded document.
const maxReceiptBytes = 8 << 10

// readReceipt reads one recorded receipt without following a symlink and
// without reading an unbounded file: the file must be a regular file inside the
// mounted volume, and the read is capped by maxReceiptBytes.
func readReceipt(path string) (contract.Receipt, bool, error) {
	var receipt contract.Receipt
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return receipt, false, nil
		}
		return receipt, false, fmt.Errorf("recorded receipt is unavailable")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxReceiptBytes {
		return receipt, false, fmt.Errorf("recorded receipt is not a bounded regular file")
	}
	b, err := io.ReadAll(io.LimitReader(f, maxReceiptBytes+1))
	if err != nil {
		return receipt, false, fmt.Errorf("recorded receipt is unavailable")
	}
	if len(b) > maxReceiptBytes {
		return receipt, false, fmt.Errorf("recorded receipt is too large")
	}
	decoder := json.NewDecoder(bytes.NewReader(b))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&receipt); err != nil || decoder.Decode(new(any)) != io.EOF {
		return receipt, false, fmt.Errorf("recorded receipt is corrupt")
	}
	return receipt, true, nil
}

// writeReceipt persists a receipt atomically inside the mounted volume.
func writeReceipt(dir, name string, receipt contract.Receipt) error {
	b, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(dir, name), b)
}

// writeFileAtomic replaces a private runtime file without exposing a partial
// value to a concurrent reader.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".write-")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	return syncDir(dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func (a *Agent) currentReceipt() (contract.Receipt, bool, error) {
	receiptPath, candidatePath := a.statePaths()
	if candidate, exists, err := readReceipt(candidatePath); err != nil || exists {
		return candidate, exists, err
	}
	return readReceipt(receiptPath)
}
