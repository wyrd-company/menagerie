package workflows

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/controller/controllertest"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

// speaksFor connects the agent of another host, which says only what the test has it say.
func (w *waiting) speaksFor(host string) func(agentprotocol.Report) {
	w.t.Helper()
	ctx, end := context.WithCancel(context.Background())
	sessions, ended := make(chan *agentsession.Session, 1), make(chan struct{})
	requests := agentsession.Requests{}
	agentsession.Answers(requests, func(_ context.Context, _ *agentsession.Session, p agentprotocol.Assign) (agentprotocol.AssignResult, error) {
		return agentprotocol.AssignResult{Revision: p.Revision}, nil
	})
	agentsession.Answers(requests, func(context.Context, *agentsession.Session, agentprotocol.Credentials) (agentprotocol.CredentialsResult, error) {
		return agentprotocol.CredentialsResult{}, nil
	})
	hello := agentprotocol.Hello{At: time.Now(), ProcessID: agentprotocol.NewID(), Host: agentprotocol.Host{MenagerieVersion: "1.0.0", Architecture: "arm64", WorkspaceRoot: "/srv/workspaces"}}
	go func() {
		defer close(ended)
		agentsession.Run(ctx, agentsession.AgentOptions{Dial: w.hosts.Pipe(host), Hello: func() agentprotocol.Hello { return hello },
			Handler: agentsession.Handler{Answer: requests.Answer, Started: func(_ context.Context, s *agentsession.Session) { sessions <- s }}})
	}()
	w.t.Cleanup(func() { end(); <-ended })
	session := <-sessions
	return func(report agentprotocol.Report) {
		if err := session.Send(w.t.Context(), report); err != nil {
			w.t.Error(err)
		}
	}
}

// TestANameThatGoesFreeWhileItsFolderIsRemovedCanBeUsedAgain has a manager remove a folder whose
// name the workspace of another host has, and that host lose the workspace meanwhile, at each wait
// of the removal. The name is then the folder's, so the controller has the workspace on this host and
// assigns it. A removal that has not decided yet refuses, and the workspace stays. One that has
// goes on, because the folder is the one that was to go. Nothing of the workspace stays then:
// neither the assignment, nor what the host holds, nor the controller's data once the host has said
// that the folder is gone. Somebody can create a workspace of the name again.
func TestANameThatGoesFreeWhileItsFolderIsRemovedCanBeUsedAgain(t *testing.T) {
	_, operations := readWaits(t)
	for n, wait := range operations["remove-copy"] {
		t.Run(wait, func(t *testing.T) {
			t.Parallel()
			w := newWaiting(t, true)
			w.createWorkspace(t, "alpha")
			waitingJobs["remove-copy"].before(w)
			says := w.speaksFor("host-b")
			w.look(t)
			eventually := func(what string, is func() (bool, error)) {
				t.Helper()
				for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(time.Millisecond) {
					done, err := is()
					if done && err == nil {
						return
					}
					if time.Now().After(deadline) {
						t.Errorf("this has not happened: %s, %v", what, err)
						return
					}
				}
			}
			assigned := func() (bool, error) {
				_, err := w.own.Assignment(t.Context(), "alpha")
				if errors.Is(err, agentstore.ErrNotAssigned) {
					return false, nil
				}
				return err == nil, err
			}
			w.watch(func(i int, name string) {
				if i != n {
					return
				}
				if name != wait {
					t.Errorf("wait %d is %q", i, name)
				}
				says(agentprotocol.Inventory{Host: agentprotocol.Host{MenagerieVersion: "1.0.0", Architecture: "arm64", WorkspaceRoot: "/srv/workspaces"}, Workspaces: []agentprotocol.ReportedWorkspace{}})
				eventually("the folder is assigned as a workspace of this host", assigned)
			})
			snap := waitEnded(t, waitingJobs["remove-copy"].run(w))
			w.watch(nil)
			_, err := os.Lstat(filepath.Join(w.root, "alpha"))
			if wait == "its turn" || wait == "Docker lists the containers" {
				held, unread := w.own.Held(t.Context(), "alpha")
				if snap.State != jobs.Failed || !strings.Contains(snap.Error.Message, "nothing was removed") || err != nil || unread != nil || len(held.Names) != 1 || len(held.Keys) != 1 {
					t.Errorf("the job comes to %s %+v, the folder is there: %v, and the host holds %+v, %v", snap.State, snap.Error, err, held, unread)
				}
				if snap := waitEnded(t, w.ask(`{"operation":"stop","workspace":"alpha"}`)); snap.State != jobs.Succeeded {
					t.Errorf("a stop of the workspace comes to %+v", snap.Error)
				}
				return
			}
			if snap.State != jobs.Succeeded || !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the job comes to %s %+v, and the folder is there: %v", snap.State, snap.Error, err)
			}
			eventually("the controller has no workspace of the name", func() (on bool, err error) {
				err = w.data.Update(t.Context(), func(tx *store.Tx) error {
					host, err := tx.Host("alpha")
					on = host != ""
					return err
				})
				return !on, err
			})
			eventually("this host has no assignment of the name", func() (bool, error) { on, err := assigned(); return !on, err })
			if held, err := w.own.Held(t.Context(), "alpha"); err != nil || !held.Empty() {
				t.Errorf("the host holds %+v, %v", held, err)
			}
			if removing, err := w.own.Removing(t.Context(), "alpha"); err != nil || removing != "" {
				t.Errorf("the host still removes %q, %v", removing, err)
			}
			if snap := waitEnded(t, w.interviewed(`{"operation":"create","workspace":"alpha","templateId":"sample","host":"`+controllertest.Host+`"}`)); snap.State != jobs.Succeeded {
				t.Errorf("a create of the name comes to %+v", snap.Error)
			}
			if on, err := w.hosts.WorkspaceHost(t.Context(), "alpha"); err != nil || on != controllertest.Host {
				t.Errorf("the new workspace is on %q, %v", on, err)
			}
		})
	}
}
