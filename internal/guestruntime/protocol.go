// Package guestruntime defines the private, typed protocol between the yesid
// guest driver and the packaged yesi-runtime supervisor. The supervisor is the
// only process that owns QEMU and the app volume; callers send typed lifecycle
// requests and never host commands, disk paths, URLs, or app environments.
package guestruntime

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/yesi-dev/yesi/internal/contract"
)

const (
	ProtocolVersion = 1
	// DefaultSocket is the private supervisor socket created by the packaged
	// systemd unit. The yesi service user is the only client.
	DefaultSocket = "/run/yesi-runtime/control.sock"

	// Guest paths are compiled into both the supervisor and the guest agent so
	// no request can redirect the volume mount or the handoff mount.
	GuestVolumeMount   = "/var/lib/yesi-app"
	GuestHandoffMount  = "/run/yesi-handoff"
	GuestHandoffTag    = "yesiruntime"
	GuestAgentPath     = "/run/current-system/sw/bin/yesi-guest-runtime"
	GuestAgentVersion  = 1
	GuestOrigin        = "http://127.0.0.1:18080"
	GuestListenAddr    = "127.0.0.1:18080"
	GuestReadyPath     = "/readyz"
	GuestReceiptFile   = "receipt.json"
	GuestCandidateFile = "candidate.json"
	GuestDataDir       = "data"
	GuestAppUnit       = "yesi-app.service"
	GuestEnvironment   = "/run/yesi-app.env"
	GuestBinding       = "/run/yesi-app.binding"
	GuestJobFile       = "job.json"
	GuestForwardFile   = "forward.json"

	// MaxExportBytes is the protocol ceiling for a verified Nix export. An
	// operator may configure a lower limit, never a higher one.
	MaxExportBytes int64 = 128 << 20
	// MaxForwardBytes is the protocol ceiling for a forwarded app response. An
	// operator may configure a lower limit.
	MaxForwardBytes int64 = 1 << 20
	// MaxEnvironmentBytes bounds the two-key fixture environment.
	MaxEnvironmentBytes = 4 << 10
	// MaxHandshakeBytes bounds supervisor JSON replies and QGA control replies.
	MaxHandshakeBytes int64 = 2 << 20
)

// Report is the guest's independent observation. Its JSON shape matches
// linuxhost.GuestReport so the typed driver can copy it across the seam.
type Report struct {
	BootID   string           `json:"boot_id"`
	VolumeID string           `json:"volume_id"`
	Receipt  contract.Receipt `json:"receipt"`
	Ready    bool             `json:"ready"`
	PID      int              `json:"pid"`
}

type Health struct {
	Version  int    `json:"version"`
	VM       string `json:"vm"`
	BootID   string `json:"boot_id"`
	VolumeID string `json:"volume_id"`
}

// Artifact carries the already-verified adapter handoff. The supervisor
// re-verifies it independently against its operator-configured artifact
// directory before any bytes reach the guest. Location is the absolute path of
// the published export inside that directory; the supervisor never accepts a
// path outside it.
type Artifact struct {
	Manifest contract.ArtifactManifest `json:"manifest"`
	Location string                    `json:"location"`
	Root     string                    `json:"root"`
}

type PrepareRequest struct {
	Previous *contract.Receipt `json:"previous"`
	Receipt  contract.Receipt  `json:"receipt"`
	Artifact Artifact          `json:"artifact"`
}

type ResumeRequest struct {
	Receipt  contract.Receipt `json:"receipt"`
	Artifact Artifact         `json:"artifact"`
}

type ReceiptRequest struct {
	Receipt contract.Receipt `json:"receipt"`
}

// ForwardRequest is a bounded relay of one fixture route. BootID, VolumeID and
// Receipt must match the supervisor's fresh guest observation; the only
// accepted header is Authorization, and only for /notes.
type ForwardRequest struct {
	BootID   string              `json:"boot_id"`
	VolumeID string              `json:"volume_id"`
	Receipt  contract.Receipt    `json:"receipt"`
	Method   string              `json:"method"`
	Path     string              `json:"path"`
	Headers  map[string][]string `json:"headers,omitempty"`
}

type ForwardResponse struct {
	Status  int                 `json:"status"`
	Headers map[string][]string `json:"headers"`
	Body    []byte              `json:"body,omitempty"`
}

// Error is returned for any non-2xx supervisor reply. Every Error is a
// fail-closed condition: callers must surface it as blocked, never retry with
// a different disk, receipt, or boot identity.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("guest runtime refused the request (HTTP %d)", e.Status)
	}
	return e.Message
}

