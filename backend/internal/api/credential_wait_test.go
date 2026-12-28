package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/gitcreds"
	"github.com/wyrd-company/menagerie/backend/internal/registry"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/templatecheck"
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
				c := hostController(t, &fixture{server: &Server{}}, nil)
				key := gitcreds.Key{Name: "workspace", PublicKey: sampleTemplateKey}
				reads := make(chan struct{}, 3)
				source := credentialLookup{
					offeredCredentials: offeredCredentials{apps: []gitcreds.App{{Name: "kit-app", Server: "https://git.example.invalid"}}},
					readKeys: once(func(ctx context.Context) ([]gitcreds.Key, error) {
						reads <- struct{}{}
						if tc.wait == gitcreds.DefaultListWait {
							<-ctx.Done()
							return nil, errors.New("the SSH agent did not list its keys")
						}
						time.Sleep(tc.wait)
						return []gitcreds.Key{key}, nil
					}),
				}
				connectHost(t, c, "local", agent.HostRequests{Credentials: source, Templates: templatecheck.Checks{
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
				c := hostController(t, &fixture{server: &Server{}}, nil)
				release := make(chan struct{})
				defer close(release)
				connectHost(t, c, tc.stalled, agent.HostRequests{Credentials: credentialLookup{readKeys: once(func(context.Context) ([]gitcreds.Key, error) {
					<-release
					return nil, nil
				})}}, nil, nil, nil)
				readyAt := make(chan time.Time, 1)
				ready := credentialLookup{readKeys: once(func(context.Context) ([]gitcreds.Key, error) {
					readyAt <- time.Now()
					return []gitcreds.Key{{PublicKey: sampleTemplateKey}}, nil
				})}
				connectHost(t, c, tc.ready, agent.HostRequests{Credentials: ready, Templates: templatecheck.Checks{Templates: agentTemplates("1.1.0")}}, nil, nil, nil)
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
		c := hostController(t, &fixture{server: &Server{}}, nil)
		release := make(chan struct{})
		defer close(release)
		connectHost(t, c, "local", agent.HostRequests{Credentials: credentialLookup{readKeys: once(func(context.Context) ([]gitcreds.Key, error) {
			<-release
			return nil, nil
		})}}, nil, nil, nil)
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

func TestCredentialListNamesHostsThatMissTheReplyDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := hostController(t, &fixture{server: &Server{}}, nil)
		release := make(chan struct{})
		defer close(release)
		for _, host := range []string{"z-host", "a-host"} {
			connectHost(t, c, host, agent.HostRequests{Credentials: credentialLookup{readKeys: once(func(context.Context) ([]gitcreds.Key, error) {
				<-release
				return nil, nil
			})}}, nil, nil, nil)
		}
		connectHost(t, c, "b-host", agent.HostRequests{Credentials: offeredCredentials{keys: []gitcreds.Key{{Name: "ready", PublicKey: sampleTemplateKey}}}}, nil, nil, nil)

		start := time.Now()
		result := policyCall(New(Options{Hosts: c}), http.MethodGet, "/api/credentials", "")
		list := decode[struct {
			SSHKeys []struct {
				Name  string
				Hosts []string
			}
			UnavailableOn []string
		}](t, result.Body.Bytes())
		if result.Code != 200 || time.Since(start) != gitcreds.DefaultListWait+time.Second ||
			len(list.SSHKeys) != 1 || list.SSHKeys[0].Name != "ready" || !slices.Equal(list.SSHKeys[0].Hosts, []string{"b-host"}) ||
			!slices.Equal(list.UnavailableOn, []string{"a-host", "z-host"}) {
			t.Fatalf("GET credentials took %s and returned %d %s", time.Since(start), result.Code, result.Body)
		}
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

func TestSSHCredentialFailureMessagesAndRoundLogs(t *testing.T) {
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(sampleTemplateKey))
	if err != nil {
		t.Fatal(err)
	}
	missingKey := "no connected host offers SSH key " + ssh.FingerprintSHA256(key)
	const unanswered = "host local did not say in time which credentials it offers; try again"
	const socketMissing = "host local listed no SSH keys: the SSH agent could not be reached; try again"
	const listFailed = "host local listed no SSH keys: the SSH agent did not list its keys; try again"
	missingAgent := &gitcreds.Source{Socket: filepath.Join(t.TempDir(), "absent.sock")}
	listError := errors.New("the SSH agent did not list its keys")
	for _, tc := range []struct {
		name         string
		source       gitcreds.ChoiceSource
		disconnect   bool
		laterHost    bool
		wait         time.Duration
		refusal, log string
	}{
		{name: "no session", refusal: missingKey},
		{name: "session lost", disconnect: true, refusal: unanswered, log: unanswered},
		{name: "no reply before deadline", source: credentialLookup{readKeys: func(context.Context) ([]gitcreds.Key, error) {
			time.Sleep(2 * gitcreds.DefaultListWait)
			return nil, nil
		}}, wait: gitcreds.DefaultListWait + time.Second, refusal: unanswered, log: unanswered},
		{name: "SSH agent missing", source: missingAgent, refusal: socketMissing, log: socketMissing},
		{name: "SSH agent hangs", source: credentialLookup{readKeys: func(ctx context.Context) ([]gitcreds.Key, error) {
			<-ctx.Done()
			return nil, listError
		}}, wait: gitcreds.DefaultListWait, refusal: listFailed, log: listFailed},
		{name: "SSH agent refuses", source: credentialLookup{readKeys: func(context.Context) ([]gitcreds.Key, error) {
			return nil, listError
		}}, refusal: listFailed, log: listFailed},
		{name: "reply lacks the selected key", source: offeredCredentials{keys: []gitcreds.Key{{PublicKey: "ssh-ed25519 OTHER-KEY"}}}, refusal: missingKey},
		{name: "a later host offers the key", source: missingAgent, laterHost: true, log: socketMissing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, mode := range []string{"single", "scheduled"} {
				t.Run(mode, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						c := hostController(t, &fixture{server: &Server{}}, nil)
						source := tc.source
						if slow, ok := source.(credentialLookup); ok {
							source = credentialLookup{readKeys: once(slow.readKeys)}
						}
						dial := c.Pipe("local")
						if tc.disconnect {
							var wire atomic.Pointer[io.ReadWriteCloser]
							dial = func(ctx context.Context) (io.ReadWriteCloser, error) {
								conn, err := c.Pipe("local")(ctx)
								if err == nil {
									wire.Store(&conn)
								}
								return conn, err
							}
							source = credentialLookup{readKeys: once(func(context.Context) ([]gitcreds.Key, error) {
								_ = (*wire.Load()).Close()
								return nil, nil
							})}
						}
						if source != nil {
							connectHost(t, c, "local", agent.HostRequests{Credentials: source}, nil, dial, nil)
						}
						if tc.laterHost {
							connectHost(t, c, "z-host", agent.HostRequests{
								Credentials: offeredCredentials{keys: []gitcreds.Key{{PublicKey: sampleTemplateKey}}},
								Templates:   templatecheck.Checks{Templates: agentTemplates("1.1.0")},
							}, nil, nil, nil)
						}
						v, _ := dataOf.Load(c)
						data := v.(*store.Store)
						checkedAt := time.Now().Add(-time.Hour)
						for _, name := range []string{"One", "Two"} {
							if _, err := data.RegisterTemplate(t.Context(), store.Template{
								Name: name, Address: kitAddress, Source: name, Credential: store.Credential{Key: sampleTemplateKey},
								CurrentVersion: "1.0.0", CurrentTag: "1.0.0", CheckedAt: checkedAt,
							}); err != nil {
								t.Fatal(err)
							}
						}
						r := &registry.Registry{Data: data, Hosts: c}
						if mode == "single" {
							s := New(Options{Hosts: c, Registry: r})
							start := time.Now()
							reply := policyCall(s, http.MethodPost, "/api/templates/one/version-checks", "")
							if tc.wait > 0 && time.Since(start) != tc.wait {
								t.Fatalf("the version check waited %s, want %s", time.Since(start), tc.wait)
							}
							if tc.laterHost {
								if reply.Code != 200 || decode[Template](t, reply.Body.Bytes()).LastCheck == nil {
									t.Fatalf("the later host did not run the check: %d %s", reply.Code, reply.Body)
								}
							} else {
								assertRefusal(t, reply.Code, reply.Body.Bytes(), 503, "host-unavailable", "", tc.refusal)
							}
						} else {
							logs := &pairingLogs{}
							ctx, cancel := context.WithCancel(t.Context())
							done := make(chan struct{})
							go func() { defer close(done); r.Schedule(ctx, nil, logs.printf) }()
							defer func() { cancel(); <-done }()
							time.Sleep(gitcreds.DefaultListWait + 2*time.Second)
							synctest.Wait()
							wantLog := ""
							if tc.log != "" {
								wantLog = "menagerie: " + tc.log
							}
							logs.mu.Lock()
							gotLog := logs.body.String()
							logs.mu.Unlock()
							if gotLog != wantLog {
								t.Fatalf("the round logged %q, want %q", gotLog, wantLog)
							}
						}
						for _, id := range []string{"one", "two"} {
							tpl, err := data.Template(t.Context(), id)
							if err != nil {
								t.Fatal(err)
							}
							if tc.laterHost && (mode == "scheduled" || id == "one") {
								if tpl.Newest() != "1.1.0" || !tpl.CheckedAt.After(checkedAt) {
									t.Fatalf("the later host did not update %s: %+v", id, tpl)
								}
							} else if !tpl.CheckedAt.Equal(checkedAt) || tpl.CheckFailure != "" {
								t.Fatalf("an unchecked template %s changed its version check: %+v", id, tpl)
							}
						}
					})
				})
			}
		})
	}
}
