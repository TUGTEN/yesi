package contract

import (
	"regexp"
	"strings"
)

var repoPattern = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,38})/[a-zA-Z0-9_.-]{1,100}$`)

func ValidRepoName(repo string) bool {
	if !repoPattern.MatchString(repo) {
		return false
	}
	_, name, _ := strings.Cut(repo, "/")
	return name != "." && name != ".."
}

func (r Request) Validate() *Problem {
	invalid := func(message string) *Problem { return &Problem{Reason: InvalidRequest, Message: message} }
	if r.Version != ProtocolVersion {
		return invalid("unsupported protocol version")
	}
	if (r.App == "" && r.Repo == "") || (r.App != "" && !ValidSlug(r.App)) || (r.Repo != "" && !ValidRepoName(r.Repo)) {
		return invalid("supply a valid app slug or GitHub repository name")
	}
	if r.Verb != Enroll && ((r.App != "" && r.Repo != "") || r.BuildNow || r.Installation != 0) {
		return invalid("unexpected enrollment fields")
	}
	if r.Verb != WaitBuild && r.Verb != WaitReady && (r.Commit != "" || r.TimeoutMS != 0) {
		return invalid("unexpected wait fields")
	}
	if r.Verb != Logs && r.AfterLog != 0 {
		return invalid("unexpected log cursor")
	}
	if r.Verb != Logs && r.Verb != WaitReady && r.Env != "" {
		return invalid("unexpected environment")
	}
	switch r.Verb {
	case Enroll:
		if r.Repo == "" || r.Installation < 0 {
			return invalid("enrollment requires a GitHub repository and an optional positive installation ID")
		}
	case Status:
	case Logs:
		if !r.Env.Valid() || r.AfterLog < 0 {
			return invalid("logs require a valid environment and nonnegative cursor")
		}
	case WaitBuild, WaitReady:
		if !ValidCommit(r.Commit) || r.TimeoutMS < 1 || r.TimeoutMS > MaxWait.Milliseconds() {
			return invalid("wait requires a full commit SHA and timeout within protocol bounds")
		}
		if r.Verb == WaitReady && !r.Env.Valid() {
			return invalid("ready wait requires a valid environment")
		}
	default:
		return invalid("unknown control verb")
	}
	return nil
}
