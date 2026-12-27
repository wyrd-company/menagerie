// ---
// relationships:
//   implements: controller-and-agents
//   references: docker-access
// ---

package devcontainer

import (
	"context"
	"time"

	"github.com/docker/docker/api/types/events"
	"github.com/docker/docker/api/types/filters"
)

// folderLabel names the workspace folder of a devcontainer.
const folderLabel = "devcontainer.local_folder"

// watchPause is the time between two connections to Docker Engine's events.
const watchPause = time.Second

// Watch calls changed with the workspace folder of a devcontainer whose state may have
// changed, as Docker Engine tells it. It calls it with "" when any may have: when the
// events are lost, because Docker Engine went away, and when they come again. It
// returns when ctx ends.
func (r *Runtime) Watch(ctx context.Context, changed func(folder string)) {
	for ctx.Err() == nil {
		r.watch(ctx, changed)
		select {
		case <-time.After(watchPause):
		case <-ctx.Done():
		}
	}
}

// watch follows one connection until it breaks.
func (r *Runtime) watch(ctx context.Context, changed func(folder string)) {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	if _, err := r.client.Ping(ctx); err != nil {
		return
	}
	happened, failed := r.client.Events(ctx, events.ListOptions{Filters: filters.NewArgs(
		filters.Arg("type", string(events.ContainerEventType)), filters.Arg("label", folderLabel))})
	// The events are followed by now, so a look sees what they do not tell.
	changed("")
	for {
		select {
		case event := <-happened:
			switch event.Action {
			case events.ActionCreate, events.ActionStart, events.ActionDie, events.ActionStop, events.ActionDestroy, events.ActionPause, events.ActionUnPause, events.ActionRename:
				changed(event.Actor.Attributes[folderLabel])
			}
		case <-failed:
			if ctx.Err() == nil {
				changed("")
			}
			return
		}
	}
}

// HostName is the name that Docker Engine gives its host.
func (r *Runtime) HostName(ctx context.Context) (string, error) {
	info, err := r.client.Info(ctx)
	return info.Name, err
}
