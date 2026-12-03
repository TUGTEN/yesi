package guestruntime

import (
	"strings"
	"testing"

	"github.com/yesi-dev/yesi/internal/contract"
)

func validArtifact() Artifact {
	return Artifact{
		Manifest: contract.ArtifactManifest{
			Version: contract.ManifestVersion, RepoID: 7, Commit: strings.Repeat("a", 40),
			TargetSystem: "aarch64-linux", LockDigest: "sha256:" + strings.Repeat("c", 64),
			Digest: "sha256:" + strings.Repeat("b", 64), Entrypoint: "bin/notes",
			Class: contract.LinuxGuest, TestsPassed: true,
		},
		Location: "/var/lib/yesi/artifacts/" + strings.Repeat("b", 64),
		Root:     "/nix/store/" + strings.Repeat("0", 32) + "-notes",
	}
}

func activeReceipt(generation uint64) contract.Receipt {
	return contract.Receipt{
		OperationID: "operation-0001", App: "notes", Env: contract.Staging,
		Commit: strings.Repeat("a", 40), Digest: "sha256:" + strings.Repeat("b", 64),
		Generation: generation, Phase: contract.Active,
	}
}

func TestValidateEnvironmentOnlyReviewsFixtureKeys(t *testing.T) {
	valid := []string{"YESI_FIXTURE_WRITE=1", "YESI_FIXTURE_PASSWORD=local-test-only"}
	if err := ValidateEnvironment(valid); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range [][]string{
		{"DATA_DIR=/tmp"},
		{"LISTEN_ADDR=0.0.0.0:1"},
		{"YESI_COMMIT=abc"},
		{"YESI_FIXTURE_WRITE=2"},
		{"YESI_FIXTURE_PASSWORD=short"},
		{"YESI_FIXTURE_PASSWORD=has space"},
		{"YESI_FIXTURE_PASSWORD=good-enough", "YESI_FIXTURE_PASSWORD=again-ok"},
	} {
		if err := ValidateEnvironment(invalid); err == nil {
			t.Errorf("%v accepted", invalid)
		}
	}
}

func TestValidateForwardRoutes(t *testing.T) {
	receipt := activeReceipt(1)
	cases := []struct {
		name  string
		req   ForwardRequest
		valid bool
	}{
		{"version", ForwardRequest{BootID: "0b8f0a2e-4f3c-4a40-9d0e-7d5f4a0b1c2d", VolumeID: "db78badf-7fe7-402b-8cb0-48ccdb29db3e", Receipt: receipt, Method: "GET", Path: "/version"}, true},
		{"notes", ForwardRequest{BootID: "0b8f0a2e-4f3c-4a40-9d0e-7d5f4a0b1c2d", VolumeID: "db78badf-7fe7-402b-8cb0-48ccdb29db3e", Receipt: receipt, Method: "GET", Path: "/notes",
			Headers: map[string][]string{"Authorization": {"Basic Zm9vOmJhcg=="}}}, true},
		{"notes without auth", ForwardRequest{BootID: "0b8f0a2e-4f3c-4a40-9d0e-7d5f4a0b1c2d", VolumeID: "db78badf-7fe7-402b-8cb0-48ccdb29db3e", Receipt: receipt, Method: "GET", Path: "/notes"}, false},
		{"version with auth", ForwardRequest{BootID: "0b8f0a2e-4f3c-4a40-9d0e-7d5f4a0b1c2d", VolumeID: "db78badf-7fe7-402b-8cb0-48ccdb29db3e", Receipt: receipt, Method: "GET", Path: "/version",
			Headers: map[string][]string{"Authorization": {"Basic Zm9vOmJhcg=="}}}, false},
		{"arbitrary path", ForwardRequest{BootID: "0b8f0a2e-4f3c-4a40-9d0e-7d5f4a0b1c2d", VolumeID: "db78badf-7fe7-402b-8cb0-48ccdb29db3e", Receipt: receipt, Method: "GET", Path: "/admin"}, false},
		{"arbitrary method", ForwardRequest{BootID: "0b8f0a2e-4f3c-4a40-9d0e-7d5f4a0b1c2d", VolumeID: "db78badf-7fe7-402b-8cb0-48ccdb29db3e", Receipt: receipt, Method: "DELETE", Path: "/notes",
			Headers: map[string][]string{"Authorization": {"Basic Zm9vOmJhcg=="}}}, false},
		{"candidate receipt", ForwardRequest{BootID: "0b8f0a2e-4f3c-4a40-9d0e-7d5f4a0b1c2d", VolumeID: "db78badf-7fe7-402b-8cb0-48ccdb29db3e", Receipt: func() contract.Receipt {
			r := receipt
			r.Phase = contract.Candidate
			return r
		}(), Method: "GET", Path: "/version"}, false},
		{"unexpected header", ForwardRequest{BootID: "0b8f0a2e-4f3c-4a40-9d0e-7d5f4a0b1c2d", VolumeID: "db78badf-7fe7-402b-8cb0-48ccdb29db3e", Receipt: receipt, Method: "GET", Path: "/notes",
			Headers: map[string][]string{"Authorization": {"Basic x"}, "X-Other": {"y"}}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateForward(tc.req, 4096)
			if tc.valid && err != nil {
				t.Fatalf("valid request rejected: %v", err)
			}
			if !tc.valid && err == nil {
				t.Fatal("invalid request accepted")
			}
		})
	}
}

