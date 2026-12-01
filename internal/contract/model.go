// Package contract defines the v1 boundaries between yesi's adapters.
package contract

import (
	"context"
	"net/http"
	"regexp"
	"time"
)

type Environment string

const (
	Staging    Environment = "staging"
	Production Environment = "production"
)

func (e Environment) Valid() bool { return e == Staging || e == Production }

var (
	slugPattern   = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,47}[a-z0-9])?$`)
	shaPattern    = regexp.MustCompile(`^[0-9a-f]{40}$`)
	digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

func ValidSlug(s string) bool   { return slugPattern.MatchString(s) }
func ValidCommit(s string) bool { return shaPattern.MatchString(s) }
func ValidDigest(s string) bool { return digestPattern.MatchString(s) }

type Repository struct {
	ID             int64  `json:"id"`
	InstallationID int64  `json:"installation_id"`
	Name           string `json:"name"` // canonical owner/name, not a URL
}

type App struct {
	Slug          string     `json:"slug"`
	Repository    Repository `json:"repository"`
	StagingURL    string     `json:"staging_url"`
	ProductionURL string     `json:"production_url,omitempty"`
	TargetSystem  string     `json:"target_system"`
}

type EventKind string

const (
	Ping    EventKind = "ping"
	Push    EventKind = "push"
	Release EventKind = "release"
)

type Event struct {
	DeliveryID     string
	Kind           EventKind
	RepoID         int64
	InstallationID int64
	Ref            string // full refs/heads/main for pushes
	Commit         string // push payload's after SHA; not trusted until resolved
	ReleaseID      int64
	Tag            string
}

type Revision struct {
	Repository Repository
	Commit     string
}

// Provider owns all interpretation of raw GitHub messages, API requests and
// repository credentials. Authenticate performs no network I/O.
type Provider interface {
	Authenticate(headers http.Header, body []byte) (Event, error)
	Enroll(ctx context.Context, repoName string, installationID int64) (Repository, error)
	Head(ctx context.Context, repo Repository) (Revision, error)
	// For pushes, Resolve succeeds only if the event is for the enrolled repo
	// and installation, refs/heads/main is protected, and its current head is
	// exactly the event SHA. It must not approve an eligible historical commit.
	// Report a verified mismatch as Superseded, an access/ref rejection as
	// Ineligible, and temporary provider failures as retryable errors.
	Resolve(ctx context.Context, repo Repository, event Event) (Revision, error)
	// Fetch exports the exact verified revision into a caller-owned empty
	// temporary directory. No credentials or Git metadata may cross this seam.
	Fetch(ctx context.Context, rev Revision, destination string) error
}

type BuildRequest struct {
	App       App
	Revision  Revision
	SourceDir string
}

type BuildClass string

const (
	DevFixture BuildClass = "dev_fixture"
	LinuxGuest BuildClass = "linux_guest"
)

type ArtifactManifest struct {
	Version      int        `json:"version"`
	RepoID       int64      `json:"repo_id"`
	Commit       string     `json:"commit"`
	TargetSystem string     `json:"target_system"`
	LockDigest   string     `json:"lock_digest"`
	Digest       string     `json:"digest"`
	Entrypoint   string     `json:"entrypoint"`
	Class        BuildClass `json:"class"`
	TestsPassed  bool       `json:"tests_passed"`
	BuiltAt      time.Time  `json:"built_at"`
}

// Artifact.Location is an internal adapter handoff, never a control response.
type Artifact struct {
	Manifest ArtifactManifest
	Location string
}

type Log func(line string)

type Builder interface {
	Build(context.Context, BuildRequest, Log) (Artifact, error)
	Available(context.Context, Artifact) (bool, error)
}

type Activation struct {
	ID                 string
	App                App
	Env                Environment
	Artifact           Artifact
	ExpectedGeneration uint64
}

type Phase string

const (
	Candidate Phase = "candidate"
	Active    Phase = "active"
	Aborted   Phase = "aborted"
	Unknown   Phase = "unknown"
)

type Receipt struct {
	OperationID string      `json:"operation_id"`
	App         string      `json:"app"`
	Env         Environment `json:"env"`
	Commit      string      `json:"commit"`
	Digest      string      `json:"digest"`
	Generation  uint64      `json:"generation"`
	Phase       Phase       `json:"phase"`
	BackupID    string      `json:"backup_id,omitempty"`
}

type Observation struct {
	Receipt
	CheckedAt time.Time `json:"checked_at"`
	Ready     bool      `json:"ready"`
}

// Host methods use typed operations, not commands. Prepare starts a private
// candidate under the shared host lock, without opening its public route.
// Probe checks the exact receipt against the running generation. Confirm may
// publish only that same candidate, and Abort must not restore data or rerun a
// migration. Status is safe to call after restart; unknown is not retryable.
type Host interface {
	Prepare(context.Context, Activation, Log) (Receipt, error)
	Probe(context.Context, Receipt) (Observation, error)
	Confirm(context.Context, Receipt) (Receipt, error)
	Abort(context.Context, Receipt) error
	Status(context.Context, string) (Receipt, error)
	Current(context.Context, App, Environment) (Receipt, error)
}
