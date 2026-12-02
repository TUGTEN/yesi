package dashboard

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yesi-dev/yesi/internal/contract"
)

func render(t *testing.T, s *contract.AppStatus, demo bool) string {
	t.Helper()
	var b bytes.Buffer
	if err := Render(&b, "requested", s, demo); err != nil {
		t.Fatal(err)
	}
	return b.String()
}
func contains(t *testing.T, s string, want ...string) {
	t.Helper()
	for _, v := range want {
		if !strings.Contains(s, v) {
			t.Errorf("missing %q", v)
		}
	}
}
func excludes(t *testing.T, s string, unwanted ...string) {
	t.Helper()
	for _, v := range unwanted {
		if strings.Contains(s, v) {
			t.Errorf("unexpected %q", v)
		}
	}
}

func TestDemoHealthyAndFailed(t *testing.T) {
	b, c := strings.Repeat("b", 40), strings.Repeat("c", 40)
	healthy := render(t, DemoStatus("notes", "healthy"), true)
	contains(t, healthy, "DEMO · FIXTURE DATA", "example/notes", "https://staging.example.invalid", b, "Ready", "2025-01-15 12:00:00 UTC", "sha256:", "Generation")
	excludes(t, healthy, "Build failure", c, "Last backup", "Production")
	failed := render(t, DemoStatus("notes", "failed"), true)
	contains(t, failed, c, b, "Failed commit", "Fixture build failed", "Build failure", "Ready")
	excludes(t, failed, "Deployment failure")
	if strings.Count(failed, "Fixture build failed") != 1 {
		t.Error("duplicate failure message")
	}
}
func TestObservationAndOptionalFields(t *testing.T) {
	s := DemoStatus("notes", "healthy")
	s.App.StagingURL = ""
	s.Environments[0].Current = nil
	out := render(t, s, false)
	contains(t, out, "No observation", "Not reported")
	excludes(t, out, "Last backup", "<a href=")
	s.Environments[0].Current = &contract.Observation{Ready: false}
	out = render(t, s, false)
	contains(t, out, "Not ready", "<dt>Observed commit</dt>")
	excludes(t, out, "No observation", "Serving commit")
	tm := time.Date(2024, 2, 3, 4, 5, 6, 0, time.UTC)
	s.Environments[0].LastBackupAt = &tm
	contains(t, render(t, s, false), "Last backup", "2024-02-03 04:05:06 UTC")
}
func TestDistinctEnvironments(t *testing.T) {
	s := DemoStatus("notes", "healthy")
	s.App.ProductionURL = "https://prod.example.invalid"
	s.Environments = append(s.Environments, contract.EnvironmentStatus{Env: contract.Production, DesiredCommit: "production-desired", Current: &contract.Observation{Receipt: contract.Receipt{Commit: "production-serving"}, Ready: true}})
	out := render(t, s, false)
	contains(t, out, `href="https://staging.example.invalid"`, `href="https://prod.example.invalid"`, "production-desired", "production-serving")
}
func TestUnavailableAndEscaping(t *testing.T) {
	out := render(t, nil, false)
	contains(t, out, "requested", "Observer unavailable")
	excludes(t, out, "adapter", "DEMO")
	s := DemoStatus(`<script>alert(1)</script>`, "healthy")
	s.App.Repository.Name = `<img src=x onerror=alert(1)>`
	s.App.StagingURL = `javascript:alert(1)`
	s.Environments[0].Failure = &contract.Problem{Message: `<script>failure</script>`}
	out = render(t, s, false)
	contains(t, out, "&lt;script&gt;", "&lt;img", "&lt;script&gt;failure")
	excludes(t, out, "<script>", "<img ", `href="javascript:`)
	for _, u := range []string{"data:text/html,abc", "//evil.example", "https://user:pass@example.invalid", "https://example.invalid\n.evil", "https://example.invalid/?key=secret", "https://example.invalid/#secret"} {
		s.App.StagingURL = u
		out := render(t, s, false)
		contains(t, out, "<dt>Endpoint</dt><dd>Not reported</dd>")
		excludes(t, out, "<a href=", "user:pass", "secret")
	}
}
func TestFreshSnapshotDoesNotRetainFailure(t *testing.T) {
	render(t, DemoStatus("notes", "failed"), true)
	out := render(t, DemoStatus("notes", "healthy"), true)
	excludes(t, out, "Fixture build failed", "Failed commit", strings.Repeat("c", 40))
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }
func TestRenderWriterError(t *testing.T) {
	if Render(failingWriter{}, "notes", nil, false) == nil {
		t.Fatal("expected write error")
	}
}
