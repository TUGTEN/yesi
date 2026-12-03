package guestbuild

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/yesi-dev/yesi/internal/build"
)

type testLauncher struct {
	*Launcher
	workDir string
	stderr  *bytes.Buffer
}

func defaultManifest() Manifest {
	return Manifest{
		Version:         manifestVersion,
		TargetSystem:    nativeTarget(),
		Runner:          "run",
		Cores:           2,
		MemoryMiB:       1024,
		DiskMiB:         2048,
		DeadlineSeconds: 60,
		MaxSourceBytes:  1 << 20,
		MaxExportBytes:  64 << 10,
	}
}

// writeImage pins a manifest and a fake runner in one directory, mirroring the
// layout of nix/builder/image.nix.
func writeImage(t *testing.T, manifest Manifest, runner string) string {
	t.Helper()
	dir := t.TempDir()
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), append(raw, '\n'), 0444); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "run"), []byte(runner), 0555); err != nil {
		t.Fatal(err)
	}
	return dir
}

func openTest(t *testing.T, imageDir, journal string) testLauncher {
	t.Helper()
	return openTestAt(t, imageDir, shortPath(t, "builder"), journal)
}

func openTestAt(t *testing.T, imageDir, workDir, journal string) testLauncher {
	t.Helper()
	if err := os.MkdirAll(workDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(workDir, 0700); err != nil {
		t.Fatal(err)
	}
	stderr := &bytes.Buffer{}
	launcher, err := Open(Config{ManifestPath: filepath.Join(imageDir, "manifest.json"), WorkDir: workDir, JournalPath: journal, Stderr: stderr})
	if err != nil {
		t.Fatal(err)
	}
	return testLauncher{Launcher: launcher, workDir: workDir, stderr: stderr}
}

func testJob(t *testing.T, maxExport int64) build.GuestJob {
	t.Helper()
	source := filepath.Join(privateDir(t), "source")
	if err := os.Mkdir(source, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "flake.lock"), []byte("lock"), 0600); err != nil {
		t.Fatal(err)
	}
	return build.GuestJob{
		SourceDir:      source,
		ExportPath:     filepath.Join(privateDir(t), "closure"),
		TargetSystem:   nativeTarget(),
		MaxExportBytes: maxExport,
	}
}

func assertNoPublished(t *testing.T, job build.GuestJob) {
	t.Helper()
	for _, path := range []string{job.ExportPath, job.ExportPath + ".part"} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("unexpected published file %s", path)
		}
	}
}

func assertNoCandidate(t *testing.T, job build.GuestJob, workDir string) {
	t.Helper()
	assertNoPublished(t, job)
	entries, err := os.ReadDir(workDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() != "build.lock" {
			t.Fatalf("build left %q in the work directory", entry.Name())
		}
	}
}

func assertLockReleased(t *testing.T, l testLauncher) {
	t.Helper()
	lock, err := l.lock()
	if err != nil {
		t.Fatalf("builder lock was not released: %v", err)
	}
	lock.Close()
}

