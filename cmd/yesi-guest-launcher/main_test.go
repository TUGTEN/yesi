package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

func TestDecodeJobAcceptsOneExactObject(t *testing.T) {
	job, err := decodeJob(strings.NewReader(`{"SourceDir":"/src","ExportPath":"/out","TargetSystem":"aarch64-linux","MaxExportBytes":1024}`))
	if err != nil {
		t.Fatal(err)
	}
	if job.SourceDir != "/src" || job.ExportPath != "/out" || job.TargetSystem != "aarch64-linux" || job.MaxExportBytes != 1024 {
		t.Fatalf("unexpected job %+v", job)
	}
	for _, body := range []string{
		``,
		`[]`,
		`{"SourceDir":"/src","Unknown":true}`,
		`{"SourceDir":"/src"}{"SourceDir":"/other"}`,
	} {
		if _, err := decodeJob(strings.NewReader(body)); err == nil {
			t.Fatalf("accepted invalid builder job %q", body)
		}
	}
}

func TestRunRequiresPinnedPathsAndReportsNoResultOnFailure(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run(nil, strings.NewReader("{}"), &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "usage:") {
		t.Fatalf("missing flags: code %d, stderr %q", code, stderr.String())
	}
	if code := run([]string{"--manifest", "/no/manifest.json", "--work-dir", "/no/work"}, strings.NewReader("{}"), &stdout, &stderr); code != 1 {
		t.Fatalf("unpinned image: code %d", code)
	}
	if stdout.Len() != 0 {
		t.Fatalf("failure wrote a guest result: %q", stdout.String())
	}
	work := filepath.Join(t.TempDir(), "builder")
	if code := run([]string{"--manifest", filepath.Join(t.TempDir(), "manifest.json"), "--work-dir", work}, strings.NewReader("{}"), &stdout, &stderr); code != 1 {
		t.Fatalf("missing work directory: code %d", code)
	}
}
