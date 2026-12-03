package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"

	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/guestruntime"
)

// forward relays exactly one reviewed fixture route to the app on guest
// loopback after independently confirming the active writer.
func (a *Agent) forward(ctx context.Context) ([]byte, error) {
	if _, err := a.ensure(ctx); err != nil {
		return nil, err
	}
	if _, err := a.handoffPath(ctx); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(filepath.Join(a.HandoffMount, guestruntime.GuestForwardFile))
	if err != nil || len(b) == 0 || len(b) > 16<<10 {
		return nil, fmt.Errorf("forward request is unavailable")
	}
	var job guestruntime.ForwardJob
	decoder := json.NewDecoder(bytes.NewReader(b))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&job); err != nil {
		return nil, fmt.Errorf("forward request is invalid")
	}
	if err := guestruntime.ValidateForwardJob(job, a.VolumeID, guestruntime.MaxForwardBytes); err != nil {
		return nil, err
	}
	current, exists, err := a.currentReceipt()
	if err != nil {
		return nil, err
	}
	if !exists || current != job.Receipt || current.Phase != contract.Active {
		return nil, fmt.Errorf("forward requires the exact active receipt")
	}
	if ready, _ := a.ready(ctx, current); !ready {
		return nil, fmt.Errorf("forward requires a ready writer")
	}
	req, err := http.NewRequestWithContext(ctx, job.Method, a.Origin+job.Path, nil)
	if err != nil {
		return nil, err
	}
	if job.Authorization != "" {
		req.Header.Set("Authorization", job.Authorization)
	}
	res, err := a.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("app did not answer")
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, job.MaxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("app response could not be read")
	}
	if int64(len(body)) > job.MaxResponseBytes {
		return nil, fmt.Errorf("app response exceeded its bound")
	}
	headers := make(map[string][]string)
	for name, values := range res.Header {
		if !guestruntime.ResponseHeaderAllowed(name) {
			continue
		}
		for _, value := range values {
			if len(value) > 4096 {
				continue
			}
			headers[name] = append(headers[name], value)
		}
	}
	return json.Marshal(guestruntime.ForwardResponse{Status: res.StatusCode, Headers: headers, Body: body})
}
