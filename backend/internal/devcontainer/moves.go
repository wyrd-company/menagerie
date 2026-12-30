// ---
// relationships:
//   implements: workspace-moves
//   references: [menagerie, moved-workspace-runs-on-two-hosts]
// ---

package devcontainer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"

	dockeropts "github.com/docker/cli/opts"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/volume"
	dockerclient "github.com/docker/docker/client"
	"github.com/docker/docker/pkg/jsonmessage"
	"github.com/wyrd-company/devcontainer-builder/pkg/host/dockercompose"
	"github.com/wyrd-company/devcontainer-builder/pkg/metadata"
	"github.com/wyrd-company/devcontainer-builder/pkg/spec"
	"github.com/wyrd-company/devcontainer-builder/pkg/substitute"
)

// Container is a container of a workspace, as it was before a move changed it.
type Container struct {
	ID      string                  `json:"id"`
	Name    string                  `json:"name"`
	Restart container.RestartPolicy `json:"restart"`
	Running bool                    `json:"running"`
}

// containerIDs are the containers of a workspace, stopped ones included, for Compose those of its
// whole project.
func (r *Runtime) containerIDs(ctx context.Context, folder string, p Progress) ([]string, error) {
	list, err := r.client.ContainerList(ctx, container.ListOptions{All: true, Filters: filters.NewArgs(filters.Arg("label", labelLocalFolder+"="+folder))})
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, c := range list {
		ids = append(ids, c.ID)
	}
	project, err := r.projectContainers(ctx, folder, p)
	if err != nil {
		return nil, err
	}
	for _, c := range project {
		ids = append(ids, c.ID)
	}
	slices.Sort(ids)
	return slices.Compact(ids), nil
}

