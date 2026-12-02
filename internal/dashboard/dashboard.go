// Package dashboard renders a read-only view of an observer status snapshot.
package dashboard

import (
	"html/template"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/yesi-dev/yesi/internal/contract"
)

type environmentView struct {
	Status                contract.EnvironmentStatus
	URL                   string
	Readiness             string
	FailureLabel          string
	DuplicateBuildFailure bool
}
type pageView struct {
	App          string
	Status       *contract.AppStatus
	Demo         bool
	FromOverview bool
	Environments []environmentView
}

// Render writes a self-contained HTML status page. A nil status is unavailable.
func Render(w io.Writer, app string, status *contract.AppStatus, demo bool) error {
	return renderDetail(w, app, status, demo, false)
}

// RenderAppDetail adds navigation back to the private overview entry.
func RenderAppDetail(w io.Writer, app string, status *contract.AppStatus, demo bool) error {
	return renderDetail(w, app, status, demo, true)
}

func renderDetail(w io.Writer, app string, status *contract.AppStatus, demo, fromOverview bool) error {
	p := pageView{App: app, Status: status, Demo: demo, FromOverview: fromOverview}
	if status != nil {
		p.App = status.App.Slug
		for _, e := range status.Environments {
			v := environmentView{Status: e, Readiness: readiness(e.Current)}
			switch e.Env {
			case contract.Staging:
				v.URL = safeEndpoint(status.App.StagingURL)
			case contract.Production:
				v.URL = safeEndpoint(status.App.ProductionURL)
			}
			if e.Failure != nil {
				v.FailureLabel = "Deployment failure"
				if e.Failure.Reason == contract.BuildFailed {
					v.FailureLabel = "Build failure"
				}
				// The status producer may label the same staging build error as a deploy error.
				v.DuplicateBuildFailure = e.Env == contract.Staging && status.BuildFailure != nil && e.Failure.Message == status.BuildFailure.Message
			}
			p.Environments = append(p.Environments, v)
		}
	}
	return page.Execute(w, p)
}

func readiness(o *contract.Observation) string {
	if o == nil {
		return "No observation"
	}
	if !o.Ready {
		return "Not ready"
	}
	return "Ready"
}

