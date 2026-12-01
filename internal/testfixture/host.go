// Package testfixture contains in-process fakes. Never wire these into yesid.
package testfixture

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"time"

	"github.com/yesi-dev/yesi/internal/contract"
)

type activation struct {
	receipt contract.Receipt
	server  *httptest.Server
}

// Host fixtures support one staging app per test. Every generation has its
// own HTTP listener; a receipt for a different generation cannot pass.
type Host struct {
	mu         sync.Mutex
	last       uint64
	operations map[string]*activation
	active     *activation
}

var _ contract.Host = (*Host)(nil)

func NewHost() *Host { return &Host{operations: make(map[string]*activation)} }

func (h *Host) Prepare(_ context.Context, req contract.Activation, _ contract.Log) (contract.Receipt, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if req.Env != contract.Staging || h.operations[req.ID] != nil || req.ExpectedGeneration != h.last {
		return contract.Receipt{}, &contract.Problem{Reason: contract.Conflict, Message: "fixture activation conflict"}
	}
	h.last++
	receipt := contract.Receipt{
		OperationID: req.ID, App: req.App.Slug, Env: req.Env, Commit: req.Artifact.Manifest.Commit,
		Digest: req.Artifact.Manifest.Digest, Generation: h.last, Phase: contract.Candidate,
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/readyz" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(receipt.Commit))
	}))
	h.operations[req.ID] = &activation{receipt: receipt, server: server}
	return receipt, nil
}

func (h *Host) Probe(ctx context.Context, receipt contract.Receipt) (contract.Observation, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	result := contract.Observation{Receipt: receipt, CheckedAt: time.Now().UTC()}
	a := h.operations[receipt.OperationID]
	if a == nil || a.receipt != receipt || (receipt.Phase != contract.Active && receipt.Phase != contract.Candidate) {
		return result, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.server.URL+"/readyz", nil)
	if err != nil {
		return result, err
	}
	res, err := a.server.Client().Do(req)
	if err != nil {
		return result, err
	}
	defer res.Body.Close()
	result.Ready = res.StatusCode == http.StatusOK
	result.CheckedAt = time.Now().UTC()
	return result, nil
}

func (h *Host) Confirm(_ context.Context, receipt contract.Receipt) (contract.Receipt, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	a := h.operations[receipt.OperationID]
	if a == nil || a.receipt != receipt || receipt.Generation != h.last || receipt.Phase != contract.Candidate {
		return contract.Receipt{}, &contract.Problem{Reason: contract.Conflict, Message: "fixture candidate changed"}
	}
	if h.active != nil {
		h.stop(h.active)
	}
	a.receipt.Phase = contract.Active
	h.active = a
	return a.receipt, nil
}

func (h *Host) stop(a *activation) {
	a.server.Close()
	a.receipt.Phase = contract.Aborted
}

func (h *Host) Abort(_ context.Context, receipt contract.Receipt) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if a := h.operations[receipt.OperationID]; a != nil && a.receipt == receipt && receipt.Phase == contract.Candidate {
		h.stop(a)
	}
	return nil
}

func (h *Host) Status(_ context.Context, id string) (contract.Receipt, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if a := h.operations[id]; a != nil {
		return a.receipt, nil
	}
	return contract.Receipt{OperationID: id, Phase: contract.Unknown}, nil
}

func (h *Host) Current(_ context.Context, app contract.App, env contract.Environment) (contract.Receipt, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.active != nil && h.active.receipt.App == app.Slug && h.active.receipt.Env == env {
		return h.active.receipt, nil
	}
	return contract.Receipt{App: app.Slug, Env: env, Generation: h.last, Phase: contract.Unknown}, nil
}

func (h *Host) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, a := range h.operations {
		h.stop(a)
	}
}
