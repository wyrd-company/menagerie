// ---
// relationships:
//   implements: [workspace-api, controller-and-agents]
// ---

package agent

import (
	"context"
	"errors"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/registrycreds"
	"github.com/wyrd-company/menagerie/backend/internal/throwaway"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// Operation checks a start-job against the host and returns the runner of its
// job, which works from the command's assignment and parameters. It runs before
// the workspace's job slot is acquired and must not change any state. A refusal
// is an *agentprotocol.Error with a kind of the workspace API.
type Operation func(ctx context.Context, command agentprotocol.StartJob) (jobs.Runner, error)

// Operations maps an operation's name to its Operation.
type Operations map[string]Operation

// ContainerRuntime runs container operations on a workspace folder.
// *devcontainer.Runtime satisfies it.
type ContainerRuntime interface {
	Start(ctx context.Context, folder string, p devcontainer.Progress) error
	Stop(ctx context.Context, folder string, p devcontainer.Progress) error
	Rebuild(ctx context.Context, folder string, p devcontainer.Progress) error
}

// ContainerOperations returns start, stop and rebuild for workspaces under
// root. Each requires an existing workspace folder. runtime is that of a job, which
// works from the assignment of its command.
func ContainerOperations(root *workspace.Root, runtime func(agentprotocol.Assignment) ContainerRuntime) Operations {
	op := func(do func(ContainerRuntime, context.Context, string, devcontainer.Progress) error) Operation {
		return func(_ context.Context, command agentprotocol.StartJob) (jobs.Runner, error) {
			folder, err := ExistingFolder(root, command.Assignment.Workspace)
			if err != nil {
				return nil, err
			}
			return func(ctx context.Context, run *jobs.Run) error {
				return ContainerFailure(do(runtime(command.Assignment), ctx, folder, run))
			}, nil
		}
	}
	return Operations{
		agentprotocol.OperationStart:   op(ContainerRuntime.Start),
		agentprotocol.OperationStop:    op(ContainerRuntime.Stop),
		agentprotocol.OperationRebuild: op(ContainerRuntime.Rebuild),
	}
}

// The kinds that refuse a request for a workspace by its name.
const (
	KindInvalidWorkspaceName = "invalid-workspace-name"
	KindWorkspaceNotFound    = "workspace-not-found"
)

// ExistingFolder resolves a workspace's folder. A refusal is an
// *agentprotocol.Error that names why the request cannot have it.
func ExistingFolder(root *workspace.Root, name string) (string, error) {
	folder, err := root.Folder(name)
	switch {
	case errors.Is(err, workspace.ErrInvalidName):
		return "", &agentprotocol.Error{Kind: KindInvalidWorkspaceName, Message: err.Error()}
	case errors.Is(err, workspace.ErrNotFound):
		return "", &agentprotocol.Error{Kind: KindWorkspaceNotFound, Message: err.Error()}
	}
	return folder, err
}

// Job error kinds of the container operations.
const (
	KindInitializeCommandFailed        = "initialize-command-failed"
	KindRegistryCredentialsUnavailable = "registry-credentials-unavailable"
	KindRunnerImageUnavailable         = "runner-image-unavailable"
	KindHostPrerequisitesMissing       = "host-prerequisites-missing"
)

// ContainerFailure names the job error kind of a container operation
// failure: registry-credentials-unavailable, runner-image-unavailable,
// initialize-command-failed, host-prerequisites-missing, or the default
// operation-failed.
func ContainerFailure(err error) error {
	var credErr *registrycreds.Error
	if errors.As(err, &credErr) {
		return &jobs.Failure{Kind: KindRegistryCredentialsUnavailable, Err: err}
	}
	var imageErr *throwaway.ImageError
	if errors.As(err, &imageErr) {
		return &jobs.Failure{Kind: KindRunnerImageUnavailable, Err: err}
	}
	var initErr *devcontainer.InitializeError
	if errors.As(err, &initErr) {
		return &jobs.Failure{Kind: KindInitializeCommandFailed, Err: err}
	}
	var unusable *workspace.Unusable
	if errors.As(err, &unusable) {
		return &jobs.Failure{Kind: workspace.KindUnusable, Err: err}
	}
	var missing *devcontainer.HostPrerequisitesError
	if errors.As(err, &missing) {
		return &jobs.Failure{Kind: KindHostPrerequisitesMissing, Err: err}
	}
	return err
}
