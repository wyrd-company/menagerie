package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/gitcreds"
	"github.com/wyrd-company/menagerie/backend/internal/registry"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/templates"
)

func TestAppsUseHelloAndKeysWaitForTheLiveList(t *testing.T) {
	for _, tc := range []struct {
		name string
		wait time.Duration
	}{
		{"slow SSH", 3 * time.Second},
		{"SSH does not list keys", gitcreds.DefaultListWait},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := hostController(t, &fixture{server: &Server{}}, nil, nil)
				key := gitcreds.Key{Name: "workspace", PublicKey: sampleTemplateKey}
				reads := make(chan struct{}, 3)
				source := credentialLookup{
					offeredCredentials: offeredCredentials{apps: []gitcreds.App{{Name: "kit-app", Server: "https://git.example.invalid"}}},
					readKeys: func(ctx context.Context) ([]gitcreds.Key, error) {
						reads <- struct{}{}
						if tc.wait == gitcreds.DefaultListWait {
							<-ctx.Done()
							return nil, errors.New("the SSH agent did not list its keys")
						}
						time.Sleep(tc.wait)
						return []gitcreds.Key{key}, nil
					},
				}
				connectHost(t, c, "local", agent.HostRequests{Credentials: source, Templates: registry.AgentChecks{
					Templates: agentTemplates("1.1.0"), Credentials: acceptAll{},
				}}, nil, nil, nil)
				start := time.Now()
				checks, err := c.SelectTemplateHost(t.Context(), store.Credential{App: "KIT-APP"}, nil, false)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = checks.ListVersions(t.Context(), kitAddress, &templates.Credential{GitHubApp: "KIT-APP"}); err != nil {
					t.Fatal(err)
				}
				if len(reads) != 0 || time.Since(start) != 0 {
					t.Fatal("using the configured App waited for the SSH agent")
				}
				if tc.wait < gitcreds.DefaultListWait {
					start = time.Now()
					checks, err = c.SelectTemplateHost(t.Context(), store.Credential{Key: sampleTemplateKey}, nil, true)
					if err != nil || time.Since(start) != tc.wait {
						t.Fatalf("choosing the key took %s and returned %v", time.Since(start), err)
					}
					if _, err = checks.ListVersions(t.Context(), kitAddress, &templates.Credential{SSHKey: sampleTemplateKey}); err != nil {
						t.Fatal(err)
					}
				}
				start = time.Now()
				rec := httptest.NewRecorder()
				New(Options{Hosts: c}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/credentials", nil))
				if rec.Code != 200 || time.Since(start) != tc.wait {
					t.Fatalf("GET credentials took %s and returned %d %s", time.Since(start), rec.Code, rec.Body)
				}
				got := decode[agentprotocol.CredentialsResult](t, rec.Body.Bytes())
				if len(got.GitHubApps) != 1 || got.GitHubApps[0].Name != "kit-app" || got.GitHubApps[0].Server != "https://git.example.invalid" {
					t.Fatalf("GET did not list the configured App: %s", rec.Body)
				}
				if tc.wait == gitcreds.DefaultListWait {
					if len(got.SSHKeys) != 0 || got.SSHAgent == nil || *got.SSHAgent != "the SSH agent did not list its keys" {
						t.Fatalf("GET did not report why no keys were listed: %s", rec.Body)
					}
				} else if len(got.SSHKeys) != 1 || got.SSHKeys[0].Name != key.Name || got.SSHKeys[0].PublicKey != key.PublicKey {
					t.Fatalf("GET did not preserve the key: %s", rec.Body)
				}
			})
		})
	}
}

func TestSSHSelectionWaitsOnlyForEarlierHosts(t *testing.T) {
	for _, tc := range []struct {
		name, stalled, ready string
		wantWait             time.Duration
	}{
		{"earlier host stalls", "a-host", "z-host", gitcreds.DefaultListWait + time.Second},
		{"later host stalls", "z-host", "a-host", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := hostController(t, &fixture{server: &Server{}}, nil, nil)
				release := make(chan struct{})
				defer close(release)
				connectHost(t, c, tc.stalled, agent.HostRequests{Credentials: credentialLookup{readKeys: func(context.Context) ([]gitcreds.Key, error) {
					<-release
					return nil, nil
				}}}, nil, nil, nil)
				readyAt := make(chan time.Time, 1)
				ready := credentialLookup{readKeys: func(context.Context) ([]gitcreds.Key, error) {
					readyAt <- time.Now()
					return []gitcreds.Key{{PublicKey: sampleTemplateKey}}, nil
				}}
				connectHost(t, c, tc.ready, agent.HostRequests{Credentials: ready, Templates: registry.AgentChecks{Templates: agentTemplates("1.1.0")}}, nil, nil, nil)
				start := time.Now()
				checks, err := c.SelectTemplateHost(t.Context(), store.Credential{Key: sampleTemplateKey}, nil, false)
				if err != nil || time.Since(start) != tc.wantWait {
					t.Fatalf("selection returned after %s with %v, want %s", time.Since(start), err, tc.wantWait)
				}
				if offered := <-readyAt; !offered.Equal(start) {
					t.Fatalf("the ready host was first contacted after %s", offered.Sub(start))
				}
				if _, err = checks.ListVersions(t.Context(), kitAddress, &templates.Credential{SSHKey: sampleTemplateKey}); err != nil {
					t.Fatalf("the ready host did not run the check: %v", err)
				}
			})
		})
	}
}

func TestAnUnansweredHostDoesNotRefuseAsAMissingKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := hostController(t, &fixture{server: &Server{}}, nil, nil)
		release := make(chan struct{})
		defer close(release)
		connectHost(t, c, "local", agent.HostRequests{Credentials: credentialLookup{readKeys: func(context.Context) ([]gitcreds.Key, error) {
			<-release
			return nil, nil
		}}}, nil, nil, nil)
		const message = "host local did not say in time which credentials it offers; try again"
		start := time.Now()
		var refusal *agentprotocol.Error
		_, err := c.SelectTemplateHost(t.Context(), store.Credential{Key: sampleTemplateKey}, nil, false)
		if !errors.As(err, &refusal) || refusal.Kind != "host-unavailable" || refusal.Message != message || time.Since(start) != gitcreds.DefaultListWait+time.Second {
			t.Fatalf("selection returned after %s with %v", time.Since(start), err)
		}
		rec := httptest.NewRecorder()
		New(Options{Hosts: c}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/credentials", nil))
		assertRefusal(t, rec.Code, rec.Body.Bytes(), 503, "host-unavailable", "", message)
	})
}

func TestCredentialsRepairAnInvalidSSHKeyLabel(t *testing.T) {
	f := newFixture(t, nil)
	f.hostOptions.Credentials = offeredCredentials{
		apps: []gitcreds.App{{Name: "kit-app", Server: "https://git.example.invalid"}},
		keys: []gitcreds.Key{{Name: "work\xffspace", PublicKey: sampleTemplateKey}},
	}
	f.connectLocal(t)
	resp, body := f.do(t, http.MethodGet, "/api/credentials", "")
	got := decode[agentprotocol.CredentialsResult](t, body)
	if resp.StatusCode != 200 || len(got.GitHubApps) != 1 || len(got.SSHKeys) != 1 || got.SSHKeys[0].Name != "work\uFFFDspace" || got.SSHKeys[0].PublicKey != sampleTemplateKey {
		t.Fatalf("credential choices with an invalid SSH label: %d %s", resp.StatusCode, body)
	}
}
