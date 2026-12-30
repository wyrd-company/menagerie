package controller_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/controller/controllertest"
	"github.com/wyrd-company/menagerie/backend/internal/firststart"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// These tests have a key retired, or a host removed, with something of the agent that had it
// still to come.

// hostRow is all that the data have of a host and of its workspaces.
func hostRow(r *rig, host string) string {
	r.Helper()
	var out []any
	if err := r.data.Update(r.Context(), func(tx *store.Tx) error {
		is, found, err := tx.Enrolled(host)
		if err != nil {
			return err
		}
		is.Key = ""
		names, err := tx.WorkspacesOf(host)
		if err != nil {
			return err
		}
		reports, err := tx.ReportsBy(host)
		if err != nil {
			return err
		}
		out = append(out, found, is, names, reports)
		for _, name := range names {
			repository, _, err := tx.WorkspaceBackupRepository(name)
			if err != nil {
				return err
			}
			id, err := tx.WorkspaceID(name)
			if err != nil {
				return err
			}
			out = append(out, id, repository)
		}
		return nil
	}); err != nil {
		r.Fatal(err)
	}
	records, err := r.data.JobRecords(r.Context())
	if err != nil {
		r.Fatal(err)
	}
	raw, err := json.Marshal(append(out, records))
	if err != nil {
		r.Fatal(err)
	}
	return string(raw)
}

// TestWhatAnAgentSaysCountsOnlyWhileItsKeyIsTheHosts has each thing that an agent can say
// arrive once the data has another key for its host, or no such host, or the host again with
// another key. Its session is still there, as it is for a moment. The same things count
// while the key is the host's.
func TestWhatAnAgentSaysCountsOnlyWhileItsKeyIsTheHosts(t *testing.T) {
	folder := func(name string) agentprotocol.ReportedWorkspace {
		return agentprotocol.ReportedWorkspace{Workspace: name, State: agentprotocol.StateStopped, BoundNames: []string{}, Values: map[string]string{}}
	}
	host := agentprotocol.Host{MenagerieVersion: "9.9.9", Architecture: "amd64", WorkspaceRoot: "/srv/workspaces", FreeBytes: 7}
	says := map[string]func(p *peer) error{
		"an inventory without the workspace": func(p *peer) error { return p.session.Send(p.Context(), agentprotocol.Inventory{Host: host}) },
		"an inventory with another": func(p *peer) error {
			return p.session.Send(p.Context(), agentprotocol.Inventory{Host: host, Workspaces: []agentprotocol.ReportedWorkspace{folder("fresh")}})
		},
		"that the workspace is gone": func(p *peer) error {
			return p.session.Send(p.Context(), agentprotocol.WorkspaceReport{Report: agentprotocol.ReportedWorkspace{Workspace: mine, State: agentprotocol.StateNoFolder}})
		},
		"that it has another": func(p *peer) error {
			return p.session.Send(p.Context(), agentprotocol.WorkspaceReport{Report: folder("fresh")})
		},
		"another version of the protocol": func(p *peer) error {
			controller.ProtocolDiffers(p.hosts, agentsession.Peer{Name: otherHost}, agentprotocol.Version+1)
			return nil
		},
		"a repository to record": func(p *peer) error {
			id := ""
			if err := p.data.Update(p.Context(), func(tx *store.Tx) (err error) { id, err = tx.WorkspaceID(mine); return err }); err != nil {
				return err
			}
			if id == "" {
				id = agentprotocol.NewID()
			}
			_, err := p.records(agentprotocol.RecordBackupRepository{JobID: agentprotocol.NewID(), Workspace: mine, WorkspaceID: id, RepositoryID: p.backups, URL: "https://git.example.invalid/one.git"})
			return err
		},
	}
	says["an offer"] = func(p *peer) error {
		_, err := agentsession.Call(p.Context(), p.session, agentprotocol.TakeOver{OfferID: agentprotocol.NewID(), PolicySettings: json.RawMessage(`{"required":[],"groups":[],"revision":0}`),
			Workspaces: []agentprotocol.OfferedWorkspace{{Assignment: agentprotocol.Assignment{Workspace: "fresh", WorkspaceID: agentprotocol.NewID(), Role: agentprotocol.RoleActive, SelectionImported: true}}}})
		return err
	}
	retired := map[string]func(tx *store.Tx) error{
		"":                   nil,
		"the key is retired": func(tx *store.Tx) error { return tx.SetKey(otherHost, "SHA256:another") },
		"the host is removed": func(tx *store.Tx) error {
			return errors.Join(tx.RemoveWorkspace(mine), tx.RemoveHost(otherHost))
		},
		"it is there again": func(tx *store.Tx) error {
			return errors.Join(tx.RemoveWorkspace(mine), tx.RemoveHost(otherHost), tx.SetKey(otherHost, "SHA256:another"))
		},
	}
	for name, say := range says {
		for how, change := range retired {
			t.Run(name+"/"+how, func(t *testing.T) {
				amongPeers(t, func(r *rig) {
					registered, err := r.data.RegisterBackupRepository(r.Context(), store.BackupRepository{Name: "One", URL: "https://git.example.invalid/one.git"})
					if err != nil {
						r.Fatal(err)
					}
					r.backups = registered.ID
					p := r.peerOn(otherHost)
					r.has(mine)
					synctest.Wait()
					if change != nil {
						if err := r.data.Update(r.Context(), change); err != nil {
							r.Fatal(err)
						}
					}
					before, assigned := hostRow(r, otherHost), p.assigned.Revision
					time.Sleep(time.Minute)
					said := make(chan error, 1)
					go func() { said <- say(p) }()
					synctest.Wait()
					time.Sleep(time.Minute)
					synctest.Wait()
					if after := hostRow(r, otherHost); (after == before) != (change != nil) {
						r.Errorf("the data have\n%s\nand before\n%s", after, before)
					}
					if change != nil && p.assigned.Revision != assigned {
						r.Errorf("the agent is still sent assignments: %s", text(p.assigned))
					}
					// The agent hears nothing of a record or of an offer until its session has ended.
					if waits := len(said) == 0; waits != (change != nil && (name == "a repository to record" || name == "an offer")) {
						r.Errorf("the agent waits for an answer: %t", waits)
					}
					p.cut()
					if err := <-said; err != nil && !errors.Is(err, agentsession.ErrEnded) {
						r.Errorf("the agent gets %v", err)
					}
					for _, line := range r.logged {
						if strings.Contains(line, "tried again") {
							r.Errorf("it is not given up: %s", line)
						}
					}
				})
			})
		}
	}
}

