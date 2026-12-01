package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yesi-dev/yesi/internal/build"
	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/control"
	"github.com/yesi-dev/yesi/internal/devhost"
	"github.com/yesi-dev/yesi/internal/source/github"
	"github.com/yesi-dev/yesi/internal/statedb"
	"github.com/yesi-dev/yesi/internal/transport"
	"github.com/yesi-dev/yesi/internal/webhook"
)

type fixtureTransport struct {
	mu        sync.Mutex
	head      string
	archives  map[string][]byte
	downloads map[string]int
}

func (f *fixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(status int, body io.Reader) *http.Response {
		return &http.Response{StatusCode: status, Body: io.NopCloser(body), Header: make(http.Header)}
	}
	jsonReply := func(status int, body string) *http.Response { return reply(status, strings.NewReader(body)) }
	p := r.URL.Path
	if r.URL.Host == "api.github.com" && r.Header.Get("Authorization") == "" {
		return jsonReply(401, "{}"), nil
	}
	switch {
	case r.URL.Host == "api.github.com" && r.Method == "POST" && p == "/app/installations/43/access_tokens":
		return jsonReply(201, fmt.Sprintf(`{"token":"offline-token","expires_at":%q,"permissions":{"contents":"read","metadata":"read"}}`, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))), nil
	case r.URL.Host == "api.github.com" && p == "/repos/Dev/Notes":
		return jsonReply(200, `{"id":42,"full_name":"Dev/Notes","default_branch":"main"}`), nil
	case r.URL.Host == "api.github.com" && p == "/repos/Dev/Notes/branches/main":
		return jsonReply(200, fmt.Sprintf(`{"protected":true,"commit":{"sha":%q}}`, f.head)), nil
	case r.URL.Host == "api.github.com" && strings.HasPrefix(p, "/repos/Dev/Notes/tarball/"):
		rev := strings.TrimPrefix(p, "/repos/Dev/Notes/tarball/")
		resp := jsonReply(302, "")
		resp.Header.Set("Location", "https://codeload.github.com/Dev/Notes/legacy.tar.gz/"+rev+"?token=offline-download-grant")
		return resp, nil
	case r.URL.Host == "codeload.github.com" && r.Header.Get("Authorization") == "":
		rev := filepath.Base(p)
		if data, ok := f.archives[rev]; ok {
			f.downloads[rev]++
			return reply(200, bytes.NewReader(data)), nil
		}
	}
	return jsonReply(404, "{}"), nil
}