func TestOpenRejectsUnpinnedImages(t *testing.T) {
	valid := defaultManifest()
	otherTarget := "x86_64-linux"
	if nativeTarget() == "x86_64-linux" {
		otherTarget = "aarch64-linux"
	}
	cases := []struct {
		name   string
		mutate func(*Manifest)
	}{
		{"version", func(m *Manifest) { m.Version = 2 }},
		{"target", func(m *Manifest) { m.TargetSystem = otherTarget }},
		{"runner path", func(m *Manifest) { m.Runner = "../run" }},
		{"network", func(m *Manifest) { m.Network = true }},
		{"export limit", func(m *Manifest) { m.MaxExportBytes = build.LinuxExportLimit + 1 }},
		{"source limit", func(m *Manifest) { m.MaxSourceBytes = 0 }},
		{"resources", func(m *Manifest) { m.Cores = 0 }},
		{"deadline", func(m *Manifest) { m.DeadlineSeconds = 0 }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			manifest := valid
			c.mutate(&manifest)
			if _, err := Open(Config{ManifestPath: filepath.Join(writeImage(t, manifest, "#!/bin/sh\nexit 1\n"), "manifest.json"), WorkDir: privateDir(t)}); err == nil {
				t.Fatal("invalid image accepted")
			}
		})
	}
	t.Run("missing runner", func(t *testing.T) {
		dir := writeImage(t, valid, "#!/bin/sh\nexit 1\n")
		if err := os.Remove(filepath.Join(dir, "run")); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(Config{ManifestPath: filepath.Join(dir, "manifest.json"), WorkDir: privateDir(t)}); err == nil {
			t.Fatal("image without a runner accepted")
		}
	})
	t.Run("writable runner", func(t *testing.T) {
		dir := writeImage(t, valid, "#!/bin/sh\nexit 1\n")
		if err := os.Chmod(filepath.Join(dir, "run"), 0777); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(Config{ManifestPath: filepath.Join(dir, "manifest.json"), WorkDir: privateDir(t)}); err == nil {
			t.Fatal("writable runner accepted")
		}
	})
	t.Run("public work directory", func(t *testing.T) {
		dir := writeImage(t, valid, "#!/bin/sh\nexit 1\n")
		public := filepath.Join(t.TempDir(), "work")
		if err := os.Mkdir(public, 0755); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(Config{ManifestPath: filepath.Join(dir, "manifest.json"), WorkDir: public}); err == nil {
			t.Fatal("public work directory accepted")
		}
	})
	t.Run("missing manifest", func(t *testing.T) {
		if _, err := Open(Config{ManifestPath: filepath.Join(t.TempDir(), "manifest.json"), WorkDir: privateDir(t)}); err == nil {
			t.Fatal("missing manifest accepted")
		}
	})
}

func privateDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "yg")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// shortPath keeps builder workspaces below the local unix-socket path limit,
// which the deployment path also satisfies.
func shortPath(t *testing.T, name string) string {
	t.Helper()
	return filepath.Join(privateDir(t), name)
}

