package linuxhost

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"os"
	"path/filepath"
	"strings"

	"github.com/yesi-dev/yesi/internal/build"
	"github.com/yesi-dev/yesi/internal/contract"
)

type fixtureGuest struct {
	report      GuestReport
	confirmErr  error
	prepareHook func(prior, next contract.Receipt) error
}

func (g *fixtureGuest) Boot(context.Context) error { return nil }
func (g *fixtureGuest) Inspect(context.Context) (GuestReport, error) {
	return g.report, nil
}
func (g *fixtureGuest) Prepare(_ context.Context, prior contract.Receipt, r contract.Receipt, _ contract.Artifact, _ string) error {
	g.report.Receipt = r
	if g.prepareHook != nil {
		return g.prepareHook(prior, r)
	}
	return nil
}
func (g *fixtureGuest) Confirm(context.Context) error {
	g.report.Receipt.Phase = contract.Active
	return g.confirmErr
}
func (g *fixtureGuest) Abort(context.Context) error {
	g.report.Receipt.Phase = contract.Aborted
	g.report.Ready = false
	return nil
}
func (g *fixtureGuest) Close() error { return nil }
func (g *fixtureGuest) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
}

func TestFirstGuestActivationRequiresMatchingFreshObservation(t *testing.T) {
	for _, ambiguous := range []bool{false, true} {
		cfg, a := fixture(t)
		g := &fixtureGuest{report: GuestReport{BootID: "boot-one", VolumeID: "notes-volume"}}
		cfg.Driver, cfg.VolumeID = g, g.report.VolumeID
		h, err := Open(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = h.Close() })
		ctx := context.Background()
		assertRoute := func(want int) {
			t.Helper()
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest("GET", "/version", nil))
			if w.Code != want {
				t.Fatalf("route status %d; want %d", w.Code, want)
			}
		}
		assertRoute(503)
		r, err := h.Prepare(ctx, a, nil)
		if err != nil || r.Generation != 1 || r.Phase != contract.Candidate {
			t.Fatalf("candidate: %+v, %v", r, err)
		}
		if _, err := h.Confirm(ctx, r); err == nil {
			t.Fatal("confirmed an unready guest")
		}
		g.report.Ready = true
		assertRoute(503)
		if ambiguous {
			g.confirmErr = errors.New("guest action result was lost")
		}
		active, err := h.Confirm(ctx, r)
		if ambiguous {
			if err == nil {
				t.Fatal("ambiguous action succeeded")
			}
			assertRoute(503)
			if _, err := h.Confirm(ctx, r); err == nil {
				t.Fatal("ambiguous action replayed")
			}
			continue
		}
		if err != nil || active.Phase != contract.Active || active.Digest != a.Artifact.Manifest.Digest {
			t.Fatalf("active: %+v, %v", active, err)
		}
		assertRoute(200)
		g.report.BootID = "boot-two"
		assertRoute(503)
	}
}

func TestWarmSwitchKeepsPriorReceiptAndNeverRoutesCandidate(t *testing.T) {
	for _, ambiguous := range []bool{false, true} {
		cfg, a := fixture(t)
		g := &fixtureGuest{report: GuestReport{BootID: "same-boot", VolumeID: "same-volume"}}
		cfg.Driver, cfg.VolumeID = g, g.report.VolumeID
		h, err := Open(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { h.Close() })
		ctx := t.Context()
		r, err := h.Prepare(ctx, a, nil)
		if err != nil {
			t.Fatal(err)
		}
		g.report.Ready = true
		first, err := h.Confirm(ctx, r)
		if err != nil {
			t.Fatal(err)
		}
		builder, err := build.NewLinux(build.LinuxConfig{Repo: a.App.Repository, TargetSystem: a.App.TargetSystem, ArtifactDir: cfg.ArtifactDir, Runner: fakeGuestBuild{}})
		if err != nil {
			t.Fatal(err)
		}
		source := t.TempDir()
		if err := os.WriteFile(filepath.Join(source, "flake.lock"), []byte(`{"version":7}`), 0600); err != nil {
			t.Fatal(err)
		}
		next, err := builder.Build(ctx, contract.BuildRequest{App: a.App, Revision: contract.Revision{Repository: a.App.Repository, Commit: strings.Repeat("b", 40)}, SourceDir: source}, nil)
		if err != nil {
			t.Fatal(err)
		}
		a.ID, a.Artifact = "op-2", next
		if _, err := h.Prepare(ctx, a, nil); err == nil {
			t.Fatal("warm switch accepted stale generation")
		}
		g.prepareHook = func(prior, next contract.Receipt) error {
			s, err := (intentStore{cfg.Root}).load()
			if err != nil || s.Previous == nil || *s.Previous != first || prior != first || s.Intent == nil || s.Intent.Receipt != next {
				t.Fatalf("warm switch did not durably retain the prior and intended receipts: %+v, %v", s, err)
			}
			if ambiguous {
				return errors.New("lost result after replacing writer")
			}
			return nil
		}
		a.ExpectedGeneration = 1
		r, err = h.Prepare(ctx, a, nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/version", nil))
		if w.Code != 503 {
			t.Fatalf("candidate route returned %d", w.Code)
		}
		if ambiguous {
			if err == nil {
				t.Fatal("accepted ambiguous warm switch")
			}
			if _, err := h.Prepare(ctx, a, nil); err == nil {
				t.Fatal("replayed an ambiguous warm switch")
			}
			continue
		}
		if err != nil || r.Generation != 2 {
			t.Fatalf("warm candidate: %+v (%v)", r, err)
		}
		if _, err := h.Confirm(ctx, r); err != nil {
			t.Fatal(err)
		}
		w = httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/version", nil))
		if w.Code != 200 {
			t.Fatalf("active route returned %d", w.Code)
		}
	}
}
