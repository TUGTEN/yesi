// Package agent implements the packaged guest-side executor. It runs only
// inside the pinned yesi runtime image as root, invoked by the restricted
// qemu-guest-agent with a typed operation name and the operator volume UUID.
// It never receives host paths or commands, never initializes a volume, and
// verifies the export, closure, entrypoint and exact receipt before starting a
// writer.
package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/guestruntime"
)

const (
	readyTimeout = 45 * time.Second
	maxClosure   = 8192
)

// commandRunner isolates guest command execution so the filesystem and probe
// logic can be exercised without a VM.
type commandRunner interface {
	Run(ctx context.Context, name string, args []string, stdin io.Reader, stdout io.Writer) error
	Output(ctx context.Context, name string, args ...string) ([]byte, error)
}

type execRunner struct{}

func (execRunner) Run(ctx context.Context, name string, args []string, stdin io.Reader, stdout io.Writer) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin, cmd.Stdout = stdin, stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func (execRunner) Output(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	return cmd.Output()
}

type Agent struct {
	VolumeID        string
	VolumeMount     string
	HandoffMount    string
	StateDir        string
	EnvironmentFile string
	BindingFile     string

	run  commandRunner
	http *http.Client
	rand io.Reader

	Origin string

	// Hooks keep the guest checks testable without a VM.
	ensure      func(context.Context) (string, error)
	mountPoints func(context.Context) (string, error)
	bootID      func() (string, error)
	probe       func(context.Context, contract.Receipt) (bool, error)
	appIDs      func(string) (int, int, error)
	appUser     string
}