// projectContainers are those of the workspace's Compose project, none for another kind of
// definition. A project of the name in which another workspace has a container is that one's: the
// name comes from the definition, which any workspace can have.
func (r *Runtime) projectContainers(ctx context.Context, folder string, p Progress) ([]dockercompose.ContainerInfo, error) {
	project, err := r.composeHost(p, anonymous).Inspect(ctx, folder)
	if errors.Is(err, dockercompose.ErrProjectNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	for _, c := range project.Containers {
		if of := c.Labels[labelLocalFolder]; of != "" && of != folder {
			fmt.Fprintf(p.Log(""), "the Compose project %s is that of %s, and is left alone\n", project.Name, filepath.Base(of))
			return nil, nil
		}
	}
	return project.Containers, nil
}

// Containers are the containers of a workspace, for Compose those of its whole project.
func (r *Runtime) Containers(ctx context.Context, folder string, p Progress) ([]Container, error) {
	ids, err := r.containerIDs(ctx, folder, p)
	if err != nil {
		return nil, err
	}
	var out []Container
	for _, id := range ids {
		info, err := r.client.ContainerInspect(ctx, id)
		if dockerclient.IsErrNotFound(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("inspect container %s: %w", shortID(id), err)
		}
		c := Container{ID: info.ID, Name: strings.TrimPrefix(info.Name, "/")}
		if info.HostConfig != nil {
			c.Restart = info.HostConfig.RestartPolicy
		}
		c.Running = info.State != nil && (info.State.Running || info.State.Restarting)
		out = append(out, c)
	}
	return out, nil
}

// SetRestart gives containers the restart policy that each has in the list, or, with never, one by
// which Docker starts none by itself. One that is gone has none.
func (r *Runtime) SetRestart(ctx context.Context, containers []Container, never bool) error {
	for _, c := range containers {
		policy := c.Restart
		if never {
			policy = container.RestartPolicy{Name: container.RestartPolicyDisabled}
		}
		if policy.IsNone() && c.Restart.IsNone() {
			// It never had another, and Docker refuses to change that of a container that it
			// removes by itself.
			continue
		}
		if _, err := r.client.ContainerUpdate(ctx, c.ID, container.UpdateConfig{RestartPolicy: policy}); err != nil && !dockerclient.IsErrNotFound(err) {
			return fmt.Errorf("set the restart policy of container %s: %w", shortID(c.ID), err)
		}
	}
	return nil
}

// StartContainers starts those containers of the list that ran, and says whether each was there.
func (r *Runtime) StartContainers(ctx context.Context, containers []Container, p Progress) (all bool, err error) {
	all = true
	for _, c := range containers {
		if !c.Running {
			continue
		}
		fmt.Fprintf(p.Log(""), "starting container %s\n", shortID(c.ID))
		err := r.client.ContainerStart(ctx, c.ID, container.StartOptions{})
		if dockerclient.IsErrNotFound(err) {
			all = false
			continue
		}
		if err != nil {
			return all, fmt.Errorf("start container %s: %w", shortID(c.ID), err)
		}
	}
	return all, nil
}

// Needs are what a workspace's definition needs of a host.
type Needs struct {
	// BindSources are those outside the workspace folder, and Networks those that have to be there.
	BindSources []string
	Networks    []string
	// Volumes are the named volumes that the definition or a container mounts, and
	// ExternalVolumes those that the definition says are not the workspace's.
	Volumes         []string
	ExternalVolumes []string
	// Refused says which mounts cannot be made for a container that is not started yet.
	Refused []string
}

// Needs reads what the workspace's definition needs of a host. An error says that it cannot be read.
func (r *Runtime) Needs(ctx context.Context, folder string, p Progress) (out Needs, err error) {
	dc, err := spec.LoadFromWorkspace(folder)
	if err != nil {
		return out, err
	}
	env := newLocalEnvironment(r.opts.Environ(), r.opts.LocalEnv).values
	sub := SubstitutionContext(dc, folder, env)
	consumer := consumerFolder(dc, sub)
	bind := func(source string) {
		if _, inside := insideFolder(source, folder); filepath.IsAbs(source) && !inside && (consumer == "" || filepath.Base(source) != consumer) {
			out.BindSources = append(out.BindSources, source)
		}
	}
	for _, source := range bindSources(ctx, dc, folder, env) {
		bind(source)
	}
	mounted := func(text string) {
		var parsed dockeropts.MountOpt
		if parsed.Set(text) != nil {
			return
		}
		switch m := parsed.Value()[0]; {
		case m.Type == "volume" && m.Source != "":
			out.Volumes = append(out.Volumes, m.Source)
		case m.Type == "bind":
			bind(m.Source)
			if m.BindOptions != nil && m.BindOptions.CreateMountpoint {
				out.Refused = append(out.Refused, text)
			}
		}
	}
	entries, err := metadata.Substitute(metadata.Collect(nil, nil, dc), func(s string) string { return substitute.Substitute(sub, s) })
	if err != nil {
		return out, err
	}
	for _, raw := range metadata.Merge(dc, entries).DevContainer.Mounts {
		mounted(mountText(raw))
	}
	if dc.Mode() == spec.ModeCompose {
		project, err := dockercompose.LoadProject(ctx, dockercompose.LoadInputs{Spec: dc, Workspace: folder, LocalEnv: env})
		if err != nil {
			return out, err
		}
		for key, v := range project.Volumes {
			name := v.Name
			if name == "" {
				name = project.Name + "_" + key
			}
			if bool(v.External) {
				out.ExternalVolumes = append(out.ExternalVolumes, name)
			} else {
				out.Volumes = append(out.Volumes, name)
			}
		}
		for key, n := range project.Networks {
			if bool(n.External) {
				name := n.Name
				if name == "" {
					name = key
				}
				out.Networks = append(out.Networks, name)
			}
		}
		for name, service := range project.Services {
			for _, v := range service.Volumes {
				if v.Type == "bind" && v.Bind != nil && v.Bind.SELinux != "" {
					out.Refused = append(out.Refused, fmt.Sprintf("%s:%s:%s of service %s", v.Source, v.Target, v.Bind.SELinux, name))
				}
			}
		}
	} else {
		args := runArgValues(dc, sub)
		out.Networks = append(out.Networks, runNetworks(dc, sub)...)
		for _, text := range args.mounts {
			mounted(text)
		}
		for _, text := range args.volumes {
			parts := strings.SplitN(text, ":", 3)
			switch {
			case len(parts) < 2:
				// An anonymous volume goes with its container.
			case filepath.IsAbs(parts[0]):
				bind(parts[0])
				if len(parts) == 3 && slices.ContainsFunc(strings.Split(parts[2], ","), func(o string) bool { return o == "z" || o == "Z" }) {
					out.Refused = append(out.Refused, text)
				}
			default:
				out.Volumes = append(out.Volumes, parts[0])
			}
		}
	}
	// What a feature or an image adds is known only of a container.
	had, err := r.NamedVolumes(ctx, folder, p)
	if err != nil {
		return out, err
	}
	for _, name := range had {
		if !slices.Contains(out.ExternalVolumes, name) {
			out.Volumes = append(out.Volumes, name)
		}
	}
	for _, list := range []*[]string{&out.BindSources, &out.Networks, &out.Volumes, &out.ExternalVolumes, &out.Refused} {
		slices.Sort(*list)
		*list = slices.Compact(*list)
	}
	return out, nil
}

// mountText is one mounts entry as the string that devcontainer-builder serializes it to.
func mountText(raw any) string {
	switch v := raw.(type) {
	case string:
		return v
	case map[string]any:
		kind, _ := v["type"].(string)
		source, _ := v["source"].(string)
		target, _ := v["target"].(string)
		return "type=" + kind + ",src=" + source + ",dst=" + target
	}
	return ""
}

// Missing are the bind sources and networks that this host lacks.
func (r *Runtime) Missing(ctx context.Context, sources, networks []string, p Progress) (noSources, noNetworks []string, err error) {
	for _, source := range sources {
		found, err := r.bindSourceExists(ctx, source, p)
		if err != nil {
			return nil, nil, err
		}
		if !found {
			noSources = append(noSources, source)
		}
	}
	for _, name := range networks {
		switch _, err := r.client.NetworkInspect(ctx, name, network.InspectOptions{}); {
		case dockerclient.IsErrNotFound(err):
			noNetworks = append(noNetworks, name)
		case err != nil:
			return nil, nil, fmt.Errorf("read network %s: %w", name, err)
		}
	}
	return noSources, noNetworks, nil
}

// Other is a container that is none of a workspace and uses something of it.
type Other struct {
	Name string
	// Folder is the workspace folder that it is of, "" for none.
	Folder  string
	Running bool
}

func (r *Runtime) others(ctx context.Context, folder string, args filters.Args, p Progress, uses func(container.MountPoint) bool) ([]Other, error) {
	own, err := r.containerIDs(ctx, folder, p)
	if err != nil {
		return nil, err
	}
	list, err := r.client.ContainerList(ctx, container.ListOptions{All: true, Filters: args})
	if err != nil {
		return nil, err
	}
	var out []Other
	for _, c := range list {
		if slices.Contains(own, c.ID) || slices.Contains(r.opts.Own, c.ID) || !slices.ContainsFunc(c.Mounts, uses) {
			continue
		}
		name := shortID(c.ID)
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		out = append(out, Other{Name: name, Folder: c.Labels[labelLocalFolder], Running: c.State == container.StateRunning || c.State == container.StateRestarting || c.State == container.StatePaused})
	}
	return out, nil
}

// FolderUsers are the running containers that are none of the workspace and mount its folder, a
// part of it or a folder above it. Menagerie's own is none.
func (r *Runtime) FolderUsers(ctx context.Context, folder string, p Progress) ([]Other, error) {
	all, err := r.others(ctx, folder, filters.NewArgs(), p, func(m container.MountPoint) bool {
		return m.Type == mount.TypeBind && (within(m.Source, folder) || within(folder, m.Source))
	})
	return slices.DeleteFunc(all, func(o Other) bool { return !o.Running }), err
}

// VolumeUsers are the containers that are none of the workspace and mount a volume.
func (r *Runtime) VolumeUsers(ctx context.Context, folder, name string, p Progress) ([]Other, error) {
	return r.others(ctx, folder, filters.NewArgs(filters.Arg("volume", name)), p, func(m container.MountPoint) bool {
		return m.Type == mount.TypeVolume && m.Name == name
	})
}

// VolumeLabel names the workspace that a move copied a volume of.
const VolumeLabel = "menagerie.workspace"

// Volume is a named volume of this host.
type Volume struct {
	// Made is when Docker made it, "" when there is none. Another volume of the name has another.
	Made string
	// Of is the workspace that a move copied it of, "" for none.
	Of string
}

// Volume is the volume of a name, nil for none.
func (r *Runtime) Volume(ctx context.Context, name string) (*Volume, error) {
	found, err := r.client.VolumeInspect(ctx, name)
	if dockerclient.IsErrNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read volume %s: %w", name, err)
	}
	return &Volume{Made: found.CreatedAt, Of: found.Labels[VolumeLabel]}, nil
}