func TestRunRejectsUnsafeJobs(t *testing.T) {
	l := openTest(t, writeImage(t, defaultManifest(), "#!/bin/sh\nexit 1\n"), filepath.Join(t.TempDir(), "absent.sock"))
	job := testJob(t, defaultManifest().MaxExportBytes)
	cases := []struct {
		name   string
		mutate func(*build.GuestJob)
	}{
		{"target", func(j *build.GuestJob) {
			if nativeTarget() == "x86_64-linux" {
				j.TargetSystem = "aarch64-linux"
			} else {
				j.TargetSystem = "x86_64-linux"
			}
		}},
		{"requested export", func(j *build.GuestJob) { j.MaxExportBytes = defaultManifest().MaxExportBytes + 1 }},
		{"relative source", func(j *build.GuestJob) { j.SourceDir = "source" }},
		{"virtfs option", func(j *build.GuestJob) { j.ExportPath = j.ExportPath + ",readonly=off" }},
		{"existing export", func(j *build.GuestJob) { os.WriteFile(j.ExportPath, []byte("old"), 0600) }},
		{"missing source", func(j *build.GuestJob) { j.SourceDir = filepath.Join(t.TempDir(), "missing") }},
		{"source without lock", func(j *build.GuestJob) {
			j.SourceDir = filepath.Join(t.TempDir(), "nolock")
			os.Mkdir(j.SourceDir, 0700)
			os.WriteFile(filepath.Join(j.SourceDir, "flake.nix"), []byte("{}"), 0600)
		}},
		{"source symlink", func(j *build.GuestJob) {
			j.SourceDir = filepath.Join(t.TempDir(), "linked")
			os.Mkdir(j.SourceDir, 0700)
			os.WriteFile(filepath.Join(j.SourceDir, "flake.lock"), []byte("lock"), 0600)
			os.Symlink("flake.lock", filepath.Join(j.SourceDir, "alias"))
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			j := job
			c.mutate(&j)
			if _, err := l.Run(context.Background(), j); err == nil {
				t.Fatal("unsafe job accepted")
			}
		})
	}
	t.Run("public export directory", func(t *testing.T) {
		j := job
		public := filepath.Join(t.TempDir(), "public")
		if err := os.Mkdir(public, 0755); err != nil {
			t.Fatal(err)
		}
		j.ExportPath = filepath.Join(public, "closure")
		if _, err := l.Run(context.Background(), j); err == nil {
			t.Fatal("public export directory accepted")
		}
	})
	t.Run("source over the image limit", func(t *testing.T) {
		manifest := defaultManifest()
		manifest.MaxSourceBytes = 64
		l := openTest(t, writeImage(t, manifest, "#!/bin/sh\nexit 1\n"), filepath.Join(t.TempDir(), "absent.sock"))
		j := testJob(t, manifest.MaxExportBytes)
		if err := os.WriteFile(filepath.Join(j.SourceDir, "large"), bytes.Repeat([]byte("x"), 65), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := l.Run(context.Background(), j); err == nil {
			t.Fatal("source over the image limit accepted")
		}
	})
}

func TestRunnerArgsExposeOnlyReadOnlySource(t *testing.T) {
	s := &guestStreams{exportPath: "/work/export.sock", metaPath: "/work/meta.sock"}
	args := runnerArgs(s, "/work/source", "aarch64-linux")
	joined := strings.Join(args, " ")
	for _, required := range []string{
		"local,path=/work/source,mount_tag=yesisource,security_model=none,readonly=on",
		"-nic none",
		"name=yesi.export",
		"name=yesi.meta",
		"path=/work/export.sock",
		"path=/work/meta.sock",
		"-machine gic-version=3,its=off",
	} {
		if !strings.Contains(joined, required) {
			t.Fatalf("runner args missing %q: %s", required, joined)
		}
	}
	for _, rejected := range []string{"tcg", "-nic user", "-virtfs local,path=/work/source,mount_tag=yesisource,security_model=none "} {
		if strings.Contains(joined, rejected) {
			t.Fatalf("runner args contain %q: %s", rejected, joined)
		}
	}
	env := guestEnv("/work")
	if len(env) != 3 || env[0] != "TMPDIR=/work" {
		t.Fatalf("guest environment is not launcher-owned: %v", env)
	}
	for _, entry := range env {
		if strings.HasPrefix(entry, "PATH=") || strings.HasPrefix(entry, "HOME=") {
			t.Fatalf("guest environment inherits %q", entry)
		}
	}
}

func TestFailedGuestPublishesNothingAndReleasesLock(t *testing.T) {
	l := openTest(t, writeImage(t, defaultManifest(), "#!/bin/sh\nexit 1\n"), filepath.Join(t.TempDir(), "absent.sock"))
	job := testJob(t, defaultManifest().MaxExportBytes)
	if _, err := l.Run(context.Background(), job); err == nil {
		t.Fatal("failed guest accepted")
	}
	assertNoCandidate(t, job, l.workDir)
	assertLockReleased(t, l)
	// A second attempt must reach the guest again rather than fail on the lock.
	if _, err := l.Run(context.Background(), job); err == nil {
		t.Fatal("second failed guest accepted")
	}
}

func TestStaleWorkspaceIsRemoved(t *testing.T) {
	l := openTest(t, writeImage(t, defaultManifest(), "#!/bin/sh\nexit 1\n"), filepath.Join(t.TempDir(), "absent.sock"))
	stale := filepath.Join(l.workDir, ".job-stale")
	if err := os.Mkdir(stale, 0700); err != nil {
		t.Fatal(err)
	}
	job := testJob(t, defaultManifest().MaxExportBytes)
	if _, err := l.Run(context.Background(), job); err == nil {
		t.Fatal("failed guest accepted")
	}
	if _, err := os.Lstat(stale); !os.IsNotExist(err) {
		t.Fatal("stale builder workspace was not removed")
	}
}

func TestCancellationKillsGuestProcessGroup(t *testing.T) {
	pids := filepath.Join(t.TempDir(), "pids")
	runner := fmt.Sprintf("#!/bin/sh\n%s 300 &\necho \"$$ $!\" > %s\nwait\n", shellQuote(tool(t, "sleep")), shellQuote(pids))
	l := openTest(t, writeImage(t, defaultManifest(), runner), filepath.Join(t.TempDir(), "absent.sock"))
	job := testJob(t, defaultManifest().MaxExportBytes)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := l.Run(ctx, job); done <- err }()
	leader, child := waitPids(t, pids)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation returned %v", err)
	}
	assertNoCandidate(t, job, l.workDir)
	assertLockReleased(t, l)
	waitGone(t, leader)
	waitGone(t, child)
}

