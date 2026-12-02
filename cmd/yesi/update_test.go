package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestReleaseVersion(t *testing.T) {
	for _, tc := range []struct {
		input string
		valid bool
	}{{"v1.4.2", true}, {"1.2.3+build.1", true}, {"1.2.3-rc.1", true}, {"01.2.3", false}, {"1.2.3-rc.01", false}, {"1.2", false}, {"1.2.3\n", false}} {
		_, ok := parseReleaseVersion(tc.input)
		if ok != tc.valid {
			t.Errorf("%q: valid %v", tc.input, ok)
		}
	}
	for _, tc := range []struct {
		a, b string
		want int
	}{{"1.10.0", "1.9.0", 1}, {"999999999999999999999999.0.0", "2.0.0", 1}, {"1.0.0-rc.10", "1.0.0-rc.2", 1}, {"1.0.0", "1.0.0-rc.1", 1}, {"v1.0.0+abc", "1.0.0+def", 0}} {
		a, _ := parseReleaseVersion(tc.a)
		b, _ := parseReleaseVersion(tc.b)
		if got := compareVersions(a, b); got != tc.want {
			t.Errorf("%s vs %s: %d", tc.a, tc.b, got)
		}
	}
}
func TestUpdateInvalidArgumentsJSON(t *testing.T) {
	var out, errout bytes.Buffer
	if code := runUpdate([]string{"bad", "--json"}, &out, &errout); code != 2 {
		t.Fatalf("code %d", code)
	}
	var result updateResult
	if err := json.Unmarshal(out.Bytes(), &result); err != nil || result.Status != "error" || result.Latest != nil || errout.Len() != 0 || !strings.HasSuffix(out.String(), "\n") {
		t.Fatalf("output %q stderr %q err %v", out.String(), errout.String(), err)
	}
}
