package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadLinuxConfig(t *testing.T) {
	dir := t.TempDir()
	base := fmt.Sprintf(`{"state_dir":%q,"github_app_id":1,"repository":{"id":2,"installation_id":3,"name":"owner/repo"},"github_private_key_file":"/run/key","webhook_secret_file":"/run/secret","builder_launcher":"/nix/store/builder","runtime_launcher":"/nix/store/runtime","target_system":"x86_64-linux","hook_host":"hooks.example.test","app_host":"app.example.test","hook_listen":"127.0.0.1:18080","app_listen":"127.0.0.1:18081"}`, dir)
	path := filepath.Join(dir, "config")
	for _, tc := range []struct {
		name, input string
		ok          bool
	}{
		{"valid", base, true},
		{"non-loopback", strings.Replace(base, "127.0.0.1:18080", "0.0.0.0:18080", 1), false},
		{"duplicate host", strings.Replace(base, "app.example.test", "hooks.example.test", 1), false},
		{"relative launcher", strings.Replace(base, "/nix/store/builder", "builder", 1), false},
		{"invalid target", strings.Replace(base, "x86_64-linux", "x86_64-darwin", 1), false},
		{"unknown field", strings.Replace(base, `"github_app_id":1`, `"extra":1,"github_app_id":1`, 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(tc.input), 0600); err != nil {
				t.Fatal(err)
			}
			_, err := loadLinuxConfig(path)
			if (err == nil) != tc.ok {
				t.Fatalf("load: %v", err)
			}
		})
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadLinuxConfig(path); err == nil {
		t.Fatal("accepted public config")
	}
}
