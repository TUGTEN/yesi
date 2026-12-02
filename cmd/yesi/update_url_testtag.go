//go:build yesi_update_test

package main

import (
	"net"
	"net/url"
	"os"
)

func updateReleaseURL() string {
	s := os.Getenv("YESI_TEST_RELEASE_URL")
	u, err := url.Parse(s)
	if err == nil && u.Scheme == "http" && u.User == nil && u.Hostname() != "" && u.Fragment == "" {
		ip := net.ParseIP(u.Hostname())
		if ip != nil && ip.IsLoopback() {
			return s
		}
	}
	return releaseURL
}
