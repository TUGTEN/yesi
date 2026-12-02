package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/yesi-dev/yesi/internal/buildinfo"
)

const releaseURL = "https://api.github.com/repos/TUGTEN/yesi/releases/latest"
const releaseLimit = 1 << 20

var semverPattern = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?(?:\+([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?$`)

type releaseVersion struct {
	parts      [3]string
	prerelease string
	normalized string
}

func parseReleaseVersion(s string) (releaseVersion, bool) {
	if len(s) > 256 {
		return releaseVersion{}, false
	}
	m := semverPattern.FindStringSubmatch(s)
	if m == nil {
		return releaseVersion{}, false
	}
	for _, p := range strings.Split(m[4], ".") {
		if len(p) > 1 && p[0] == '0' && strings.Trim(p, "0123456789") == "" {
			return releaseVersion{}, false
		}
	}
	return releaseVersion{parts: [3]string{m[1], m[2], m[3]}, prerelease: m[4], normalized: strings.TrimPrefix(s, "v")}, true
}
func compareNumber(a, b string) int {
	if len(a) < len(b) {
		return -1
	}
	if len(a) > len(b) {
		return 1
	}
	return strings.Compare(a, b)
}
func compareVersions(a, b releaseVersion) int {
	for i := range a.parts {
		if n := compareNumber(a.parts[i], b.parts[i]); n != 0 {
			return n
		}
	}
	if a.prerelease == b.prerelease {
		return 0
	}
	if a.prerelease == "" {
		return 1
	}
	if b.prerelease == "" {
		return -1
	}
	aa, bb := strings.Split(a.prerelease, "."), strings.Split(b.prerelease, ".")
	for i := 0; i < len(aa) && i < len(bb); i++ {
		x, y := aa[i], bb[i]
		xn, yn := strings.Trim(x, "0123456789") == "", strings.Trim(y, "0123456789") == ""
		n := 0
		if xn && yn {
			n = compareNumber(x, y)
		} else if xn {
			n = -1
		} else if yn {
			n = 1
		} else {
			n = strings.Compare(x, y)
		}
		if n != 0 {
			return n
		}
	}
	if len(aa) < len(bb) {
		return -1
	}
	return 1
}

type updateResult struct {
	Status    string  `json:"status"`
	Installed string  `json:"installed"`
	Latest    *string `json:"latest"`
}

func runUpdate(args []string, out, errout io.Writer) int {
	installed := buildinfo.Version()
	result := updateResult{Status: "error", Installed: installed}
	jsonMode := false
	invalid := false
	for _, a := range args {
		if a == "--json" || a == "-json" {
			jsonMode = true
		} else {
			invalid = true
		}
	}
	code := 0
	message := ""
	if invalid {
		code = 2
		message = "invalid update arguments"
	} else {
		v, ok := parseReleaseVersion(installed)
		if !ok || v.prerelease != "" {
			result.Status = "development"
		} else {
			var latest *releaseVersion
			latest, result.Status, code = fetchLatestRelease()
			if code != 0 {
				message = "could not check for updates"
			} else if latest != nil {
				normalized := latest.normalized
				result.Latest = &normalized
				switch compareVersions(v, *latest) {
				case -1:
					result.Status = "available"
				case 0:
					result.Status = "current"
				case 1:
					result.Status = "ahead"
				}
			}
		}
	}
	if jsonMode {
		_ = json.NewEncoder(out).Encode(result)
	} else if code != 0 {
		fmt.Fprintln(errout, message)
	} else if result.Status == "available" {
		fmt.Fprintf(out, "yesi %s is available (installed: %s)\nhttps://github.com/TUGTEN/yesi/releases\nUpdate your CLI pin.\n", *result.Latest, installed)
	} else {
		switch result.Status {
		case "current":
			fmt.Fprintf(out, "yesi %s is the latest stable release.\n", installed)
		case "ahead":
			fmt.Fprintf(out, "Installed yesi %s is newer than the latest stable release (%s).\n", installed, *result.Latest)
		case "development":
			fmt.Fprintln(out, "Installed yesi has no comparable stable version.")
		case "no_stable_release":
			fmt.Fprintln(out, "No stable yesi release is published.")
		}
	}
	return code
}
func fetchLatestRelease() (*releaseVersion, string, int) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, updateReleaseURL(), nil)
	if err != nil {
		return nil, "error", 4
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "yesi-update")
	transport := &http.Transport{
		DialContext:            (&net.Dialer{}).DialContext,
		MaxResponseHeaderBytes: 64 << 10,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, "error", 5
		}
		return nil, "error", 6
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, "no_stable_release", 0
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden {
		return nil, "error", 6
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "error", 4
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, releaseLimit+1))
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, "error", 5
		}
		return nil, "error", 6
	}
	if len(body) > releaseLimit {
		return nil, "error", 4
	}
	var raw struct {
		Tag        *string `json:"tag_name"`
		Draft      *bool   `json:"draft"`
		Prerelease *bool   `json:"prerelease"`
	}
	if json.Unmarshal(body, &raw) != nil || raw.Tag == nil || raw.Draft == nil || raw.Prerelease == nil {
		return nil, "error", 4
	}
	v, ok := parseReleaseVersion(*raw.Tag)
	if !ok {
		return nil, "error", 4
	}
	if *raw.Draft || *raw.Prerelease || v.prerelease != "" {
		return nil, "no_stable_release", 0
	}
	return &v, "", 0
}
