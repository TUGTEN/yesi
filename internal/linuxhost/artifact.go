package linuxhost

import (
	"github.com/yesi-dev/yesi/internal/build"
	"github.com/yesi-dev/yesi/internal/contract"
)

func verifyArtifact(cfg Config, a contract.Artifact) error {
	if _, ok := build.VerifyLinuxArtifact(cfg.ArtifactDir, cfg.App, a); !ok {
		return &contract.Problem{Reason: contract.Ineligible, Message: "invalid Linux guest artifact"}
	}
	return nil
}