// MakeVolume makes a volume for the copy of a workspace's.
func (r *Runtime) MakeVolume(ctx context.Context, name, workspace string) error {
	if _, err := r.client.VolumeCreate(ctx, volume.CreateOptions{Name: name, Labels: map[string]string{VolumeLabel: workspace}}); err != nil {
		return fmt.Errorf("create volume %s: %w", name, err)
	}
	return nil
}

// RemoveVolume removes the volume that Docker made then. One that is gone is removed, and why is not
// "", with nothing changed, for one that stays: a container uses it, or it is another of the name.
func (r *Runtime) RemoveVolume(ctx context.Context, name, made string) (why string, err error) {
	is, err := r.Volume(ctx, name)
	if err != nil || is == nil {
		return "", err
	}
	if is.Made != made {
		return "which somebody has made since", nil
	}
	users, err := r.client.ContainerList(ctx, container.ListOptions{All: true, Filters: filters.NewArgs(filters.Arg("volume", name))})
	if err != nil {
		return "", err
	}
	if len(users) > 0 {
		return "which a container uses", nil
	}
	if err := r.client.VolumeRemove(ctx, name, false); err != nil && !dockerclient.IsErrNotFound(err) {
		return "", fmt.Errorf("remove volume %s: %w", name, err)
	}
	return "", nil
}

