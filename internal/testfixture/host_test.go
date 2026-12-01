package testfixture

import (
	"context"
	"strings"
	"testing"

	"github.com/yesi-dev/yesi/internal/contract"
)

func TestExactGeneration(t *testing.T) {
	ctx := context.Background()
	h := NewHost()
	t.Cleanup(h.Close)
	req := contract.Activation{ID: "op-1", App: contract.App{Slug: "notes"}, Env: contract.Staging,
		Artifact: contract.Artifact{Manifest: contract.ArtifactManifest{Commit: strings.Repeat("a", 40)}}}
	candidate, err := h.Prepare(ctx, req, nil)
	if err != nil {
		t.Fatal(err)
	}
	if active, _ := h.Current(ctx, req.App, req.Env); active.Phase != contract.Unknown {
		t.Fatalf("candidate visible before confirmation: %+v", active)
	}
	if observed, err := h.Probe(ctx, candidate); err != nil || !observed.Ready {
		t.Fatalf("candidate not ready: %+v %v", observed, err)
	}
	active, err := h.Confirm(ctx, candidate)
	if err != nil {
		t.Fatal(err)
	}
	active.Generation++
	if observed, err := h.Probe(ctx, active); err != nil || observed.Ready {
		t.Fatalf("wrong generation passed: %+v %v", observed, err)
	}
}