func TestSecondBuildFailsWhileGuestRuns(t *testing.T) {
	pids := filepath.Join(t.TempDir(), "pids")
	runner := fmt.Sprintf("#!/bin/sh\necho \"$$ $$\" > %s\n%s 300\n", shellQuote(pids), shellQuote(tool(t, "sleep")))
	imageDir := writeImage(t, defaultManifest(), runner)
	workDir := shortPath(t, "builder")
	first := openTestAt(t, imageDir, workDir, filepath.Join(t.TempDir(), "absent.sock"))
	second := openTestAt(t, imageDir, workDir, filepath.Join(t.TempDir(), "absent.sock"))
	job := testJob(t, defaultManifest().MaxExportBytes)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := first.Run(ctx, job); done <- err }()
	leader, _ := waitPids(t, pids)
	if _, err := second.Run(context.Background(), job); err == nil || !strings.Contains(err.Error(), "another guest build") {
		t.Fatalf("concurrent build accepted: %v", err)
	}
	cancel()
	<-done
	waitGone(t, leader)
}

func waitPids(t *testing.T, path string) (int, int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(path)
		if err == nil {
			var leader, child int
			if _, scanErr := fmt.Sscan(strings.TrimSpace(string(raw)), &leader, &child); scanErr == nil && leader > 0 && child > 0 {
				return leader, child
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the fake guest did not start")
	return 0, 0
}

func waitGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("guest process %d survived teardown", pid)
}

// unixWriter returns an absolute unix-socket client command for a fake guest.
// It must deliver its payload and close its write side, so the launcher sees the
// end of the export stream. Linux nc needs -N for that; macOS nc closes on
// stdin EOF alone. Tests skip with a clear reason when no client qualifies.
func unixWriter(t *testing.T) string {
	t.Helper()
	nc, err := exec.LookPath("nc")
	if err != nil {
		t.Skip("no unix-socket client available for the fake guest")
	}
	absolute, err := filepath.Abs(nc)
	if err != nil {
		t.Fatal(err)
	}
	for _, flags := range [][]string{{"-U", "-N"}, {"-U"}} {
		if probeUnixClient(absolute, flags) {
			return shellQuote(absolute) + " " + strings.Join(flags, " ")
		}
	}
	t.Skipf("%s cannot deliver and close a unix-socket stream", absolute)
	return ""
}

func probeUnixClient(nc string, flags []string) bool {
	dir, err := os.MkdirTemp("", "yg")
	if err != nil {
		return false
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "probe.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		return false
	}
	defer listener.Close()
	cmd := exec.Command(nc, append(append([]string{}, flags...), sock)...)
	cmd.Stdin = strings.NewReader("probe")
	if err := cmd.Start(); err != nil {
		return false
	}
	_ = listener.SetDeadline(time.Now().Add(5 * time.Second))
	conn, err := listener.AcceptUnix()
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return false
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	payload, readErr := io.ReadAll(conn)
	conn.Close()
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	return readErr == nil && string(payload) == "probe"
}

// tool resolves an absolute helper path: the launcher passes the guest an
// empty environment, so fake guest scripts cannot rely on PATH.
func tool(t *testing.T, name string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		t.Skipf("%s is required for the fake guest", name)
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	return absolute
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// fakeGuest writes a runner script that behaves like the pinned image for the
// two guest streams: it connects to each chardev, writes its payload and exits.
// Production QEMU opens both streams at startup; the trailing pause keeps the
// accept race out of the test.
func fakeGuest(t *testing.T, client, payload, meta string) string {
	return "#!/bin/sh\nset -u\n" +
		"export_sock=\nmeta_sock=\n" +
		"for a in \"$@\"; do\n" +
		"  case \"$a\" in\n" +
		"    socket,id=export,path=*) export_sock=${a#socket,id=export,path=} ;;\n" +
		"    socket,id=meta,path=*) meta_sock=${a#socket,id=meta,path=} ;;\n" +
		"  esac\n" +
		"done\n" +
		"[ -n \"$export_sock\" ] && [ -n \"$meta_sock\" ] || exit 9\n" +
		"printf 'YESI_BUILDER guest-ready\\n'\n" +
		"printf 'YESI_BUILDER check-start\\n'\n" +
		"printf '%s' " + shellQuote(payload) + " | " + client + " \"$export_sock\"\n" +
		"printf 'YESI_BUILDER check-done\\n'\n" +
		"printf '%s' " + shellQuote(meta) + " | " + client + " \"$meta_sock\"\n" +
		shellQuote(tool(t, "sleep")) + " 0.5\n" +
		"exit 0\n"
}

func guestRoot() string {
	return "/nix/store/" + strings.Repeat("a", 32) + "-notes"
}

// guestReport is the four-line status the pinned image writes after exporting
// the stream: root, entrypoint, exact byte length and its sha256.
func guestReport(payload string) string {
	sum := sha256.Sum256([]byte(payload))
	return fmt.Sprintf("%s\nbin/notes\n%d\nsha256:%x\n", guestRoot(), len(payload), sum)
}

func TestGuestSuccessPublishesAfterTeardown(t *testing.T) {
	client := unixWriter(t)
	journal, received := journalSocket(t)
	imageDir := writeImage(t, defaultManifest(), fakeGuest(t, client, "closure-bytes", guestReport("closure-bytes")))
	l := openTest(t, imageDir, journal)
	job := testJob(t, defaultManifest().MaxExportBytes)
	result, err := l.Run(context.Background(), job)
	if err != nil {
		t.Fatalf("guest build failed: %v", err)
	}
	if result.Root != guestRoot() || result.Entrypoint != "bin/notes" {
		t.Fatalf("unexpected result %+v", result)
	}
	published, err := os.ReadFile(job.ExportPath)
	if err != nil || string(published) != "closure-bytes" {
		t.Fatalf("export not published: %q (%v)", published, err)
	}
	if _, err := os.Lstat(job.ExportPath + ".part"); !os.IsNotExist(err) {
		t.Fatal("partial export left behind")
	}
	assertLockReleased(t, l)
	record := waitRecord(t, received)
	for _, field := range []string{"result=ok", "phase=done", "boot_ms=", "check_ms=", "export_ms=", "teardown_ms="} {
		if !strings.Contains(record, field) {
			t.Fatalf("timing record missing %q: %s", field, record)
		}
	}
	if strings.Contains(record, "closure-bytes") || strings.Contains(record, "nix/store") || strings.Contains(record, "yesi-builder:") {
		t.Fatalf("timing record leaks guest output or paths: %s", record)
	}
}

func TestOversizedOrIncompleteOutputIsNotPublished(t *testing.T) {
	client := unixWriter(t)
	manifest := defaultManifest()
	manifest.MaxExportBytes = 64
	payload := "closure-bytes"
	sum := sha256.Sum256([]byte(payload))
	cases := []struct {
		name string
		body string
	}{
		{"oversized export", fakeGuest(t, client, strings.Repeat("x", 65), guestReport(strings.Repeat("x", 65)))},
		{"empty export", fakeGuest(t, client, "", guestReport(""))},
		{"missing status", fakeGuest(t, client, payload, "")},
		{"invalid root", fakeGuest(t, client, payload, fmt.Sprintf("/tmp/notes\nbin/notes\n%d\nsha256:%x\n", len(payload), sum))},
		{"invalid entrypoint", fakeGuest(t, client, payload, fmt.Sprintf("%s\nnotes\n%d\nsha256:%x\n", guestRoot(), len(payload), sum))},
		{"short reported length", fakeGuest(t, client, payload, fmt.Sprintf("%s\nbin/notes\n%d\nsha256:%x\n", guestRoot(), len(payload)-1, sum))},
		{"long reported length", fakeGuest(t, client, payload, fmt.Sprintf("%s\nbin/notes\n%d\nsha256:%x\n", guestRoot(), len(payload)+1, sum))},
		{"non-numeric length", fakeGuest(t, client, payload, fmt.Sprintf("%s\nbin/notes\nmany\nsha256:%x\n", guestRoot(), sum))},
		{"wrong digest", fakeGuest(t, client, payload, fmt.Sprintf("%s\nbin/notes\n%d\nsha256:%x\n", guestRoot(), len(payload), sha256.Sum256([]byte("other"))))},
		{"missing digest prefix", fakeGuest(t, client, payload, fmt.Sprintf("%s\nbin/notes\n%d\n%x\n", guestRoot(), len(payload), sum))},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			l := openTest(t, writeImage(t, manifest, c.body), filepath.Join(t.TempDir(), "absent.sock"))
			job := testJob(t, manifest.MaxExportBytes)
			if _, err := l.Run(context.Background(), job); err == nil {
				t.Fatal("invalid guest output accepted")
			}
			assertNoCandidate(t, job, l.workDir)
			assertLockReleased(t, l)
		})
	}
}

