//go:build yesi_update_test

package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestFetchLatestRelease(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		wantStatus string
		code       int
		latest     string
	}{
		{"stable", 200, `{"tag_name":"v1.10.0","draft":false,"prerelease":false,"extra":1}`, "", 0, "1.10.0"},
		{"draft", 200, `{"tag_name":"1.0.0","draft":true,"prerelease":false}`, "no_stable_release", 0, ""},
		{"prerelease", 200, `{"tag_name":"1.0.0-rc.1","draft":false,"prerelease":true}`, "no_stable_release", 0, ""},
		{"missing", 404, "", "no_stable_release", 0, ""},
		{"rate", 429, "", "error", 6, ""},
		{"server", 500, "", "error", 4, ""},
		{"redirect", 302, "", "error", 4, ""},
		{"missing field", 200, `{"tag_name":"1.0.0","draft":false}`, "error", 4, ""},
		{"invalid tag", 200, `{"tag_name":"hello","draft":false,"prerelease":false}`, "error", 4, ""},
		{"oversized", 200, strings.Repeat("x", releaseLimit+1), "error", 4, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.Header.Get("Authorization") != "" {
					t.Errorf("request: %s headers %v", r.Method, r.Header)
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			t.Setenv("YESI_TEST_RELEASE_URL", server.URL)
			v, status, code := fetchLatestRelease()
			if status != tc.wantStatus || code != tc.code {
				t.Fatalf("status %q code %d", status, code)
			}
			if tc.latest != "" && (v == nil || v.normalized != tc.latest) {
				t.Fatalf("version %#v", v)
			}
			if tc.latest == "" && v != nil {
				t.Fatalf("unexpected version %#v", v)
			}
		})
	}
}
func TestUpdateReleaseURLRejectsNonLoopback(t *testing.T) {
	for _, s := range []string{"https://127.0.0.1/", "http://localhost/", "http://example.com/", "http://user@127.0.0.1/"} {
		t.Setenv("YESI_TEST_RELEASE_URL", s)
		if updateReleaseURL() != releaseURL {
			t.Errorf("accepted %q", s)
		}
	}
}

func TestFetchLatestReleaseTimeoutAndNetwork(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { time.Sleep(3200 * time.Millisecond) }))
	t.Setenv("YESI_TEST_RELEASE_URL", server.URL)
	_, _, code := fetchLatestRelease()
	if code != 5 {
		t.Errorf("timeout code %d", code)
	}
	server.Close()
	_, _, code = fetchLatestRelease()
	if code != 6 {
		t.Errorf("network code %d", code)
	}
}
