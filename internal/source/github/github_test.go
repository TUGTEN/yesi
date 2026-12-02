package github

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
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yesi-dev/yesi/internal/contract"
)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func setup(t *testing.T, tr http.RoundTripper) *Provider {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(Config{AppID: 1, PrivateKeyPEM: pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), WebhookSecret: []byte("secret"), Transport: tr})
	if err != nil {
		t.Fatal(err)
	}
	return p
}
func sign(body []byte) http.Header {
	m := hmac.New(sha256.New, []byte("secret"))
	m.Write(body)
	return http.Header{"X-Hub-Signature-256": []string{"sha256=" + hex.EncodeToString(m.Sum(nil))}, "X-Github-Delivery": []string{"delivery-1"}, "X-Github-Event": []string{"push"}}
}
func TestAuthenticate(t *testing.T) {
	p := setup(t, nil)
	body := []byte(`{"ref":"refs/heads/main","after":"` + strings.Repeat("a", 40) + `","repository":{"id":42},"installation":{"id":7}}`)
	h := sign(body)
	e, err := p.Authenticate(h, body)
	if err != nil || e.RepoID != 42 || e.Kind != contract.Push {
		t.Fatalf("%+v %v", e, err)
	}
	for _, b := range [][]byte{append(bytes.Clone(body), ' '), bytes.Repeat([]byte("x"), maxBody+1), []byte(strings.Replace(string(body), "refs/heads/main", "refs/pull/1/head", 1)), []byte(strings.Replace(string(body), `"id":42`, `"id":42,"fork":true`, 1))} {
		if _, err = p.Authenticate(sign(b), b); err == nil && !bytes.Equal(b, append(bytes.Clone(body), ' ')) {
			t.Fatal("accepted invalid")
		}
	}
	if _, err = p.Authenticate(h, append(body, ' ')); err == nil {
		t.Fatal("accepted bad signature")
	}
	h.Set("X-GitHub-Event", "pull_request")
	if _, err = p.Authenticate(h, body); err == nil {
		t.Fatal("accepted PR")
	}
}
func response(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func isProblem(err error, want contract.Reason) bool {
	var p *contract.Problem
	return errors.As(err, &p) && p.Reason == want
}
func TestEnrollmentAndPush(t *testing.T) {
	sha := strings.Repeat("a", 40)
	protected := true
	id := 42
	p := setup(t, transport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "api.github.com" {
			t.Fatal(r.URL)
		}
		switch {
		case strings.Contains(r.URL.Path, "access_tokens"):
			return response(201, fmt.Sprintf(`{"token":"token","expires_at":%q,"permissions":{"contents":"read","metadata":"read"}}`, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))), nil
		case strings.HasSuffix(r.URL.Path, "/branches/main"):
			return response(200, fmt.Sprintf(`{"protected":%t,"commit":{"sha":%q}}`, protected, sha)), nil
		default:
			return response(200, fmt.Sprintf(`{"id":%d,"full_name":"Owner/Repo","fork":false}`, id)), nil
		}
	}))
	ctx := context.Background()
	repo, err := p.Enroll(ctx, "owner/repo", 7)
	if err != nil || repo.Name != "Owner/Repo" {
		t.Fatalf("%+v %v", repo, err)
	}
	event := contract.Event{Kind: contract.Push, Ref: "refs/heads/main", Commit: sha, RepoID: 42, InstallationID: 7}
	if _, err = p.Resolve(ctx, repo, event); err != nil {
		t.Fatal(err)
	}
	event.Commit = strings.Repeat("b", 40)
	if _, err = p.Resolve(ctx, repo, event); !isProblem(err, contract.Superseded) {
		t.Fatalf("historical commit should be superseded: %v", err)
	}
	event.Commit = sha
	event.InstallationID = 8
	if _, err = p.Resolve(ctx, repo, event); err == nil {
		t.Fatal("foreign installation")
	}
	event.InstallationID = 7
	protected = false
	if _, err = p.Resolve(ctx, repo, event); !isProblem(err, contract.Ineligible) {
		t.Fatalf("unprotected branch should be ineligible: %v", err)
	}
	protected = true
	id = 43
	if _, err = p.Resolve(ctx, repo, event); err == nil {
		t.Fatal("changed identity")
	}
	event.Kind = contract.Release
	if _, err = p.Resolve(ctx, repo, event); err == nil {
		t.Fatal("release supported unexpectedly")
	}
}
func archive(t *testing.T, name string, typ byte) string {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	// GitHub codeload prepends git archive's commit metadata before the tree.
	if err := tw.WriteHeader(&tar.Header{Name: "pax_global_header", Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"comment": strings.Repeat("a", 40)}}); err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: typ, Mode: 0644, Size: 3}); err != nil {
		t.Fatal(err)
	}
	tw.Write([]byte("abc"))
	tw.Close()
	gz.Close()
	return b.String()
}
func TestFetch(t *testing.T) {
	for _, tc := range []struct {
		name string
		typ  byte
		ok   bool
	}{{"root/file", tar.TypeReg, true}, {"root/.git/config", tar.TypeReg, false}, {"root/../escape", tar.TypeReg, false}, {"root/link", tar.TypeSymlink, false}} {
		t.Run(tc.name, func(t *testing.T) {
			data := archive(t, tc.name, tc.typ)
			p := setup(t, transport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "codeload.github.com" {
					if r.Header.Get("Authorization") != "" {
						t.Fatal("credential leaked")
					}
					return response(200, data), nil
				}
				switch {
				case strings.Contains(r.URL.Path, "access_tokens"):
					return response(201, fmt.Sprintf(`{"token":"secret-token","expires_at":%q,"permissions":{"contents":"read"}}`, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))), nil
				case strings.Contains(r.URL.Path, "/tarball/"):
					res := response(302, "")
					res.Header.Set("Location", "https://codeload.github.com/fixed?token=short-lived-fixture-grant")
					return res, nil
				default:
					return response(200, `{"id":42,"full_name":"Owner/Repo"}`), nil
				}
			}))
			dir := t.TempDir()
			err := p.Fetch(context.Background(), contract.Revision{Repository: contract.Repository{ID: 42, InstallationID: 7, Name: "Owner/Repo"}, Commit: strings.Repeat("a", 40)}, dir)
			if (err == nil) != tc.ok {
				t.Fatalf("%v", err)
			}
			if tc.ok {
				b, e := os.ReadFile(filepath.Join(dir, "file"))
				if e != nil || string(b) != "abc" {
					t.Fatal(string(b), e)
				}
			}
		})
	}
}
func TestConfigRejectsInvalid(t *testing.T) {
	if _, err := New(Config{}); err == nil {
		t.Fatal("invalid config")
	}
}

func TestFetchRejectsUnsafeRedirect(t *testing.T) {
	for _, location := range []string{"http://codeload.github.com/x", "https://evil.example/x", "https://codeload.github.com@evil.example/x", "https://api.github.com/x"} {
		t.Run(location, func(t *testing.T) {
			p := setup(t, transport(func(r *http.Request) (*http.Response, error) {
				switch {
				case strings.Contains(r.URL.Path, "access_tokens"):
					return response(201, fmt.Sprintf(`{"token":"token","expires_at":%q,"permissions":{"contents":"read"}}`, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))), nil
				case strings.Contains(r.URL.Path, "/tarball/"):
					res := response(302, "")
					res.Header.Set("Location", location)
					return res, nil
				default:
					return response(200, `{"id":42,"full_name":"Owner/Repo"}`), nil
				}
			}))
			err := p.Fetch(context.Background(), contract.Revision{Repository: contract.Repository{ID: 42, InstallationID: 7, Name: "Owner/Repo"}, Commit: strings.Repeat("a", 40)}, t.TempDir())
			if err == nil {
				t.Fatal("unsafe redirect accepted")
			}
		})
	}
}
