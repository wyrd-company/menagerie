package controller

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/registry"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/templates"
)

// PairingToken asks the workspace's host to mint a token once.
func (c *Controller) PairingToken(ctx context.Context, name string) (agentprotocol.PairingTokenResult, error) {
	host, err := c.workspaceHost(ctx, name)
	if err != nil {
		return agentprotocol.PairingTokenResult{}, err
	}
	return Ask(ctx, c, host, agentprotocol.PairingToken{Workspace: name})
}

// Hosts returns the names of connected hosts in name order.
func (c *Controller) Hosts() []string { return c.sessions.Hosts() }

// WorkspaceHost gives the host that holds a workspace.
func (c *Controller) WorkspaceHost(ctx context.Context, name string) (string, error) {
	return c.workspaceHost(ctx, name)
}

// ReadAddress asks the first connected host to parse an address without contacting Git.
func (c *Controller) ReadAddress(ctx context.Context, address string) (*templates.Address, error) {
	s, err := c.checkingHost(ctx, store.Credential{}, nil)
	if err != nil {
		return nil, err
	}
	out, err := checkCall(ctx, s, agentprotocol.ReadTemplateAddress{Address: address})
	if err != nil {
		return nil, err
	}
	return &templates.Address{Source: out.Source, Reference: out.Ref, Base: out.Base, URL: out.URL}, nil
}

// SelectTemplateHost selects a single session for all the repository reads of a check.
func (c *Controller) SelectTemplateHost(ctx context.Context, credential store.Credential, workspaces []string, registration bool) (registry.RepositoryChecks, error) {
	s, err := c.checkingHost(ctx, credential, workspaces)
	if err != nil {
		return nil, err
	}
	return templateChecks{session: s, registration: registration}, nil
}

// CheckBackupRepository asks the selected host to check repository access.
func (c *Controller) CheckBackupRepository(ctx context.Context, repo store.BackupRepository) error {
	s, err := c.checkingHost(ctx, repo.Credential, repo.Workspaces)
	if err != nil {
		return err
	}
	_, err = checkCall(ctx, s, agentprotocol.CheckBackupRepository{URL: repo.URL, Credential: wireCredential(repo.Credential)})
	return err
}

func wireCredential(c store.Credential) *agentprotocol.Credential {
	if c.IsZero() {
		return nil
	}
	return &agentprotocol.Credential{GitHubApp: c.App, SSHKey: c.Key}
}

func unavailableHost() error {
	return &agentprotocol.Error{Kind: "host-unavailable", Message: "no connected host can run this check"}
}

func (c *Controller) checkingHost(ctx context.Context, credential store.Credential, workspaces []string) (*agentsession.Session, error) {
	preferred := map[string]bool{}
	if credential.IsZero() {
		for _, workspace := range workspaces {
			host, err := c.workspaceHost(ctx, workspace)
			if err != nil {
				return nil, err
			}
			preferred[host] = true
		}
	}
	var first *agentsession.Session
	for _, host := range c.Hosts() {
		session, ok := c.sessions.Session(host)
		if !ok {
			continue
		}
		if !credential.IsZero() {
			if slices.ContainsFunc(session.Hello().Host.Credentials, func(offered agentprotocol.Credential) bool {
				return credential.App != "" && strings.EqualFold(offered.GitHubApp, credential.App) ||
					credential.Key != "" && offered.SSHKey == credential.Key
			}) {
				return session, nil
			}
			continue
		}
		if preferred[host] {
			return session, nil
		}
		if first == nil {
			first = session
		}
	}
	if first != nil {
		return first, nil
	}
	return nil, unavailableHost()
}

func checkCall[R agentprotocol.Result](ctx context.Context, session *agentsession.Session, p agentprotocol.ParamsFor[R]) (R, error) {
	result, err := agentsession.Call(ctx, session, p)
	if errors.Is(err, agentsession.ErrEnded) {
		return result, unavailableHost()
	}
	return result, err
}

type templateChecks struct {
	session      *agentsession.Session
	registration bool
}

func (c templateChecks) ListVersions(ctx context.Context, address string, credential *templates.Credential) (*templates.Versions, error) {
	out, err := c.check(ctx, address, credential, nil)
	if err != nil {
		return nil, err
	}
	versions := make([]templates.Version, 0, len(out.Versions))
	for _, v := range out.Versions {
		versions = append(versions, templates.Version(v))
	}
	return &templates.Versions{Source: out.Source, Versions: versions}, nil
}

func (c templateChecks) Check(ctx context.Context, address, ref string, credential *templates.Credential) (*templates.Checked, error) {
	out, err := c.check(ctx, address, credential, &ref)
	if err != nil {
		return nil, err
	}
	if out.Check == nil {
		return nil, &templates.UnavailableError{Err: errors.New("agent reply has no version check")}
	}
	return &templates.Checked{Source: out.Source, Commit: out.Check.Commit, Definition: out.Check.Definition, Descends: out.Check.Descends}, nil
}

func (c templateChecks) check(ctx context.Context, address string, credential *templates.Credential, ref *string) (agentprotocol.CheckTemplateResult, error) {
	p := agentprotocol.CheckTemplate{Address: address, Ref: ref, Registration: c.registration}
	if credential != nil {
		p.Credential = &agentprotocol.Credential{GitHubApp: credential.GitHubApp, SSHKey: credential.SSHKey}
	}
	return checkCall(ctx, c.session, p)
}
