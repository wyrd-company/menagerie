package agent

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/wyrd-company/wyrwood/operator"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/backuprepos"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/gitcreds"
	"github.com/wyrd-company/menagerie/backend/internal/registry"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/t3code"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// PolicySource reads the current grant of Menagerie's operator key at Wyrwood and the
// policies it covers.
type PolicySource interface {
	Policies(context.Context) (operator.Grant, []operator.Policy, error)
}

// HostRequests supplies dependencies for requests that do not start jobs.
type HostRequests struct {
	Root   *workspace.Root
	Status interface {
		Status(context.Context, string) (devcontainer.Status, error)
	}
	PairingTokens interface {
		Mint(context.Context, string) (t3code.PairingToken, error)
	}
	Policies    PolicySource
	Credentials gitcreds.ChoiceSource
	Templates   registry.AgentChecks
	Backups     *backuprepos.Registry
}

func (a *Agent) pairingToken(ctx context.Context, _ *agentsession.Session, p agentprotocol.PairingToken) (agentprotocol.PairingTokenResult, error) {
	return a.opts.HostRequests.mintWorkspaceToken(ctx, p.Workspace)
}

// mintWorkspaceToken gets a token once from the workspace's running container.
func (h HostRequests) mintWorkspaceToken(ctx context.Context, name string) (agentprotocol.PairingTokenResult, error) {
	var out agentprotocol.PairingTokenResult
	folder, err := h.Root.Folder(name)
	switch {
	case errors.Is(err, workspace.ErrInvalidName):
		return out, &agentprotocol.Error{Kind: "invalid-workspace-name", Message: err.Error()}
	case errors.Is(err, workspace.ErrNotFound):
		return out, &agentprotocol.Error{Kind: "workspace-not-found", Message: err.Error()}
	case err != nil:
		return out, err
	case h.PairingTokens == nil:
		return out, &agentprotocol.Error{Kind: "not-found", Message: "this service mints no pairing tokens"}
	}
	status, err := h.Status.Status(ctx, folder)
	if err != nil {
		return out, &agentprotocol.Error{Kind: "docker-unavailable", Message: err.Error()}
	}
	if status.State != devcontainer.StateRunning {
		return out, &agentprotocol.Error{Kind: "workspace-not-running", Message: t3code.ErrNotRunning.Error()}
	}
	token, err := h.PairingTokens.Mint(ctx, status.ContainerID)
	if err != nil {
		message := err.Error()
		if token.Token != "" {
			message = strings.ReplaceAll(message, token.Token, "[redacted]")
		}
		kind := "docker-unavailable"
		switch {
		case errors.Is(err, t3code.ErrNotRunning):
			kind = "workspace-not-running"
		case errors.Is(err, t3code.ErrNotInstalled):
			kind = "t3-code-not-installed"
		case errors.Is(err, t3code.ErrFailed):
			kind = "pairing-token-failed"
		}
		return out, &agentprotocol.Error{Kind: kind, Message: message}
	}
	expires, err := time.Parse(time.RFC3339Nano, token.ExpiresAt)
	if err != nil || token.Token == "" {
		return out, &agentprotocol.Error{Kind: "pairing-token-failed", Message: t3code.ErrFailed.Error()}
	}
	return agentprotocol.PairingTokenResult{Token: token.Token, ExpiresAt: expires}, nil
}

func (a *Agent) policies(ctx context.Context, _ *agentsession.Session, _ agentprotocol.Policies) (agentprotocol.PoliciesResult, error) {
	var out agentprotocol.PoliciesResult
	if a.opts.HostRequests.Policies == nil {
		return out, nil
	}
	grant, policies, err := a.opts.HostRequests.Policies.Policies(ctx)
	if err != nil {
		return out, &agentprotocol.Error{Kind: "wyrwood-unavailable", Message: err.Error()}
	}
	out.Grant = &agentprotocol.Grant{Agents: grant.Agents, Policies: grant.Policies}
	for _, action := range grant.Actions {
		out.Grant.Actions = append(out.Grant.Actions, string(action))
	}
	for _, p := range policies {
		out.Policies = append(out.Policies, agentprotocol.Policy{Name: p.Name, ValueNames: p.ValueNames})
	}
	return out, nil
}

func (a *Agent) credentials(ctx context.Context, _ *agentsession.Session, _ agentprotocol.Credentials) (agentprotocol.CredentialsResult, error) {
	return gitcreds.Choices(ctx, a.opts.HostRequests.Credentials), nil
}

func (a *Agent) readTemplateAddress(ctx context.Context, _ *agentsession.Session, p agentprotocol.ReadTemplateAddress) (agentprotocol.ReadTemplateAddressResult, error) {
	return a.opts.HostRequests.Templates.ReadAddress(ctx, p)
}

func (a *Agent) checkTemplate(ctx context.Context, _ *agentsession.Session, p agentprotocol.CheckTemplate) (agentprotocol.CheckTemplateResult, error) {
	return a.opts.HostRequests.Templates.CheckTemplate(ctx, p)
}

func (a *Agent) checkBackupRepository(ctx context.Context, _ *agentsession.Session, p agentprotocol.CheckBackupRepository) (agentprotocol.CheckBackupRepositoryResult, error) {
	var result agentprotocol.CheckBackupRepositoryResult
	var credential store.Credential
	if p.Credential != nil {
		credential = store.Credential{App: p.Credential.GitHubApp, Key: p.Credential.SSHKey}
	}
	ctx, cancel := context.WithTimeout(ctx, agentsession.BackupCheckWait+agentsession.AgentCheckGrace)
	defer cancel()
	err := a.opts.HostRequests.Backups.Check(ctx, store.BackupRepository{URL: p.URL, Credential: credential})
	var failed *backuprepos.CheckError
	if errors.As(err, &failed) {
		err = &agentprotocol.Error{Kind: "backup-repository-check-failed", Check: failed.Check, Message: failed.Message}
	}
	return result, err
}
