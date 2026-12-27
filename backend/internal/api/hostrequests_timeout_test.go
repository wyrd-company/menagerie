package api

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/backuprepos"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/registry"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/templates"
)

type waitingTemplateChecks struct {
	registry.TemplateService
	wait func(context.Context) error
}

func (s waitingTemplateChecks) ReadAddress(ctx context.Context, _ string) (*templates.Address, error) {
	return nil, s.wait(ctx)
}

func (s waitingTemplateChecks) ListVersions(ctx context.Context, _ string, _ *templates.Credential) (*templates.Versions, error) {
	return nil, s.wait(ctx)
}

type waitingBackupFit struct {
	backuprepos.Credentials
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
					Templates: registry.AgentChecks{Templates: waitingTemplateChecks{wait: wait}},
					Backups:   &backuprepos.Registry{Credentials: waitingBackupFit{wait: wait}},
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
