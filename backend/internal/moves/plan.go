// ---
// relationships:
//   implements: [workspace-moves, agent-protocol]
// ---

package moves

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/backup"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/gitcreds"
)

// Kinds of the refusals of a plan, beside those of a start.
const (
	KindUnreadable    = "definition-unreadable"
	KindMountRefused  = "mount-not-supported"
	KindNotMeasured   = "size-unknown"
	KindUnfinished    = "create-unfinished"
	KindFolderThere   = "folder-exists"
	KindNoSpace       = "not-enough-space"
	KindSourceMissing = "bind-source-missing"
	KindNoNetwork     = "network-missing"
	KindNameTaken     = "container-name-taken"
	KindVolumeTaken   = "volume-taken"
)

// quiet is the progress of what is no job.
type quiet struct{}

func (quiet) Phase(string) error   { return nil }
func (quiet) Here() error          { return nil }
func (quiet) Log(string) io.Writer { return io.Discard }
func refusal(kind, format string, args ...any) agentprotocol.Error {
	return agentprotocol.Error{Kind: kind, Message: fmt.Sprintf(format, args...)}
}

// Plan says what stops a move on this host's side, every reason at once, and changes nothing.
func (m *Moves) Plan(ctx context.Context, p agentprotocol.PlanMove) (agentprotocol.PlanMoveResult, error) {
	name := p.Assignment.Workspace
	folder, err := m.opts.Root.FolderPath(name)
	if err != nil {
		return agentprotocol.PlanMoveResult{}, &agentprotocol.Error{Kind: agent.KindInvalidWorkspaceName, Message: err.Error()}
	}
	if p.Side == agentprotocol.SideSource {
		return m.planSource(ctx, p, name, folder)
	}
	return m.planDestination(ctx, p, name, folder)
}

func (m *Moves) planSource(ctx context.Context, p agentprotocol.PlanMove, name, folder string) (out agentprotocol.PlanMoveResult, err error) {
	refuse := func(kind, format string, args ...any) {
		out.Refusals = append(out.Refusals, refusal(kind, format, args...))
	}
	if err := m.opts.Data.Moving(ctx, name); err != nil {
		refuse(agent.KindWorkspaceMoving, "%s", err)
		return out, nil
	}
	if _, err := agent.ExistingFolder(m.opts.Root, name); err != nil {
		return out, err
	}
	if pending, err := backup.CreatePending(folder, name); err != nil {
		refuse(KindUnreadable, "the workspace's repository cannot be read: %s", err)
	} else if pending {
		refuse(KindUnfinished, "the workspace's create has not finished; start the workspace to finish it")
	}
	if b := p.Assignment.BackupRepository; b != nil && gitcreds.Lacks(gitcreds.Choices(ctx, m.opts.Credentials), gitcreds.Assigned(b.Credential)) {
		refuse("host-lacks-credential", "the workspace's host does not offer the credential of backup repository %s, and the move begins with a backup", b.Name)
	}
	used, err := m.inUse(ctx, folder, nil, quiet{})
	if err != nil {
		return out, err
	}
	out.Refusals = append(out.Refusals, used...)
	needs, own, external, err := m.volumes(ctx, folder, quiet{})
	if err != nil {
		refuse(KindUnreadable, "the workspace's definition cannot be read: %s", err)
		return out, nil
	}
	for _, text := range needs.Refused {
		refuse(KindMountRefused, "the definition's mount %s cannot be made for a container before it is started, which a move does", text)
	}
	containers, err := m.opts.Runtime.Containers(ctx, folder, quiet{})
	if err != nil {
		return out, err
	}
	n := agentprotocol.Needs{ExternalVolumes: external, BindSources: needs.BindSources, Networks: needs.Networks}
	for _, c := range containers {
		n.ContainerNames = append(n.ContainerNames, c.Name)
		n.Running = n.Running || c.Running
	}
	var names []string
	for _, v := range own {
		names = append(names, v.Name)
	}
	sizes, err := m.measure(ctx, p.MoveID, folder, names)
	if ctx.Err() != nil {
		return out, ctx.Err()
	}
	if err != nil {
		refuse(KindNotMeasured, "the size of the workspace cannot be measured: %s", err)
		return out, nil
	}
	n.Bytes, n.Files = sizes[0].Bytes, sizes[0].Files
	for i, v := range own {
		v.Bytes = sizes[i+1].Bytes
		n.Volumes = append(n.Volumes, v)
	}
	out.Needs = &n
	return out, nil
}

// volumes are the volumes of a workspace that are there: its own, without their sizes, and those that
// are not, because its definition says so or another workspace has them too. An error says that the
// definition cannot be read.
func (m *Moves) volumes(ctx context.Context, folder string, p devcontainer.Progress) (needs devcontainer.Needs, own []agentprotocol.Volume, external []string, err error) {
	if needs, err = m.opts.Runtime.Needs(ctx, folder, p); err != nil {
		return needs, nil, nil, err
	}
	external = needs.ExternalVolumes
	for _, name := range needs.Volumes {
		if is, err := m.opts.Runtime.Volume(ctx, name); err != nil {
			return needs, nil, nil, err
		} else if is == nil {
			continue // The definition names it, and nothing made it yet.
		}
		users, err := m.opts.Runtime.VolumeUsers(ctx, folder, name, p)
		if err != nil {
			return needs, nil, nil, err
		}
		if slices.ContainsFunc(users, func(o devcontainer.Other) bool { return o.Folder != "" }) {
			external = append(external, name)
			continue
		}
		v := agentprotocol.Volume{Name: name}
		for _, o := range users {
			if o.Running {
				v.UsedBy = append(v.UsedBy, o.Name)
			}
		}
		own = append(own, v)
	}
	return needs, own, external, nil
}

