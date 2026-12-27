package controller

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/gitcreds"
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
	ctx, cancel := context.WithTimeout(ctx, agentsession.TemplateCheckWait)
	defer cancel()
	out, err := checkCall(ctx, s, agentprotocol.ReadTemplateAddress{Address: address})
	if err != nil {
		return nil, err
	}
	return &templates.Address{Source: out.Source, Reference: out.Ref, Base: out.Base, URL: out.URL}, nil
}

// SelectTemplateHost selects a single session for all the repository reads of a check.
func (c *Controller) SelectTemplateHost(ctx context.Context, credential store.Credential, workspaces []string, registration bool) (templates.RepositoryChecks, error) {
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
	ctx, cancel := context.WithTimeout(ctx, agentsession.BackupCheckWait)
	defer cancel()
	_, err = checkCall(ctx, s, agentprotocol.CheckBackupRepository{URL: repo.URL, Credential: wireCredential(repo.Credential)})
	return err
}

func wireCredential(c store.Credential) *agentprotocol.Credential {
	if c.IsZero() {
		return nil
	}
	return &agentprotocol.Credential{GitHubApp: c.App, SSHKey: c.Key}
}

func unavailableHost(credential store.Credential) error {
	message := "no connected host can run this check"
	if !credential.IsZero() {
		message = "no connected host offers " + strings.TrimPrefix(gitcreds.Phrase(credential), " with ")
	}
	return &agentprotocol.Error{Kind: "host-unavailable", Message: message}
}

// Credentials reads what the host offers now and records the last answer it gave.
func (c *Controller) Credentials(ctx context.Context, host string) (agentprotocol.CredentialsResult, error) {
	s, ok := c.sessions.Session(host)
	if !ok {
		return agentprotocol.CredentialsResult{}, ErrOffline
	}
	return c.readCredentials(ctx, s)
}

func (c *Controller) readCredentials(ctx context.Context, s *agentsession.Session) (agentprotocol.CredentialsResult, error) {
	out, err := agentsession.Call(ctx, s, agentprotocol.Credentials{})
	if errors.Is(err, agentsession.ErrEnded) {
		return out, ErrOffline
	}
	if err == nil {
		c.credentialsMu.Lock()
		current, connected := c.sessions.Session(s.Host())
		if !connected || current == s {
			c.lastCredentials[s.Host()] = out
		}
		c.credentialsMu.Unlock()
	}
	return out, err
}

// LastCredentials returns the last answer from a host, including while it is away.
func (c *Controller) LastCredentials(host string) (agentprotocol.CredentialsResult, bool) {
	c.credentialsMu.Lock()
	defer c.credentialsMu.Unlock()
	out, ok := c.lastCredentials[host]
	out.GitHubApps = slices.Clone(out.GitHubApps)
	out.SSHKeys = slices.Clone(out.SSHKeys)
	if out.SSHAgent != nil {
		reason := *out.SSHAgent
		out.SSHAgent = &reason
	}
	return out, ok
}

type credentialRoundKey struct{}

// CredentialRound uses one round of live answers for a scheduled batch of checks.
func (c *Controller) CredentialRound(ctx context.Context) context.Context {
	return context.WithValue(ctx, credentialRoundKey{}, c.credentialOffers(ctx))
}

func (c *Controller) credentialOffers(ctx context.Context) map[*agentsession.Session]agentprotocol.CredentialsResult {
	ctx, cancel := context.WithTimeout(ctx, agentsession.CredentialSelectionWait)
	defer cancel()
	offers := map[*agentsession.Session]agentprotocol.CredentialsResult{}
	var mu sync.Mutex
	var reads sync.WaitGroup
	for _, host := range c.Hosts() {
		s, ok := c.sessions.Session(host)
		if !ok {
			continue
		}
		reads.Go(func() {
			out, err := c.readCredentials(ctx, s)
			if err == nil {
				mu.Lock()
				offers[s] = out
				mu.Unlock()
			}
		})
	}
	reads.Wait()
	return offers
}

func (c *Controller) checkingHost(ctx context.Context, credential store.Credential, workspaces []string) (*agentsession.Session, error) {
	var offers map[*agentsession.Session]agentprotocol.CredentialsResult
	if !credential.IsZero() {
		var batched bool
		offers, batched = ctx.Value(credentialRoundKey{}).(map[*agentsession.Session]agentprotocol.CredentialsResult)
		if !batched {
			offers = c.credentialOffers(ctx)
		}
	}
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
			offered := offers[session]
			if slices.ContainsFunc(offered.GitHubApps, func(app agentprotocol.GitHubAppChoice) bool {
				return credential.App != "" && strings.EqualFold(app.Name, credential.App)
			}) || slices.ContainsFunc(offered.SSHKeys, func(key agentprotocol.SSHKeyChoice) bool {
				return credential.Key != "" && key.PublicKey == credential.Key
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
	return nil, unavailableHost(credential)
}

func checkCall[R agentprotocol.Result](ctx context.Context, session *agentsession.Session, p agentprotocol.ParamsFor[R]) (R, error) {
	result, err := agentsession.Call(ctx, session, p)
	if errors.Is(err, agentsession.ErrEnded) {
		return result, unavailableHost(store.Credential{})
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
	p := agentprotocol.CheckTemplate{Address: address, Ref: ref, Registration: c.registration && ref == nil}
	if credential != nil {
		p.Credential = &agentprotocol.Credential{GitHubApp: credential.GitHubApp, SSHKey: credential.SSHKey}
	}
	ctx, cancel := context.WithTimeout(ctx, agentsession.TemplateCheckWait)
	defer cancel()
	return checkCall(ctx, c.session, p)
}
