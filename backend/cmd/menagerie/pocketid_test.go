//go:build pocketid

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	dockerclient "github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
	"github.com/docker/go-connections/nat"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/api"
	"github.com/wyrd-company/menagerie/backend/internal/auth"
	"github.com/wyrd-company/menagerie/backend/internal/config"
	"github.com/wyrd-company/menagerie/backend/internal/controller/controllertest"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// pocketIDImage is the Pocket ID release the gate signs in through.
const pocketIDImage = "ghcr.io/pocket-id/pocket-id:v3.6.0@sha256:ac9641f9d6edf9f98f02aa946706206fea63ffe18e8d7c05fe142c8f03b9de21"

// readyAttempts bounds the wait for Pocket ID's discovery document, at
// readyInterval apart. It started in about one second on the shared host.
const (
	readyAttempts = 120
	readyInterval = 500 * time.Millisecond
)

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func randomHex() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// pocketID is a disposable Pocket ID container with synthetic keys.
type pocketID struct {
	t      *testing.T
	docker *dockerclient.Client
	id     string
	url    string
	apiKey string
}

func startPocketID(t *testing.T) *pocketID {
	t.Helper()
	return startPocketIDAt(t, "127.0.0.1", freePort(t))
}

// startPocketIDAt publishes Pocket ID on hostIP:port of the Docker Engine's
// host. Its URL is http://localhost:port either way.
func startPocketIDAt(t *testing.T, hostIP string, port int) *pocketID {
	t.Helper()
	ctx := context.Background()
	docker, err := dockerclient.NewClientWithOpts(dockerclient.FromEnv, dockerclient.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { docker.Close() })
	if _, err := docker.ImageInspect(ctx, pocketIDImage); err != nil {
		rc, err := docker.ImagePull(ctx, pocketIDImage, image.PullOptions{})
		if err != nil {
			t.Fatalf("pull %s: %v", pocketIDImage, err)
		}
		_, _ = io.Copy(io.Discard, rc)
		rc.Close()
	}
	p := &pocketID{t: t, docker: docker, url: fmt.Sprintf("http://localhost:%d", port), apiKey: randomHex()}
	created, err := docker.ContainerCreate(ctx,
		&container.Config{
			Image:        pocketIDImage,
			Env:          []string{"APP_URL=" + p.url, "ENCRYPTION_KEY=" + randomHex(), "STATIC_API_KEY=" + p.apiKey, "TRUST_PROXY=false"},
			ExposedPorts: nat.PortSet{"1411/tcp": {}},
			Labels:       map[string]string{"menagerie-test": "pocketid"},
		},
		&container.HostConfig{PortBindings: nat.PortMap{"1411/tcp": {{HostIP: hostIP, HostPort: fmt.Sprint(port)}}}},
		nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	p.id = created.ID
	// Remove by the recorded id, whatever the test's outcome.
	t.Cleanup(func() {
		_ = docker.ContainerRemove(context.Background(), p.id, container.RemoveOptions{Force: true, RemoveVolumes: true})
	})
	if err := docker.ContainerStart(ctx, p.id, container.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	for i := 0; ; i++ {
		resp, err := http.Get(p.url + "/.well-known/openid-configuration")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if i == readyAttempts {
			t.Fatalf("Pocket ID did not serve discovery: %v", err)
		}
		time.Sleep(readyInterval)
	}
	return p
}

// admin calls the Pocket ID admin API with the static API key.
func (p *pocketID) admin(method, path string, body any) map[string]any {
	p.t.Helper()
	data, _ := json.Marshal(body)
	req, _ := http.NewRequest(method, p.url+"/api/admin"+path, bytes.NewReader(data))
	req.Header.Set("X-API-KEY", p.apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		detail, _ := io.ReadAll(resp.Body)
		p.t.Fatalf("%s %s answered %d: %s", method, req.URL.Path, resp.StatusCode, detail)
	}
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return out
}

func (p *pocketID) user(username, first, last string, groupID string) {
	p.t.Helper()
	u := p.admin(http.MethodPost, "/users", map[string]any{"username": username, "email": username + "@example.test", "firstName": first, "lastName": last, "isAdmin": false})
	if groupID != "" {
		p.admin(http.MethodPut, "/user-groups/"+groupID+"/users", map[string]any{"userIds": []any{u["id"]}})
	}
}

// signInLink returns the token of a one-time sign-in link for username,
// from Pocket ID's own command.
func (p *pocketID) signInLink(username string) string {
	p.t.Helper()
	ctx := context.Background()
	exec, err := p.docker.ContainerExecCreate(ctx, p.id, container.ExecOptions{Cmd: []string{"/app/pocket-id", "one-time-access-token", username}, AttachStdout: true, AttachStderr: true})
	if err != nil {
		p.t.Fatal(err)
	}
	att, err := p.docker.ContainerExecAttach(ctx, exec.ID, container.ExecAttachOptions{})
	if err != nil {
		p.t.Fatal(err)
	}
	defer att.Close()
	token, err := pocketIDSignInToken(att.Reader)
	if err != nil {
		p.t.Fatal(err)
	}
	return token
}

// Pocket ID writes the link to stdout and startup logs to stderr. Keeping
// the streams separate matters even when a log arrives after the link:
// the command need not end the URL with a newline.
func pocketIDSignInToken(r io.Reader) (string, error) {
	var out bytes.Buffer
	if _, err := stdcopy.StdCopy(&out, io.Discard, r); err != nil {
		return "", err
	}
	_, token, ok := strings.Cut(strings.TrimSpace(out.String()), "/lc/")
	if !ok || token == "" || strings.ContainsAny(token, " /?&#\t\r\n") {
		return "", fmt.Errorf("Pocket ID returned no valid sign-in link in %q", out.String())
	}
	return token, nil
}

func TestPocketIDSignInToken(t *testing.T) {
	for _, tt := range []struct {
		name   string
		stdout string
		want   string
	}{
		{"link without newline", "http://localhost:1411/lc/sample-code", "sample-code"},
		{"link with newline", "http://localhost:1411/lc/sample-code\n", "sample-code"},
		{"missing link", "", ""},
		{"empty token", "http://localhost:1411/lc/", ""},
		{"malformed token", "http://localhost:1411/lc/code/extra", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var stream bytes.Buffer
			_, _ = io.WriteString(stdcopy.NewStdWriter(&stream, stdcopy.Stderr), "startup log before link\n")
			_, _ = io.WriteString(stdcopy.NewStdWriter(&stream, stdcopy.Stdout), tt.stdout)
			_, _ = io.WriteString(stdcopy.NewStdWriter(&stream, stdcopy.Stderr), "2026/11/06 INFO Connected to database\n")
			got, err := pocketIDSignInToken(&stream)
			if got != tt.want || (err != nil) != (tt.want == "") {
				t.Fatalf("token = %q, error = %v; want %q", got, err, tt.want)
			}
		})
	}
}

type step struct {
	status   int
	location string
	body     string
	url      *url.URL
}

// signInBrowser is a cookie-keeping client that stops at Pocket ID's
// interaction page and follows every other redirect.
func signInBrowser() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar, CheckRedirect: func(req *http.Request, _ []*http.Request) error {
		if req.URL.Path == "/interaction" {
			return http.ErrUseLastResponse
		}
		return nil
	}}
}

