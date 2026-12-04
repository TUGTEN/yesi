package linuxhost

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/transport"
)

// supervisorDriver is used only under Host.mu. Every operation that acts on a
// writer is preceded by Host.observed comparing a fresh Inspect to the intent
// store. Carry that observation across the socket; never select a writer by PID.
type supervisorDriver struct {
	client   *http.Client
	observed GuestReport
}

func NewSupervisorDriver(socket string) ReattachDriver {
	t := &http.Transport{DisableCompression: true, MaxResponseHeaderBytes: 4096, IdleConnTimeout: 30 * time.Second,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}
	return &supervisorDriver{client: &http.Client{Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// Fixed operation names only. A lost reply never triggers a lifecycle retry.
func (d *supervisorDriver) call(ctx context.Context, op string, in, out any, limit time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil || len(b) > 16<<10 {
			return blocked()
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://runtime/v1/"+op, body)
	if err != nil {
		return blocked()
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := d.client.Do(req)
	if err != nil {
		return blocked()
	}
	defer res.Body.Close()
	if out == nil {
		if res.StatusCode != http.StatusNoContent {
			return blocked()
		}
		return nil
	}
	if res.StatusCode != http.StatusOK {
		return blocked()
	}
	var max int64 = 16 << 10
	if op == "forward" {
		max = 384 << 10
	}
	if transport.Decode(res.Body, max, out) != nil {
		return blocked()
	}
	return nil
}
func (d *supervisorDriver) Boot(ctx context.Context) error {
	return d.call(ctx, "boot", nil, nil, 3*time.Minute+10*time.Second)
}
func (d *supervisorDriver) Inspect(ctx context.Context) (GuestReport, error) {
	d.observed = GuestReport{}
	// Missing fields are not zero observations. In particular, a truncated
	// inspect reply must never authorize first boot as an empty volume.
	var wire struct {
		BootID   string            `json:"boot_id"`
		VolumeID string            `json:"volume_id"`
		Receipt  *contract.Receipt `json:"receipt"`
		Ready    *bool             `json:"ready"`
		PID      *int              `json:"pid"`
	}
	if err := d.call(ctx, "inspect", nil, &wire, 8*time.Second); err != nil {
		return GuestReport{}, err
	}
	if wire.Ready == nil || wire.PID == nil || wire.Receipt == nil {
		return GuestReport{}, blocked()
	}
	r := GuestReport{BootID: wire.BootID, VolumeID: wire.VolumeID, Receipt: *wire.Receipt, Ready: *wire.Ready, PID: *wire.PID}
	if r.BootID == "" || r.VolumeID == "" || r.PID < 0 || r.Ready && r.PID == 0 || r.Receipt == (contract.Receipt{}) && r.PID != 0 {
		return GuestReport{}, blocked()
	}
	d.observed = r
	return r, nil
}

type runtimeArtifact struct {
	Manifest contract.ArtifactManifest `json:"manifest"`
	Location string                    `json:"location"`
	Root     string                    `json:"root"`
}
type runtimeTransfer struct {
	Previous *contract.Receipt `json:"previous,omitempty"`
	Receipt  contract.Receipt  `json:"receipt"`
	Artifact runtimeArtifact   `json:"artifact"`
}

func (d *supervisorDriver) Prepare(ctx context.Context, p, r contract.Receipt, a contract.Artifact, root string) error {
	job := runtimeTransfer{Receipt: r, Artifact: runtimeArtifact{a.Manifest, a.Location, root}}
	if p != (contract.Receipt{}) {
		job.Previous = &p
	}
	return d.call(ctx, "prepare", job, nil, 6*time.Minute+10*time.Second)
}
func (d *supervisorDriver) Resume(ctx context.Context, r contract.Receipt, a contract.Artifact, root string) error {
	return d.call(ctx, "resume", runtimeTransfer{Receipt: r, Artifact: runtimeArtifact{a.Manifest, a.Location, root}}, nil, 6*time.Minute+10*time.Second)
}
func (d *supervisorDriver) act(ctx context.Context, op string) error {
	r := d.observed.Receipt
	if r.OperationID == "" {
		return blocked()
	}
	return d.call(ctx, op, struct {
		Receipt contract.Receipt `json:"receipt"`
	}{r}, nil, 2*time.Minute)
}
func (d *supervisorDriver) Confirm(ctx context.Context) error { return d.act(ctx, "confirm") }
func (d *supervisorDriver) Abort(ctx context.Context) error   { return d.act(ctx, "abort") }
func (d *supervisorDriver) Stop(ctx context.Context) error    { return d.act(ctx, "stop") }
func (d *supervisorDriver) Close() error                      { d.client.CloseIdleConnections(); return nil }

type forwardRequest struct {
	BootID   string           `json:"boot_id"`
	VolumeID string           `json:"volume_id"`
	Receipt  contract.Receipt `json:"receipt"`
	Method   string           `json:"method"`
	Path     string           `json:"path"`
	Headers  http.Header      `json:"headers"`
}

func (d *supervisorDriver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.EscapedPath()
	if r.URL.RawQuery != "" || r.URL.ForceQuery || r.URL.IsAbs() || !(path == "/version" && r.Method == "GET" || path == "/notes" && (r.Method == "GET" || r.Method == "POST")) {
		http.NotFound(w, r)
		return
	}
	if r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
		http.Error(w, "unexpected request body", 400)
		return
	}
	g := d.observed
	if !g.Ready || g.PID <= 0 || g.Receipt.Phase != contract.Active {
		http.Error(w, "runtime unavailable", 503)
		return
	}
	job := forwardRequest{g.BootID, g.VolumeID, g.Receipt, r.Method, path, make(http.Header)}
	if path == "/notes" {
		auth := r.Header.Values("Authorization")
		if len(auth) > 1 || len(auth) == 1 && len(auth[0]) > 2048 {
			http.Error(w, "invalid authorization", 400)
			return
		}
		if len(auth) == 0 || auth[0] == "" {
			w.Header().Set("WWW-Authenticate", `Basic realm="fixture"`)
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		job.Headers.Set("Authorization", auth[0])
	}
	var res struct {
		Status  int         `json:"status"`
		Headers http.Header `json:"headers"`
		Body    []byte      `json:"body"`
	}
	if d.call(r.Context(), "forward", job, &res, 15*time.Second) != nil || res.Status < 200 || res.Status > 599 || res.Status >= 300 && res.Status < 400 || len(res.Body) > 256<<10 {
		http.Error(w, "runtime unavailable", 503)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(res.Status)
	_, _ = w.Write(res.Body)
}