func TestFailingCheckIsNotPublished(t *testing.T) {
	client := unixWriter(t)
	// A failing check connects both guest streams and reports nothing.
	runner := "#!/bin/sh\nset -u\n" +
		"export_sock=\nmeta_sock=\n" +
		"for a in \"$@\"; do\n" +
		"  case \"$a\" in\n" +
		"    socket,id=export,path=*) export_sock=${a#socket,id=export,path=} ;;\n" +
		"    socket,id=meta,path=*) meta_sock=${a#socket,id=meta,path=} ;;\n" +
		"  esac\n" +
		"done\n" +
		"printf 'YESI_BUILDER guest-ready\\n'\n" +
		"printf 'YESI_BUILDER check-start\\n'\n" +
		"[ -n \"$export_sock\" ] && " + client + " \"$export_sock\" < /dev/null\n" +
		"[ -n \"$meta_sock\" ] && " + client + " \"$meta_sock\" < /dev/null\n" +
		shellQuote(tool(t, "sleep")) + " 0.5\n" +
		"exit 1\n"
	l := openTest(t, writeImage(t, defaultManifest(), runner), filepath.Join(t.TempDir(), "absent.sock"))
	job := testJob(t, defaultManifest().MaxExportBytes)
	if _, err := l.Run(context.Background(), job); err == nil {
		t.Fatal("failed check accepted")
	}
	assertNoCandidate(t, job, l.workDir)
	assertLockReleased(t, l)
}