// TestAnAlertOfAHostThatIsGoneIsNotRecorded has the delivery of an alert end after the host
// of its job was removed. Nobody tries for ever to record that.
func TestAnAlertOfAHostThatIsGoneIsNotRecorded(t *testing.T) {
	amongPeers(t, func(r *rig) {
		if err := r.data.RecordAlert(r.Context(), store.Alert{Host: otherHost, Job: "job", Event: "job-failed"}, "process"); err != nil {
			r.Error(err)
		}
		if alerts, err := r.data.Alerts(r.Context()); err != nil || len(alerts) != 0 {
			r.Errorf("%v, %v", alerts, err)
		}
	})
}

// removesHost removes a host, whose folder of the workspace somebody deleted before.
func (r *rig) removesHost(host, workspace string) {
	r.Helper()
	if err := errors.Join(r.data.Update(r.Context(), func(tx *store.Tx) error { return tx.RemoveWorkspace(workspace) }), r.hosts.RemoveHost(r.Context(), host)); err != nil {
		r.Fatal(err)
	}
	synctest.Wait()
}

// TestARemovedHostTakesItsUnfinishedJobsWithIt removes a host whose job runs, connected or
// not. Nobody is shown a job that never ends: neither in the list, nor for a workspace that
// gets the name on another host, nor in the console that somebody watches. The jobs of other
// hosts and those that have ended stay. When the host is approved again, its hello brings
// the job back with all its console.
func TestARemovedHostTakesItsUnfinishedJobsWithIt(t *testing.T) {
	for name, away := range map[string]bool{"connected": false, "away": true} {
		t.Run(name, func(t *testing.T) {
			amongPeers(t, func(r *rig) {
				p, q := r.peerOn(otherHost), r.peerOn("host-c")
				r.has(mine)
				synctest.Wait()
				ended, runs, elsewhere := agentprotocol.NewID(), agentprotocol.NewID(), agentprotocol.NewID()
				p.tells(ended, mine, "stop", 1, "state", running)
				p.tells(ended, mine, "stop", 2, "result", result("succeeded", ""))
				p.tells(runs, mine, "delete", 1, "state", running)
				p.tells(runs, mine, "delete", 2, "log", line)
				q.tells(elsewhere, "third", "stop", 1, "state", running)
				synctest.Wait()
				watched, ok := r.hosts.Get(runs)
				if !ok {
					r.Fatal("the job is not shown")
				}
				_, over, changed := watched.EventsAfter(2)
				if over {
					r.Fatal("the job is over")
				}
				var inUse *controller.HostInUseError
				if err := r.hosts.RemoveHost(r.Context(), otherHost); !errors.As(err, &inUse) {
					r.Errorf("a host with a workspace: %v", err)
				}
				if _, ok := r.hosts.Get(runs); !ok {
					r.Error("a removal that is refused takes the job")
				}
				if away {
					p.cut()
				}
				r.removesHost(otherHost, mine)
				select {
				case <-changed:
				default:
					r.Error("whoever watches the console does not hear of the end")
				}
				if events, over, _ := watched.EventsAfter(0); !over || len(events) != 2 {
					r.Errorf("the console has %d events and is over: %t", len(events), over)
				}
				select {
				case <-watched.Done():
				default:
					r.Error("whoever waits for the job waits for ever")
				}
				p.cut()
				shown := func() (ids []string) {
					for _, snap := range r.hosts.List() {
						ids = append(ids, snap.JobID)
					}
					slices.Sort(ids)
					return ids
				}
				want := []string{ended, elsewhere}
				slices.Sort(want)
				if got := shown(); !slices.Equal(got, want) {
					r.Errorf("the list has %v, not %v", got, want)
				}
				// The name is that of a workspace of another host now.
				if err := r.data.Update(r.Context(), func(tx *store.Tx) error { return tx.AddWorkspace(mine, "host-c") }); err != nil {
					r.Fatal(err)
				}
				if job, ok := r.hosts.Active("host-c", mine); ok {
					r.Errorf("the workspace of another host has the job %+v", job)
				}
				if err := r.data.Update(r.Context(), func(tx *store.Tx) error { return tx.RemoveWorkspace(mine) }); err != nil {
					r.Fatal(err)
				}
				if len(r.alerts()) != 0 {
					r.Errorf("the alerts are %q", r.alerts())
				}

				// The same process is there again once its host is approved.
				if err := r.data.AddHost(r.Context(), otherHost); err != nil {
					r.Fatal(err)
				}
				p.returns(agentprotocol.Job{JobID: runs, Workspace: mine, Operation: "delete", LastEventID: 2}, agentprotocol.Job{JobID: ended, Workspace: mine, Operation: "stop", LastEventID: 2, Ended: true})
				if asked, a := next[agentprotocol.JobEvents](p); asked.JobID != runs || asked.After != 0 {
					r.Errorf("it is asked for %+v", asked)
				} else {
					a.with(agentprotocol.JobEventsResult{LastEventID: 2}, nil)
				}
				p.tells(runs, mine, "delete", 1, "state", running)
				p.tells(runs, mine, "delete", 2, "log", line)
				p.tells(runs, mine, "delete", 3, "result", result("succeeded", ""))
				synctest.Wait()
				if job, ok := r.hosts.Get(runs); !ok || job.Snapshot().State != jobs.Succeeded || job.Snapshot().LastEventID != 3 {
					r.Errorf("the job is shown: %t", ok)
				}
			})
		})
	}
}

