package control

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/statedb"
	"github.com/yesi-dev/yesi/internal/testfixture"
)

type stagingBuilder struct {
	builder
	class contract.BuildClass
}

func (b stagingBuilder) Build(ctx context.Context, req contract.BuildRequest, log contract.Log) (contract.Artifact, error) {
	a, err := b.builder.Build(ctx, req, log)
	a.Manifest.Class = b.class
	return a, err
}

func TestStagingArtifactPolicy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		class  contract.BuildClass
		cached bool
	}{
		{"reject fresh fixture", contract.DevFixture, false},
		{"reject cached fixture", contract.DevFixture, true},
		{"replace cached fixture with guest", contract.LinuxGuest, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db, err := statedb.Open(filepath.Join(t.TempDir(), "state.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			host := testfixture.NewHost()
			t.Cleanup(host.Close)
			app := contract.App{
				Slug: "notes", Repository: contract.Repository{ID: 1, InstallationID: 2, Name: "owner/notes"},
				StagingURL: "https://stage.example", TargetSystem: "x86_64-linux",
			}
			c, err := NewStaging(db, &provider{repo: app.Repository, head: sha}, stagingBuilder{class: tc.class}, host, app)
			if err != nil {
				t.Fatal(err)
			}
			enroll := contract.Request{Version: 1, Verb: contract.Enroll, Repo: app.Repository.Name, BuildNow: true}
			if r := c.Handle(ctx, contract.Admin, enroll); r.OK || r.Problem.Reason != contract.Ineligible {
				t.Fatalf("accepted staging build-now: %+v", r)
			}
			enroll.BuildNow = false
			if r := c.Handle(ctx, contract.Admin, enroll); !r.OK {
				t.Fatal(r.Problem)
			}
			if err := c.Enqueue(ctx, event("push", sha)); err != nil {
				t.Fatal(err)
			}
			if tc.cached {
				old, err := (builder{}).Build(ctx, contract.BuildRequest{App: app, Revision: contract.Revision{Repository: app.Repository, Commit: sha}}, nil)
				if err != nil {
					t.Fatal(err)
				}
				raw, err := json.Marshal(old.Manifest)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := db.Exec(`UPDATE jobs SET artifact=?`, string(raw)); err != nil {
					t.Fatal(err)
				}
				req := contract.Request{Version: 1, Verb: contract.WaitBuild, App: app.Slug, Commit: sha, TimeoutMS: 100}
				if r := c.Handle(ctx, contract.Observe, req); r.OK || r.Problem.Reason != contract.InternalError {
					t.Fatalf("reported cached fixture as built: %+v", r)
				}
			}
			run(t, c)
			r := wait(t, c, contract.WaitReady, sha)
			if tc.class == contract.LinuxGuest {
				if !r.OK || r.Ready == nil || r.Ready.Commit != sha {
					t.Fatalf("guest not activated: %+v", r)
				}
				return
			}
			if r.OK {
				t.Fatalf("fixture activated by staging: %+v", r)
			}
			current, err := host.Current(ctx, app, contract.Staging)
			if err != nil || current.Phase == contract.Active {
				t.Fatalf("no guest should be active: %+v, %v", current, err)
			}
		})
	}
}