func safeEndpoint(s string) string {
	if strings.TrimSpace(s) != s || strings.ContainsAny(s, "\r\n\t") {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil || u.Opaque != "" || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	return s
}
func display(s string) string {
	if s == "" {
		return "Not reported"
	}
	return s
}
func timestamp(t time.Time) string {
	if t.IsZero() {
		return "Not reported"
	}
	return t.UTC().Format("2006-01-02 15:04:05 UTC")
}

const dashboardStyle = `:root{color-scheme:light;--ink:#192921;--muted:#627268;--line:#dce5df;--green:#216346;--paper:#f4f7f3}*{box-sizing:border-box}body{margin:0;background:var(--paper);color:var(--ink);font:15px/1.5 system-ui,-apple-system,sans-serif}header{background:#163e30;color:#fff;padding:20px max(24px,calc((100vw - 1100px)/2));display:flex;justify-content:space-between;gap:20px;align-items:center}.brand{font-weight:800;letter-spacing:.12em}.mode{font-size:12px;border:1px solid #749587;border-radius:99px;padding:5px 10px}main{max-width:1100px;margin:auto;padding:48px 24px 80px}.eyebrow{text-transform:uppercase;letter-spacing:.14em;font-size:11px;font-weight:750;color:var(--green)}h1{font-size:clamp(32px,5vw,48px);line-height:1.1;letter-spacing:-.04em;margin:10px 0}h2{font-size:20px;margin:0;text-transform:capitalize}p{color:var(--muted)}.intro{margin-bottom:34px;overflow-wrap:anywhere}.grid{display:grid;grid-template-columns:repeat(auto-fit,minmax(min(100%,360px),1fr));gap:18px}.card,.notice{background:white;border:1px solid var(--line);border-radius:16px;padding:24px;box-shadow:0 8px 30px #19392908}.cardhead{display:flex;justify-content:space-between;align-items:center;gap:12px;border-bottom:1px solid var(--line);padding-bottom:18px}.badge{font-size:12px;font-weight:700;padding:5px 10px;border-radius:99px;background:#eaf3ed;color:#285b40}.badge.warn{background:#fff0e8;color:#943d20}dl{margin:10px 0 0}dt{color:var(--muted);font-size:12px;margin-top:16px}dd{margin:3px 0 0;overflow-wrap:anywhere;font-weight:550}code{font-size:12px;overflow-wrap:anywhere}.failure{margin-top:22px;background:#fff5ef;border:1px solid #f5d7c5;border-radius:10px;padding:14px}.failure strong{color:#883b20}.failure p{color:#653e30;margin:5px 0 0;overflow-wrap:anywhere}a{color:#176543}footer{color:var(--muted);font-size:12px;margin-top:32px}@media(max-width:500px){main{padding-top:32px}.card{padding:20px}header{padding:16px 24px}}`

var page = template.Must(template.New("dashboard").Funcs(template.FuncMap{"display": display, "timestamp": timestamp}).Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>{{.App}} · yesi</title>
<style>
` + dashboardStyle + `.back{margin:0 0 20px;font-weight:650}
</style></head><body><header><div class="brand">YESI <span style="font-weight:400;letter-spacing:0"> / dashboard</span></div><span class="mode">{{if .Demo}}DEMO · FIXTURE DATA{{else}}READ ONLY{{end}}</span></header><main>{{if .FromOverview}}<nav class="back" aria-label="Dashboard"><a href="../">← All apps</a></nav>{{end}}<div class="intro"><div class="eyebrow">App overview</div><h1>{{.App}}</h1>{{if .Status}}<p>Repository · {{display .Status.App.Repository.Name}}</p>{{else}}<p>Status unavailable</p>{{end}}</div>
{{if .Status}}{{if .Status.BuildFailure}}<section class="notice failure"><strong>Build failure</strong><p>{{.Status.BuildFailure.Message}}</p></section><br>{{end}}
<div class="grid">{{range .Environments}}<section class="card"><div class="cardhead"><h2>{{.Status.Env}}</h2><span class="badge{{if ne .Readiness "Ready"}} warn{{end}}">{{.Readiness}}</span></div><dl><dt>Endpoint</dt><dd>{{if .URL}}<a href="{{.URL}}">{{.URL}}</a>{{else}}Not reported{{end}}</dd>
<dt>Desired commit</dt><dd><code>{{display .Status.DesiredCommit}}</code></dd>
<dt>{{if eq .Readiness "Ready"}}Serving commit{{else}}Observed commit{{end}}</dt><dd><code>{{if .Status.Current}}{{display .Status.Current.Commit}}{{else}}Not reported{{end}}</code></dd>
<dt>Artifact digest</dt><dd><code>{{if .Status.Current}}{{display .Status.Current.Digest}}{{else}}Not reported{{end}}</code></dd>
<dt>Generation</dt><dd>{{if .Status.Current}}{{.Status.Current.Generation}}{{else}}Not reported{{end}}</dd>
<dt>Last probe</dt><dd>{{if .Status.Current}}{{timestamp .Status.Current.CheckedAt}}{{else}}Not reported{{end}}</dd>{{if .Status.LastBackupAt}}<dt>Last backup</dt><dd>{{timestamp .Status.LastBackupAt}}</dd>{{end}}</dl>{{if .Status.Failure}}<div class="failure"><strong>{{if .DuplicateBuildFailure}}Build failure{{else}}{{.FailureLabel}}{{end}}</strong>{{if not .DuplicateBuildFailure}}<p>{{.Status.Failure.Message}}</p>{{end}}{{if .Status.FailedCommit}}<p>Failed commit · <code>{{.Status.FailedCommit}}</code></p>{{end}}</div>{{end}}</section>{{end}}</div>{{if not .Environments}}<div class="notice">No environments reported.</div>{{end}}{{else}}<section class="notice"><strong>Observer unavailable</strong><p>Unable to load the current status. No deployment state is shown.</p></section>{{end}}<footer>Read-only snapshot · No actions available</footer></main></body></html>`))
