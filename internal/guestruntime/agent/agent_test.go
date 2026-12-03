package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/guestruntime"
)

const testVolumeID = "db78badf-7fe7-402b-8cb0-48ccdb29db3e"

func testReceipt(phase contract.Phase, generation uint64) contract.Receipt {
	return contract.Receipt{
		OperationID: "operation-0001", App: "notes", Env: contract.Staging,
		Commit: strings.Repeat("a", 40), Digest: "sha256:" + strings.Repeat("b", 64),
		Generation: generation, Phase: phase,
	}
}

func testAgent(t *testing.T) *Agent {
	t.Helper()
	a := New(testVolumeID)
	a.VolumeMount = t.TempDir()
	a.HandoffMount = t.TempDir()
	a.StateDir = t.TempDir()
	a.EnvironmentFile = filepath.Join(a.StateDir, "yesi-app.env")
	a.BindingFile = filepath.Join(a.StateDir, "yesi-app.binding")
	a.ensure = func(context.Context) (string, error) { return a.VolumeMount, nil }
	a.mountPoints = func(context.Context) (string, error) { return a.HandoffMount, nil }
	a.bootID = func() (string, error) { return "0b8f0a2e-4f3c-4a40-9d0e-7d5f4a0b1c2d", nil }
	a.probe = func(context.Context, contract.Receipt) (bool, error) { return true, nil }
	a.run = &fakeRunner{output: map[string]string{mainPIDKey(): "0\n"}}
	return a
}

type fakeRunner struct {
	output map[string]string
	errs   map[string]error
	runs   []string
	// stdin and stdinPath record the stdin bytes and file name of each run, so
	// a test can assert which bytes and which file an import consumed.
	stdin     map[string][]byte
	stdinPath map[string]string
	// stdout is written to the command's output, standing in for tool output.
	stdout map[string]string
	// onRun lets a test change the fake's replies between guest commands.
	onRun func(key string)
}

func (f *fakeRunner) key(name string, args []string) string {
	return name + " " + strings.Join(args, " ")
}

func (f *fakeRunner) Run(_ context.Context, name string, args []string, stdin io.Reader, stdout io.Writer) error {
	key := f.key(name, args)
	f.runs = append(f.runs, key)
	if f.onRun != nil {
		f.onRun(key)
	}
	if stdout != nil && f.stdout != nil {
		if _, err := io.WriteString(stdout, f.stdout[key]); err != nil {
			return err
		}
	}
	if stdin != nil {
		if file, ok := stdin.(*os.File); ok && f.stdinPath != nil {
			f.stdinPath[key] = file.Name()
		}
		if f.stdin != nil {
			b, err := io.ReadAll(io.LimitReader(stdin, 1<<20))
			if err != nil {
				return err
			}
			f.stdin[key] = b
		}
	}
	if f.errs != nil {
		if err := f.errs[f.key(name, args)]; err != nil {
			return err
		}
	}
	return nil
}

func (f *fakeRunner) Output(_ context.Context, name string, args ...string) ([]byte, error) {
	f.runs = append(f.runs, f.key(name, args))
	if f.errs != nil {
		if err := f.errs[f.key(name, args)]; err != nil {
			return nil, err
		}
	}
	return []byte(f.output[f.key(name, args)]), nil
}

func mainPIDKey() string {
	return tool("systemctl") + " show --property=MainPID --value " + guestruntime.GuestAppUnit
}

func writeJobFile(t *testing.T, a *Agent) guestruntime.Job {
	t.Helper()
	job := guestruntime.Job{
		Version: guestruntime.ProtocolVersion, Op: "prepare", VolumeID: testVolumeID,
		App: "notes", Env: contract.Staging,
		Root: "/nix/store/" + strings.Repeat("0", 32) + "-notes", Entrypoint: "bin/notes",
		Digest: "sha256:" + strings.Repeat("b", 64), MaxExportBytes: 4096,
		Receipt: testReceipt(contract.Candidate, 1),
	}
	writeStagedJob(t, a, job)
	return job
}

