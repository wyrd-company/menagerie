// ---
// relationships:
//   implements: workspace-moves
//   references: [moved-workspace-runs-on-two-hosts, agent-protocol]
// ---

package controller

import (
	"fmt"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

// This file decides what a move does next. It has the stored move and nothing else to go by, so a
// controller that starts again decides as the one before. moves.go does what is decided here.
//
//	Step     Its jobs, in order                           When they succeed  When one fails or is lost thrice, or it is cancelled
//	check    none: both hosts are asked for a plan        build              undo
//	build    move-build source; move-build destination    stop               undo
//	stop     move-stop source                             copy               undo
//	copy     move-copy on both, for the folder, and
//	         then for each volume                         start              undo
//	start    move-start destination                       switch             undo
//	switch   none: the controller records it              release            it cannot be cancelled
//	release  move-release destination and source, each
//	         on its own                                   the end            again, until it succeeds
//	undo     move-undo destination, if it was to start;
//	         then move-undo source, if it was to stop     the end            again, until it succeeds
//
// Two rules keep the workspace from running on two hosts. The destination is told to start only
// once the source has stopped the workspace, and holds it. The source is told to start it again
// only when the destination was never to start it, or has said that nothing of it is there. A
// manager can say in the destination's place that it is off (OwesUndo). Then it has its part of the
// undo still to do, also once the move has ended, and nothing else moves to or from that host
// before.

// command is a job of a step, and the side whose host runs it.
type command struct{ side, operation string }

func source(operation string) command { return command{agentprotocol.SideSource, operation} }
func destination(operation string) command {
	return command{agentprotocol.SideDestination, operation}
}

// host is the one that runs it.
func (x command) host(m store.Move) string {
	if x.side == agentprotocol.SideSource {
		return m.Source
	}
	return m.Destination
}

// cancels says that the agent ends the job when it is asked to. Every other one is short.
func (x command) cancels() bool { return cancellable(x.operation) }

func cancellable(operation string) bool {
	return operation == agentprotocol.OperationMoveBuild || operation == agentprotocol.OperationMoveCopy || operation == agentprotocol.OperationMoveStart
}

// todo are the jobs that a move is to have next, all at the same time.
func todo(m store.Move) (out []command) {
	switch m.Step {
	case store.MoveBuild:
		if m.Part == 0 {
			return []command{source(agentprotocol.OperationMoveBuild)}
		}
		return []command{destination(agentprotocol.OperationMoveBuild)}
	case store.MoveStop:
		return []command{source(agentprotocol.OperationMoveStop)}
	case store.MoveCopy:
		return []command{source(agentprotocol.OperationMoveCopy), destination(agentprotocol.OperationMoveCopy)}
	case store.MoveStart:
		return []command{destination(agentprotocol.OperationMoveStart)}
	case store.MoveRelease:
		if !m.DestinationDone {
			out = append(out, destination(agentprotocol.OperationMoveRelease))
		}
		if !m.SourceDone {
			out = append(out, source(agentprotocol.OperationMoveRelease))
		}
	case store.MoveUndo:
		if m.Starting && !m.DestinationDone {
			out = append(out, destination(agentprotocol.OperationMoveUndo))
			if !m.OwesUndo {
				// Until it is done the workspace may run there.
				return out
			}
		}
		if m.Stopping && !m.SourceDone {
			out = append(out, source(agentprotocol.OperationMoveUndo))
		}
	}
	return out
}

// repeats says that the jobs of the move's step are repeated until they succeed, each on its own.
func repeats(m store.Move) bool { return m.Step == store.MoveRelease || m.Step == store.MoveUndo }

// isOver says that nothing is left to do, also of what a host owes.
func isOver(m store.Move) bool { return m.EndedAt != nil && !m.OwesUndo }

// stops says that the move is to be undone now: a manager cancelled it, or it passed its limit.
func stops(m store.Move) bool {
	return canStop(m) && (m.Cancelled || m.Failure != nil)
}

// canStop says that the move can still be undone and is not.
func canStop(m store.Move) bool {
	return !repeats(m) && m.Step != store.MoveSwitch
}

// needs says that a move still has a part for a side, whose host is no other move's until then.
func needs(m store.Move, side string) bool {
	if !repeats(m) {
		return m.EndedAt == nil
	}
	for _, x := range todo(m) {
		if x.side == side {
			return true
		}
	}
	// An undo of the source follows that of the destination.
	return m.Step == store.MoveUndo && side == agentprotocol.SideSource && m.EndedAt == nil && m.Stopping && !m.SourceDone
}

// enter begins a step.
func enter(m *store.Move, step string) {
	m.Step, m.Part, m.Copying = step, 0, false
	m.SourceJob, m.DestinationJob, m.SourceDone, m.DestinationDone = "", "", false, false
}

// goOn has a move go on after the jobs of its part have succeeded.
func goOn(m *store.Move) {
	switch m.Step {
	case store.MoveCheck:
		enter(m, store.MoveBuild)
	case store.MoveBuild:
		if m.Part == 0 {
			m.Part, m.SourceJob = 1, ""
			return
		}
		enter(m, store.MoveStop)
	case store.MoveStop:
		enter(m, store.MoveCopy)
	case store.MoveCopy:
		if m.Part < len(m.Volumes) {
			m.Part, m.Copying, m.SourceJob, m.DestinationJob = m.Part+1, false, "", ""
			return
		}
		enter(m, store.MoveStart)
	case store.MoveStart:
		enter(m, store.MoveSwitch)
	case store.MoveSwitch:
		enter(m, store.MoveRelease)
	}
}

// undone begins the undo of a move, which is over at once when no host has begun anything that
// stays. failure is why, nil when that is in the move by now.
func undone(m *store.Move, failure *store.MoveFailure, at time.Time) {
	if m.Failure == nil && !m.Cancelled {
		m.Failure = failure
	}
	enter(m, store.MoveUndo)
	ends(m, at)
}

// did records that a side has done its part of a release or an undo.
func did(m *store.Move, side string, at time.Time) {
	if side == agentprotocol.SideSource {
		m.SourceDone, m.SourceJob = true, ""
	} else {
		m.DestinationDone, m.DestinationJob, m.OwesUndo = true, "", false
	}
	ends(m, at)
}

// ends ends a release or an undo when nothing is left of it but what the destination owes.
func ends(m *store.Move, at time.Time) {
	left := todo(*m)
	if m.EndedAt == nil && (len(left) == 0 || m.OwesUndo && len(left) == 1 && left[0].side == agentprotocol.SideDestination) {
		m.EndedAt = &at
	}
}

// lostTooOften is how often the jobs of a move can be lost before it switches.
const lostTooOften = 3

// lost records that a job of a move was lost, and why. It is sent again, or the move is undone.
func lost(m *store.Move, why string, at time.Time) {
	forgetJobs(m)
	if m.Losses++; m.Losses >= lostTooOften {
		undone(m, &store.MoveFailure{Kind: KindAgentRestarted, Message: "a job of the move was lost for the third time, because " + why}, at)
	}
}

// forgetJobs says that no job of the part is on its way.
func forgetJobs(m *store.Move) { m.SourceJob, m.DestinationJob = "", "" }

// recorded is the job that was to be sent for a side, "" for none.
func recorded(m store.Move, side string) string {
	if side == agentprotocol.SideSource {
		return m.SourceJob
	}
	return m.DestinationJob
}

// records records the job of a command before it is sent.
func records(m *store.Move, x command, job string) {
	if x.side == agentprotocol.SideSource {
		m.SourceJob = job
	} else {
		m.DestinationJob = job
	}
	switch x.operation {
	case agentprotocol.OperationMoveStop:
		m.Stopping = true
	case agentprotocol.OperationMoveStart:
		m.Starting = true
	case agentprotocol.OperationMoveCopy:
		m.Copying = true
	}
}

// parametersOf are those of a command. pair is what the two sides of a copy know each other by.
func parametersOf(m store.Move, x command, pair string) agentprotocol.Parameters {
	volumes := append([]string{}, m.Volumes...)
	if x.operation != agentprotocol.OperationMoveCopy {
		return agentprotocol.MoveParameters{Side: x.side, Volumes: volumes, Bytes: m.Bytes, Stopped: !m.Running}
	}
	out := agentprotocol.MoveCopyParameters{Side: x.side, Volumes: volumes, Bytes: m.Bytes, CopyID: pair, Checksum: m.HasCopy || m.Copying}
	if m.Part > 0 {
		out.Volume = &volumes[m.Part-1]
	}
	return out
}

// says is the line that the console gets as a command is sent.
func says(m store.Move, x command) string {
	host := x.host(m)
	switch x.operation {
	case agentprotocol.OperationMoveBuild:
		if x.side == agentprotocol.SideSource {
			return fmt.Sprintf("backing up the workspace's changes on host %s", host)
		}
		return fmt.Sprintf("building the devcontainer's image on host %s", host)
	case agentprotocol.OperationMoveStop:
		return fmt.Sprintf("stopping the workspace on host %s", host)
	case agentprotocol.OperationMoveCopy:
		if x.side == agentprotocol.SideSource {
			return "" // The destination's says it.
		}
		if m.Part > 0 {
			return fmt.Sprintf("copying volume %s to host %s", m.Volumes[m.Part-1], host)
		}
		return fmt.Sprintf("copying the folder to host %s", host)
	case agentprotocol.OperationMoveStart:
		return fmt.Sprintf("starting the workspace on host %s", host)
	case agentprotocol.OperationMoveRelease:
		if x.side == agentprotocol.SideSource {
			return fmt.Sprintf("removing the containers and the binding on host %s; the folder stays as an old copy", host)
		}
		return fmt.Sprintf("giving the containers on host %s their restart policy", host)
	case agentprotocol.OperationMoveUndo:
		if x.side == agentprotocol.SideSource {
			return fmt.Sprintf("making the workspace on host %s as it was", host)
		}
		return fmt.Sprintf("removing the containers and the binding on host %s; what the workspace wrote there since it was started is lost", host)
	}
	return ""
}