// BuildImage builds the image of the definition in a folder that is no workspace, or pulls the one
// that it names, without running anything of it. It leaves what the build cached, and no image.
func (r *Runtime) BuildImage(ctx context.Context, folder string, p Progress) error {
	b, err := r.begin(folder, p, false)
	if err != nil {
		return err
	}
	if err := b.reaches(ctx); err != nil {
		return err
	}
	if b.lock, err = featureLockfile(b.dc); err != nil {
		return err
	}
	b.auth = r.credentials(ctx)
	if b.dc.Mode() == spec.ModeCompose {
		err = b.buildCompose(ctx)
	} else {
		err = b.buildSingle(ctx)
	}
	if err != nil {
		return err
	}
	if !b.imageBuilt {
		return r.pull(ctx, b.image, b.auth, p)
	}
	if _, err := r.client.ImageRemove(ctx, b.image, image.RemoveOptions{}); err != nil && !dockerclient.IsErrNotFound(err) {
		fmt.Fprintf(p.Log(""), "image %s of the test build could not be removed: %v\n", b.image, err)
	}
	return nil
}

// pull gets an image that a definition names, for this host's architecture, unless it is there.
func (r *Runtime) pull(ctx context.Context, name string, auth RegistryAuth, p Progress) error {
	if name == "" {
		return nil
	}
	if _, err := r.client.ImageInspect(ctx, name); err == nil {
		return nil
	} else if !dockerclient.IsErrNotFound(err) {
		return fmt.Errorf("read image %s: %w", name, err)
	}
	if err := p.Phase("build"); err != nil {
		return err
	}
	options := image.PullOptions{}
	if a, ok := auth.(interface{ EngineAuth(string) (string, error) }); ok {
		var err error
		if options.RegistryAuth, err = a.EngineAuth(name); err != nil {
			return err
		}
	}
	fmt.Fprintf(p.Log(""), "pulling image %s\n", name)
	said, err := r.client.ImagePull(ctx, name, options)
	if err != nil {
		return fmt.Errorf("pull image %s: %w", name, err)
	}
	defer said.Close()
	if err := jsonmessage.DisplayJSONMessagesStream(said, io.Discard, 0, false, nil); err != nil {
		return fmt.Errorf("pull image %s: %w", name, err)
	}
	return nil
}