func fetch(t *testing.T, c *http.Client, method, target string, body io.Reader, header http.Header) step {
	t.Helper()
	req, _ := http.NewRequest(method, target, body)
	for k, v := range header {
		req.Header[k] = v
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return step{resp.StatusCode, resp.Header.Get("Location"), string(b), resp.Request.URL}
}

func (p *pocketID) redeemSignInCode(t *testing.T, c *http.Client, username string) {
	t.Helper()
	body, err := json.Marshal(map[string]string{"token": p.signInLink(username)})
	if err != nil {
		t.Fatal(err)
	}
	s := fetch(t, c, http.MethodPost, p.url+"/api/one-time-access-token", bytes.NewReader(body), http.Header{"Content-Type": {"application/json"}})
	if s.status != http.StatusOK {
		t.Fatalf("one-time sign-in answered %d %s", s.status, s.body)
	}
}

// signIn signs c into Pocket ID as username, opens target on Menagerie and
// grants consent when Pocket ID asks for it, the way its own page does.
// It returns the last step and the callback URL Menagerie answered.
func (p *pocketID) signIn(t *testing.T, c *http.Client, username, target string) (step, string) {
	t.Helper()
	p.redeemSignInCode(t, c, username)
	var callback string
	c.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
		if req.URL.Path == auth.CallbackPath {
			callback = req.URL.String()
		}
		if req.URL.Path == "/interaction" {
			return http.ErrUseLastResponse
		}
		return nil
	}
	s := fetch(t, c, http.MethodGet, target, nil, nil)
	if s.status >= 300 && s.status < 400 && strings.HasPrefix(s.location, "/interaction?interaction=") {
		id := strings.TrimPrefix(s.location, "/interaction?interaction=")
		consent := fetch(t, c, http.MethodPost, p.url+"/api/oidc/interactions/"+id+"/complete", strings.NewReader(`{"step":"consent"}`), http.Header{"Content-Type": {"application/json"}})
		if consent.status != http.StatusOK {
			t.Fatalf("consent answered %d %s", consent.status, consent.body)
		}
		s = fetch(t, c, http.MethodGet, p.url+"/authorize?interaction="+id, nil, nil)
	}
	return s, callback
}

