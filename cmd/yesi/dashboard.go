package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/dashboard"
	"github.com/yesi-dev/yesi/internal/transport"
)

type dashboardView struct {
	targets  []dashboardTarget
	overview bool
	demo     map[string]*contract.AppStatus // non-nil in demo mode, including unavailable examples
}

func singleDashboard(app, socket string, demo bool, scenario string) dashboardView {
	v := dashboardView{targets: []dashboardTarget{{App: app, Socket: socket}}}
	if demo {
		v.demo = map[string]*contract.AppStatus{app: dashboard.DemoStatus(app, scenario)}
	}
	return v
}

func runDashboard(args []string, out, errout io.Writer) int {
	fail := func() int {
		fmt.Fprintln(errout, "invalid_request: use dashboard [--demo | --config FILE] or dashboard APP [--demo | --socket PATH]")
		return 2
	}
	app := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		app, args = args[0], args[1:]
		if !contract.ValidSlug(app) {
			return fail()
		}
	}
	fs := flag.NewFlagSet("dashboard", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	socket := fs.String("socket", "", "app observer socket")
	config := fs.String("config", "", "app inventory")
	demo := fs.Bool("demo", false, "demo")
	scenario := fs.String("scenario", "healthy", "app demo scenario")
	if err := fs.Parse(args); err == flag.ErrHelp {
		fmt.Fprintln(out, "Usage: yesi dashboard [--demo | --config FILE]\n       yesi dashboard APP --socket PATH\n       yesi dashboard APP --demo [--scenario healthy|failed]\nWithout flags, reads yesi/dashboard.json in your user config directory.")
		return 0
	} else if err != nil || fs.NArg() != 0 {
		return fail()
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	var v dashboardView
	if app != "" {
		if set["config"] || (*demo && set["socket"]) || (!*demo && (*socket == "" || set["scenario"])) || (*scenario != "healthy" && *scenario != "failed") {
			return fail()
		}
		v = singleDashboard(app, *socket, *demo, *scenario)
	} else {
		if set["socket"] || set["scenario"] || (set["config"] && (*config == "" || *demo)) {
			return fail()
		}
		v.overview = true
		var err error
		switch {
		case *demo:
			v.demo = make(map[string]*contract.AppStatus)
			for _, example := range dashboard.DemoOverview() {
				v.targets = append(v.targets, dashboardTarget{App: example.App})
				v.demo[example.App] = example.Status
			}
		case set["config"]:
			v.targets, err = readDashboardInventory(*config)
		default:
			v.targets, err = defaultDashboardInventory()
		}
		if err != nil {
			fmt.Fprintln(errout, "invalid_request: could not load dashboard inventory; expected a JSON file with an apps array of unique app and absolute socket entries")
			return 2
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := serveDashboard(ctx, out, v); err != nil {
		fmt.Fprintln(errout, "dashboard unavailable")
		return 6
	}
	return 0
}

func serveDashboard(ctx context.Context, out io.Writer, view dashboardView) error {
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		return err
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer listener.Close()
	host := listener.Addr().String()
	path := "/" + hex.EncodeToString(token[:])
	if view.overview {
		path += "/"
	}
	server := &http.Server{
		Handler:           dashboardHandler(host, path, view),
		BaseContext:       func(net.Listener) context.Context { return ctx },
		DisableGeneralOptionsHandler: true,
		ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 30 * time.Second,
		MaxHeaderBytes: 8 << 10, ErrorLog: log.New(io.Discard, "", 0),
	}
	if _, err := fmt.Fprintf(out, "http://%s%s\n", host, path); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	select {
	case err := <-done:
		if err == http.ErrServerClosed {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdown); err != nil {
			// A browser may have opened a connection without sending a request.
			err = server.Close()
			<-done
			return err
		}
		<-done
		return nil
	}
}

func dashboardHandler(host, path string, view dashboardView) http.Handler {
	details := make(map[string]dashboardTarget, len(view.targets))
	for _, target := range view.targets {
		route := path
		if view.overview {
			route += "apps/" + target.App
		}
		details[route] = target
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		target, detail := details[r.URL.Path]
		overview := view.overview && r.URL.Path == path
		if r.Host != host || r.RequestURI != r.URL.Path || r.URL.RawPath != "" || (!overview && !detail) {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		var body bytes.Buffer
		var err error
		code := http.StatusOK
		if overview {
			err = dashboard.RenderOverview(&body, view.snapshots(ctx), view.demo != nil)
		} else {
			status := view.status(ctx, target)
			if status == nil {
				code = http.StatusServiceUnavailable
			}
			if view.overview {
				err = dashboard.RenderAppDetail(&body, target.App, status, view.demo != nil)
			} else {
				err = dashboard.Render(&body, target.App, status, view.demo != nil)
			}
		}
		if err != nil {
			http.Error(w, "dashboard unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(code)
		_, _ = w.Write(body.Bytes())
	})
}

// Every app gets its own Status request under the same deadline. A missing or
// slow observer must not make healthy neighbors disappear from the overview.
func (view dashboardView) snapshots(ctx context.Context) []dashboard.AppSnapshot {
	snapshots := make([]dashboard.AppSnapshot, len(view.targets))
	var pending sync.WaitGroup
	for i, target := range view.targets {
		pending.Go(func() {
			snapshots[i] = dashboard.AppSnapshot{App: target.App, Status: view.status(ctx, target)}
		})
	}
	pending.Wait()
	return snapshots
}

func (view dashboardView) status(ctx context.Context, target dashboardTarget) *contract.AppStatus {
	if view.demo != nil {
		return view.demo[target.App]
	}
	reply, err := transport.UnixRequest(ctx, target.Socket, contract.Request{
		Version: contract.ProtocolVersion, Verb: contract.Status, App: target.App,
	})
	if err != nil || !reply.OK || reply.Problem != nil || reply.Status == nil || reply.Status.App.Slug != target.App || reply.App != nil || reply.Artifact != nil || reply.Ready != nil || len(reply.Logs) != 0 {
		return nil
	}
	return reply.Status
}