// journalSocket returns a systemd-journal-shaped datagram socket.
func journalSocket(t *testing.T) (string, chan string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "yesi-journal-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "socket")
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		t.Fatalf("cannot create a journal socket: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	received := make(chan string, 4)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, _, err := conn.ReadFromUnix(buf)
			if err != nil {
				return
			}
			received <- string(buf[:n])
		}
	}()
	return path, received
}

func waitRecord(t *testing.T, received chan string) string {
	t.Helper()
	select {
	case record := <-received:
		return record
	case <-time.After(5 * time.Second):
		t.Fatal("no timing record was written to the journal socket")
		return ""
	}
}

func TestTimingFallsBackToStderrWithoutJournal(t *testing.T) {
	l := openTest(t, writeImage(t, defaultManifest(), "#!/bin/sh\nexit 1\n"), filepath.Join(t.TempDir(), "absent.sock"))
	job := testJob(t, defaultManifest().MaxExportBytes)
	if _, err := l.Run(context.Background(), job); err == nil {
		t.Fatal("failed guest accepted")
	}
	if !strings.Contains(l.stderr.String(), "result=failed") || !strings.Contains(l.stderr.String(), "phase=stream") {
		t.Fatalf("no sanitized fallback record: %q", l.stderr.String())
	}
	if strings.Contains(l.stderr.String(), job.SourceDir) || strings.Contains(l.stderr.String(), job.ExportPath) {
		t.Fatalf("fallback record exposes host paths: %q", l.stderr.String())
	}
}

