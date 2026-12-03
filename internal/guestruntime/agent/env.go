package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/guestruntime"
)

// renderEnvironment supplies everything the app needs for the exact activation.
// The operator may add only the two reviewed fixture keys.
func renderEnvironment(fixture []string, entry, commit string) []string {
	environment := []string{
		"LISTEN_ADDR=" + guestruntime.GuestListenAddr,
		"DATA_DIR=" + filepath.Join(guestruntime.GuestVolumeMount, guestruntime.GuestDataDir),
		"YESI_COMMIT=" + commit,
		"YESI_APP_ENTRY=" + entry,
	}
	return append(environment, fixture...)
}

func writeEnvironment(path string, environment []string) error {
	for _, entry := range environment {
		if strings.ContainsAny(entry, "\x00\r\n") {
			return fmt.Errorf("app environment entry rejected")
		}
		name, _, ok := strings.Cut(entry, "=")
		if !ok || name == "" {
			return fmt.Errorf("app environment entry rejected")
		}
		switch name {
		case "LISTEN_ADDR", "DATA_DIR", "YESI_COMMIT", "YESI_APP_ENTRY":
			// Written by the agent for the exact activation.
		default:
			if err := guestruntime.ValidateEnvironment([]string{entry}); err != nil {
				return err
			}
		}
	}
	return writeFileAtomic(path, []byte(strings.Join(environment, "\n")+"\n"))
}

func environmentValue(path, name string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if len(b) > guestruntime.MaxEnvironmentBytes {
		return "", fmt.Errorf("app environment is too large")
	}
	for _, line := range strings.Split(string(b), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if ok && key == name {
			return value, nil
		}
	}
	return "", fmt.Errorf("app environment does not define the running entrypoint")
}

func writeBinding(path string, receipt contract.Receipt) error {
	b, err := json.Marshal(binding(receipt))
	if err != nil {
		return err
	}
	return writeFileAtomic(path, b)
}
