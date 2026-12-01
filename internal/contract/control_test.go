package contract

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func TestProtocolGolden(t *testing.T) {
	sha := "0123456789abcdef0123456789abcdef01234567"
	req := Request{Version: ProtocolVersion, Verb: WaitReady, App: "notes", Env: Staging, Commit: sha, TimeoutMS: 5000}
	if problem := req.Validate(); problem != nil {
		t.Fatal(problem)
	}
	for file, value := range map[string]any{
		"wait-ready": req,
		"ready": Reply{Version: ProtocolVersion, OK: true, Ready: &Observation{
			Receipt: Receipt{OperationID: "test-op-1", App: "notes", Env: Staging, Commit: sha,
				Digest: "sha256:" + strings.Repeat("a", 64), Generation: 2, Phase: Active},
			CheckedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Ready: true,
		}},
		"superseded": Failure(Superseded, "a newer revision is desired"),
	} {
		t.Run(file, func(t *testing.T) {
			want, err := os.ReadFile("testdata/" + file + ".json")
			if err != nil {
				t.Fatal(err)
			}
			got, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(bytes.TrimSpace(want), got) {
				t.Fatalf("got %s\nwant %s", got, want)
			}
		})
	}
}

func TestRequestValidation(t *testing.T) {
	for _, req := range []Request{
		{Version: 2, Verb: Status, App: "notes"},
		{Version: 1, Verb: Status, App: "notes", BuildNow: true},
		{Version: 1, Verb: Status, App: "notes", Repo: "yesi-dev/notes"},
		{Version: 1, Verb: Status, Repo: "https://github.com/a/b"},
		{Version: 1, Verb: Enroll, Repo: "yesi-dev/.."},
		{Version: 1, Verb: WaitBuild, App: "notes", Commit: strings.Repeat("a", 40), TimeoutMS: -1},
		{Version: 1, Verb: WaitReady, App: "notes", Commit: strings.Repeat("a", 40), TimeoutMS: 1},
		{Version: 1, Verb: "exec", App: "notes"},
	} {
		if req.Validate() == nil {
			t.Errorf("accepted invalid request: %+v", req)
		}
	}
	if Observe.Allows(Enroll) || Admin.Allows("exec") || Grant("clone").Allows(Status) {
		t.Fatal("control grants permitted a disallowed verb")
	}
}