// TestLauncherDeathReleasesGuestAndLock proves the Linux guest-death signal and
// the kernel-released lock: a launcher killed while a guest runs leaves neither
// a running guest nor a held build lock.
func TestLauncherDeathReleasesGuestAndLock(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the guest death signal is enforced on Linux only")
	}
	pids := filepath.Join(privateDir(t), "pids")
	runner := fmt.Sprintf("#!/bin/sh\necho \"$$\" > %s\nexec %s 300\n", shellQuote(pids), shellQuote(tool(t, "sleep")))
	imageDir := writeImage(t, defaultManifest(), runner)
	workDir := shortPath(t, "builder")
	if err := os.Mkdir(workDir, 0700); err != nil {
		t.Fatal(err)
	}
	job := testJob(t, defaultManifest().MaxExportBytes)
	ready := filepath.Join(privateDir(t), "ready")
	cmd := exec.Command(os.Args[0], "-test.run=^TestLauncherDeathHelper$")
	cmd.Env = append(os.Environ(),
		"YESI_LAUNCHER_DEATH_HELPER=1",
		"YESI_HELPER_MANIFEST="+filepath.Join(imageDir, "manifest.json"),
		"YESI_HELPER_WORKDIR="+workDir,
		"YESI_HELPER_SOURCE="+job.SourceDir,
		"YESI_HELPER_EXPORT="+job.ExportPath,
		"YESI_HELPER_PIDS="+pids,
		"YESI_HELPER_READY="+ready,
	)
	var helperLog bytes.Buffer
	cmd.Stdout, cmd.Stderr = &helperLog, &helperLog
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("the helper launcher did not start its guest: %s", helperLog.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("the helper launcher exited cleanly")
	}
	waitGone(t, readPid(t, pids))
	// The dead launcher leaves its private workspace behind, but publishes nothing.
	assertNoPublished(t, job)
	// The kernel released the lock, and the replacement launcher clears the
	// workspace the dead launcher left behind.
	replace := openTestAt(t, imageDir, workDir, filepath.Join(t.TempDir(), "absent.sock"))
	assertLockReleased(t, replace)
	job.ExportPath = filepath.Join(privateDir(t), "closure")
	if _, err := replace.Run(context.Background(), job); err == nil {
		t.Fatal("replacement guest accepted")
	} else if strings.Contains(err.Error(), "another guest build") {
		t.Fatalf("lock survived launcher death: %v", err)
	}
	assertNoCandidate(t, job, workDir)
}

// TestLauncherDeathHelper is the killed launcher process, not a test of its own.
func TestLauncherDeathHelper(t *testing.T) {
	if os.Getenv("YESI_LAUNCHER_DEATH_HELPER") != "1" {
		t.Skip("helper process")
	}
	launcher, err := Open(Config{
		ManifestPath: os.Getenv("YESI_HELPER_MANIFEST"),
		WorkDir:      os.Getenv("YESI_HELPER_WORKDIR"),
		JournalPath:  "/nonexistent/journal.sock",
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	job := build.GuestJob{
		SourceDir:      os.Getenv("YESI_HELPER_SOURCE"),
		ExportPath:     os.Getenv("YESI_HELPER_EXPORT"),
		TargetSystem:   nativeTarget(),
		MaxExportBytes: defaultManifest().MaxExportBytes,
	}
	go func() { _, _ = launcher.Run(context.Background(), job) }()
	pids := os.Getenv("YESI_HELPER_PIDS")
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(pids); err == nil {
			break
		}
	}
	if err := os.WriteFile(os.Getenv("YESI_HELPER_READY"), []byte("ready"), 0600); err != nil {
		os.Exit(3)
	}
	// Die without teardown, as a killed or crashed launcher would.
	os.Exit(9)
}

func readPid(t *testing.T, path string) int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid guest pid %q", raw)
	}
	return pid
}