var (
	volumeIDPattern   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	storeRootPattern  = regexp.MustCompile(`^/nix/store/[0-9abcdfghijklmnpqrsvwxyz]{32}-[A-Za-z0-9+._?=-]+$`)
	entrypointPattern = regexp.MustCompile(`^bin/[A-Za-z0-9][A-Za-z0-9._+-]*$`)
	environmentName   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	operationID       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	credentialPattern = regexp.MustCompile(`^[A-Za-z0-9._+-]{8,128}$`)
	bootIDPattern     = regexp.MustCompile(`^[0-9a-fA-F-]{8,64}$`)
)

func ValidVolumeID(id string) bool    { return volumeIDPattern.MatchString(id) }
func ValidStoreRoot(root string) bool { return storeRootPattern.MatchString(root) }
func ValidEntrypoint(e string) bool   { return entrypointPattern.MatchString(e) }
func ValidOperationID(id string) bool { return operationID.MatchString(id) }
func ValidBootID(id string) bool      { return bootIDPattern.MatchString(id) }

// ValidateEnvironment accepts only the two explicitly provisioned fixture
// keys. Everything else an app needs is supplied by the guest agent for the
// exact activation, so an adapter or operator file cannot shadow DATA_DIR,
// LISTEN_ADDR, YESI_COMMIT or YESI_APP_ENTRY.
func ValidateEnvironment(entries []string) error {
	total := 0
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || !environmentName.MatchString(name) || seen[name] {
			return fmt.Errorf("app environment entry rejected")
		}
		seen[name] = true
		switch name {
		case "YESI_FIXTURE_WRITE":
			if value != "0" && value != "1" {
				return fmt.Errorf("YESI_FIXTURE_WRITE must be 0 or 1")
			}
		case "YESI_FIXTURE_PASSWORD":
			if !credentialPattern.MatchString(value) {
				return fmt.Errorf("YESI_FIXTURE_PASSWORD must be 8 to 128 characters from A-Za-z0-9._+-")
			}
		default:
			return fmt.Errorf("provisioned app environment key rejected")
		}
		total += len(entry) + 1
	}
	if total > MaxEnvironmentBytes {
		return fmt.Errorf("app environment is too large")
	}
	return nil
}

// responseHeaders are the only app response headers relayed to the controller.
var responseHeaders = map[string]bool{
	"Cache-Control": true, "Content-Type": true, "Www-Authenticate": true,
}

func ResponseHeaderAllowed(name string) bool { return responseHeaders[canonicalHeader(name)] }

