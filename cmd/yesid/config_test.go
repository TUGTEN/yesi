package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadPrivateSecretFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secret")
	value := strings.Repeat("x", 32)
	if err := os.WriteFile(path, []byte(value+"\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := readSecretLine(path); err != nil || got != value {
		t.Fatal("did not read private secret")
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := readSecretLine(path); err == nil {
		t.Fatal("read a world-readable secret")
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	link := path + "-link"
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readSecretLine(link); err == nil {
		t.Fatal("read secret via symlink")
	}
}
