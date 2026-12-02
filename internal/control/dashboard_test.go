package control

import (
	"bytes"
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/dashboard"
)

type dashboardProbeHost struct {
	contract.Host
	notReady    atomic.Bool
	beforeProbe func(context.Context) error
}

func (h *dashboardProbeHost) Probe(ctx context.Context, r contract.Receipt) (contract.Observation, error) {
	if h.notReady.Load() && r.Phase == contract.Active {
		if err := h.beforeProbe(ctx); err != nil {
			return contract.Observation{}, err
		}
		o, err := h.Host.Probe(ctx, r)
		o.Ready = false
		return o, err
	}
	return h.Host.Probe(ctx, r)
}

func TestDashboardUsesControllerStatus(t *testing.T) {
	c, h := setup(t, builder{})
	c.builder = failFirstBuilder{}
	const next = "dddddddddddddddddddddddddddddddddddddddd"
	probe := &dashboardProbeHost{Host: h, beforeProbe: func(ctx context.Context) error {
		// Model a new verified desired commit arriving during the host probe.
		_, err := c.db.ExecContext(ctx, `UPDATE apps SET desired=? WHERE slug=?`, next, c.app.Slug)
		return err
	}}
	c.host = probe
	run(t, c)
	ctx := context.Background()
	c.provider.(*provider).setHead(sha2)
	if err := c.Enqueue(ctx, event("served", sha2)); err != nil {
		t.Fatal(err)
	}
	if r := wait(t, c, contract.WaitReady, sha2); !r.OK {
		t.Fatal(r.Problem)
	}
	c.provider.(*provider).setHead(sha)
	if err := c.Enqueue(ctx, event("failed", sha)); err != nil {
		t.Fatal(err)
	}
	if r := wait(t, c, contract.WaitBuild, sha); r.Problem == nil || r.Problem.Reason != contract.BuildFailed {
		t.Fatalf("expected a build failure, got %+v", r)
	}

	render := func() string {
		t.Helper()
		r := c.Handle(ctx, contract.Observe, contract.Request{Version: contract.ProtocolVersion, Verb: contract.Status, App: c.app.Slug})
		if !r.OK || r.Status == nil {
			t.Fatalf("status unavailable: %+v", r)
		}
		var out bytes.Buffer
		if err := dashboard.Render(&out, c.app.Slug, r.Status, false); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	verify := func(page string, want, absent []string) {
		t.Helper()
		for _, s := range want {
			if !strings.Contains(page, s) {
				t.Errorf("missing rendered field %q", s)
			}
		}
		for _, s := range absent {
			if strings.Contains(page, s) {
				t.Errorf("unexpected rendered field %q", s)
			}
		}
	}
	verify(render(), []string{"Desired commit</dt><dd><code>" + sha, "Serving commit</dt><dd><code>" + sha2,
		"Failed commit · <code>" + sha, "build failed", ">Ready</span>"}, []string{"secret", "DEMO · FIXTURE DATA"})
	probe.notReady.Store(true)
	verify(render(), []string{"Desired commit</dt><dd><code>" + sha, "Observed commit</dt><dd><code>" + sha2,
		"Failed commit · <code>" + sha, ">Not ready</span>"}, []string{"Serving commit", next})
	verify(render(), []string{"Desired commit</dt><dd><code>" + next, "Observed commit</dt><dd><code>" + sha2,
		">Not ready</span>"}, []string{"Serving commit", "Failed commit", "Build failure"})
}