// TestAnAnswerIsGivenUpWithItsHost has a manager answer an interview whose host goes away
// and is removed before it said that it has the answer.
func TestAnAnswerIsGivenUpWithItsHost(t *testing.T) {
	amongPeers(t, func(r *rig) {
		p := r.peerOn(otherHost)
		r.has(mine)
		synctest.Wait()
		id := agentprotocol.NewID()
		p.tells(id, mine, "upgrade", 1, "state", waiting)
		answered := make(chan error, 1)
		go func() {
			_, err := r.hosts.Answer(r.Context(), id, json.RawMessage(`{}`), json.RawMessage(`{}`))
			answered <- err
		}()
		_, _ = next[agentprotocol.AnswerJob](p)
		p.cut()
		r.removesHost(otherHost, mine)
		select {
		case err := <-answered:
			if !errors.Is(err, controller.ErrOffline) {
				r.Errorf("the manager gets %v", err)
			}
		default:
			r.Error("the manager still waits")
		}
	})
}

// TestAJobThatComesAfterItsHostIsRemovedIsNotKept has the controller hear of a job, and removes
// the host between the look at whose the job's workspace is and the job's place in the list:
// by an event of the job, and by a refusal that names it, whose manager waits for the job.
func TestAJobThatComesAfterItsHostIsRemovedIsNotKept(t *testing.T) {
	for name, tells := range map[string]func(r *rig, p *peer, id string){
		"an event": func(r *rig, p *peer, id string) { p.tells(id, mine, "delete", 1, "state", running) },
		"a refusal": func(r *rig, p *peer, id string) {
			_, a := next[agentprotocol.StartJob](p)
			a.answer <- func() (agentprotocol.Result, error) {
				return nil, &agentprotocol.Error{Kind: "workspace-busy", Message: "busy", ActiveJobID: id}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			amongPeers(t, func(r *rig) {
				p := r.peerOn(otherHost)
				r.has(mine)
				synctest.Wait()
				manager := make(chan error, 1)
				if name == "a refusal" {
					go func() { _, err := r.hosts.Start(r.Context(), r.command("rebuild", mine)); manager <- err }()
					synctest.Wait()
				}
				if err := r.data.Update(r.Context(), func(tx *store.Tx) error { return tx.RemoveWorkspace(mine) }); err != nil {
					r.Fatal(err)
				}
				id, found, goes := agentprotocol.NewID(), make(chan struct{}), make(chan struct{})
				r.mu.Lock()
				r.found = func() { close(found); <-goes }
				r.mu.Unlock()
				tells(r, p, id)
				<-found
				if err := r.hosts.RemoveHost(r.Context(), otherHost); err != nil {
					r.Fatal(err)
				}
				p.cut()
				close(goes)
				synctest.Wait()
				if name == "a refusal" {
					select {
					case err := <-manager:
						var refused *agentprotocol.Error
						if !errors.As(err, &refused) || refused.Kind != "workspace-busy" || refused.ActiveJobID != "" {
							r.Errorf("the manager gets %v", err)
						}
					default:
						r.Error("the manager waits for a job that never comes")
					}
				}
				// Another process on the host says nothing of the job.
				if err := r.data.AddHost(r.Context(), otherHost); err != nil {
					r.Fatal(err)
				}
				p.restarts()
				if _, ok := r.hosts.Get(id); ok || len(r.alerts()) != 0 {
					r.Errorf("the job is shown: %t, and the alerts are %q", ok, r.alerts())
				}
			})
		})
	}
}

