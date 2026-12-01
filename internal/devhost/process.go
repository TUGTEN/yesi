package devhost

import (
	"context"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/yesi-dev/yesi/internal/contract"
)

type process struct {
	receipt   contract.Receipt
	cmd       *exec.Cmd
	tempDir   string
	done      chan struct{}
	transport *http.Transport
	proxy     http.Handler
	lastProbe time.Time
	stopping  bool
}

func (h *Host) start(exe string, receipt contract.Receipt) (*process, error) {
	dir, err := os.MkdirTemp("", "yesi-fixture-")
	if err != nil {
		return nil, problem(contract.DeployFailed, "could not allocate a private fixture endpoint")
	}
	socket := filepath.Join(dir, "app.sock")
	// Unix-domain socket address limits differ by OS; use the stricter
	// Darwin limit and fail before starting any process.
	if len(socket) >= 104 {
		_ = os.RemoveAll(dir)
		return nil, problem(contract.DeployFailed, "temporary directory path is too long for a dev fixture socket")
	}

	cmd := exec.Command(exe)
	cmd.Dir = filepath.Join(h.cfg.Root, "data")
	// Never pass GitHub credentials, agent environment, or operator secrets
	// other than this synthetic fixture's own login password.
	cmd.Env = []string{
		"LISTEN_ADDR=unix:" + socket,
		"DATA_DIR=" + cmd.Dir,
		"YESI_COMMIT=" + receipt.Commit,
		"YESI_FIXTURE_PASSWORD=" + h.cfg.Password,
	}
	cmd.ExtraFiles = []*os.File{h.lease}
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(dir)
		return nil, problem(contract.DeployFailed, "could not start the fixture")
	}
	p := &process{receipt: receipt, cmd: cmd, tempDir: dir, done: make(chan struct{})}
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	p.transport = &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socket)
		},
		ResponseHeaderTimeout: 3 * time.Second,
		IdleConnTimeout:       15 * time.Second,
		MaxIdleConns:          4,
	}
	p.proxy = &httputil.ReverseProxy{
		Transport: p.transport,
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(&url.URL{Scheme: "http", Host: "fixture"})
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			w.WriteHeader(http.StatusServiceUnavailable)
		},
	}
	go func() {
		_ = cmd.Wait()
		// This directory was created exclusively for this generation.
		_ = os.RemoveAll(dir)
		close(p.done)
	}()
	return p, nil
}

func (p *process) running() bool {
	if p.done == nil {
		return false
	}
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

func (p *process) ready(ctx context.Context, commit string) bool {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://fixture/readyz", nil)
	if err != nil {
		return false
	}
	// RoundTrip never follows redirects and always uses this process's socket.
	resp, err := p.transport.RoundTrip(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK && resp.Header.Get("X-Yesi-Commit") == commit
}

// stop closes the route first and guarantees the process has exited before
// returning success, so the next activation can reuse the same DATA_DIR.
func (p *process) stop() error {
	p.stopping = true
	if p.running() {
		_ = p.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-p.done:
		case <-time.After(2 * time.Second):
			_ = p.cmd.Process.Kill()
			select {
			case <-p.done:
			case <-time.After(2 * time.Second):
				return problem(contract.Blocked, "could not confirm the old fixture process had exited")
			}
		}
	}
	p.transport.CloseIdleConnections()
	p.receipt.Phase = contract.Aborted
	return nil
}
