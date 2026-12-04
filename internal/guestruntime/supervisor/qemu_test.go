package supervisor

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// fdsetOption returns the value of every -add-fd the supervisor adds, keyed by
// its "fd"/"set"/"opaque" fields.
func fdsetOption(t *testing.T, args []string) []map[string]string {
	t.Helper()
	var entries []map[string]string
	for i, arg := range args {
		if arg != "-add-fd" {
			continue
		}
		if i+1 >= len(args) {
			t.Fatalf("-add-fd without a value")
		}
		entry := map[string]string{}
		for _, field := range strings.Split(args[i+1], ",") {
			name, value, ok := strings.Cut(field, "=")
			if !ok {
				t.Fatalf("-add-fd field %q is not key=value", field)
			}
			entry[name] = value
		}
		entries = append(entries, entry)
	}
	return entries
}

func driveOption(t *testing.T, args []string) string {
	t.Helper()
	for i, arg := range args {
		if arg == "-drive" && i+1 < len(args) {
			return args[i+1]
		}
	}
	t.Fatalf("the runner arguments carry no -drive")
	return ""
}

// QEMU resolves /dev/fdset/N by matching the requesting access mode against the
// descriptors in the set, and its block layer opens the image read-only before
// reopening it read-write. A set holding only the supervisor's read-write
// descriptor is refused at launch, so both modes must be advertised.
func TestRunnerArgsAdvertiseBothDiskAccessModes(t *testing.T) {
	vm := newQEMU(Config{}, imageMeta{}, nil, "/state/handoff", "/state/agent.sock", "/state/tmp")
	args := vm.runnerArgs()

	entries := fdsetOption(t, args)
	if len(entries) != 2 {
		t.Fatalf("got %d -add-fd arguments, want the read-write and read-only descriptors", len(entries))
	}
	fds := map[string]bool{}
	for _, entry := range entries {
		if entry["set"] != "1" {
			t.Fatalf("-add-fd set = %q, want one set", entry["set"])
		}
		if entry["opaque"] == "" {
			t.Fatalf("-add-fd has no opaque description")
		}
		if strings.Contains(entry["opaque"], "/") {
			t.Fatalf("-add-fd opaque %q leaks a path", entry["opaque"])
		}
		fds[entry["fd"]] = true
	}
	if !fds["3"] || !fds["4"] {
		t.Fatalf("-add-fd fds = %v, want 3 and 4", fds)
	}

	// os/exec numbers ExtraFiles from 3, so the advertised descriptors are the
	// supervisor's read-write disk and the read-only descriptor next to it.
	if diskReadWriteFD != 3 || diskReadOnlyFD != 4 {
		t.Fatalf("inherited fd numbers are %d/%d, want 3/4", diskReadWriteFD, diskReadOnlyFD)
	}
	if drive := driveOption(t, args); drive != "file=/dev/fdset/1,format=raw,if=none,id=yesiapp" {
		t.Fatalf("drive = %q, want the fdset-backed app disk", drive)
	}
}

// diskDescriptors binds the read-only descriptor QEMU needs to the same file the
// supervisor already opened for writing.
func TestDiskDescriptorsPairOneFileWithBothAccessModes(t *testing.T) {
	dir := realTempDir(t)
	path := filepath.Join(dir, "volume.img")
	if err := os.WriteFile(path, []byte("volume"), 0600); err != nil {
		t.Fatal(err)
	}
	disk, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer disk.Close()

	descriptors, err := diskDescriptors(Config{Disk: path}, disk)
	if err != nil {
		t.Fatalf("disk descriptors: %v", err)
	}
	if len(descriptors) != 2 {
		t.Fatalf("got %d descriptors, want the read-write and read-only pair", len(descriptors))
	}
	defer descriptors[1].Close()
	if descriptors[0] != disk {
		t.Fatalf("first descriptor is not the supervisor's read-write disk")
	}
	writable, err := disk.Stat()
	if err != nil {
		t.Fatal(err)
	}
	readOnly, err := descriptors[1].Stat()
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(writable, readOnly) {
		t.Fatalf("the read-only descriptor is not the bound disk")
	}
	if _, err := descriptors[1].Write([]byte("x")); err == nil {
		t.Fatalf("the second descriptor is not read-only")
	}
	if _, err := descriptors[0].WriteAt([]byte("x"), 0); err != nil {
		t.Fatalf("the supervisor's disk handle is not writable: %v", err)
	}
}

// A path replaced between the supervisor's verified open and the guest launch
// must fail the boot instead of handing QEMU a different file.
func TestDiskDescriptorsRefuseAReplacedPath(t *testing.T) {
	dir := realTempDir(t)
	bound := filepath.Join(dir, "volume.img")
	replacement := filepath.Join(dir, "replacement.img")
	for _, path := range []string{bound, replacement} {
		if err := os.WriteFile(path, []byte("volume"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	disk, err := os.OpenFile(bound, os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer disk.Close()

	if _, err := diskDescriptors(Config{Disk: replacement}, disk); err == nil {
		t.Fatalf("a replaced app disk path was accepted")
	}
}
