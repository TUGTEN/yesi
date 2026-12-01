package contract

import (
	"context"
	"time"
)

const (
	ProtocolVersion = 1
	StateVersion    = 1
	ManifestVersion = 1
	MaxRequestBytes = 8 << 10
	MaxReplyBytes   = 1 << 20
	MaxWait         = 30 * time.Minute
)

type Verb string

const (
	Enroll    Verb = "enroll"
	Status    Verb = "status"
	Logs      Verb = "logs"
	WaitBuild Verb = "wait_build"
	WaitReady Verb = "wait_ready"
)

// Grants come from trusted SSH/local configuration, never from Request.
type Grant string

const (
	Observe Grant = "observe"
	Admin   Grant = "admin"
)

func (g Grant) Allows(v Verb) bool {
	switch v {
	case Enroll:
		return g == Admin
	case Status, Logs, WaitBuild, WaitReady:
		return g == Observe || g == Admin
	default:
		return false
	}
}

type Request struct {
	Version      int         `json:"version"`
	Verb         Verb        `json:"verb"`
	App          string      `json:"app,omitempty"`
	Repo         string      `json:"repo,omitempty"`
	Installation int64       `json:"installation_id,omitempty"`
	Env          Environment `json:"env,omitempty"`
	Commit       string      `json:"commit,omitempty"`
	TimeoutMS    int64       `json:"timeout_ms,omitempty"`
	BuildNow     bool        `json:"build_now,omitempty"`
	AfterLog     int64       `json:"after_log,omitempty"`
}

type Reason string

const (
	InvalidRequest Reason = "invalid_request"
	Unauthorized   Reason = "unauthorized"
	NotFound       Reason = "not_found"
	Conflict       Reason = "conflict"
	Ineligible     Reason = "ineligible"
	Unavailable    Reason = "unavailable"
	BuildFailed    Reason = "build_failed"
	DeployFailed   Reason = "deploy_failed"
	Blocked        Reason = "blocked"
	Superseded     Reason = "superseded"
	Timeout        Reason = "timeout"
	TransportError Reason = "transport_error"
	InternalError  Reason = "internal_error"
)

type Problem struct {
	Reason  Reason `json:"reason"`
	Message string `json:"message"` // safe for clients and logs; never wrap raw adapter errors here
}

func (p *Problem) Error() string { return p.Message }

type Reply struct {
	Version  int               `json:"version"`
	OK       bool              `json:"ok"`
	Problem  *Problem          `json:"problem,omitempty"`
	App      *App              `json:"app,omitempty"`
	Status   *AppStatus        `json:"status,omitempty"`
	Artifact *ArtifactManifest `json:"artifact,omitempty"`
	Ready    *Observation      `json:"ready,omitempty"`
	Logs     []LogEntry        `json:"logs,omitempty"`
}

func Failure(reason Reason, message string) Reply {
	return Reply{Version: ProtocolVersion, Problem: &Problem{Reason: reason, Message: message}}
}

type AppStatus struct {
	App          App                 `json:"app"`
	Environments []EnvironmentStatus `json:"environments"`
	BuildFailure *Problem            `json:"build_failure,omitempty"`
}

type EnvironmentStatus struct {
	Env           Environment  `json:"env"`
	DesiredCommit string       `json:"desired_commit,omitempty"`
	Current       *Observation `json:"current,omitempty"`
	Failure       *Problem     `json:"failure,omitempty"`
	FailedCommit  string       `json:"failed_commit,omitempty"`
	LastBackupAt  *time.Time   `json:"last_backup_at,omitempty"`
}

type LogEntry struct {
	Sequence int64     `json:"sequence"`
	At       time.Time `json:"at"`
	Message  string    `json:"message"`
}

type Control interface {
	Handle(context.Context, Grant, Request) Reply
}