func New(volumeID string) *Agent {
	a := &Agent{
		VolumeID:        volumeID,
		VolumeMount:     guestruntime.GuestVolumeMount,
		HandoffMount:    guestruntime.GuestHandoffMount,
		StateDir:        "/run",
		EnvironmentFile: guestruntime.GuestEnvironment,
		BindingFile:     guestruntime.GuestBinding,
		run:             execRunner{},
		http: &http.Client{
			Transport:     &http.Transport{Proxy: nil, DisableCompression: true},
			Timeout:       10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		rand:    rand.Reader,
		appUser: "yesi-app",
		Origin:  guestruntime.GuestOrigin,
	}
	a.ensure = a.mountVolume
	a.mountPoints = a.mountHandoff
	a.bootID = readBootID
	a.appIDs = lookupAppIDs
	return a
}

func tool(name string) string { return "/run/current-system/sw/bin/" + name }

// Main is the command-line entry point invoked through qemu-guest-agent.
func Main(ctx context.Context, args []string) int {
	if len(args) != 2 || !guestruntime.ValidVolumeID(args[1]) {
		fmt.Fprintln(os.Stderr, "usage: yesi-guest-runtime agent <inspect|prepare|confirm|abort|stop|resume|forward> <volume-uuid>")
		return 2
	}
	if os.Geteuid() != 0 {
		fmt.Fprintln(os.Stderr, "guest runtime agent must run as root")
		return 1
	}
	a := New(args[1])
	out, err := a.dispatch(ctx, args[0])
	if err != nil {
		fmt.Fprintf(os.Stderr, "guest runtime %s: %v\n", args[0], err)
		return 1
	}
	if len(out) > 0 {
		if _, err := os.Stdout.Write(out); err != nil {
			return 1
		}
	}
	return 0
}

func (a *Agent) dispatch(ctx context.Context, op string) ([]byte, error) {
	switch op {
	case "inspect":
		return a.inspect(ctx)
	case "prepare":
		return nil, a.prepare(ctx)
	case "confirm":
		return nil, a.confirm(ctx)
	case "abort":
		return nil, a.abort(ctx)
	case "stop":
		return nil, a.stop(ctx)
	case "resume":
		return nil, a.resume(ctx)
	case "forward":
		return a.forward(ctx)
	default:
		return nil, fmt.Errorf("unknown operation")
	}
}

func (a *Agent) statePaths() (receipt, candidate string) {
	return filepath.Join(a.VolumeMount, guestruntime.GuestReceiptFile),
		filepath.Join(a.VolumeMount, guestruntime.GuestCandidateFile)
}

func (a *Agent) inspect(ctx context.Context) ([]byte, error) {
	if _, err := a.ensure(ctx); err != nil {
		return nil, err
	}
	bootID, err := a.bootID()
	if err != nil || !guestruntime.ValidBootID(bootID) {
		return nil, fmt.Errorf("guest boot identity is invalid")
	}
	current, exists, err := a.currentReceipt()
	if err != nil {
		return nil, err
	}
	pid, err := a.mainPID(ctx)
	if err != nil {
		return nil, err
	}
	ready := false
	if exists {
		ready, _ = a.ready(ctx, current)
	}
	report := guestruntime.Report{BootID: bootID, VolumeID: a.VolumeID, Receipt: current, Ready: ready, PID: pid}
	return json.Marshal(report)
}

// mainPID reports the writer unit's main process. A stopped unit reports 0; any
// lookup or parse failure is an error, so it can never be read as "no writer".
func (a *Agent) mainPID(ctx context.Context) (int, error) {
	out, err := a.run.Output(ctx, tool("systemctl"), "show", "--property=MainPID", "--value", guestruntime.GuestAppUnit)
	if err != nil {
		return 0, fmt.Errorf("app unit main process could not be read")
	}
	pid := 0
	if _, err := fmt.Sscanf(strings.TrimSpace(string(out)), "%d", &pid); err != nil || pid < 0 {
		return 0, fmt.Errorf("app unit main process is invalid")
	}
	return pid, nil
}

func (a *Agent) unitActive(ctx context.Context) bool {
	return a.run.Run(ctx, tool("systemctl"), []string{"is-active", "--quiet", guestruntime.GuestAppUnit}, nil, nil) == nil
}

func (a *Agent) ready(ctx context.Context, receipt contract.Receipt) (bool, error) {
	if a.probe != nil {
		return a.probe(ctx, receipt)
	}
	return a.probeReady(ctx, receipt)
}

// probeReady independently checks the binding, running executable, boot-time
// commit and app readiness endpoint for the exact receipt.
func (a *Agent) probeReady(ctx context.Context, receipt contract.Receipt) (bool, error) {
	pid, err := a.mainPID(ctx)
	if err != nil {
		return false, err
	}
	if pid <= 0 {
		return false, nil
	}
	bound, exists, err := readReceipt(a.BindingFile)
	if err != nil || !exists || bound != binding(receipt) {
		return false, nil
	}
	entry, err := environmentValue(a.EnvironmentFile, "YESI_APP_ENTRY")
	if err != nil || !strings.HasPrefix(entry, "/nix/store/") {
		return false, nil
	}
	if !a.unitActive(ctx) {
		return false, nil
	}
	exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil || exe != entry {
		return false, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.Origin+guestruntime.GuestReadyPath, nil)
	if err != nil {
		return false, nil
	}
	res, err := a.http.Do(req)
	if err != nil {
		return false, nil
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
	if res.StatusCode != http.StatusOK || res.Header.Get("X-Yesi-Commit") != receipt.Commit {
		return false, nil
	}
	return true, nil
}

func (a *Agent) fixtureEnvironment(job guestruntime.Job) ([]string, error) {
	environment := append([]string(nil), job.Environment...)
	provisioned := false
	for _, entry := range environment {
		if strings.HasPrefix(entry, "YESI_FIXTURE_PASSWORD=") {
			provisioned = true
		}
	}
	if !provisioned {
		password, err := a.fixturePassword()
		if err != nil {
			return nil, err
		}
		environment = append(environment, "YESI_FIXTURE_PASSWORD="+password)
	}
	if err := guestruntime.ValidateEnvironment(environment); err != nil {
		return nil, err
	}
	return environment, nil
}

// fixturePassword creates an unguessable per-boot credential when the operator
// does not provision one, so the notes service can start while /notes stays
// inaccessible. /run is guest tmpfs, so the value never survives a reboot.
func (a *Agent) fixturePassword() (string, error) {
	path := filepath.Join(a.StateDir, "yesi-fixture-password")
	if b, err := os.ReadFile(path); err == nil && len(b) >= 8 {
		return strings.TrimSpace(string(b)), nil
	} else if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	raw := make([]byte, 16)
	if _, err := io.ReadFull(a.rand, raw); err != nil {
		return "", err
	}
	password := hex.EncodeToString(raw)
	if err := os.WriteFile(path, []byte(password), 0600); err != nil {
		return "", err
	}
	return password, nil
}

func (a *Agent) sync() { syscall.Sync() }

func readBootID() (string, error) {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

func lookupAppIDs(name string) (int, int, error) {
	uid, gid := 0, 0
	out, err := execRunner{}.Output(context.Background(), tool("id"), "-u", name)
	if err != nil {
		return 0, 0, err
	}
	if _, err := fmt.Sscanf(strings.TrimSpace(string(out)), "%d", &uid); err != nil {
		return 0, 0, err
	}
	out, err = execRunner{}.Output(context.Background(), tool("id"), "-g", name)
	if err != nil {
		return 0, 0, err
	}
	if _, err := fmt.Sscanf(strings.TrimSpace(string(out)), "%d", &gid); err != nil {
		return 0, 0, err
	}
	return uid, gid, nil
}
