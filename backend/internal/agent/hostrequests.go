package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/wyrd-company/wyrwood/operator"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/backups"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/gitcreds"
	"github.com/wyrd-company/menagerie/backend/internal/t3code"
	"github.com/wyrd-company/menagerie/backend/internal/templatecheck"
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
	Templates   templatecheck.Checks
	Backups     *backups.Repositories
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
	out = agentprotocol.PairingTokenResult{Token: token.Token, ExpiresAt: expires}
	if token.URL != "" {
		out.URL = &token.URL
	}
	return out, nil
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
	a.looks.again()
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
	ctx, cancel := context.WithTimeout(ctx, agentsession.BackupCheckWait+agentsession.AgentCheckGrace)
	defer cancel()
	err := a.opts.HostRequests.Backups.Check(ctx, agentprotocol.BackupRepository{URL: p.URL, Credential: p.Credential})
	var failed *backups.CheckError
	if errors.As(err, &failed) {
		err = &agentprotocol.Error{Kind: "backup-repository-check-failed", Check: failed.Check, Message: failed.Message}
	}
	return result, err
}

// checkJobCredentials asks once for the explicit credentials this command uses. An
// unsuccessful key listing leaves the job to report the result of using its key.
func (a *Agent) checkJobCredentials(ctx context.Context, job agentprotocol.StartJob) error {
	var template, backup *agentprotocol.Credential
	switch job.Operation {
	case agentprotocol.OperationCreate:
		if job.Assignment.Template != nil {
			template = job.Assignment.Template.Credential
		}
		if job.Assignment.BackupRepository != nil {
			backup = job.Assignment.BackupRepository.Credential
		}
	case agentprotocol.OperationUpgrade, agentprotocol.OperationChangeAnswers:
		if job.Assignment.Template != nil {
			template = job.Assignment.Template.Credential
		}
	case agentprotocol.OperationMoveBackup:
		if p, ok := job.Parameters.(agentprotocol.MoveBackupParameters); ok {
			backup = p.Destination.Credential
		}
	case agentprotocol.OperationCommit, agentprotocol.OperationApplyBranch:
		if job.Assignment.BackupRepository != nil {
			backup = job.Assignment.BackupRepository.Credential
		}
	}
	tpl, repo := gitcreds.Assigned(template), gitcreds.Assigned(backup)
	if tpl.IsZero() && repo.IsZero() {
		return nil
	}
	source := a.opts.HostRequests.Credentials
	var choices agentprotocol.CredentialsResult
	if tpl.Key != "" || repo.Key != "" {
		choices = gitcreds.Choices(ctx, source)
	} else {
		choices.GitHubApps = gitcreds.AppChoices(source)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if gitcreds.Lacks(choices, tpl) {
		return missingCredential("template", gitcreds.Phrase(tpl))
	}
	if gitcreds.Lacks(choices, repo) {
		return missingCredential("backup repository", gitcreds.Phrase(repo))
	}
	return nil
}

func missingCredential(use, phrase string) error {
	return &agentprotocol.Error{Kind: "host-lacks-credential", Message: fmt.Sprintf("this host does not offer the %s's credential (%s)", use, strings.TrimPrefix(phrase, " with "))}
}