func TestValidateArtifactRejectsMismatchedPolicy(t *testing.T) {
	if err := ValidateArtifact(validArtifact(), 7, "aarch64-linux"); err != nil {
		t.Fatal(err)
	}
	bad := validArtifact()
	bad.Manifest.RepoID = 8
	if err := ValidateArtifact(bad, 7, "aarch64-linux"); err == nil {
		t.Fatal("artifact from another repository accepted")
	}
	bad = validArtifact()
	bad.Location = "relative/path"
	if err := ValidateArtifact(bad, 7, "aarch64-linux"); err == nil {
		t.Fatal("relative artifact location accepted")
	}
}

func TestValidateJobGenerationRules(t *testing.T) {
	artifact := validArtifact()
	receipt := activeReceipt(1)
	candidate := receipt
	candidate.Phase = contract.Candidate
	candidate.Generation = 2
	candidate.OperationID = "operation-0002"
	candidate.Commit = strings.Repeat("d", 40)
	candidate.Digest = "sha256:" + strings.Repeat("e", 64)

	first := Job{
		Version: ProtocolVersion, Op: "prepare", VolumeID: "db78badf-7fe7-402b-8cb0-48ccdb29db3e",
		App: "notes", Env: contract.Staging, Root: artifact.Root, Entrypoint: "bin/notes",
		Digest: artifact.Manifest.Digest, MaxExportBytes: 4096, Receipt: func() contract.Receipt {
			r := candidate
			r.Generation = 1
			r.Commit = artifact.Manifest.Commit
			r.Digest = artifact.Manifest.Digest
			return r
		}(),
	}
	if err := ValidateJob(first, first.VolumeID); err != nil {
		t.Fatal(err)
	}
	second := Job{
		Version: ProtocolVersion, Op: "prepare", VolumeID: first.VolumeID, App: "notes", Env: contract.Staging,
		Root: artifact.Root, Entrypoint: "bin/notes", Digest: candidate.Digest, MaxExportBytes: 4096,
		Receipt: candidate, Previous: &receipt,
	}
	if err := ValidateJob(second, second.VolumeID); err != nil {
		t.Fatal(err)
	}
	skipped := second
	skipped.Receipt.Generation = 4
	if err := ValidateJob(skipped, skipped.VolumeID); err == nil {
		t.Fatal("generation gap accepted")
	}
	resume := Job{
		Version: ProtocolVersion, Op: "resume", VolumeID: first.VolumeID, App: "notes", Env: contract.Staging,
		Root: artifact.Root, Entrypoint: "bin/notes", Digest: receipt.Digest, MaxExportBytes: 4096, Receipt: receipt,
	}
	if err := ValidateJob(resume, resume.VolumeID); err != nil {
		t.Fatal(err)
	}
	resume.Receipt.Phase = contract.Candidate
	if err := ValidateJob(resume, resume.VolumeID); err == nil {
		t.Fatal("resume accepted a candidate receipt")
	}
}
