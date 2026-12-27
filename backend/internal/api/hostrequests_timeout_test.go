package api

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/backups"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/gitcreds"
	"github.com/wyrd-company/menagerie/backend/internal/registry"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/templatecheck"
	"github.com/wyrd-company/menagerie/backend/internal/templates"
)

type waitingTemplateChecks struct {
	templatecheck.TemplateService
	wait func(context.Context) error
}

func (s waitingTemplateChecks) ReadAddress(ctx context.Context, _ string) (*templates.Address, error) {
	return nil, s.wait(ctx)
}

func (s waitingTemplateChecks) ListVersions(ctx context.Context, _ string, _ *templates.Credential) (*templates.Versions, error) {
	return nil, s.wait(ctx)
}

type waitingBackupFit struct {
	backups.Credentials
	wait func(context.Context) error
}

func (s waitingBackupFit) Fit(ctx context.Context, _ string, _ store.Credential) error {
	return s.wait(ctx)
}

func TestAbandonedHostChecksEndOnTheAgent(t *testing.T) {
	for _, tc := range []struct {
		name string
		wait time.Duration
		call func(context.Context, *controller.Controller) error
	}{
		{"template address", agentsession.TemplateCheckWait, func(ctx context.Context, c *controller.Controller) error {
			_, err := c.ReadAddress(ctx, kitAddress)
			return err
		}},
		{"template repository", agentsession.TemplateCheckWait, func(ctx context.Context, c *controller.Controller) error {
			checks, err := c.SelectTemplateHost(ctx, store.Credential{}, nil, false)
			if err != nil {
				return err
			}
			_, err = checks.ListVersions(ctx, kitAddress, nil)
			return err
		}},
		{"backup repository", agentsession.BackupCheckWait, func(ctx context.Context, c *controller.Controller) error {
			return c.CheckBackupRepository(ctx, store.BackupRepository{URL: kitAddress})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := hostController(t, &fixture{server: &Server{}}, nil, nil)
				started := make(chan time.Time, 1)
				type completion struct {
					at  time.Time
					err error
				}
				stopped := make(chan completion, 1)
				wait := func(ctx context.Context) error {
					started <- time.Now()
					<-ctx.Done()
					stopped <- completion{at: time.Now(), err: ctx.Err()}
					return ctx.Err()
				}
				connectHost(t, c, "local", agent.HostRequests{
					Templates: templatecheck.Checks{Templates: waitingTemplateChecks{wait: wait}},
					Backups:   &backups.Repositories{Credentials: waitingBackupFit{wait: wait}},
				}, nil, nil, nil)
				start := time.Now()
				err := tc.call(t.Context(), c)
				if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != tc.wait {
					t.Fatalf("controller stopped after %s with %v", time.Since(start), err)
				}
				var agentStart time.Time
				select {
				case agentStart = <-started:
				default:
					t.Fatal("the request did not reach the agent")
				}
				agentWait := tc.wait + agentsession.AgentCheckGrace
				time.Sleep(time.Until(agentStart.Add(agentWait)) + time.Nanosecond)
				synctest.Wait()
				select {
				case stop := <-stopped:
					if elapsed := stop.at.Sub(agentStart); elapsed != agentWait || !errors.Is(stop.err, context.DeadlineExceeded) {
						t.Fatalf("agent stopped after %s with %v, want its deadline %s", elapsed, stop.err, agentWait)
					}
				default:
					t.Fatal("agent kept running after its deadline")
				}
			})
		})
	}
}

type stalledRepositoryReads struct{ *templateService }

func (s stalledRepositoryReads) ListVersions(ctx context.Context, _ string, _ *templates.Credential) (*templates.Versions, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (s stalledRepositoryReads) Check(ctx context.Context, _, _ string, _ *templates.Credential) (*templates.Checked, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestTemplateCheckDeadlinesNameTheWaitInTheHTTPRefusal(t *testing.T) {
	for _, tc := range []struct {
		name, method, route, request string
		service                      templatecheck.TemplateService
	}{
		{"parse", http.MethodPost, "/api/templates/addresses", `{"address":"` + kitAddress + `"}`, waitingTemplateChecks{wait: func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		}}},
		{"registration listing", http.MethodPost, "/api/templates", `{"name":"Other","address":"` + kitAddress + `"}`, stalledRepositoryReads{&templateService{}}},
		{"upgrade fetch", http.MethodPost, "/api/templates/kit/upgrades", `{"version":"1.1.0"}`, stalledRepositoryReads{&templateService{}}},
		{"credential change", http.MethodPut, "/api/templates/kit/credential", `{"credential":{"githubApp":"kit-app"}}`, stalledRepositoryReads{&templateService{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				data, err := store.Open(filepath.Join(t.TempDir(), "db.sqlite"))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = data.Close() })
				if _, err := data.RegisterTemplate(t.Context(), store.Template{
					Name: "Kit", Source: "earlier-source", Address: kitAddress, CurrentVersion: "1.0.0", CurrentTag: "1.0.0", CheckedAt: time.Now(),
					Versions: []store.Version{{Version: "1.1.0", Tag: "1.1.0", Commit: commitOf("1.1.0")}},
				}, nil); err != nil {
					t.Fatal(err)
				}
				c := hostController(t, &fixture{server: &Server{}}, nil, nil)
				connectHost(t, c, "local", agent.HostRequests{
					Credentials: offeredCredentials{apps: []gitcreds.App{{Name: "kit-app"}}},
					Templates:   templatecheck.Checks{Templates: tc.service, Credentials: acceptAll{}},
				}, nil, nil, nil)
				s := New(Options{Hosts: c, Registry: &registry.Registry{Data: data, Hosts: c}})
				start := time.Now()
				r := policyCall(s, tc.method, tc.route, tc.request)
				if elapsed := time.Since(start); elapsed != 2*time.Minute {
					t.Fatalf("the request waited %s, want two minutes", elapsed)
				}
				assertRefusal(t, r.Code, r.Body.Bytes(), 503, "template-service-unavailable", "", "the template service did not answer within 2m0s; try again")
			})
		})
	}
}