func TestOfflineMacProtectedPush(t *testing.T) {
	if runtime.GOOS != "darwin" || os.Getenv("YESI_TEST_OFFLINE_MAC") != "1" {
		t.Skip("set YESI_TEST_OFFLINE_MAC=1 on a Mac to run native fixture builds against mocked GitHub")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	dir, err := os.MkdirTemp("", "yesi-smoke-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	app := contract.App{
		Slug: "notes", Repository: contract.Repository{ID: 42, InstallationID: 43, Name: "Dev/Notes"},
		StagingURL: "https://" + appHost, TargetSystem: map[string]string{"arm64": "aarch64-darwin", "amd64": "x86_64-darwin"}[runtime.GOARCH],
	}
	const secret = "offline-only-webhook-signing-key"
	const password = "offline-only-fixture-login"
	a, b, failed := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	api := &fixtureTransport{head: a, archives: make(map[string][]byte), downloads: make(map[string]int)}
	var approved []string
	for sha, overlay := range map[string]map[string]string{
		a:      nil,
		b:      {"cmd/notes/migrations/002.sql": "variants/002.sql"},
		failed: {"cmd/notes/failing_test.go": "variants/failure.go.txt"},
	} {
		archive, digest := archiveFixture(t, filepath.Join(dir, sha[:1]), overlay)
		api.archives[sha] = archive
		approved = append(approved, digest)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	provider, err := github.New(github.Config{AppID: 12,
		PrivateKeyPEM: pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}),
		WebhookSecret: []byte(secret), Transport: api,
	})
	if err != nil {
		t.Fatal(err)
	}
	artifacts := filepath.Join(dir, "artifacts")
	host, err := devhost.Open(devhost.Config{Root: filepath.Join(dir, "rt"), ArtifactDir: artifacts, RepoID: 42, Slug: "notes", Password: password})
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	builder, err := build.NewMac(app.Repository, approved, artifacts)
	if err != nil {
		t.Fatal(err)
	}
	db, err := statedb.Open(filepath.Join(dir, "control.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	controller, err := control.New(db, provider, builder, host, app)
	if err != nil {
		t.Fatal(err)
	}
	controlCtx, stop := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer func() { stop(); workers.Wait() }()
	workers.Go(func() {
		if err := controller.Run(controlCtx); err != nil && controlCtx.Err() == nil {
			t.Error(err)
		}
	})
	socket := filepath.Join(dir, "admin.sock")
	listener, err := listenControl(socket)
	if err != nil {
		t.Fatal(err)
	}
	workers.Go(func() {
		if err := transport.Serve(controlCtx, listener, contract.Admin, controller); err != nil && controlCtx.Err() == nil {
			t.Error(err)
		}
	})
	control := func(req contract.Request) contract.Reply {
		t.Helper()
		req.Version = contract.ProtocolVersion
		if req.App == "" {
			req.App = "notes"
		}
		reply, err := transport.UnixRequest(ctx, socket, req)
		if err != nil {
			t.Fatal(err)
		}
		return reply
	}
	if reply := control(contract.Request{Verb: contract.Enroll, Repo: "dev/notes"}); !reply.OK {
		t.Fatalf("enroll: %+v", reply.Problem)
	}
	status := control(contract.Request{Verb: contract.Status})
	if !status.OK || status.Status.Environments[0].Current != nil {
		t.Fatalf("unexpected pre-push status: %+v", status)
	}

	hooks := onlyHost(hookHost, webhook.New(provider.Authenticate, controller.Enqueue))
	public := onlyHost(appHost, host)
	deliver := func(receipt, sha string, repo int, validSignature bool) int {
		t.Helper()
		body := fmt.Sprintf(`{"ref":"refs/heads/main","after":%q,"repository":{"id":%d},"installation":{"id":43}}`, sha, repo)
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = mac.Write([]byte(body))
		r := httptest.NewRequest(http.MethodPost, "https://"+hookHost+webhook.Path, strings.NewReader(body))
		r.Header.Set("X-Github-Event", "push")
		r.Header.Set("X-Github-Delivery", receipt)
		if validSignature {
			r.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		}
		w := httptest.NewRecorder()
		hooks.ServeHTTP(w, r)
		return w.Code
	}
	checkApp := func(hostname, path string, authenticated bool, code int, content string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "https://"+hostname+path, nil)
		if authenticated {
			r.SetBasicAuth("fixture", password)
		}
		w := httptest.NewRecorder()
		public.ServeHTTP(w, r)
		if w.Code != code || (content != "" && !strings.Contains(w.Body.String(), content)) {
			t.Fatalf("%s: want %d and %q, got %d %q", path, code, content, w.Code, w.Body.String())
		}
	}
	wait := func(verb contract.Verb, sha string) contract.Reply {
		req := contract.Request{Verb: verb, Commit: sha, TimeoutMS: (3 * time.Minute).Milliseconds()}
		if verb == contract.WaitReady {
			req.Env = contract.Staging
		}
		return control(req)
	}
	checkApp(appHost, "/version", false, 503, "")
	if got := deliver("foreign", a, 999, true); got != 422 {
		t.Fatalf("foreign repo got %d", got)
	}
	if got := deliver("unsigned", a, 42, false); got != 401 {
		t.Fatalf("unsigned got %d", got)
	}
	for _, sha := range []string{a, b} {
		api.mu.Lock()
		api.head = sha
		api.mu.Unlock()
		for _, id := range []string{sha, sha, "duplicate-" + sha} {
			if got := deliver(id, sha, 42, true); got != 202 {
				t.Fatalf("delivery got %d", got)
			}
		}
		if r := wait(contract.WaitBuild, sha); !r.OK || r.Artifact.Commit != sha {
			t.Fatalf("build %s: %+v", sha, r.Problem)
		}
		if r := wait(contract.WaitReady, sha); !r.OK || r.Ready.Commit != sha {
			t.Fatalf("ready %s: %+v", sha, r.Problem)
		}
		checkApp(appHost, "/version", false, 200, sha)
		checkApp(appHost, "/", false, 200, sha)
	}
	checkApp(appHost, "/notes", false, 401, "")
	checkApp(appHost, "/notes", true, 200, "migrated")
	checkApp(hookHost, "/version", false, 404, "")
	checkApp(appHost, "/admin", false, 404, "")
	api.mu.Lock()
	api.head = failed
	api.mu.Unlock()
	if got := deliver("failed", failed, 42, true); got != 202 {
		t.Fatalf("failed variant delivery got %d", got)
	}
	if reply := wait(contract.WaitBuild, failed); reply.OK || reply.Problem.Reason != contract.BuildFailed {
		t.Fatalf("failing fixture was not blocked: %+v", reply.Problem)
	}
	checkApp(appHost, "/version", false, 200, b)
	if reply := control(contract.Request{Verb: contract.Logs, Env: contract.Staging}); !reply.OK || len(reply.Logs) < 3 {
		t.Fatalf("missing build/activation/failure log: %+v", reply)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	for _, sha := range []string{a, b, failed} {
		if api.downloads[sha] != 1 {
			t.Errorf("expected exactly one fetch for %s, got %d", sha, api.downloads[sha])
		}
	}
}

func archiveFixture(t *testing.T, out string, overlay map[string]string) ([]byte, string) {
	t.Helper()
	root := filepath.Join("..", "..", "examples", "notes")
	if err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		target := filepath.Join(out, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0700)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("fixture contains nonregular file")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, info.Mode().Perm())
	}); err != nil {
		t.Fatal(err)
	}
	for target, source := range overlay {
		data, err := os.ReadFile(filepath.Join(root, source))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(out, target), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	digest, err := build.TreeDigest(out)
	if err != nil {
		t.Fatal(err)
	}
	var data bytes.Buffer
	gz := gzip.NewWriter(&data)
	tw := tar.NewWriter(gz)
	if err := filepath.WalkDir(out, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		h, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(out, path)
		if err != nil {
			return err
		}
		h.Name = "Dev-Notes-snapshot/" + filepath.ToSlash(rel)
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(tw, f)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return data.Bytes(), digest
}