func canonicalHeader(name string) string {
	parts := strings.Split(strings.ToLower(name), "-")
	for i, p := range parts {
		if p != "" {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
	}
	return strings.Join(parts, "-")
}

// ValidForwardRoute limits relaying to the two reviewed fixture routes.
func ValidForwardRoute(method, path string) bool {
	switch {
	case method == "GET" && path == "/version":
		return true
	case (method == "GET" || method == "POST") && path == "/notes":
		return true
	}
	return false
}

// ValidateForward checks the bounded relay request. The guest applies the same
// checks again.
func ValidateForward(r ForwardRequest, maxResponseBytes int64) error {
	if !ValidBootID(r.BootID) || !ValidVolumeID(r.VolumeID) || r.Receipt.Phase != contract.Active ||
		!ValidOperationID(r.Receipt.OperationID) {
		return fmt.Errorf("forward identity rejected")
	}
	if !ValidForwardRoute(r.Method, r.Path) {
		return fmt.Errorf("forward route rejected")
	}
	if maxResponseBytes < 1 || maxResponseBytes > MaxForwardBytes {
		return fmt.Errorf("forward limit rejected")
	}
	if len(r.Headers) > 1 {
		return fmt.Errorf("forward header rejected")
	}
	auth, present := r.Headers["Authorization"]
	if r.Path == "/notes" {
		if !present || len(auth) != 1 || len(auth[0]) < 1 || len(auth[0]) > 2048 || strings.ContainsAny(auth[0], "\x00\r\n") {
			return fmt.Errorf("forward needs the provisioned fixture credential")
		}
	} else if present {
		return fmt.Errorf("forward route does not accept credentials")
	}
	return nil
}

// ValidateArtifact is the coarse shape check shared by the driver and the
// supervisor. The supervisor additionally calls build.VerifyLinuxArtifact.
func ValidateArtifact(a Artifact, repositoryID int64, target string) error {
	m := a.Manifest
	if m.Version != contract.ManifestVersion || m.RepoID != repositoryID || m.TargetSystem != target ||
		m.Class != contract.LinuxGuest || !m.TestsPassed || !contract.ValidCommit(m.Commit) ||
		!contract.ValidDigest(m.Digest) || !contract.ValidDigest(m.LockDigest) || !ValidEntrypoint(m.Entrypoint) {
		return fmt.Errorf("artifact manifest rejected")
	}
	if !ValidStoreRoot(a.Root) || !filepath.IsAbs(a.Location) || filepath.Clean(a.Location) != a.Location {
		return fmt.Errorf("artifact handoff rejected")
	}
	return nil
}

// Job is the exact prepare/resume instruction the supervisor stages for the
// guest agent. It contains no arbitrary host paths: the root is a store path
// and the volume is identified by UUID.
type Job struct {
	Version        int                  `json:"version"`
	Op             string               `json:"op"`
	VolumeID       string               `json:"volume_id"`
	App            string               `json:"app"`
	Env            contract.Environment `json:"env"`
	Root           string               `json:"root"`
	Entrypoint     string               `json:"entrypoint"`
	Digest         string               `json:"digest"`
	MaxExportBytes int64                `json:"max_export_bytes"`
	Environment    []string             `json:"environment,omitempty"`
	Receipt        contract.Receipt     `json:"receipt"`
	Previous       *contract.Receipt    `json:"previous,omitempty"`
}

// ForwardJob is the staged guest-loopback relay. It carries only the reviewed
// route and at most one Authorization value.
type ForwardJob struct {
	Version          int              `json:"version"`
	Op               string           `json:"op"`
	VolumeID         string           `json:"volume_id"`
	Receipt          contract.Receipt `json:"receipt"`
	Method           string           `json:"method"`
	Path             string           `json:"path"`
	Authorization    string           `json:"authorization,omitempty"`
	MaxResponseBytes int64            `json:"max_response_bytes"`
}

func ValidateJob(job Job, volumeID string) error {
	if job.Version != ProtocolVersion || (job.Op != "prepare" && job.Op != "resume") || job.VolumeID != volumeID ||
		!ValidVolumeID(job.VolumeID) || !contract.ValidSlug(job.App) || job.Env != contract.Staging ||
		!ValidStoreRoot(job.Root) || !ValidEntrypoint(job.Entrypoint) || !contract.ValidDigest(job.Digest) ||
		job.MaxExportBytes < 1 || job.MaxExportBytes > MaxExportBytes || !ValidOperationID(job.Receipt.OperationID) ||
		job.Receipt.App != job.App || job.Receipt.Env != job.Env || !contract.ValidCommit(job.Receipt.Commit) ||
		job.Receipt.Digest != job.Digest || job.Receipt.Generation == 0 {
		return fmt.Errorf("guest job rejected")
	}
	if job.Op == "prepare" {
		if job.Receipt.Phase != contract.Candidate {
			return fmt.Errorf("prepare requires a candidate receipt")
		}
		if job.Previous == nil {
			if job.Receipt.Generation != 1 {
				return fmt.Errorf("first activation must be generation 1")
			}
		} else if job.Previous.Phase != contract.Active || job.Previous.App != job.App || job.Previous.Env != job.Env ||
			job.Receipt.Generation != job.Previous.Generation+1 || job.Receipt.Commit == job.Previous.Commit ||
			job.Receipt.OperationID == job.Previous.OperationID {
			return fmt.Errorf("previous receipt rejected")
		}
	} else if job.Receipt.Phase != contract.Active {
		return fmt.Errorf("resume requires the exact active receipt")
	}
	return ValidateEnvironment(job.Environment)
}

func ValidateForwardJob(job ForwardJob, volumeID string, maxResponseBytes int64) error {
	if job.Version != ProtocolVersion || job.Op != "forward" || job.VolumeID != volumeID || !ValidVolumeID(job.VolumeID) {
		return fmt.Errorf("forward job rejected")
	}
	if job.Receipt.Phase != contract.Active || !ValidOperationID(job.Receipt.OperationID) {
		return fmt.Errorf("forward job receipt rejected")
	}
	if !ValidForwardRoute(job.Method, job.Path) {
		return fmt.Errorf("forward job route rejected")
	}
	if job.Path == "/notes" {
		if len(job.Authorization) < 1 || len(job.Authorization) > 2048 || strings.ContainsAny(job.Authorization, "\x00\r\n") {
			return fmt.Errorf("forward job credential rejected")
		}
	} else if job.Authorization != "" {
		return fmt.Errorf("forward job route does not accept credentials")
	}
	if job.MaxResponseBytes < 1 || job.MaxResponseBytes > maxResponseBytes || job.MaxResponseBytes > MaxForwardBytes {
		return fmt.Errorf("forward job limit rejected")
	}
	return nil
}