func TestSignInThroughPocketID(t *testing.T) {
	p := startPocketID(t)

	// Menagerie: the real API server and a web UI, composed as main does.
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "alpha"), 0o755); err != nil {
		t.Fatal(err)
	}
	root, err := workspace.NewRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	rt := &recordingRuntime{release: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	manager := jobs.NewManager(ctx, jobs.Options{})
	t.Cleanup(func() { close(rt.release); cancel(); manager.Wait() })
	data := testData(t)
	hosts := controllertest.Connect(t, ctx, data, agent.Options{HostRequests: agent.HostRequests{Root: root, Status: rt}, Jobs: manager,
		Operations: agent.ContainerOperations(root, func(agentprotocol.Assignment) agent.ContainerRuntime { return rt })})
	server := api.New(api.Options{Data: data, Hosts: hosts,
		UI: fstest.MapFS{"index.html": {Data: []byte("ui-index")}}})
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	site := fmt.Sprintf("http://localhost:%d", l.Addr().(*net.TCPAddr).Port)

	group := p.admin(http.MethodPost, "/user-groups", map[string]any{"friendlyName": "Managers", "name": auth.ManagersGroup})
	other := p.admin(http.MethodPost, "/user-groups", map[string]any{"friendlyName": "Other", "name": "other"})
	p.user("sample-manager", "Sample", "Manager", group["id"].(string))
	p.user("sample-other", "Sample", "Other", other["id"].(string))
	client := p.admin(http.MethodPost, "/clients", map[string]any{"name": "Menagerie sample", "callbackURLs": []string{site + auth.CallbackPath}, "isPublic": true, "pkceEnabled": true})
	if _, ok := client["createdSecret"]; ok {
		t.Fatal("public client was given a secret")
	}

	h, err := signedIn(server, config.OIDC{Issuer: p.url, ClientID: client["id"].(string), RedirectURL: site + auth.CallbackPath})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.Listener.Close()
	srv.Listener = l
	srv.Start()
	t.Cleanup(srv.Close)

	t.Run("manager", func(t *testing.T) {
		c := signInBrowser()
		s, callback := p.signIn(t, c, "sample-manager", site+"/workspaces/alpha/upgrade?step=1")
		if s.status != http.StatusOK || s.url.String() != site+"/workspaces/alpha/upgrade?step=1" || s.body != "ui-index" {
			t.Fatalf("sign-in ended at %s with %d %q", s.url, s.status, s.body)
		}
		q, _ := url.ParseQuery(strings.SplitN(callback, "?", 2)[1])
		if q.Get("iss") != p.url {
			t.Errorf("callback iss %q", q.Get("iss"))
		}
		if s := fetch(t, c, http.MethodGet, site+"/api/workspaces", nil, nil); s.status != http.StatusOK || !strings.Contains(s.body, `"name":"alpha"`) {
			t.Fatalf("workspaces answered %d %q", s.status, s.body)
		}
		if s := fetch(t, c, http.MethodGet, callback, nil, nil); s.status != http.StatusBadRequest || !strings.Contains(s.body, `data-kind="sign-in-expired"`) {
			t.Fatalf("replayed callback answered %d", s.status)
		}
		if s := fetch(t, c, http.MethodPost, site+auth.LogoutPath, nil, http.Header{"Origin": {site}, "Sec-Fetch-Site": {"same-origin"}}); s.status != http.StatusOK || s.url.Path != auth.SignedOutPath {
			t.Fatalf("logout answered %d at %s", s.status, s.url)
		}
		if s := fetch(t, c, http.MethodGet, site+"/api/workspaces", nil, nil); s.status != http.StatusUnauthorized {
			t.Fatalf("after logout workspaces answered %d", s.status)
		}
	})

	t.Run("non-manager", func(t *testing.T) {
		c := signInBrowser()
		s, _ := p.signIn(t, c, "sample-other", site+"/")
		if s.status != http.StatusForbidden || !strings.Contains(s.body, `data-kind="not-a-manager"`) || !strings.Contains(s.body, "Sample Other") {
			t.Fatalf("non-manager sign-in answered %d %q", s.status, s.body)
		}
		start := fetch(t, c, http.MethodPost, site+"/api/jobs", strings.NewReader(`{"operation":"start","workspace":"alpha"}`), http.Header{"Content-Type": {"application/json"}})
		if start.status != http.StatusUnauthorized || rt.callCount() != 0 || len(manager.List()) != 0 {
			t.Fatalf("non-manager start answered %d; operations %v", start.status, rt.calls)
		}
	})
}
