package supervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/yesi-dev/yesi/internal/guestruntime"
)

const (
	smallBody = 8 << 10
	jobBody   = 32 << 10
)

// Handler is the complete private RPC surface. There are no test, debug,
// mutation, or arbitrary-proxy routes.
func (s *Supervisor) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/v1/inspect", s.typed(smallBody, 30*time.Second, func(ctx context.Context, _ []byte) (any, error) {
		return s.inspect(ctx)
	}))
	mux.Handle("/v1/boot", s.typed(smallBody, time.Duration(s.cfg.Limits.BootTimeoutSeconds+60)*time.Second, func(ctx context.Context, _ []byte) (any, error) {
		return nil, s.boot(ctx)
	}))
	mux.Handle("/v1/prepare", s.typed(jobBody, time.Duration(s.cfg.Limits.OperationTimeoutSeconds+60)*time.Second, func(ctx context.Context, body []byte) (any, error) {
		var req guestruntime.PrepareRequest
		if err := decodeJSON(body, &req); err != nil {
			return nil, refuse("invalid prepare request")
		}
		return nil, s.prepare(ctx, req)
	}))
	mux.Handle("/v1/confirm", s.typed(smallBody, time.Duration(s.cfg.Limits.OperationTimeoutSeconds+60)*time.Second, func(ctx context.Context, body []byte) (any, error) {
		var req guestruntime.ReceiptRequest
		if err := decodeJSON(body, &req); err != nil {
			return nil, refuse("invalid confirm request")
		}
		return nil, s.confirm(ctx, req)
	}))
	mux.Handle("/v1/abort", s.typed(smallBody, time.Duration(s.cfg.Limits.OperationTimeoutSeconds+60)*time.Second, func(ctx context.Context, body []byte) (any, error) {
		var req guestruntime.ReceiptRequest
		if err := decodeJSON(body, &req); err != nil {
			return nil, refuse("invalid abort request")
		}
		return nil, s.abort(ctx, req)
	}))
	mux.Handle("/v1/stop", s.typed(smallBody, time.Duration(s.cfg.Limits.OperationTimeoutSeconds+60)*time.Second, func(ctx context.Context, body []byte) (any, error) {
		var req guestruntime.ReceiptRequest
		if err := decodeJSON(body, &req); err != nil {
			return nil, refuse("invalid stop request")
		}
		return nil, s.stop(ctx, req)
	}))
	mux.Handle("/v1/resume", s.typed(jobBody, time.Duration(s.cfg.Limits.OperationTimeoutSeconds+60)*time.Second, func(ctx context.Context, body []byte) (any, error) {
		var req guestruntime.ResumeRequest
		if err := decodeJSON(body, &req); err != nil {
			return nil, refuse("invalid resume request")
		}
		return nil, s.resume(ctx, req)
	}))
	mux.Handle("/v1/forward", s.typed(smallBody, time.Duration(s.cfg.Limits.ForwardTimeoutSeconds+10)*time.Second, func(ctx context.Context, body []byte) (any, error) {
		var req guestruntime.ForwardRequest
		if err := decodeJSON(body, &req); err != nil {
			return nil, refuse("invalid forward request")
		}
		reply, err := s.forward(ctx, req)
		if err != nil {
			return nil, err
		}
		return reply, nil
	}))
	mux.HandleFunc("/v1/health", s.health)
	return mux
}

func (s *Supervisor) typed(maxBody int64, timeout time.Duration, fn func(context.Context, []byte) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil {
			writeError(w, http.StatusBadRequest, "request body rejected")
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed {
			writeError(w, http.StatusServiceUnavailable, "runtime is shutting down")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		result, err := fn(ctx, body)
		if err != nil {
			if detail, ok := asRefusal(err); ok {
				writeError(w, http.StatusConflict, detail.message)
				return
			}
			s.log("guest runtime refused %s", r.URL.Path)
			writeError(w, http.StatusConflict, "guest runtime refused the operation")
			return
		}
		if result == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeJSON(w, http.StatusOK, result)
	}
}

func (s *Supervisor) health(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	health := guestruntime.Health{Version: guestruntime.ProtocolVersion}
	if !s.mu.TryLock() {
		health.VM = "busy"
		writeJSON(w, http.StatusOK, health)
		return
	}
	defer s.mu.Unlock()
	health.VM = s.state.VM
	health.BootID = s.state.BootID
	health.VolumeID = s.state.VolumeID
	if s.vm != nil && s.vm.Running() {
		health.VM = "running"
	}
	writeJSON(w, http.StatusOK, health)
}

func decodeJSON(body []byte, target any) error {
	if len(bytes.TrimSpace(body)) == 0 {
		return fmt.Errorf("empty request")
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if decoder.More() {
		return fmt.Errorf("trailing request data")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	data, err := json.Marshal(value)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not encode the reply")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, struct {
		Error string `json:"error"`
	}{message})
}