func writeStagedJob(t *testing.T, a *Agent, job guestruntime.Job) {
	t.Helper()
	data, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.HandoffMount, guestruntime.GuestJobFile), data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestInspectReportsReceiptAndReady(t *testing.T) {
	a := testAgent(t)
	receipt := testReceipt(contract.Active, 3)
	if err := writeReceipt(a.VolumeMount, guestruntime.GuestReceiptFile, receipt); err != nil {
		t.Fatal(err)
	}
	a.run = &fakeRunner{output: map[string]string{mainPIDKey(): "42\n"}}
	out, err := a.inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var report guestruntime.Report
	if err := json.Unmarshal(out, &report); err != nil {
		t.Fatal(err)
	}
	if report.BootID != "0b8f0a2e-4f3c-4a40-9d0e-7d5f4a0b1c2d" || report.VolumeID != testVolumeID {
		t.Fatalf("unexpected identity: %+v", report)
	}
	if report.Receipt != receipt || !report.Ready || report.PID != 42 {
		t.Fatalf("unexpected report: %+v", report)
	}
}

func TestInspectWithoutReceiptIsEmptyAndNotReady(t *testing.T) {
	a := testAgent(t)
	a.probe = func(context.Context, contract.Receipt) (bool, error) {
		t.Fatal("must not probe without a receipt")
		return false, nil
	}
	out, err := a.inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var report guestruntime.Report
	if err := json.Unmarshal(out, &report); err != nil {
		t.Fatal(err)
	}
	if report.Receipt != (contract.Receipt{}) || report.Ready || report.PID != 0 {
		t.Fatalf("unexpected report: %+v", report)
	}
}

func TestForwardRelaysReviewedRouteWithCredential(t *testing.T) {
	a := testAgent(t)
	receipt := testReceipt(contract.Active, 2)
	if err := writeReceipt(a.VolumeMount, guestruntime.GuestReceiptFile, receipt); err != nil {
		t.Fatal(err)
	}
	var gotAuthorization string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/notes" || r.Method != http.MethodGet {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		gotAuthorization = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Set-Cookie", "must-not-cross")
		_, _ = w.Write([]byte(`[{"id":1}]`))
	}))
	defer server.Close()
	a.Origin = server.URL
	job := guestruntime.ForwardJob{
		Version: guestruntime.ProtocolVersion, Op: "forward", VolumeID: testVolumeID, Receipt: receipt,
		Method: http.MethodGet, Path: "/notes", Authorization: "Basic Zm9vOmJhcg==", MaxResponseBytes: 4096,
	}
	data, _ := json.Marshal(job)
	if err := os.WriteFile(filepath.Join(a.HandoffMount, guestruntime.GuestForwardFile), data, 0600); err != nil {
		t.Fatal(err)
	}
	out, err := a.forward(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var reply guestruntime.ForwardResponse
	if err := json.Unmarshal(out, &reply); err != nil {
		t.Fatal(err)
	}
	if reply.Status != http.StatusOK || string(reply.Body) != `[{"id":1}]` {
		t.Fatalf("unexpected reply: %+v", reply)
	}
	if gotAuthorization != "Basic Zm9vOmJhcg==" {
		t.Fatalf("authorization did not cross: %q", gotAuthorization)
	}
	if _, ok := reply.Headers["Set-Cookie"]; ok {
		t.Fatal("response relayed a header outside the allowlist")
	}
}

func TestForwardRefusesMismatchedReceiptAndRoute(t *testing.T) {
	a := testAgent(t)
	receipt := testReceipt(contract.Active, 2)
	if err := writeReceipt(a.VolumeMount, guestruntime.GuestReceiptFile, receipt); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("app must not be reached")
	}))
	defer server.Close()
	a.Origin = server.URL

	other := testReceipt(contract.Active, 2)
	other.OperationID = "other-operation"
	unauthenticated := guestruntime.ForwardJob{
		Version: guestruntime.ProtocolVersion, Op: "forward", VolumeID: testVolumeID, Receipt: receipt,
		Method: http.MethodGet, Path: "/notes", MaxResponseBytes: 4096,
	}
	cases := []guestruntime.ForwardJob{
		unauthenticated,
		{Version: guestruntime.ProtocolVersion, Op: "forward", VolumeID: testVolumeID, Receipt: other,
			Method: http.MethodGet, Path: "/version", MaxResponseBytes: 4096},
	}
	for i, job := range cases {
		data, _ := json.Marshal(job)
		if err := os.WriteFile(filepath.Join(a.HandoffMount, guestruntime.GuestForwardFile), data, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := a.forward(context.Background()); err == nil {
			t.Fatalf("case %d: forward accepted an invalid request", i)
		}
	}
}

