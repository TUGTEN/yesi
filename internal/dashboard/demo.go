package dashboard

import (
	"strings"
	"time"

	"github.com/yesi-dev/yesi/internal/contract"
)

// DemoStatus returns deterministic, illustrative data; scenario is healthy or failed.
func DemoStatus(app string, scenario string) *contract.AppStatus {
	b := strings.Repeat("b", 40)
	c := strings.Repeat("c", 40)
	s := &contract.AppStatus{App: contract.App{Slug: app, Repository: contract.Repository{Name: "example/" + app}, StagingURL: "https://staging.example.invalid"}, Environments: []contract.EnvironmentStatus{{Env: contract.Staging, DesiredCommit: b, Current: &contract.Observation{Receipt: contract.Receipt{App: app, Env: contract.Staging, Commit: b, Digest: "sha256:" + strings.Repeat("b", 64), Generation: 2, Phase: contract.Active}, CheckedAt: time.Date(2025, 1, 15, 12, 0, 0, 0, time.UTC), Ready: true}}}}
	if scenario == "failed" {
		s.Environments[0].DesiredCommit = c
		s.Environments[0].FailedCommit = c
		s.Environments[0].Failure = &contract.Problem{Reason: contract.BuildFailed, Message: "Fixture build failed"}
		s.BuildFailure = &contract.Problem{Reason: contract.BuildFailed, Message: "Fixture build failed"}
	}
	return s
}

// DemoOverview illustrates independent app and environment states without a socket.
func DemoOverview() []AppSnapshot {
	notes := DemoStatus("notes", "healthy")
	notes.App.StagingURL = "https://staging.notes.example.invalid"
	notes.Environments[0].DesiredCommit = strings.Repeat("a", 40)
	notes.Environments[0].Current.Commit = notes.Environments[0].DesiredCommit
	notes.Environments[0].Current.Digest = "sha256:" + strings.Repeat("a", 64)

	site := DemoStatus("site", "failed")
	site.App.StagingURL = "https://staging.site.example.invalid"
	site.App.ProductionURL = "https://site.example.invalid"
	production := *site.Environments[0].Current
	production.Env = contract.Production
	production.Commit = strings.Repeat("d", 40)
	production.Digest = "sha256:" + strings.Repeat("d", 64)
	production.Ready = false
	site.Environments = append(site.Environments, contract.EnvironmentStatus{Env: contract.Production, DesiredCommit: production.Commit, Current: &production})

	return []AppSnapshot{{App: "notes", Status: notes}, {App: "site", Status: site}, {App: "worker"}}
}
