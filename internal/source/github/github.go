// Package github implements the GitHub App source provider.
package github

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/yesi-dev/yesi/internal/contract"
)

const maxBody = 1 << 20
const maxArchive = 64 << 20
const maxFiles = 10000

var errInvalid = errors.New("github: invalid or ineligible input")

type Config struct {
	AppID         int64
	PrivateKeyPEM []byte
	WebhookSecret []byte
	// Transport may supply network policy or a test transport; request URLs remain fixed.
	Transport http.RoundTripper
}
type Provider struct {
	appID  int64
	key    *rsa.PrivateKey
	secret []byte
	client *http.Client
}

var _ contract.Provider = (*Provider)(nil)

func New(c Config) (*Provider, error) {
	block, _ := pem.Decode(c.PrivateKeyPEM)
	if c.AppID <= 0 || len(c.WebhookSecret) == 0 || block == nil {
		return nil, errInvalid
	}
	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		k, e := x509.ParsePKCS8PrivateKey(block.Bytes)
		if e != nil {
			return nil, errInvalid
		}
		var ok bool
		key, ok = k.(*rsa.PrivateKey)
		if !ok {
			return nil, errInvalid
		}
	}
	if err := key.Validate(); err != nil {
		return nil, errInvalid
	}
	return &Provider{c.AppID, key, append([]byte(nil), c.WebhookSecret...), &http.Client{Transport: c.Transport, Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

func (p *Provider) Authenticate(h http.Header, body []byte) (contract.Event, error) {
	var event contract.Event
	if len(body) > maxBody {
		return event, &contract.Problem{Reason: contract.InvalidRequest, Message: "invalid webhook body"}
	}
	sig := h.Get("X-Hub-Signature-256")
	if !strings.HasPrefix(sig, "sha256=") {
		return event, &contract.Problem{Reason: contract.Unauthorized, Message: "invalid webhook signature"}
	}
	got, err := hex.DecodeString(strings.TrimPrefix(sig, "sha256="))
	if err != nil || len(got) != sha256.Size {
		return event, &contract.Problem{Reason: contract.Unauthorized, Message: "invalid webhook signature"}
	}
	mac := hmac.New(sha256.New, p.secret)
	mac.Write(body)
	if !hmac.Equal(got, mac.Sum(nil)) {
		return event, &contract.Problem{Reason: contract.Unauthorized, Message: "invalid webhook signature"}
	}
	delivery := h.Get("X-GitHub-Delivery")
	if delivery == "" || len(delivery) > 128 || strings.ContainsAny(delivery, "\r\n") {
		return event, &contract.Problem{Reason: contract.InvalidRequest, Message: "invalid delivery ID"}
	}
	var v struct {
		Ref, After string
		Deleted    bool
		Repository struct {
			ID   int64
			Fork bool
		}
		Installation struct{ ID int64 }
		Action       string
		Release      struct {
			ID                int64
			TagName           string `json:"tag_name"`
			Draft, Prerelease bool
		}
	}
	if json.Unmarshal(body, &v) != nil {
		return event, &contract.Problem{Reason: contract.InvalidRequest, Message: "invalid webhook JSON"}
	}
	event.DeliveryID = delivery
	switch h.Get("X-GitHub-Event") {
	case "ping":
		event.Kind = contract.Ping
		return event, nil
	case "push":
		if v.Deleted || v.Ref != "refs/heads/main" || !contract.ValidCommit(v.After) {
			return contract.Event{}, &contract.Problem{Reason: contract.Ineligible, Message: "ineligible webhook event"}
		}
		event.Kind = contract.Push
		event.Ref = v.Ref
		event.Commit = v.After
	case "release":
		if v.Action != "published" || v.Release.Draft || v.Release.Prerelease || v.Release.ID <= 0 || v.Release.TagName == "" {
			return contract.Event{}, &contract.Problem{Reason: contract.Ineligible, Message: "ineligible webhook event"}
		}
		event.Kind = contract.Release
		event.ReleaseID = v.Release.ID
		event.Tag = v.Release.TagName
	default:
		return contract.Event{}, &contract.Problem{Reason: contract.Ineligible, Message: "ineligible webhook event"}
	}
	if v.Repository.ID <= 0 || v.Repository.Fork || v.Installation.ID <= 0 {
		return contract.Event{}, &contract.Problem{Reason: contract.Ineligible, Message: "ineligible webhook event"}
	}
	event.RepoID = v.Repository.ID
	event.InstallationID = v.Installation.ID
	return event, nil
}
func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }
func (p *Provider) jwt() (string, error) {
	now := time.Now().Unix()
	header := b64([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, _ := json.Marshal(map[string]any{"iat": now - 60, "exp": now + 540, "iss": strconv.FormatInt(p.appID, 10)})
	s := header + "." + b64(claims)
	h := sha256.Sum256([]byte(s))
	sig, err := rsa.SignPKCS1v15(rand.Reader, p.key, crypto.SHA256, h[:])
	if err != nil {
		return "", err
	}
	return s + "." + b64(sig), nil
}

func (p *Provider) request(ctx context.Context, method, target, token string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return p.client.Do(req)
}
func (p *Provider) json(ctx context.Context, method, endpoint, token string, body io.Reader, out any) error {
	r, err := p.request(ctx, method, "https://api.github.com"+endpoint, token, body)
	if err != nil {
		return errors.New("github: request failed")
	}
	defer r.Body.Close()
	if r.StatusCode < 200 || r.StatusCode >= 300 {
		return errors.New("github: API request rejected")
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil || len(data) > maxBody || json.Unmarshal(data, out) != nil {
		return errors.New("github: invalid API response")
	}
	return nil
}
func (p *Provider) token(ctx context.Context, installation, repoID int64) (string, error) {
	if installation <= 0 {
		return "", errInvalid
	}
	jwt, err := p.jwt()
	if err != nil {
		return "", err
	}
	body := map[string]any{"permissions": map[string]string{"contents": "read", "metadata": "read"}}
	if repoID > 0 {
		body["repository_ids"] = []int64{repoID}
	}
	data, _ := json.Marshal(body)
	var v struct {
		Token       string
		ExpiresAt   time.Time `json:"expires_at"`
		Permissions map[string]string
	}
	err = p.json(ctx, "POST", fmt.Sprintf("/app/installations/%d/access_tokens", installation), jwt, strings.NewReader(string(data)), &v)
	if err != nil {
		return "", err
	}
	if v.Token == "" || !v.ExpiresAt.After(time.Now()) || v.ExpiresAt.After(time.Now().Add(61*time.Minute)) || v.Permissions["contents"] != "read" {
		return "", errInvalid
	}
	for _, permission := range v.Permissions {
		if permission != "read" {
			return "", errInvalid
		}
	}
	return v.Token, nil
}

type repoInfo struct {
	ID            int64
	FullName      string `json:"full_name"`
	Fork          bool
	DefaultBranch string `json:"default_branch"`
}

func (p *Provider) metadata(ctx context.Context, name, token string) (repoInfo, error) {
	var v repoInfo
	if !contract.ValidRepoName(name) {
		return v, errInvalid
	}
	err := p.json(ctx, "GET", "/repos/"+name, token, nil, &v)
	if err != nil {
		return v, err
	}
	if v.ID <= 0 || v.Fork || !contract.ValidRepoName(v.FullName) || !strings.EqualFold(name, v.FullName) {
		return v, errInvalid
	}
	return v, nil
}
func (p *Provider) Enroll(ctx context.Context, name string, installation int64) (contract.Repository, error) {
	if !contract.ValidRepoName(name) || installation <= 0 {
		return contract.Repository{}, errInvalid
	}
	token, err := p.token(ctx, installation, 0)
	if err != nil {
		return contract.Repository{}, err
	}
	v, err := p.metadata(ctx, name, token)
	if err != nil {
		return contract.Repository{}, err
	}
	repo := contract.Repository{ID: v.ID, InstallationID: installation, Name: v.FullName}
	// Reading public metadata alone does not prove access via this installation.
	if _, err := p.token(ctx, installation, repo.ID); err != nil {
		return contract.Repository{}, err
	}
	return repo, nil
}
func (p *Provider) verified(ctx context.Context, repo contract.Repository) (string, error) {
	if repo.ID <= 0 || repo.InstallationID <= 0 || !contract.ValidRepoName(repo.Name) {
		return "", errInvalid
	}
	token, err := p.token(ctx, repo.InstallationID, repo.ID)
	if err != nil {
		return "", err
	}
	v, err := p.metadata(ctx, repo.Name, token)
	if err != nil {
		return "", err
	}
	if v.ID != repo.ID || v.FullName != repo.Name {
		return "", errInvalid
	}
	return token, nil
}
func (p *Provider) head(ctx context.Context, repo contract.Repository, token string) (contract.Revision, error) {
	var branch struct {
		Protected bool
		Commit    struct{ SHA string }
	}
	err := p.json(ctx, "GET", "/repos/"+repo.Name+"/branches/main", token, nil, &branch)
	if err != nil {
		return contract.Revision{}, err
	}
	if !branch.Protected || !contract.ValidCommit(branch.Commit.SHA) {
		return contract.Revision{}, &contract.Problem{Reason: contract.Ineligible, Message: "main is not a protected commit"}
	}
	return contract.Revision{Repository: repo, Commit: branch.Commit.SHA}, nil
}
func (p *Provider) Head(ctx context.Context, repo contract.Repository) (contract.Revision, error) {
	token, err := p.verified(ctx, repo)
	if err != nil {
		return contract.Revision{}, err
	}
	return p.head(ctx, repo, token)
}
func (p *Provider) Resolve(ctx context.Context, repo contract.Repository, event contract.Event) (contract.Revision, error) {
	if event.Kind != contract.Push || event.Ref != "refs/heads/main" || !contract.ValidCommit(event.Commit) || event.RepoID != repo.ID || event.InstallationID != repo.InstallationID {
		return contract.Revision{}, &contract.Problem{Reason: contract.Ineligible, Message: "event is outside the enrolled protected main"}
	}
	rev, err := p.Head(ctx, repo)
	if err != nil {
		return rev, err
	}
	if rev.Commit != event.Commit {
		return contract.Revision{}, &contract.Problem{Reason: contract.Superseded, Message: "delivery does not match protected main head"}
	}
	return rev, nil
}
func (p *Provider) Fetch(ctx context.Context, rev contract.Revision, dest string) error {
	if !contract.ValidCommit(rev.Commit) {
		return errInvalid
	}
	entries, err := os.ReadDir(dest)
	if err != nil || len(entries) != 0 {
		return errInvalid
	}
	token, err := p.verified(ctx, rev.Repository)
	if err != nil {
		return err
	}
	target := "https://api.github.com/repos/" + rev.Repository.Name + "/tarball/" + rev.Commit
	r, err := p.request(ctx, "GET", target, token, nil)
	if err != nil {
		return errors.New("github: archive request failed")
	}
	if r.StatusCode >= 300 && r.StatusCode < 400 {
		location := r.Header.Get("Location")
		r.Body.Close()
		u, e := url.Parse(location)
		// Private archives can carry a short-lived download grant in the URL.
		// Follow it only to the exact codeload host, without the API token.
		if e != nil || u.Scheme != "https" || u.Host != "codeload.github.com" || u.User != nil || u.Fragment != "" {
			return errInvalid
		}
		r, err = p.request(ctx, "GET", u.String(), "", nil)
		if err != nil {
			return errors.New("github: archive request failed")
		}
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusOK {
		return errors.New("github: archive rejected")
	}
	compressed := &io.LimitedReader{R: r.Body, N: maxArchive + 1}
	gz, err := gzip.NewReader(compressed)
	if err != nil {
		return errInvalid
	}
	defer gz.Close()
	uncompressed := &io.LimitedReader{R: gz, N: maxArchive + (8 << 20) + 1}
	tr := tar.NewReader(uncompressed)
	var total int64
	count := 0
	root := ""
	seen := map[string]bool{}
	for {
		h, e := tr.Next()
		if e == io.EOF {
			break
		}
		if e != nil {
			return errInvalid
		}
		count++
		if count > maxFiles || h.Size < 0 || h.Size > maxArchive || total+h.Size > maxArchive {
			return errInvalid
		}
		total += h.Size
		name := strings.TrimSuffix(h.Name, "/")
		// git archive starts with a global PAX commit comment; it is metadata,
		// not a member of the exported tree. Accept only this specific header.
		if h.Typeflag == tar.TypeXGlobalHeader {
			if count != 1 || h.Name != "pax_global_header" || len(h.PAXRecords) != 1 || h.PAXRecords["comment"] != rev.Commit {
				return errInvalid
			}
			continue
		}
		parts := strings.Split(name, "/")
		if len(parts) == 0 || parts[0] == "" || parts[0] == "." || parts[0] == ".." {
			return errInvalid
		}
		if root == "" {
			root = parts[0]
		}
		if parts[0] != root {
			return errInvalid
		}
		if len(parts) == 1 {
			if h.Typeflag != tar.TypeDir {
				return errInvalid
			}
			continue
		}
		rel := strings.Join(parts[1:], "/")
		if path.Clean(rel) != rel || strings.Contains(rel, "\\") {
			return errInvalid
		}
		for _, part := range parts[1:] {
			if part == "" || part == "." || part == ".." || strings.EqualFold(part, ".git") {
				return errInvalid
			}
		}
		if seen[rel] {
			return errInvalid
		}
		seen[rel] = true
		out := filepath.Join(dest, filepath.FromSlash(rel))
		switch h.Typeflag {
		case tar.TypeDir:
			if err = os.MkdirAll(out, 0755); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if err = os.MkdirAll(filepath.Dir(out), 0755); err != nil {
				return err
			}
			mode := os.FileMode(0644)
			if h.Mode&0111 != 0 {
				mode = 0755
			}
			f, e := os.OpenFile(out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
			if e != nil {
				return e
			}
			_, e = io.CopyN(f, tr, h.Size)
			closeErr := f.Close()
			if e != nil {
				return errInvalid
			}
			if closeErr != nil {
				return closeErr
			}
		default:
			return errInvalid
		}
	}
	if _, err = io.Copy(io.Discard, uncompressed); err != nil || uncompressed.N <= 0 || compressed.N <= 0 || root == "" {
		return errInvalid
	}
	return nil
}
