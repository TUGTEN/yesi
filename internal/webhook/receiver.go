// Package webhook exposes only the bounded public receive endpoint.
package webhook

import (
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/yesi-dev/yesi/internal/contract"
)

const (
	Path         = "/github/webhook"
	MaxBodyBytes = 1 << 20
)

type Authenticate func(http.Header, []byte) (contract.Event, error)
type Enqueue func(context.Context, contract.Event) error

// New returns an ingress handler; authentication, authorization and enqueue
// remain pluggable. Enqueue must not return success until state is durable.
func New(authenticate Authenticate, enqueue Enqueue) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != Path || r.URL.EscapedPath() != Path || r.URL.RawQuery != "" || r.URL.ForceQuery {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.ContentLength > MaxBodyBytes {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBodyBytes))
		if err != nil {
			var limit *http.MaxBytesError
			if errors.As(err, &limit) {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
			} else {
				w.WriteHeader(http.StatusBadRequest)
			}
			return
		}
		event, err := authenticate(r.Header, body)
		if err != nil {
			w.WriteHeader(errorStatus(err))
			return
		}
		switch event.Kind {
		case contract.Ping:
			w.WriteHeader(http.StatusNoContent)
			return
		case contract.Push, contract.Release:
		default:
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		if err := enqueue(r.Context(), event); err != nil {
			w.WriteHeader(errorStatus(err))
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})
}

func errorStatus(err error) int {
	var problem *contract.Problem
	if errors.As(err, &problem) {
		switch problem.Reason {
		case contract.Unauthorized:
			return http.StatusUnauthorized
		case contract.InvalidRequest:
			return http.StatusBadRequest
		case contract.Ineligible, contract.NotFound, contract.Conflict, contract.Superseded:
			return http.StatusUnprocessableEntity
		}
	}
	return http.StatusServiceUnavailable
}
