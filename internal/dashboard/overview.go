package dashboard

import (
	"html/template"
	"io"

	"github.com/yesi-dev/yesi/internal/contract"
)

// AppSnapshot pairs an inventory entry with its fresh observer response. A nil
// Status means the observer did not return data for this entry.
type AppSnapshot struct {
	App    string
	Status *contract.AppStatus
}

type environmentSummary struct {
	Name       string
	Readiness  string
	Desired    string
	Observed   string
	ProbeReady bool
	Failure    string
}

type appSummary struct {
	App          string
	Repository   string
	Unavailable  bool
	BuildFailed  bool
	Environments [2]environmentSummary
}

// RenderOverview writes the private inventory view without consulting the
// controller or treating an unobserved state as an app outage.
func RenderOverview(w io.Writer, snapshots []AppSnapshot, demo bool) error {
	apps := make([]appSummary, 0, len(snapshots))
	for _, snapshot := range snapshots {
		app := appSummary{App: snapshot.App, Unavailable: snapshot.Status == nil}
		if s := snapshot.Status; s != nil {
			app.Repository = s.App.Repository.Name
			app.BuildFailed = s.BuildFailure != nil
			app.Environments = [2]environmentSummary{{Name: "Staging", Readiness: "Not reported"}, {Name: "Production", Readiness: "Not reported"}}
			for _, env := range s.Environments {
				var summary *environmentSummary
				switch env.Env {
				case contract.Staging:
					summary = &app.Environments[0]
				case contract.Production:
					summary = &app.Environments[1]
				default:
					continue
				}
				summary.Readiness = readiness(env.Current)
				summary.Desired = env.DesiredCommit
				if env.Current != nil {
					summary.Observed = env.Current.Commit
					summary.ProbeReady = env.Current.Ready
				}
				if env.Failure != nil {
					if env.Failure.Reason == contract.BuildFailed || (env.Env == contract.Staging && app.BuildFailed && env.Failure.Message == s.BuildFailure.Message) {
						summary.Failure = "Build failed"
					} else {
						summary.Failure = "Deployment issue"
					}
				}
			}
			if app.Environments[0].Failure == "Build failed" {
				app.BuildFailed = false // show the failure once, in staging
			}
		}
		apps = append(apps, app)
	}
	return overview.Execute(w, struct {
		Apps []appSummary
		Demo bool
	}{apps, demo})
}

func shortCommit(commit string) string {
	if contract.ValidCommit(commit) {
		return commit[:12]
	}
	return commit
}

var overview = template.Must(template.New("overview").Funcs(template.FuncMap{"shortCommit": shortCommit}).Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>All apps · yesi</title>
<style>` + dashboardStyle + `
.apps{display:grid;grid-template-columns:repeat(auto-fit,minmax(min(100%,292px),1fr));gap:18px;align-items:start}
.apps .card{min-width:0;overflow-wrap:anywhere}.app-title{text-transform:none}.app-title a{color:var(--ink);text-underline-offset:.18em}.app-title a:hover{color:var(--green)}
.repo{margin:6px 0 0}.envs{list-style:none;padding:0;margin:20px 0 0}.env{border-top:1px solid var(--line);padding:14px 0}.env:last-child{padding-bottom:0}
.envhead{display:flex;justify-content:space-between;align-items:center;gap:8px}.envhead h3{font-size:14px;margin:0}.envhead .badge{white-space:nowrap}.badge.neutral{background:#f1f3f1;color:#455a50}.env dl{display:grid;grid-template-columns:auto minmax(0,1fr);gap:3px 12px;margin:10px 0 0}.env dt,.env dd{margin:0}.env dd{font-size:12px}.issue{margin:9px 0 0;color:#883b20;font-weight:700;font-size:13px}.unavailable{border-top:1px solid var(--line);margin:20px 0 0;padding:14px 0 0}
</style></head>
<body><header><div class="brand">YESI <span style="font-weight:400;letter-spacing:0"> / dashboard</span></div><span class="mode">{{if .Demo}}DEMO · FIXTURE DATA{{else}}READ ONLY{{end}}</span></header>
<main><div class="intro"><div class="eyebrow">Deployment overview</div><h1>All apps</h1><p>{{len .Apps}} configured {{if eq (len .Apps) 1}}app{{else}}apps{{end}}. Select an app for its deployment details.</p></div>
{{if .Apps}}<div class="apps">
{{range .Apps}}<article class="card">
<h2 class="app-title"><a href="apps/{{.App}}">{{.App}}</a></h2>{{if .Repository}}<p class="repo">{{.Repository}}</p>{{end}}
{{if .Unavailable}}<p class="unavailable"><strong>Observer unavailable</strong><br>No deployment state reported.</p>{{else}}
{{if .BuildFailed}}<p class="issue">Desired build failed</p>{{end}}
<ul class="envs">{{range .Environments}}<li class="env">
<div class="envhead"><h3>{{.Name}}</h3><span class="badge{{if eq .Readiness "Not ready"}} warn{{else if ne .Readiness "Ready"}} neutral{{end}}">{{.Readiness}}</span></div>
{{if or .Desired .Observed}}<dl>{{if .Desired}}<dt>Desired</dt><dd><code>{{shortCommit .Desired}}</code></dd>{{end}}
{{if .Observed}}<dt>{{if .ProbeReady}}Serving{{else}}Observed{{end}}</dt><dd><code>{{shortCommit .Observed}}</code></dd>{{end}}</dl>{{end}}
{{if .Failure}}<p class="issue">{{.Failure}}</p>{{end}}
</li>{{end}}</ul>{{end}}
</article>{{end}}</div>{{else}}<section class="notice"><strong>No apps configured</strong><p>Add apps and local observer sockets to your dashboard inventory, then restart yesi dashboard.</p></section>{{end}}
<footer>Read-only snapshots · Refresh for current status</footer></main></body></html>`))