func TestPrepareRefusesExistingCandidateAndReceipt(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(*Agent)
	}{
		{"candidate", func(a *Agent) {
			if err := writeReceipt(a.VolumeMount, guestruntime.GuestCandidateFile, testReceipt(contract.Aborted, 1)); err != nil {
				t.Fatal(err)
			}
		}},
		{"receipt", func(a *Agent) {
			if err := writeReceipt(a.VolumeMount, guestruntime.GuestReceiptFile, testReceipt(contract.Active, 1)); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := testAgent(t)
			writeJobFile(t, a)
			tc.prepare(a)
			if err := a.prepare(context.Background()); err == nil {
				t.Fatal("prepare accepted a non-empty first activation")
			}
		})
	}
}

func TestConfirmRequiresReadyCandidate(t *testing.T) {
	a := testAgent(t)
	candidate := testReceipt(contract.Candidate, 2)
	if err := writeReceipt(a.VolumeMount, guestruntime.GuestCandidateFile, candidate); err != nil {
		t.Fatal(err)
	}
	a.probe = func(context.Context, contract.Receipt) (bool, error) { return false, nil }
	if err := a.confirm(context.Background()); err == nil {
		t.Fatal("confirm accepted a candidate that is not ready")
	}
	a.probe = func(context.Context, contract.Receipt) (bool, error) { return true, nil }
	if err := a.confirm(context.Background()); err != nil {
		t.Fatal(err)
	}
	active, exists, err := readReceipt(filepath.Join(a.VolumeMount, guestruntime.GuestReceiptFile))
	if err != nil || !exists || active.Phase != contract.Active || active.OperationID != candidate.OperationID {
		t.Fatalf("unexpected active receipt: %+v %v", active, err)
	}
	if _, exists, _ := readReceipt(filepath.Join(a.VolumeMount, guestruntime.GuestCandidateFile)); exists {
		t.Fatal("candidate was not cleared after confirmation")
	}
}

func TestWriteEnvironmentIncludesActivationValues(t *testing.T) {
	a := testAgent(t)
	entry := "/nix/store/" + strings.Repeat("0", 32) + "-notes/bin/notes"
	environment := renderEnvironment([]string{"YESI_FIXTURE_WRITE=1"}, entry, strings.Repeat("a", 40))
	if err := writeEnvironment(a.EnvironmentFile, environment); err != nil {
		t.Fatal(err)
	}
	got, err := environmentValue(a.EnvironmentFile, "YESI_APP_ENTRY")
	if err != nil || got != entry {
		t.Fatalf("entrypoint environment: %q %v", got, err)
	}
	if got, _ := environmentValue(a.EnvironmentFile, "LISTEN_ADDR"); got != guestruntime.GuestListenAddr {
		t.Fatalf("listen address: %q", got)
	}
	if err := writeEnvironment(a.EnvironmentFile, []string{"UNREVIEWED_KEY=1"}); err == nil {
		t.Fatal("unreviewed app environment key accepted")
	}
}

func TestFixturePasswordGeneratedOncePerBoot(t *testing.T) {
	a := testAgent(t)
	a.rand = bytes.NewReader(bytes.Repeat([]byte{0xab}, 32))
	first, err := a.fixtureEnvironment(guestruntime.Job{})
	if err != nil {
		t.Fatal(err)
	}
	second, err := a.fixtureEnvironment(guestruntime.Job{})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(first) != fmt.Sprint(second) {
		t.Fatalf("generated password changed: %v %v", first, second)
	}
	found := false
	for _, entry := range first {
		if strings.HasPrefix(entry, "YESI_FIXTURE_PASSWORD=") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no generated password: %v", first)
	}
}
