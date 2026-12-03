package linuxhost

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"

	"github.com/yesi-dev/yesi/internal/contract"
)

type recoveryGuest struct {
	fixtureGuest
	bootErr               error
	replacement           GuestReport
	stops, boots, resumes int
}

func (g *recoveryGuest) Stop(context.Context) error {
	g.stops++
	g.report = GuestReport{}
	return nil
}

func (g *recoveryGuest) Boot(context.Context) error {
	g.boots++
	g.report = g.replacement
	return g.bootErr
}

func (g *recoveryGuest) Resume(_ context.Context, r contract.Receipt, _ contract.Artifact, _ string) error {
	if r != g.report.Receipt || g.report.Ready {
		return errors.New("not the stopped receipt")
	}
	g.resumes++
	g.report.Ready = true
	return nil
}

func TestPlannedReattachPreservesExactReceipt(t *testing.T) {
	for _, scenario := range []string{"reattach", "missing disk", "wrong disk", "old boot", "conflicting receipt", "unfinished stop"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			cfg, a := fixture(t)
			r := contract.Receipt{OperationID: a.ID, App: a.App.Slug, Env: a.Env, Commit: a.Artifact.Manifest.Commit,
				Digest: a.Artifact.Manifest.Digest, Generation: 2, Phase: contract.Active}
			g := &recoveryGuest{fixtureGuest: fixtureGuest{report: GuestReport{BootID: "old", VolumeID: "volume", Receipt: r, Ready: true}},
				replacement: GuestReport{BootID: "new", VolumeID: "volume", Receipt: r}}
			cfg.Driver, cfg.VolumeID = g, g.report.VolumeID
			store := intentStore{cfg.Root}
			s := intentState{Version: 1, Identity: guestIdentity{App: cfg.App, Env: a.Env, VolumeID: cfg.VolumeID, BootID: g.report.BootID}, Receipt: r}
			if err := store.save(s); err != nil {
				t.Fatal(err)
			}
			h, err := Open(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			route := func(want int) {
				t.Helper()
				w := httptest.NewRecorder()
				h.ServeHTTP(w, httptest.NewRequest("GET", "/version", nil))
				if w.Code != want {
					t.Fatalf("route=%d; want %d", w.Code, want)
				}
			}
			if err := h.Reattach(ctx, a.Artifact); err == nil || g.boots != 0 {
				t.Fatal("booted without a planned stop")
			}
			if scenario == "unfinished stop" {
				s.Intent = &guestIntent{Action: "stop", Receipt: r}
				if err := store.save(s); err != nil {
					t.Fatal(err)
				}
			} else if err := h.StopForReattach(ctx, r); err != nil || g.stops != 1 {
				t.Fatalf("planned stop: %v", err)
			}
			route(503)
			switch scenario {
			case "missing disk":
				g.bootErr = errors.New("no disk")
			case "wrong disk":
				g.replacement.VolumeID = "wrong"
			case "old boot":
				g.replacement.BootID = "old"
			case "conflicting receipt":
				g.replacement.Receipt.OperationID = "wrong"
			}
			err = h.Reattach(ctx, a.Artifact)
			if scenario != "reattach" {
				var p *contract.Problem
				if !errors.As(err, &p) || p.Reason != contract.Blocked || g.resumes != 0 || (scenario == "unfinished stop" && g.boots != 0) {
					t.Fatalf("unsafe recovery: boots=%d resumes=%d err=%v", g.boots, g.resumes, err)
				}
				boots := g.boots
				if h.Reattach(ctx, a.Artifact) == nil || g.boots != boots {
					t.Fatal("replayed an unfinished action")
				}
				route(503)
				return
			}
			if err != nil || g.boots != 1 || g.resumes != 1 {
				t.Fatalf("planned recovery: boots=%d resumes=%d err=%v", g.boots, g.resumes, err)
			}
			got, err := store.load()
			if err != nil || got.Stopped || got.Intent != nil || got.Receipt != r || got.Identity.BootID != "new" {
				t.Fatalf("wrong recovered state: %+v (%v)", got, err)
			}
			route(200)
		})
	}
}

func TestStoppedReceiptReportsOnlyCompletedStops(t *testing.T) {
	ctx := t.Context()
	cfg, a := fixture(t)
	r := contract.Receipt{OperationID: a.ID, App: a.App.Slug, Env: a.Env, Commit: a.Artifact.Manifest.Commit,
		Digest: a.Artifact.Manifest.Digest, Generation: 2, Phase: contract.Active}
	g := &recoveryGuest{fixtureGuest: fixtureGuest{report: GuestReport{BootID: "old", VolumeID: "volume", Receipt: r, Ready: true}}}
	cfg.Driver, cfg.VolumeID = g, g.report.VolumeID
	store := intentStore{cfg.Root}
	s := intentState{Version: 1, Identity: guestIdentity{App: cfg.App, Env: a.Env, VolumeID: cfg.VolumeID, BootID: "old"}, Receipt: r}
	if err := store.save(s); err != nil {
		t.Fatal(err)
	}
	h, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if _, err := h.StoppedReceipt(ctx); err == nil {
		t.Fatal("reported a receipt without a planned stop")
	}
	if err := h.StopForReattach(ctx, r); err != nil {
		t.Fatal(err)
	}
	got, err := h.StoppedReceipt(ctx)
	if err != nil || got != r {
		t.Fatalf("stopped receipt: %+v (%v)", got, err)
	}
	s.Stopped, s.Intent = true, &guestIntent{Action: "reattach", Receipt: r}
	if err := store.save(s); err != nil {
		t.Fatal(err)
	}
	if _, err := h.StoppedReceipt(ctx); err == nil {
		t.Fatal("reported a receipt while an action outcome is unfinished")
	}
}