// TestAHostThatIsRemovedAsItsSessionBeginsBringsNoJob removes a host while the controller takes
// the jobs that its hello names. When the host is there again with another process, nobody hears
// that they failed.
func TestAHostThatIsRemovedAsItsSessionBeginsBringsNoJob(t *testing.T) {
	amongPeers(t, func(r *rig) {
		p := r.peerOn(otherHost)
		id := agentprotocol.NewID()
		p.cut()
		var once sync.Once
		removed := make(chan error, 1)
		controller.Beginning(r.hosts, func() {
			once.Do(func() { removed <- r.hosts.RemoveHost(context.Background(), otherHost) })
		})
		p.hello.Jobs = []agentprotocol.Job{{JobID: id, Workspace: mine, Operation: "delete", LastEventID: 2}}
		p.network.Restore()
		if err := <-removed; err != nil {
			r.Fatal(err)
		}
		p.cut()
		if err := r.data.AddHost(r.Context(), otherHost); err != nil {
			r.Fatal(err)
		}
		p.restarts()
		if _, ok := r.hosts.Get(id); ok || len(r.alerts()) != 0 {
			r.Errorf("the job is shown: %t, and the alerts are %q", ok, r.alerts())
		}
	})
}

// TestAHostWithACreateUnderWayStays removes a host while the data of a create are being made,
// and creates a workspace on a host that is being removed. One of the two is refused.
func TestAHostWithACreateUnderWayStays(t *testing.T) {
	t.Run("the create is first", func(t *testing.T) {
		amongPeers(t, func(r *rig) {
			p := r.peerOn(otherHost)
			removed := make(chan error, 1)
			r.prepares = func(string) {
				go func() { removed <- r.hosts.RemoveHost(context.Background(), otherHost) }()
				time.Sleep(moment)
			}
			started := make(chan error, 1)
			go func() { _, err := r.hosts.Start(r.Context(), r.command("create", mine)); started <- err }()
			time.Sleep(time.Second)
			start, a := next[agentprotocol.StartJob](p)
			var inUse *controller.HostInUseError
			if err := <-removed; !errors.As(err, &inUse) || !strings.Contains(inUse.Message, mine) {
				r.Errorf("the removal: %v", err)
			}
			a.with(agentprotocol.StartJobResult{JobID: start.JobID}, nil)
			p.tells(start.JobID, mine, "create", 1, "state", running)
			if err := <-started; err != nil {
				r.Errorf("the create: %v", err)
			}
		})
	})
	t.Run("the removal is first", func(t *testing.T) {
		amongPeers(t, func(r *rig) {
			r.peerOn(otherHost)
			// The host goes once the create has found it. Its session is there for a moment.
			found, goes := make(chan struct{}), make(chan struct{})
			r.mu.Lock()
			r.found = func() { close(found); <-goes }
			r.mu.Unlock()
			created := make(chan error, 1)
			go func() {
				_, err := r.hosts.Start(r.Context(), controller.Command{Workspace: mine, Operation: "create", Prepare: r.command("create", mine).Prepare})
				created <- err
			}()
			<-found
			if err := r.data.Update(r.Context(), func(tx *store.Tx) error { return tx.RemoveHost(otherHost) }); err != nil {
				r.Fatal(err)
			}
			close(goes)
			if err := <-created; !errors.Is(err, controller.ErrOffline) {
				r.Errorf("the create: %v", err)
			}
			if r.exists(mine) {
				r.Error("a workspace is there without a host")
			}
		})
	})
}

// TestAnotherVersionOfTheProtocolIsShown has an approved agent speak another version. Its host
// needs an update, until a session begins or another key is approved, and what is known
// of it stays. A key that is not the host's any more says nothing.
func TestAnotherVersionOfTheProtocolIsShown(t *testing.T) {
	t.Parallel()
	speaks := func(e *enrolling, a *dialing) {
		e.Helper()
		conn, err := e.ssh(a).Dial(e.Context())
		if err != nil {
			e.Fatal(err)
		}
		defer conn.Close()
		if _, err := conn.Write([]byte(`{"type":"hello","protocol":3,"later":"unknown here"}` + "\n")); err != nil {
			e.Fatal(err)
		}
		line := make([]byte, 100)
		n, _ := conn.Read(line)
		if got := string(line[:n]); got != `{"type":"goodbye","reason":"protocol-differs"}`+"\n" {
			e.Errorf("the agent gets %q", got)
		}
	}
	needs := func(e *enrolling, want bool) {
		e.Helper()
		if !eventually(func() bool { host, _ := e.list(); return host != nil && host.UpdateNeeded == want }) {
			e.Fatalf("the host does not say that it needs an update: %t", want)
		}
	}
	first := func(t *testing.T) *enrolling {
		e := newEnrolling(t)
		e.enrolls(e.this)
		needs(e, false)
		e.this.visit.leave()
		if !eventually(func() bool { return !e.connected() }) {
			t.Fatal("the session goes on")
		}
		speaks(e, e.this)
		needs(e, true)
		if host, pending := e.list(); host.Connected || host.Described == nil || host.Described.MenagerieVersion != "1.2.3" || len(pending) != 0 {
			t.Errorf("the host is %+v, and %v are pending", host, pending)
		}
		return e
	}
	t.Run("until it is updated", func(t *testing.T) {
		t.Parallel()
		e := first(t)
		// Another start of the controller knows it too.
		e.stop()
		e.start()
		needs(e, true)
		if err := e.dials(e.this); err != nil {
			t.Fatal(err)
		}
		needs(e, false)
	})
	t.Run("until another key is approved", func(t *testing.T) {
		t.Parallel()
		e := first(t)
		_ = e.dials(e.other)
		if err := e.hosts.Approve(t.Context(), e.name, e.other.fingerprint); err != nil {
			t.Fatal(err)
		}
		needs(e, false)
		controller.ProtocolDiffers(e.hosts, agentsession.Peer{Name: e.name, Fingerprint: e.this.fingerprint}, agentprotocol.Version+1)
		if err := e.dials(e.other); err != nil {
			t.Fatal(err)
		}
		controller.ProtocolDiffers(e.hosts, agentsession.Peer{Name: e.name, Fingerprint: e.this.fingerprint}, agentprotocol.Version+1)
		time.Sleep(200 * time.Millisecond)
		needs(e, false)
	})
	t.Run("a pending key says nothing of the version", func(t *testing.T) {
		t.Parallel()
		e := newEnrolling(t)
		if _, err := e.ssh(e.this).Dial(t.Context()); !errors.Is(err, agentsession.ErrNotApproved) {
			t.Fatal(err)
		}
		if host, pending := e.list(); host != nil || len(pending) != 1 {
			t.Errorf("%+v, %v", host, pending)
		}
	})
}