// inUse refuses while a container that is none of the workspace runs with its folder, or with the
// volume when there is one: it could write to it during the copy.
func (m *Moves) inUse(ctx context.Context, folder string, volume *string, p devcontainer.Progress) (out []agentprotocol.Error, err error) {
	what, users := "the workspace's folder", []devcontainer.Other(nil)
	if volume == nil {
		users, err = m.opts.Runtime.FolderUsers(ctx, folder, p)
	} else {
		what = "volume " + *volume
		users, err = m.opts.Runtime.VolumeUsers(ctx, folder, *volume, p)
	}
	for _, o := range users {
		if o.Running {
			out = append(out, refusal(KindInUse, "container %s runs and mounts %s, so it could write there during the copy; stop it first", o.Name, what))
		}
	}
	return out, err
}

func (m *Moves) planDestination(ctx context.Context, p agentprotocol.PlanMove, name, folder string) (out agentprotocol.PlanMoveResult, err error) {
	refuse := func(kind, format string, args ...any) {
		out.Refusals = append(out.Refusals, refusal(kind, format, args...))
	}
	if p.Needs == nil {
		return out, fmt.Errorf("a plan for a destination that says nothing of what the workspace needs")
	}
	had, err := m.opts.Data.Copy(ctx, name)
	if err != nil {
		return out, err
	}
	var at unix.Statfs_t
	if err := unix.Statfs(m.opts.Root.Path(), &at); err != nil {
		return out, fmt.Errorf("read the free space of the workspace root: %w", err)
	}
	free := int64(at.Bavail) * at.Bsize
	out.FreeBytes, out.HasCopy = &free, had != nil
	if had == nil {
		if entries, err := os.ReadDir(folder); err == nil && len(entries) > 0 {
			refuse(KindFolderThere, "the host has a folder %s, which is not a copy of the workspace", name)
		} else if err != nil && !os.IsNotExist(err) {
			return out, fmt.Errorf("read the folder %s: %w", name, err)
		}
	}
	needed := p.Needs.Bytes
	for _, volume := range p.Needs.Volumes {
		if slices.Contains(p.Copies, volume.Name) {
			needed += volume.Bytes
		}
	}
	// What an earlier copy takes is used again.
	room := free
	if had != nil {
		room += had.Bytes
	}
	if room < needed {
		refuse(KindNoSpace, "the host has %s free, and the workspace takes %s", inGigabytes(free), inGigabytes(needed))
	}
	sources, networks, err := m.opts.Runtime.Missing(ctx, p.Needs.BindSources, p.Needs.Networks, quiet{})
	if err != nil {
		return out, err
	}
	for _, source := range sources {
		refuse(KindSourceMissing, "the host has no %s, which the definition mounts", source)
	}
	for _, network := range networks {
		refuse(KindNoNetwork, "the host has no Docker network %s, which the definition names", network)
	}
	for _, container := range p.Needs.ContainerNames {
		owner, found, err := m.opts.Runtime.ContainerHolder(ctx, container)
		if err != nil {
			return out, err
		}
		if found && owner != folder {
			refuse(KindNameTaken, "a container on the host has the name %s", container)
		}
	}
	for _, volume := range p.Copies {
		taken, err := m.volumeTaken(ctx, name, folder, volume, quiet{})
		if err != nil {
			return out, err
		}
		if taken != nil {
			out.Refusals = append(out.Refusals, *taken)
		}
		if is, err := m.opts.Runtime.Volume(ctx, volume); err != nil {
			return out, err
		} else if is != nil {
			out.HasCopy = true
		}
	}
	lacks, err := m.opts.Steps(p.Assignment).Lacks(ctx, gitcreds.Choices(ctx, m.opts.Credentials))
	if err != nil {
		return out, err
	}
	out.Refusals = append(out.Refusals, lacks...)
	return out, nil
}

// volumeTaken refuses a volume of this host that no move made for the workspace, or that something
// else uses. It is nil for one that is not there.
func (m *Moves) volumeTaken(ctx context.Context, name, folder, volume string, p devcontainer.Progress) (*agentprotocol.Error, error) {
	is, err := m.opts.Runtime.Volume(ctx, volume)
	if err != nil || is == nil {
		return nil, err
	}
	had, err := m.opts.Data.Copy(ctx, name)
	if err != nil {
		return nil, err
	}
	if is.Of != name && (had == nil || had.Made[volume] != is.Made || is.Made == "") {
		r := refusal(KindVolumeTaken, "the host has a volume %s, which is not a copy of the workspace's", volume)
		return &r, nil
	}
	users, err := m.opts.Runtime.VolumeUsers(ctx, folder, volume, p)
	if err != nil || len(users) == 0 {
		return nil, err
	}
	var names []string
	for _, o := range users {
		names = append(names, o.Name)
	}
	r := refusal(KindVolumeTaken, "the copy of volume %s on the host is used by %s", volume, strings.Join(names, ", "))
	return &r, nil
}

func inGigabytes(bytes int64) string { return fmt.Sprintf("%.1f GB", float64(bytes)/1e9) }
