// ---
// relationships:
//   validates: [workspace-moves, workspace-api]
//   references: moved-workspace-runs-on-two-hosts
// ---

package controller_test

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// whole are the commands of a move from the first host to the second that copies the folder alone.
var whole = []string{"move-build site-a", "move-build site-b", "move-stop site-a", "move-copy site-a", "move-copy site-b", "move-start site-b", "move-release site-b", "move-release site-a"}

// paired sorts the commands of what two hosts do at the same time.
func paired(commands []string) []string {
	out := slices.Clone(commands)
	for i := 1; i < len(out); i++ {
		a, b := strings.Fields(out[i-1]), strings.Fields(out[i])
		if a[0] != b[0] || a[1] == b[1] || a[0] != "move-copy" && a[0] != "move-release" {
			continue
		}
		if (a[1] > b[1]) == (a[0] == "move-copy") {
			out[i-1], out[i] = out[i], out[i-1]
		}
		i++
	}
	return out
}

func TestAMoveGoesThroughItsSteps(t *testing.T) {
	inWorld(t, func(w *world) {
		var before string
		w.changes(func(tx *store.Tx) (err error) { before, err = tx.WorkspaceID(subject); return err })
		lets := w.holds("move-start site-b")
		job := w.move(subject, siteB, "data", "cache", "data")
		snap := job.Snapshot()
		if snap.Operation != "move" || snap.Workspace != subject || snap.Host != siteA || snap.State != jobs.Running || snap.Phase != "start" || snap.Move == nil || *snap.Move != (jobs.Move{From: siteA, To: siteB}) {
			t.Errorf("the move is shown as %+v, %+v", snap, snap.Move)
		}
		if active, ok := w.rig.hosts.Active(siteA, subject); !ok || active.JobID != job.ID() {
			t.Errorf("the job of the workspace is %+v", active)
		}
		lets()
		if snap = w.ends(job); snap.State != jobs.Succeeded || snap.Host != siteB || snap.Error != nil {
			t.Errorf("it ended as %+v", snap)
		}
		w.runs(subject, siteB)
		w.mu.Lock()
		got := paired(w.commands)
		var copies []string
		pairs := map[string]int{}
		for _, command := range w.started {
			a := command.Assignment
			if command.MoveID != job.ID() || a.Workspace != subject || a.Role != agentprotocol.RoleActive || a.BackupRepository == nil || (a.WorkspaceID == before) == (command.Operation == "move-release") {
				t.Errorf("%s was sent with %+v of move %s", command.Operation, a, command.MoveID)
			}
			switch p := command.Parameters.(type) {
			case agentprotocol.MoveParameters:
				if p.Bytes != 1320 || !slices.Equal(p.Volumes, []string{"cache", "data"}) || p.Stopped {
					t.Errorf("%s was sent with %+v", command.Operation, p)
				}
			case agentprotocol.MoveCopyParameters:
				if p.Checksum || p.Bytes != 1320 {
					t.Errorf("the copy was sent with %+v", p)
				}
				pairs[p.CopyID]++
				if p.Side == "source" {
					copies = append(copies, deref(p.Volume))
				}
			}
		}
		w.mu.Unlock()
		copying := []string{"move-copy site-a", "move-copy site-b"}
		if want := slices.Concat(whole[:3], copying, copying, copying, whole[5:]); !slices.Equal(got, want) {
			t.Errorf("the hosts were asked for %q", got)
		}
		if !slices.Equal(copies, []string{"", "cache", "data"}) || len(pairs) != 3 {
			t.Errorf("%q were copied, as %v", copies, pairs)
		}
		if got := phases(job); !slices.Equal(got, []string{"check", "build", "stop", "copy", "start", "switch", "release", "succeeded"}) {
			t.Errorf("its phases were %q", got)
		}
		for _, line := range []string{"move-build site-a", "copying the folder to host site-b", "copying volume data to host site-b", `[progress] {"bytes":5,"percent":50}`, "workspace alpha is on host site-b now"} {
			if !strings.Contains(console(job), line) {
				t.Errorf("the console lacks %q:\n%s", line, console(job))
			}
		}
		w.hears("moved alpha from site-a to site-b, on site-b")
		w.changes(func(tx *store.Tx) error {
			if after, _ := tx.WorkspaceID(subject); after == before {
				t.Error("the workspace kept its ID")
			}
			copies, err := tx.CopiesOf(subject)
			if len(copies) != 1 || copies[0].Host != siteA || copies[0].Copy.State != store.CopyOld || !slices.Equal(copies[0].Copy.Volumes, []string{"cache", "data"}) {
				t.Errorf("the copies are %+v", copies)
			}
			if taken, _ := tx.NamesTaken(siteA); len(taken) != 0 {
				t.Errorf("the names %q are taken", taken)
			}
			return err
		})
		if list := w.rig.hosts.List(); len(list) != 1 || list[0].JobID != job.ID() {
			t.Errorf("the jobs are %+v", list)
		}
	})
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// steps are those of whole with the phase in which each is, and what the hosts are asked for so
// that a move that ends there is undone.
var moveSteps = []struct {
	command, phase string
	undo           []string
}{
	{"move-build site-a", "build", nil},
	{"move-build site-b", "build", nil},
	{"move-stop site-a", "stop", []string{"move-undo site-a"}},
	{"move-copy site-a", "copy", []string{"move-undo site-a"}},
	{"move-copy site-b", "copy", []string{"move-undo site-a"}},
	{"move-start site-b", "start", []string{"move-undo site-b", "move-undo site-a"}},
	{"move-release site-b", "release", nil},
	{"move-release site-a", "release", nil},
}

// upTo are the commands of a move up to and with this one, and with the other half of its pair.
func upTo(command string) []string {
	i := slices.Index(whole, command)
	if strings.HasPrefix(command, "move-copy") {
		i = 4
	}
	return slices.Clone(whole[:i+1])
}

func TestAStepThatFailsUndoesTheMove(t *testing.T) {
	for _, step := range moveSteps[:6] {
		for name, fault := range map[string]func(w *world){
			"fails": func(w *world) {
				w.fails(step.command, &jobs.Failure{Kind: "sample-failure", Err: errors.New("it went wrong")})
			},
			"is refused": func(w *world) {
				w.refusals[step.command] = []error{&agentprotocol.Error{Kind: "sample-failure", Message: "it went wrong"}}
			},
		} {
			t.Run(step.command+" "+name, func(t *testing.T) {
				inWorld(t, func(w *world) {
					fault(w)
					job := w.move(subject, siteB)
					snap := w.ends(job)
					if snap.State != jobs.Failed || snap.Error.Kind != "sample-failure" || !strings.HasPrefix(snap.Error.Message, "it went wrong; the move was undone") || snap.Host != siteA {
						t.Errorf("it ended as %+v, %+v\n%s", snap, snap.Error, console(job))
					}
					w.runs(subject, siteA)
					want := append(upTo(step.command), step.undo...)
					if name == "is refused" {
						want = slices.DeleteFunc(want, func(c string) bool { return c == step.command })
					}
					if got := paired(w.asked()); !slices.Equal(got, want) && step.phase != "copy" {
						t.Errorf("the hosts were asked for %q, not %q", got, want)
					}
					if undone := phases(job); !slices.Equal(undone[len(undone)-2:], []string{"undo", "failed"}) {
						t.Errorf("its phases were %q", undone)
					}
					w.hears("failed move alpha sample-failure")
					// Another move goes on from what this one left.
					if snap := w.ends(w.move(subject, siteB)); snap.State != jobs.Succeeded {
						t.Errorf("the next one ended as %+v", snap)
					}
					w.runs(subject, siteB)
				})
			})
		}
	}
}

func TestAReleaseThatFailsIsRepeated(t *testing.T) {
	for _, step := range moveSteps[6:] {
		t.Run(step.command, func(t *testing.T) {
			inWorld(t, func(w *world) {
				w.fails(step.command, errors.New("one"), errors.New("two"), errors.New("three"), errors.New("four"))
				w.refusals[step.command] = []error{&agentprotocol.Error{Kind: "sample-failure", Message: "it went wrong"}}
				if snap := w.ends(w.move(subject, siteB)); snap.State != jobs.Succeeded {
					t.Errorf("it ended as %+v", snap)
				}
				w.runs(subject, siteB)
			})
		})
	}
}

func TestACancelledMoveIsUndone(t *testing.T) {
	for _, step := range moveSteps {
		t.Run(step.command, func(t *testing.T) {
			inWorld(t, func(w *world) {
				lets := w.holds(step.command)
				job := w.move(subject, siteB)
				if snap := job.Snapshot(); snap.Phase != step.phase {
					t.Fatalf("it is in %s", snap.Phase)
				}
				_, err := w.rig.hosts.CancelMove(w.Context(), job.ID())
				if step.phase == "release" {
					if !errors.Is(err, controller.ErrSwitched) {
						t.Errorf("it is cancelled: %v", err)
					}
					lets()
					if snap := w.ends(job); snap.State != jobs.Succeeded {
						t.Errorf("it ended as %+v", snap)
					}
					w.runs(subject, siteB)
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if _, err := w.rig.hosts.CancelMove(w.Context(), job.ID()); err != nil && !errors.Is(err, controller.ErrNotWaiting) {
					t.Error(err)
				}
				lets()
				if snap := w.ends(job); snap.State != jobs.Ended || snap.Error != nil {
					t.Errorf("it ended as %+v\n%s", snap, console(job))
				}
				w.runs(subject, siteA)
				if got := paired(w.asked()); !slices.Equal(got, append(upTo(step.command), step.undo...)) {
					t.Errorf("the hosts were asked for %q", got)
				}
				w.hears()
				if _, err := w.rig.hosts.CancelMove(w.Context(), job.ID()); !errors.Is(err, controller.ErrNotWaiting) {
					t.Errorf("one that has ended is cancelled: %v", err)
				}
			})
		})
	}
}

// A start that ends well although it was cancelled gives the workspace to nobody.
func TestAStepThatSucceedsAfterACancellationIsUndone(t *testing.T) {
	for _, step := range moveSteps[:6] {
		t.Run(step.command, func(t *testing.T) {
			inWorld(t, func(w *world) {
				w.deaf[step.command] = true
				lets := w.holds(step.command)
				job := w.move(subject, siteB)
				if _, err := w.rig.hosts.CancelMove(w.Context(), job.ID()); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if snap := job.Snapshot(); snap.State != jobs.Running || snap.Phase != step.phase {
					t.Errorf("while the step runs it is %+v", snap)
				}
				lets()
				if snap := w.ends(job); snap.State != jobs.Ended {
					t.Errorf("it ended as %+v", snap)
				}
				w.runs(subject, siteA)
			})
		})
	}
}

// The two sides of a copy fail because the connection of one ended, and say so when it is back.
func TestACopyWhoseConnectionEndedIsSentAgain(t *testing.T) {
	inWorld(t, func(w *world) {
		w.deaf["move-copy site-b"] = true
		lets := w.holds("move-copy site-b")
		w.holds("move-copy site-a")
		job := w.move(subject, siteB)
		w.mu.Lock()
		first := w.gates["move-copy site-a"]
		delete(w.gates, "move-copy site-a")
		w.mu.Unlock()
		w.host(siteA).network.Cut()
		synctest.Wait()
		close(first)
		w.back(siteA)
		lets()
		if snap := w.ends(job); snap.State != jobs.Succeeded {
			t.Errorf("it ended as %+v, %+v\n%s", snap, snap.Error, console(job))
		}
		w.runs(subject, siteB)
		w.wasAskedPaired(slices.Insert(slices.Clone(whole), 5, "move-copy site-a", "move-copy site-b"))
	})
}

// A controller whose data were lost finds no workspace in what the source of a move holds.
func TestWhatIsHeldForAnUnknownMoveIsNotFound(t *testing.T) {
	inWorld(t, func(w *world) {
		w.mu.Lock()
		w.hosts[siteC].folders["beta"] = &folder{id: agentprotocol.NewID(), held: agentprotocol.NewID()}
		w.hosts[siteC].folders["gamma"] = &folder{id: agentprotocol.NewID()}
		w.mu.Unlock()
		w.host(siteC).reports("beta")
		w.host(siteC).reports("gamma")
		synctest.Wait()
		for name, want := range map[string]bool{"beta": false, "gamma": true} {
			if found, err := w.data.Exists(w.Context(), name); err != nil || found != want {
				t.Errorf("%s is found %t, %v", name, found, err)
			}
		}
	})
}

// Each side's agent restarts, or its connection is cut, or the controller restarts, while each step
// runs, and the move goes on.
func TestAMoveGoesOnAfterALoss(t *testing.T) {
	for _, step := range moveSteps {
		host := strings.Fields(step.command)[1]
		for name, loses := range map[string]func(w *world){
			"its agent restarts":      func(w *world) { w.host(host).restarts() },
			"its connection is cut":   func(w *world) { w.host(host).network.Cut() },
			"the controller restarts": func(w *world) { w.restartController() },
		} {
			t.Run(step.command+", "+name, func(t *testing.T) {
				inWorld(t, func(w *world) {
					lets := w.holds(step.command)
					job := w.move(subject, siteB)
					loses(w)
					time.Sleep(time.Minute)
					lets()
					w.back(siteA, siteB, siteC)
					job = w.again(job.ID())
					if snap := w.ends(job); snap.State != jobs.Succeeded || snap.Move == nil || snap.Move.WaitingFor != nil {
						t.Errorf("it ended as %+v, %+v\n%s", snap, snap.Error, console(job))
					}
					w.runs(subject, siteB)
					want := slices.Clone(whole)
					again := name == "its agent restarts"
					if step.phase == "copy" {
						want, again = slices.Insert(want, 5, "move-copy site-a", "move-copy site-b"), false
						w.mu.Lock()
						last := w.started[slices.IndexFunc(w.started, func(c agentprotocol.StartJob) bool { return c.Operation == "move-start" })-1]
						if p := last.Parameters.(agentprotocol.MoveCopyParameters); !p.Checksum {
							t.Errorf("the copy that was sent again has %+v", p)
						}
						w.mu.Unlock()
					}
					if again && step.command == "move-release site-b" {
						// The other host does its part meanwhile.
						want = append(want, step.command)
					} else if again {
						want = slices.Insert(want, slices.Index(want, step.command), step.command)
					}
					if got := paired(w.asked()); !slices.Equal(got, paired(want)) {
						t.Errorf("the hosts were asked for\n%q\nnot\n%q", got, want)
					}
					w.hears("moved alpha from site-a to site-b, on site-b")
				})
			})
		}
	}
}

func TestTheThirdLossBeforeTheSwitchUndoesTheMove(t *testing.T) {
	for _, step := range moveSteps {
		t.Run(step.command, func(t *testing.T) {
			inWorld(t, func(w *world) {
				lets := w.holds(step.command)
				host := strings.Fields(step.command)[1]
				job := w.move(subject, siteB)
				for range 3 {
					if snap := job.Snapshot(); snap.Phase != step.phase {
						t.Fatalf("it is in %s after %q", snap.Phase, w.asked())
					}
					w.host(host).restarts()
					w.back(host)
				}
				if step.phase == "release" {
					lets()
				}
				snap := w.ends(job)
				if step.phase == "release" {
					if snap.State != jobs.Succeeded {
						t.Errorf("it ended as %+v", snap)
					}
					w.runs(subject, siteB)
					return
				}
				if snap.State != jobs.Failed || snap.Error.Kind != controller.KindAgentRestarted {
					t.Errorf("it ended as %+v, %+v", snap, snap.Error)
				}
				w.runs(subject, siteA)
			})
		})
	}
}

// A failure that an agent has because its process ends is a loss too.
func TestAStepThatEndsWithItsAgentIsLost(t *testing.T) {
	inWorld(t, func(w *world) {
		gone := &jobs.Failure{Kind: controller.KindAgentRestarted, Err: errors.New("the agent stops")}
		w.fails("move-start site-b", gone, gone)
		if snap := w.ends(w.move(subject, siteB)); snap.State != jobs.Succeeded {
			t.Errorf("it ended as %+v", snap)
		}
		w.runs(subject, siteB)
	})
}

// The source starts nothing while the destination, which was told to start, cannot say that nothing
// of the workspace runs there.
func TestAnUndoWaitsForTheDestination(t *testing.T) {
	for _, again := range []bool{false, true} {
		t.Run(fmt.Sprintf("the controller restarts %t", again), func(t *testing.T) {
			inWorld(t, func(w *world) {
				w.holds("move-start site-b")
				job := w.move(subject, siteB)
				w.host(siteB).network.Cut()
				synctest.Wait()
				if snap := job.Snapshot(); snap.Phase != "start" || deref(snap.Move.WaitingFor) != "destination" {
					t.Errorf("without the destination it is %+v, %+v", snap, snap.Move)
				}
				if err := w.rig.hosts.DestinationOff(w.Context(), job.ID()); !errors.Is(err, controller.ErrNotWaiting) {
					t.Errorf("a move that is not undone goes on without its destination: %v", err)
				}
				if _, err := w.rig.hosts.CancelMove(w.Context(), job.ID()); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if again {
					w.restartController()
					w.back(siteA)
					job = w.again(job.ID())
				}
				time.Sleep(time.Hour)
				synctest.Wait()
				if snap := job.Snapshot(); snap.State != jobs.Running || snap.Phase != "undo" || deref(snap.Move.WaitingFor) != "destination" {
					t.Errorf("it waits as %+v, %+v", snap, snap.Move)
				}
				if got := w.asked(); slices.Contains(got, "move-undo site-a") {
					t.Errorf("the source was asked for %q", got)
				}
				// The host is back, and says that nothing is there.
				w.back(siteB)
				if snap := w.ends(job); snap.State != jobs.Ended {
					t.Errorf("it ended as %+v\n%s", snap, console(job))
				}
				w.runs(subject, siteA)
				if got := paired(w.asked()); !slices.Equal(got, append(upTo("move-start site-b"), "move-undo site-b", "move-undo site-a")) {
					t.Errorf("the hosts were asked for %q", got)
				}
			})
		})
	}
}

func TestAManagerConfirmsThatTheDestinationIsOff(t *testing.T) {
	for _, again := range []bool{false, true} {
		t.Run(fmt.Sprintf("the controller restarts %t", again), func(t *testing.T) {
			inWorld(t, func(w *world) {
				w.fails("move-start site-b", errors.New("it does not start"))
				w.holds("move-undo site-b")
				job := w.move(subject, siteB)
				if err := w.rig.hosts.DestinationOff(w.Context(), job.ID()); !errors.Is(err, controller.ErrNotWaiting) {
					t.Errorf("a host that is there is off: %v", err)
				}
				w.host(siteB).network.Cut()
				synctest.Wait()
				w.mu.Lock()
				w.confirmed[subject] = true
				w.mu.Unlock()
				if err := w.rig.hosts.DestinationOff(w.Context(), job.ID()); err != nil {
					t.Fatal(err)
				}
				if snap := w.ends(job); snap.State != jobs.Failed || snap.Error.Kind != "operation-failed" {
					t.Errorf("it ended as %+v", snap)
				}
				for _, id := range []string{job.ID(), agentprotocol.NewID()} {
					if err := w.rig.hosts.DestinationOff(w.Context(), id); !errors.Is(err, controller.ErrNotWaiting) && !errors.Is(err, controller.ErrNoJob) {
						t.Errorf("%s: %v", id, err)
					}
				}
				w.mu.Lock()
				if f := w.hosts[siteA].folders[subject]; !f.running || f.held != "" {
					t.Errorf("the source has %+v", f)
				}
				w.mu.Unlock()
				// What the host owes is remembered, and keeps it.
				if again {
					w.restartController()
					w.back(siteA, siteC)
				}
				var inUse *controller.HostInUseError
				if err := w.rig.hosts.RemoveHost(w.Context(), siteB); !errors.As(err, &inUse) {
					t.Errorf("the host is removed: %v", err)
				}
				if err := <-w.removal(siteB); kindOf(err) != controller.KindWorkspaceMoving {
					t.Errorf("its copy is removed: %v", err)
				}
				before := len(w.asked())
				lets := w.holds("move-undo site-b")
				w.host(siteB).restarts()
				w.back(siteB)
				// The host is no other move's before.
				w.has(siteC, "beta")
				w.host(siteC).reports("beta")
				synctest.Wait()
				next := w.move("beta", siteB)
				if snap := next.Snapshot(); snap.Phase != "check" || deref(snap.Move.WaitingFor) != "destination" {
					t.Errorf("the next move is %+v, %+v", snap, snap.Move)
				}
				if _, err := w.rig.hosts.CancelMove(w.Context(), next.ID()); err != nil {
					t.Error(err)
				}
				w.ends(next)
				lets()
				if got := w.asked()[before:]; !slices.Equal(got, []string{"move-undo site-b"}) {
					t.Errorf("the host that is back was asked for %q", got)
				}
				w.runs(subject, siteA)
				w.mu.Lock()
				w.confirmed[subject] = false
				w.mu.Unlock()
				if snap := w.ends(w.move(subject, siteB)); snap.State != jobs.Succeeded {
					t.Errorf("the next move ended as %+v", snap)
				}
			})
		})
	}
}

func kindOf(err error) string {
	var refused *agentprotocol.Error
	if errors.As(err, &refused) {
		return refused.Kind
	}
	return ""
}

func TestAHostTakesPartInOneMoveAtATime(t *testing.T) {
	inWorld(t, func(w *world) {
		w.has(siteC, "beta")
		w.has(siteC, "gamma")
		w.has(siteB, "delta")
		w.host(siteC).reports("beta")
		w.host(siteC).reports("gamma")
		w.host(siteB).reports("delta")
		synctest.Wait()
		lets := w.holds("move-copy site-b")
		first := w.move(subject, siteB)
		second := w.move("beta", siteB)
		// It needs none of the hosts of the first, but the second was asked for before.
		third := w.move("gamma", siteA)
		if a, b := second.Snapshot(), third.Snapshot(); a.Phase != "check" || deref(a.Move.WaitingFor) != "destination" || b.Phase != "check" || deref(b.Move.WaitingFor) != "source" {
			t.Errorf("they wait as %+v and %+v", a.Move, b.Move)
		}
		if !strings.Contains(console(second), "waiting for another move that host site-b takes part in") {
			t.Errorf("the console says\n%s", console(second))
		}
		w.wasAskedPaired(upTo("move-copy site-b"))
		// One that waits can be cancelled, and nobody is asked for anything.
		if _, err := w.rig.hosts.CancelMove(w.Context(), third.ID()); err != nil {
			t.Fatal(err)
		}
		if snap := w.ends(third); snap.State != jobs.Ended {
			t.Errorf("it ended as %+v", snap)
		}
		w.restartController()
		w.back(siteA, siteB, siteC)
		second = w.again(second.ID())
		if snap := second.Snapshot(); snap.Phase != "check" || deref(snap.Move.WaitingFor) != "destination" {
			t.Errorf("it waits as %+v after the controller restarted", snap)
		}
		lets()
		if a, b := w.ends(w.again(first.ID())), w.ends(second); a.State != jobs.Succeeded || b.State != jobs.Succeeded || b.FinishedAt.Before(*a.FinishedAt) {
			t.Errorf("they ended as %+v and %+v", a, b)
		}
		w.runs(subject, siteB)
		w.runs("beta", siteB)
	})
}

// The plan of a move that waited for another is made again when its turn comes.
func TestAMoveThatWaitedIsPlannedAgain(t *testing.T) {
	inWorld(t, func(w *world) {
		w.has(siteC, "beta")
		w.host(siteC).reports("beta")
		synctest.Wait()
		lets := w.holds("move-start site-b")
		w.move(subject, siteB)
		second := w.move("beta", siteB)
		w.mu.Lock()
		tries := 0
		w.hosts[siteB].plan = func(p agentprotocol.PlanMove) (agentprotocol.PlanMoveResult, error) {
			out := agentprotocol.PlanMoveResult{Refusals: []agentprotocol.Error{}}
			if p.MoveID != second.ID() {
				t.Errorf("a plan of move %s was asked for", p.MoveID)
			}
			if tries++; tries > 1 {
				out.Refusals = append(out.Refusals, agentprotocol.Error{Kind: "too-little-space", Message: "the disk is full"})
			} else {
				// One that passes by itself does not end the move.
				out.Refusals = append(out.Refusals, agentprotocol.Error{Kind: "workspace-busy", Message: "a commit runs"})
			}
			return out, nil
		}
		w.mu.Unlock()
		lets()
		if snap := w.ends(second); snap.State != jobs.Failed || snap.Error.Kind != controller.KindMoveRefused || !strings.HasPrefix(snap.Error.Message, "the disk is full; ") {
			t.Errorf("it ended as %+v, %+v", snap, snap.Error)
		}
		w.runs(subject, siteB)
		w.runs("beta", siteC)
	})
}

func TestAWorkspaceThatWasStoppedIsStoppedAgain(t *testing.T) {
	inWorld(t, func(w *world) {
		w.mu.Lock()
		w.hosts[siteA].folders[subject].running = false
		w.mu.Unlock()
		if snap := w.ends(w.move(subject, siteB)); snap.State != jobs.Succeeded {
			t.Errorf("it ended as %+v", snap)
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		if f := w.hosts[siteB].folders[subject]; f.running || f.copy != nil {
			t.Errorf("the destination has %+v", f)
		}
	})
}

// A commit on the schedule of the source has the workspace when a step comes.
func TestAStepWaitsForAJobOfTheWorkspace(t *testing.T) {
	inWorld(t, func(w *world) {
		busy := &agentprotocol.Error{Kind: "workspace-busy", Message: "a commit runs", ActiveJobID: agentprotocol.NewID()}
		w.refusals["move-stop site-a"] = []error{busy, busy, busy, busy}
		if snap := w.ends(w.move(subject, siteB)); snap.State != jobs.Succeeded {
			t.Errorf("it ended as %+v", snap)
		}
		w.wasAskedPaired(whole)
	})
}

func (w *world) wasAskedPaired(want []string) {
	w.Helper()
	if got := paired(w.asked()); !slices.Equal(got, want) {
		w.Errorf("the hosts were asked for %q, not %q", got, want)
	}
}

func TestAMovePastItsLimitIsUndone(t *testing.T) {
	inWorldWith(t, 10*time.Minute, 30*time.Minute, func(w *world) {
		w.holds("move-start site-b")
		job := w.move(subject, siteB)
		if snap := job.Snapshot(); snap.Deadline == nil || snap.Limit == nil || snap.Limit.Seconds != 1800 || snap.Limit.Scope != jobs.ScopeJob {
			t.Errorf("its limit is %v, %+v", snap.Deadline, snap.Limit)
		}
		time.Sleep(9 * time.Minute)
		w.hears()
		time.Sleep(2 * time.Minute)
		w.hears(`long-running move alpha in "start"`)
		// Another controller goes on counting, and warns of nothing twice.
		w.restartController()
		w.back(siteA, siteB, siteC)
		job = w.again(job.ID())
		time.Sleep(18 * time.Minute)
		if snap := job.Snapshot(); snap.State != jobs.Running || snap.Phase != "start" {
			t.Errorf("before its limit it is %+v", snap)
		}
		snap := w.ends(job)
		if snap.State != jobs.Failed || snap.Error.Kind != jobs.KindTimedOut || snap.Limit != nil {
			t.Errorf("it ended as %+v, %+v", snap, snap.Error)
		}
		w.runs(subject, siteA)
		w.hears(`long-running move alpha in "start"`, "failed move alpha timed-out")
	})
}

// A controller that starts again lists a move that has ended, and sends its alert once.
func TestAMoveThatEndedIsListedAfterARestart(t *testing.T) {
	inWorld(t, func(w *world) {
		w.fails("move-build site-b", errors.New("it does not build"))
		failed, moved := w.ends(w.move(subject, siteB)), w.ends(w.move(subject, siteB))
		w.hears("failed move alpha operation-failed", "moved alpha from site-a to site-b, on site-b")
		for range 2 {
			w.host(siteA).restarts()
			w.restartController()
			w.back(siteA, siteB, siteC)
		}
		for _, was := range []jobs.Snapshot{failed, moved} {
			job := w.again(was.JobID)
			is := job.Snapshot()
			was.LastEventID, is.LastEventID = 0, 0
			if a, b := text(is), text(was); a != b {
				t.Errorf("it is shown as\n%s\nnot\n%s", a, b)
			}
			if _, over, _ := job.EventsAfter(0); !over {
				t.Error("its events go on")
			}
		}
		w.hears("failed move alpha operation-failed", "moved alpha from site-a to site-b, on site-b")
		time.Sleep(8 * 24 * time.Hour)
		w.restartController()
		w.back(siteA, siteB, siteC)
		if list := w.rig.hosts.List(); len(list) != 0 {
			t.Errorf("a week later the jobs are %+v", list)
		}
	})
}

func TestNothingElseIsAskedOfAWorkspaceThatMoves(t *testing.T) {
	inWorld(t, func(w *world) {
		lets := w.holds("move-start site-b")
		job := w.move(subject, siteB)
		refused := func(what string, err error) {
			t.Helper()
			var by *agentprotocol.Error
			if !errors.As(err, &by) || by.Kind != controller.KindWorkspaceMoving || by.ActiveJobID != job.ID() {
				t.Errorf("%s: %v", what, err)
			}
		}
		for _, operation := range []string{"start", "stop", "delete", "commit", "apply-policies"} {
			_, err := w.rig.hosts.Start(w.Context(), controller.Command{Workspace: subject, Operation: operation})
			refused(operation, err)
		}
		_, err := w.rig.hosts.Move(w.Context(), subject, siteC, nil)
		refused("another move", err)
		_, err = w.rig.hosts.PlanMove(w.Context(), subject, siteC)
		refused("a plan", err)
		for _, host := range []string{siteA, siteB} {
			refused("the removal of the folder on "+host, <-w.removal(host))
			var inUse *controller.HostInUseError
			if err := w.rig.hosts.RemoveHost(w.Context(), host); !errors.As(err, &inUse) {
				t.Errorf("host %s is removed: %v", host, err)
			}
		}
		if err := <-w.removal(siteC); kindOf(err) != controller.KindUnknownCopy {
			t.Errorf("the removal on another host: %v", err)
		}
		// What is chosen meanwhile is applied when the move is over.
		if applied, err := w.rig.hosts.ApplyPolicies(w.Context(), subject); applied != nil || err != nil {
			t.Errorf("the policies were applied: %v, %v", applied, err)
		}
		lets()
		w.ends(job)
		w.mu.Lock()
		defer w.mu.Unlock()
		if !slices.Equal(w.others, []string{"apply-policies site-b"}) {
			t.Errorf("the hosts were asked for %q too", w.others)
		}
	})
}

// A copy is known whatever becomes of the workspace, is none itself, and goes with a remove-copy.
func TestACopyIsNoWorkspace(t *testing.T) {
	for name, removed := range map[string]bool{"and is removed": true, "and goes with its host": false} {
		t.Run(name, func(t *testing.T) { copyIsNoWorkspace(t, removed) })
	}
}

func copyIsNoWorkspace(t *testing.T, removed bool) {
	t.Helper()
	inWorld(t, func(w *world) {
		w.ends(w.move(subject, siteB, "data"))
		w.host(siteA).network.Cut()
		// The workspace is deleted.
		w.mu.Lock()
		delete(w.hosts[siteB].folders, subject)
		w.mu.Unlock()
		w.host(siteB).reports(subject)
		synctest.Wait()
		copies := func(want int) {
			t.Helper()
			hosts, _, err := w.rig.hosts.Enrolled(w.Context())
			if err != nil {
				t.Fatal(err)
			}
			for _, h := range hosts {
				if len(h.NamesTaken) != 0 || len(h.Workspaces) != 0 || h.Name == siteA && len(h.Copies) != want || h.Name != siteA && len(h.Copies) != 0 {
					t.Errorf("host %s has the workspaces %q, takes %q, and has the copies %+v", h.Name, h.Workspaces, h.NamesTaken, h.Copies)
				}
			}
		}
		copies(1)
		w.back(siteA)
		copies(1)
		if exists, _ := w.data.Exists(w.Context(), subject); exists {
			t.Error("the copy is a workspace")
		}
		if err := <-w.removal(siteB); kindOf(err) != controller.KindUnknownCopy {
			t.Errorf("a host without a copy: %v", err)
		}
		w.changes(func(tx *store.Tx) error {
			holder, volumes, err := controller.Copy(tx, siteA, subject)
			if holder == "" || !slices.Equal(volumes, []string{"data"}) {
				t.Errorf("the copy is of %q with %q", holder, volumes)
			}
			return err
		})
		if !removed {
			// The host can be broken, so its copy does not keep it.
			if err := w.rig.hosts.RemoveHost(w.Context(), siteA); err != nil {
				t.Errorf("a host with a copy is not removed: %v", err)
			}
			return
		}
		if err := <-w.removal(siteA); err != nil {
			t.Errorf("the copy is not removed: %v", err)
		}
		w.mu.Lock()
		delete(w.hosts[siteA].folders, subject)
		w.mu.Unlock()
		w.host(siteA).reports(subject)
		synctest.Wait()
		copies(0)
		if err := w.rig.hosts.RemoveHost(w.Context(), siteA); err != nil {
			t.Error(err)
		}
	})
}

// While the source waits for its release what it holds is neither a copy nor a name that is taken.
func TestWhatTheSourceHoldsIsNoWorkspace(t *testing.T) {
	inWorld(t, func(w *world) {
		w.holds("move-release site-b")
		w.holds("move-release site-a")
		w.move(subject, siteB)
		w.mu.Lock()
		delete(w.hosts[siteB].folders, subject)
		w.mu.Unlock()
		for _, host := range []string{siteA, siteB, siteC} {
			w.host(host).network.Cut()
			w.back(host)
		}
		w.changes(func(tx *store.Tx) error {
			on, err := tx.Host(subject)
			taken, _ := tx.NamesTaken(siteA)
			copies, _ := tx.CopiesOf(subject)
			if on != siteB || len(taken) != 0 || len(copies) != 0 {
				t.Errorf("the workspace is on %q, the names %q are taken, and the copies are %+v", on, taken, copies)
			}
			return err
		})
	})
}

func TestThePlanNamesEveryReasonAtOnce(t *testing.T) {
	refusal := func(kind string) agentprotocol.Error { return agentprotocol.Error{Kind: kind, Message: kind + "."} }
	for name, c := range map[string]struct {
		prepares func(w *world)
		volumes  *[]string
		kinds    []string
		needs    bool
	}{
		"nothing": {func(*world) {}, nil, nil, true},
		"both hosts have reasons": {func(w *world) {
			for _, host := range []string{siteA, siteB} {
				plans := w.hosts[host].plans
				w.hosts[host].plan = func(p agentprotocol.PlanMove) (agentprotocol.PlanMoveResult, error) {
					w.mu.Lock()
					plan := w.hosts[host].plan
					w.hosts[host].plan = nil
					w.mu.Unlock()
					out, err := plans(p)
					w.mu.Lock()
					w.hosts[host].plan = plan
					w.mu.Unlock()
					out.Refusals = append(out.Refusals, refusal("one-"+host), refusal("two-"+host))
					return out, err
				}
			}
		}, nil, []string{"one-site-a", "two-site-a", "one-site-b", "two-site-b"}, true},
		"a volume that is copied is in use": {func(w *world) {
			plans := w.hosts[siteA].plans
			w.hosts[siteA].plan = func(p agentprotocol.PlanMove) (agentprotocol.PlanMoveResult, error) {
				w.mu.Lock()
				plan := w.hosts[siteA].plan
				w.hosts[siteA].plan = nil
				w.mu.Unlock()
				out, err := plans(p)
				w.mu.Lock()
				w.hosts[siteA].plan = plan
				w.mu.Unlock()
				out.Needs.Volumes[1].UsedBy = []string{"writer"}
				return out, err
			}
		}, nil, []string{"workspace-in-use"}, true},
		"the source cannot tell": {func(w *world) {
			w.hosts[siteA].plan = func(agentprotocol.PlanMove) (agentprotocol.PlanMoveResult, error) {
				return agentprotocol.PlanMoveResult{Refusals: []agentprotocol.Error{refusal("docker-unavailable")}}, nil
			}
		}, nil, []string{"docker-unavailable"}, false},
		"the source refuses": {func(w *world) {
			w.hosts[siteA].plan = func(agentprotocol.PlanMove) (agentprotocol.PlanMoveResult, error) {
				return agentprotocol.PlanMoveResult{}, &agentprotocol.Error{Kind: "sample", Message: "no"}
			}
		}, nil, []string{"sample"}, false},
		"the source does not answer": {func(w *world) {
			w.hosts[siteA].plan = func(agentprotocol.PlanMove) (agentprotocol.PlanMoveResult, error) {
				time.Sleep(time.Hour)
				return agentprotocol.PlanMoveResult{}, errors.New("late")
			}
		}, nil, []string{"host-unavailable"}, false},
		"the destination is away": {func(w *world) { w.hosts[siteB].network.Cut() }, nil, []string{"host-offline"}, true},
		"both are away":           {func(w *world) { w.hosts[siteA].network.Cut(); w.hosts[siteB].network.Cut() }, nil, []string{"host-offline", "host-offline"}, false},
		"it has no backup repository": {func(w *world) {
			w.changes(func(tx *store.Tx) error {
				id, _ := tx.WorkspaceID(subject)
				return errors.Join(tx.RemoveWorkspace(subject), tx.AddFoundWorkspace(subject, siteA, id))
			})
		}, nil, []string{"no-backup-repository"}, true},
		"a volume is not its own": {func(*world) {}, &[]string{"data", "shared"}, []string{"unknown-volume"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(w *world) {
				c.prepares(w)
				synctest.Wait()
				plan, err := w.rig.hosts.PlanMove(w.Context(), subject, siteB)
				if c.volumes != nil {
					_, err := w.rig.hosts.Move(w.Context(), subject, siteB, *c.volumes)
					if kindOf(err) != controller.KindMoveRefused {
						t.Errorf("it moves: %v", err)
					}
					return
				}
				var kinds []string
				for _, r := range plan.Refusals {
					kinds = append(kinds, r.Kind)
				}
				if err != nil || !slices.Equal(kinds, c.kinds) || (plan.Needs != nil) != c.needs {
					t.Errorf("the plan has the refusals %q and needs %+v, %v", plan.Refusals, plan.Needs, err)
				}
				if c.needs && (!slices.Equal(plan.Volumes, []string{"cache", "data"}) || plan.SourceArchitecture != "arm64") {
					t.Errorf("it copies %q from %s", plan.Volumes, plan.SourceArchitecture)
				}
				_, err = w.rig.hosts.Move(w.Context(), subject, siteB, plan.Volumes)
				if len(c.kinds) > 0 && kindOf(err) != controller.KindMoveRefused || len(c.kinds) == 0 && err != nil {
					t.Errorf("it moves: %v", err)
				}
				if got := w.asked(); len(c.kinds) > 0 && len(got) != 0 {
					t.Errorf("the hosts were asked for %q", got)
				}
			})
		})
	}
	t.Run("what there is not to plan", func(t *testing.T) {
		inWorld(t, func(w *world) {
			if _, err := w.rig.hosts.PlanMove(w.Context(), subject, siteA); kindOf(err) != controller.KindHostUnchanged {
				t.Error(err)
			}
			if _, err := w.rig.hosts.PlanMove(w.Context(), subject, "nobody"); !errors.Is(err, controller.ErrUnknownHost) {
				t.Error(err)
			}
			if _, err := w.rig.hosts.PlanMove(w.Context(), "nothing", siteB); !errors.Is(err, workspace.ErrNotFound) {
				t.Error(err)
			}
		})
	})
}

// Whatever is lost, fails or is cancelled, and whenever, the workspace never runs on two hosts,
// which the world checks after each change, and runs on one in the end.
func TestAMoveEndsWhateverHappens(t *testing.T) {
	for seed := range uint64(60) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			inWorld(t, func(w *world) {
				chance := rand.New(rand.NewPCG(seed, 1))
				var said []string
				hosts := []string{siteA, siteB}
				for range 1 + chance.IntN(2) {
					on, err := w.data.Host(w.Context(), subject)
					if err != nil {
						t.Fatal(err)
					}
					to := siteB
					if on == siteB {
						to = siteA
					}
					job := w.move(subject, to)
					id := job.ID()
					held := map[string]func(){}
					hold := func() {
						for _, step := range moveSteps {
							for _, host := range hosts {
								name := strings.Fields(step.command)[0] + " " + host
								if held[name] == nil && chance.IntN(3) == 0 {
									held[name] = w.holds(name)
								}
							}
						}
						for _, host := range hosts {
							if name := "move-undo " + host; held[name] == nil && chance.IntN(3) == 0 {
								held[name] = w.holds(name)
							}
						}
					}
					hold()
					for range chance.IntN(12) {
						host := hosts[chance.IntN(2)]
						what := chance.IntN(8)
						said = append(said, fmt.Sprintf("%d %s in %s", what, host, w.again(id).Snapshot().Phase))
						switch what {
						case 0:
							w.host(host).restarts()
						case 1:
							w.host(host).network.Cut()
						case 2:
							w.host(host).network.Restore()
						case 3:
							w.restartController()
						case 4:
							if chance.IntN(3) == 0 {
								_, _ = w.rig.hosts.CancelMove(w.Context(), id)
							}
						case 5:
							step := moveSteps[chance.IntN(len(moveSteps))].command
							w.fails(strings.Fields(step)[0]+" "+host, errors.New("it fails"))
						default:
							for name, lets := range held {
								if chance.IntN(2) == 0 {
									lets()
									delete(held, name)
								}
							}
						}
						time.Sleep(time.Duration(chance.IntN(20_000)) * time.Millisecond)
						synctest.Wait()
					}
					for _, lets := range held {
						lets()
					}
					w.back(hosts...)
					job = w.again(id)
					snap := w.ends(job)
					w.mu.Lock()
					w.faults = map[string][]error{}
					w.mu.Unlock()
					want := on
					if snap.State == jobs.Succeeded {
						want = to
					}
					w.runs(subject, want)
					if t.Failed() {
						t.Fatalf("after %q, and %q:\n%s", said, w.asked(), console(job))
					}
				}
			})
		})
	}
}
