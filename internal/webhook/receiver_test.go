package webhook

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yesi-dev/yesi/internal/contract"
)

func TestReceive(t *testing.T) {
	const payload = "{ \"test\": true }\n"
	for _, test := range []struct {
		name, method, path    string
		kind                  contract.EventKind
		authErr, enqueueErr   error
		status                int
		wantAuth, wantEnqueue bool
	}{
		{"push", "POST", Path, contract.Push, nil, nil, 202, true, true},
		{"ping", "POST", Path, contract.Ping, nil, nil, 204, true, false},
		{"invalid signature", "POST", Path, "", &contract.Problem{Reason: contract.Unauthorized}, nil, 401, true, false},
		{"unregistered", "POST", Path, contract.Push, nil, &contract.Problem{Reason: contract.Ineligible}, 422, true, true},
		{"not durable", "POST", Path, contract.Push, nil, errors.New("private db error"), 503, true, true},
		{"unexpected method", "GET", Path, "", nil, nil, 405, false, false},
		{"unknown path", "POST", "/admin", "", nil, nil, 404, false, false},
		{"escaped path", "POST", "/%67ithub/webhook", "", nil, nil, 404, false, false},
		{"query", "POST", Path + "?", "", nil, nil, 404, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			var authenticated, queued bool
			handler := New(func(_ http.Header, b []byte) (contract.Event, error) {
				authenticated = true
				if string(b) != payload {
					t.Errorf("signature was not given exact bytes: %q", b)
				}
				return contract.Event{Kind: test.kind, DeliveryID: "example"}, test.authErr
			}, func(_ context.Context, event contract.Event) error {
				queued = true
				if !authenticated || event.DeliveryID != "example" || event.Kind != test.kind {
					t.Errorf("enqueued unverified event: %+v", event)
				}
				return test.enqueueErr
			})
			r := httptest.NewRequest(test.method, test.path, strings.NewReader(payload))
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != test.status || w.Body.Len() != 0 || authenticated != test.wantAuth || queued != test.wantEnqueue {
				t.Fatalf("status=%d body=%q authenticated=%v queued=%v", w.Code, w.Body.String(), authenticated, queued)
			}
		})
	}
}

func TestOversizedStreamingDelivery(t *testing.T) {
	handler := New(func(http.Header, []byte) (contract.Event, error) {
		t.Fatal("authenticated oversized body")
		return contract.Event{}, nil
	}, nil)
	r := httptest.NewRequest(http.MethodPost, Path, strings.NewReader(strings.Repeat("a", MaxBodyBytes+1)))
	r.ContentLength = -1
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("got %d", w.Code)
	}
}