// TestAnotherControllersKeyIsRefusedByTheAgent dials a controller whose key is not the one that
// the agent pins. The controller lists nothing.
func TestAnotherControllersKeyIsRefusedByTheAgent(t *testing.T) {
	t.Parallel()
	e := newEnrolling(t)
	d := e.ssh(e.this)
	d.HostKey = e.this.fingerprint
	if _, err := d.Dial(t.Context()); !errors.Is(err, agentsession.ErrHostKey) || !strings.Contains(err.Error(), e.hosts.HostKey()) {
		t.Errorf("the agent gets %v", err)
	}
	if host, pending := e.list(); host != nil || len(pending) != 0 {
		t.Errorf("the controller has %+v and %v", host, pending)
	}
}

// TestTheHostsAreShownAsTheyLastAnswered follows what managers see of a host from its first
// dial until it is removed.
func TestTheHostsAreShownAsTheyLastAnswered(t *testing.T) {
	t.Parallel()
	e := newEnrolling(t)
	e.changes(func(tx *store.Tx) error {
		return errors.Join(tx.SetKey("host-a", "SHA256:first"), tx.AddWorkspace("taken", "host-a"), tx.AddWorkspace("other", "host-a"))
	})
	e.this.offers = agentprotocol.CredentialsResult{GitHubApps: []agentprotocol.GitHubAppChoice{{Name: "app", Server: "https://git.example.invalid"}}, SSHKeys: []agentprotocol.SSHKeyChoice{{Name: "key", Fingerprint: "SHA256:key", PublicKey: "ssh-ed25519 KEY"}}}
	_ = e.dials(e.this)
	if err := e.hosts.Approve(t.Context(), e.name, e.this.fingerprint); err != nil {
		t.Fatal(err)
	}
	host, _ := e.list()
	if host.Connected || host.UpdateNeeded || host.Described != nil || !host.ReportedAt.IsZero() || host.Credentials != nil || len(host.Workspaces) != 0 || host.Key != e.this.fingerprint {
		t.Errorf("a host that has said nothing is %+v", host)
	}
	if err := e.dials(e.this); err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	if err := e.this.visit.session.Send(t.Context(), agentprotocol.Inventory{
		Host: agentprotocol.Host{MenagerieVersion: "1.2.4", Architecture: "arm64", WorkspaceRoot: "/srv/workspaces", FreeBytes: 43},
		Workspaces: []agentprotocol.ReportedWorkspace{
			{Workspace: "taken", State: agentprotocol.StateStopped, BoundNames: []string{}, Values: map[string]string{}},
			{Workspace: "sample", State: agentprotocol.StateStopped, BoundNames: []string{}, Values: map[string]string{}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	said := func(host *controller.EnrolledHost) bool {
		return host.Described != nil && *host.Described == store.Described{MenagerieVersion: "1.2.4", Architecture: "arm64", FreeBytes: 43} && slices.Equal(host.Workspaces, []string{"sample"}) &&
			slices.Equal(host.NamesTaken, []string{"taken"}) && !host.ReportedAt.Before(before) && !host.ReportedAt.After(time.Now()) &&
			host.Credentials != nil && len(host.Credentials.GitHubApps) == 1 && len(host.Credentials.SSHKeys) == 1
	}
	if !eventually(func() bool { host, _ = e.list(); return said(host) && host.Connected }) {
		t.Fatalf("the host is %+v", host)
	}
	e.this.visit.leave()
	if !eventually(func() bool { host, _ = e.list(); return !host.Connected }) || !said(host) {
		t.Errorf("while it is away the host is %+v", host)
	}
	e.stop()
	e.start()
	if host, _ = e.list(); host.Credentials != nil {
		t.Errorf("another controller knows the credentials %+v", host.Credentials)
	}
	if host.Credentials = new(agentprotocol.CredentialsResult); host.Described == nil || !slices.Equal(host.Workspaces, []string{"sample"}) || host.ReportedAt.IsZero() {
		t.Errorf("another controller has forgotten %+v", host)
	}
	// Another agent has the host, with the workspaces, and says for itself what it offers.
	if err := e.dials(e.this); err != nil {
		t.Fatal(err)
	}
	if !eventually(func() bool { host, _ = e.list(); return host.Credentials != nil }) {
		t.Fatal("the credentials are not asked for again")
	}
	_ = e.dials(e.other)
	if err := e.hosts.Approve(t.Context(), e.name, e.other.fingerprint); err != nil {
		t.Fatal(err)
	}
	if host, _ = e.list(); host.Credentials != nil || !slices.Equal(host.Workspaces, []string{"sample"}) {
		t.Errorf("with another key the host is %+v", host)
	}
}

// TestTheKeyThatDialedLongestAgoGoes fills the list while an agent goes on dialing. It stays,
// and the ones that do not dial again go in the order in which they last did.
func TestTheKeyThatDialedLongestAgoGoes(t *testing.T) {
	t.Parallel()
	e := newEnrolling(t)
	dials := func(name string) {
		t.Helper()
		if ok, err := controller.Dials(t.Context(), e.hosts, agentsession.Peer{Name: name, Fingerprint: "SHA256:" + name, Address: "192.0.2.7"}); ok || err != nil {
			t.Fatalf("%t, %v", ok, err)
		}
	}
	dials("waits")
	for i := range 300 {
		dials(fmt.Sprintf("host-%03d", i))
		if i == 99 || i == 199 {
			dials("waits")
		}
	}
	_, pending, err := e.hosts.Enrolled(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range pending {
		names = append(names, p.Name)
	}
	if len(names) != 256 || names[0] != "host-045" || names[254] != "host-299" || names[255] != "waits" {
		t.Errorf("%d keys are pending: %v", len(names), names)
	}
}

// TestAHostWhoseSessionsEndedIsHeardOfForTheFirstTime has an agent say what it offers and that it
// has applied the policies of its workspace. Then its host is removed, or gets another key,
// and the same agent is approved for it again, with an agent.db that is new. Nothing of what it
// said before is left, also when its ended session still brings that: no credentials are shown
// until it has connected, and its first inventory has the policies applied.
func TestAHostWhoseSessionsEndedIsHeardOfForTheFirstTime(t *testing.T) {
	t.Parallel()
	for name, goes := range map[string]func(e *enrolling) error{
		"its host was removed": func(e *enrolling) error {
			e.changes(func(tx *store.Tx) error { return tx.RemoveWorkspace("sample") })
			return e.hosts.RemoveHost(e.Context(), e.name)
		},
		"another key was approved": func(e *enrolling) error {
			_ = e.dials(e.other)
			return e.hosts.Approve(e.Context(), e.name, e.other.fingerprint)
		},
	} {
		for how, late := range map[string]bool{"": false, "/and its session still brings something": true} {
			t.Run(name+how, func(t *testing.T) {
				t.Parallel()
				e := newEnrolling(t)
				e.this.offers = agentprotocol.CredentialsResult{GitHubApps: []agentprotocol.GitHubAppChoice{{Name: "app", Server: "https://git.example.invalid"}}}
				e.enrolls(e.this)
				if !eventually(func() bool { host, _ := e.list(); return host.Credentials != nil }) {
					t.Fatal("the host does not say what it offers")
				}
				e.selects("sample")
				revision := e.selection("sample")
				e.inventories(e.this, "sample", &revision)
				if !eventually(func() bool { host, _ := e.list(); return !host.ReportedAt.IsZero() }) {
					t.Fatal("the inventory is not recorded")
				}
				ended := controller.SessionOf(e.hosts, e.name)
				if err := goes(e); err != nil {
					t.Fatal(err)
				}
				if late {
					controller.Brings(e.hosts, ended, e.this.offers)
				}
				if err := e.dials(e.this); err == nil {
					t.Fatal("the agent is let in")
				}
				if err := e.hosts.Approve(t.Context(), e.name, e.this.fingerprint); err != nil {
					t.Fatal(err)
				}
				if host, _ := e.list(); host.Connected || host.Credentials != nil {
					t.Errorf("before it has connected the host is %+v, with the credentials %+v", host, host.Credentials)
				}
				if name == "its host was removed" {
					e.selects("sample")
				}
				if err := e.dials(e.this); err != nil {
					t.Fatal(err)
				}
				if !eventually(func() bool { host, _ := e.list(); return host.Credentials != nil }) {
					t.Error("once it has connected it shows no credentials")
				}
				e.inventories(e.this, "sample", nil)
				if !eventually(func() bool { return e.this.starts.Load() > 0 }) {
					t.Error("the agent is not asked to apply the policies")
				}
			})
		}
	}
}

// selects gives the host a workspace with a policy.
func (e *enrolling) selects(workspace string) {
	e.Helper()
	e.changes(func(tx *store.Tx) error {
		return errors.Join(tx.AddWorkspace(workspace, e.name), tx.SetCreateSelection(workspace, []string{"read"}, []string{"read"}))
	})
}

func (e *enrolling) selection(workspace string) (revision int64) {
	e.Helper()
	selection, err := e.data.Selection(e.Context(), workspace)
	if err != nil {
		e.Fatal(err)
	}
	return selection.Revision
}

// inventories has an agent send an inventory with one workspace, to whose binding it has applied
// this revision.
func (e *enrolling) inventories(a *dialing, workspace string, applied *int64) {
	e.Helper()
	var id string
	e.changes(func(tx *store.Tx) (err error) { id, err = tx.WorkspaceID(workspace); return err })
	if err := a.visit.session.Send(e.Context(), agentprotocol.Inventory{Host: agentprotocol.Host{MenagerieVersion: "1.2.3", Architecture: "arm64", WorkspaceRoot: "/srv/workspaces"},
		Workspaces: []agentprotocol.ReportedWorkspace{{Workspace: workspace, WorkspaceID: &id, State: agentprotocol.StateStopped, BoundNames: []string{}, Values: map[string]string{}, AppliedRevision: applied}}}); err != nil {
		e.Fatal(err)
	}
}

// TestThePoliciesOfAReplacedAgentAreAppliedAgain approves another key for a host whose workspace
// has its policies applied. The agent that takes its place, whose data are new, does not know
// that, so the controller has it apply them once its first inventory is there.
func TestThePoliciesOfAReplacedAgentAreAppliedAgain(t *testing.T) {
	t.Parallel()
	e := newEnrolling(t)
	e.enrolls(e.this)
	e.selects("sample")
	revision := e.selection("sample")
	e.inventories(e.this, "sample", &revision)
	if !eventually(func() bool { host, _ := e.list(); return !host.ReportedAt.IsZero() }) {
		t.Fatal("the inventory is not recorded")
	}
	_ = e.dials(e.other)
	if err := e.hosts.Approve(t.Context(), e.name, e.other.fingerprint); err != nil {
		t.Fatal(err)
	}
	if err := e.dials(e.other); err != nil {
		t.Fatal(err)
	}
	e.inventories(e.other, "sample", nil)
	if !eventually(func() bool { return e.other.starts.Load() > 0 }) {
		t.Error("the agent is not asked to apply the policies")
	}
	if e.this.starts.Load() != 0 {
		t.Error("the agent that had applied them was asked again")
	}
}

// TestWhatIsQueuedGoesWithTheHost has policies wait for the end of the delete of a host's last
// workspace, and removes the host. When another host gets a workspace of the name, they are
// not applied there. What waits for a workspace that another host has by then stays.
func TestWhatIsQueuedGoesWithTheHost(t *testing.T) {
	for name, elsewhere := range map[string]bool{"no host has the name": false, "another host has the name by then": true} {
		t.Run(name, func(t *testing.T) {
			amongPeers(t, func(r *rig) {
				p, q := r.peerOn(otherHost), r.peerOn("host-c")
				r.has(mine)
				synctest.Wait()
				id := agentprotocol.NewID()
				p.tells(id, mine, "delete", 1, "state", running)
				queued := make(chan error, 1)
				go func() { _, err := r.hosts.ApplyPolicies(r.Context(), mine); queued <- err }()
				_, a := next[agentprotocol.StartJob](p)
				a.with(nil, &agentprotocol.Error{Kind: "workspace-busy", Message: "busy", ActiveJobID: id})
				if err := <-queued; err != nil {
					r.Fatal(err)
				}
				on := func(host string) {
					r.Helper()
					if err := r.data.Update(r.Context(), func(tx *store.Tx) error {
						return errors.Join(tx.RemoveWorkspace(mine), tx.AddWorkspace(mine, host))
					}); err != nil {
						r.Fatal(err)
					}
				}
				q.cut()
				if elsewhere {
					on("host-c")
					if err := r.hosts.RemoveHost(r.Context(), otherHost); err != nil {
						r.Fatal(err)
					}
				} else {
					r.removesHost(otherHost, mine)
					on("host-c")
				}
				p.cut()
				q.returns()
				if asked := len(q.asked) > 0; asked != elsewhere {
					r.Errorf("the other host is asked to apply policies: %t", asked)
				}
			})
		})
	}
}

// TestWhatIsQueuedSinceStays has a command for policies that were forgotten with their host still
// find out that nobody has the workspace, once the same name waits for policies on another
// host. That does not take those away.
func TestWhatIsQueuedSinceStays(t *testing.T) {
	amongPeers(t, func(r *rig) {
		r.peerOn(otherHost)
		q := r.peerOn("host-c")
		q.cut()
		if err := r.data.AddHost(r.Context(), otherHost); err != nil {
			r.Fatal(err)
		}
		reached, goes := make(chan struct{}), make(chan struct{})
		var held atomic.Bool
		r.mu.Lock()
		r.looks = func(string) {
			if !held.Swap(true) {
				close(reached)
				<-goes
			}
		}
		r.mu.Unlock()
		r.has(mine)
		first := make(chan error, 1)
		go func() { _, err := r.hosts.ApplyPolicies(r.Context(), mine); first <- err }()
		<-reached
		r.removesHost(otherHost, mine)
		if err := r.data.Update(r.Context(), func(tx *store.Tx) error { return tx.AddWorkspace(mine, "host-c") }); err != nil {
			r.Fatal(err)
		}
		if _, err := r.hosts.ApplyPolicies(r.Context(), mine); err != nil {
			r.Fatal(err)
		}
		r.locate(workspace.ErrNotFound)
		close(goes)
		if err := <-first; !errors.Is(err, workspace.ErrNotFound) {
			r.Errorf("the first: %v", err)
		}
		r.locate(nil)
		synctest.Wait()
		q.returns()
		if len(q.asked) != 1 {
			r.Error("the other host is not asked to apply the policies of its workspace")
		}
	})
}

// noRuntime is a host without a container and without a definition.
type noRuntime struct{ firststart.Runtime }

// TestAReplacementWithoutItsWorkspacesEndsNone approves the key of an agent with a new data
// volume for a host that has workspaces. While its workspace root is empty, no workspace goes.
// With the right root everything goes on, and with the operator's file the others go.
func TestAReplacementWithoutItsWorkspacesEndsNone(t *testing.T) {
	t.Parallel()
	for name, then := range map[string]func(t *testing.T, root string) (want []string){
		"the right root comes": func(t *testing.T, root string) []string {
			for _, name := range []string{"alpha", "beta"} {
				git := filepath.Join(root+".right", name, ".git")
				if err := errors.Join(os.MkdirAll(git, 0o755), os.WriteFile(filepath.Join(git, "HEAD"), nil, 0o644)); err != nil {
					t.Fatal(err)
				}
			}
			if err := errors.Join(os.Rename(root, root+".empty"), os.Rename(root+".right", root)); err != nil {
				t.Fatal(err)
			}
			return []string{"alpha", "beta"}
		},
		"an operator accepts it": func(t *testing.T, root string) []string {
			if err := os.WriteFile(filepath.Join(root, workspace.AcceptName), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnrolling(t)
			e.enrolls(e.other)
			ids := map[string]string{}
			e.changes(func(tx *store.Tx) (err error) {
				for _, name := range []string{"alpha", "beta"} {
					if err := tx.AddWorkspace(name, e.name); err != nil {
						return err
					}
					if ids[name], err = tx.WorkspaceID(name); err != nil {
						return err
					}
				}
				return nil
			})

			// A process of an agent alone, on a host whose data volume and disk are new.
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, "workspaces"), 0o755); err != nil {
				t.Fatal(err)
			}
			root, err := workspace.NewRoot(filepath.Join(dir, "workspaces"))
			if err != nil {
				t.Fatal(err)
			}
			held, err := firststart.OpenAgent(t.Context(), firststart.Options{Agent: filepath.Join(dir, "state", "agent.db"), Runtime: noRuntime{}, Workspaces: root, Records: firststart.Records{Folder: filepath.Join(dir, "none")}, Logf: t.Logf}, nil)
			if err != nil {
				t.Fatal(err)
			}
			d, err := agentsession.Enroll(e.ssh(e.this), filepath.Join(dir, "state", "agent-key"), t.Logf)
			if err != nil {
				t.Fatal(err)
			}
			opts := agent.Options{Data: held, HostRequests: agent.HostRequests{Root: root}, Jobs: jobs.NewManager(t.Context(), jobs.Options{Place: agent.Places(held, root)}), Logf: t.Logf}
			controllertest.Complete(t, &opts)
			ctx, stop := context.WithCancel(context.Background())
			var running sync.WaitGroup
			a := agent.New(ctx, opts)
			running.Go(func() { a.Run(ctx, d.Dial) })
			t.Cleanup(func() { stop(); running.Wait(); a.Wait(); _ = held.Close() })

			var pending []controller.PendingKey
			if !eventually(func() bool { _, pending = e.list(); return len(pending) == 1 }) {
				t.Fatal("the agent is not pending")
			}
			if !pending[0].Replaces {
				t.Error("the list does not say that it replaces a host's key")
			}
			if err := e.hosts.Approve(t.Context(), e.name, pending[0].Fingerprint); err != nil {
				t.Fatal(err)
			}
			if got := e.other.visit.reason(t); got != string(agentprotocol.Replaced) {
				t.Errorf("the session of the agent before ended with %q", got)
			}
			problem := func() (problem string) {
				e.changes(func(tx *store.Tx) (err error) { problem, err = tx.RootProblem(e.name); return err })
				return problem
			}
			has := func() (names []string) {
				e.changes(func(tx *store.Tx) (err error) { names, err = tx.WorkspacesOf(e.name); return err })
				return names
			}
			if !eventually(func() bool { return strings.Contains(problem(), workspace.AcceptName) }) {
				t.Fatalf("the host does not say that its root is not the right one: %q", problem())
			}
			time.Sleep(3 * time.Second)
			if got := has(); !slices.Equal(got, slices.Sorted(maps.Keys(ids))) {
				t.Fatalf("an empty root leaves the workspaces %q", got)
			}
			want := then(t, root.Path())
			if !eventually(func() bool { return problem() == "" && slices.Equal(has(), want) }) {
				t.Fatalf("then the host has %q, and the problem %q", has(), problem())
			}
			for _, name := range want {
				e.changes(func(tx *store.Tx) error {
					if id, err := tx.WorkspaceID(name); err != nil || id != ids[name] {
						t.Errorf("%s is another workspace: %v", name, err)
					}
					return nil
				})
			}
		})
	}
}
