package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/gitcreds"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/templates"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// PairingToken asks the workspace's host to mint a token once.
func (c *Controller) PairingToken(ctx context.Context, name string) (agentprotocol.PairingTokenResult, error) {
	host, err := c.WorkspaceHost(ctx, name)
	if err != nil {
		return agentprotocol.PairingTokenResult{}, err
	}
	return Ask(ctx, c, host, agentprotocol.PairingToken{Workspace: name})
}

// Hosts returns the names of connected hosts in name order.
func (c *Controller) Hosts() []string { return c.sessions.Hosts() }

// WorkspaceHost gives the host that has a workspace. A name that none has is of one that
// is to be created: on the only host, while there is one. workspace.ErrNotFound means
// that there are several, so that a create has to name one.
func (c *Controller) WorkspaceHost(ctx context.Context, name string) (host string, err error) {
	found, err := c.looks(name)
	if err != nil {
		return "", err
	}
	defer found()
	err = c.opts.Data.Update(ctx, func(tx *store.Tx) error {
		if host, err = tx.Host(name); err != nil || host != "" {
			return err
		}
		hosts, err := tx.Hosts()
		if err != nil {
			return err
		}
		if len(hosts) != 1 {
			return fmt.Errorf("%w: %s", workspace.ErrNotFound, name)
		}
		host = hosts[0]
		return nil
	})
	return host, err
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
	_, err = checkCall(ctx, s, agentprotocol.CheckBackupRepository{URL: repo.URL, Credential: credential(repo.Credential)})
	return err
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
	out, err := c.readCredentials(ctx, s)
	if ctx.Err() == nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrOffline)) {
		err = credentialsUnanswered(host)
	}
	return out, err
}

// Allow the reply time to cross the session after SSH key listing ends.
const credentialReplyWait = gitcreds.DefaultListWait + time.Second

func (c *Controller) readCredentials(ctx context.Context, s *agentsession.Session) (agentprotocol.CredentialsResult, error) {
	ctx, cancel := context.WithTimeout(ctx, credentialReplyWait)
	defer cancel()
	out, err := agentsession.Call(ctx, s, agentprotocol.Credentials{})
	if errors.Is(err, agentsession.ErrEnded) {
		return out, ErrOffline
	}
	if err == nil {
		c.credentialsMu.Lock()
		current, connected := c.sessions.Session(s.Host())
		if !connected || current == s {
			c.lastCredentials[s.Host()] = heardCredentials{s.Key(), out}
		}
		c.credentialsMu.Unlock()
	}
	return out, err
}

// heardCredentials is a host's last answer, with the key of the agent that gave it.
type heardCredentials struct {
	key string
	agentprotocol.CredentialsResult
}

// LastCredentials returns the last answer of the agent that has this key of a host, including
// while it is away. Those of another key are of another agent.
func (c *Controller) LastCredentials(host, key string) (agentprotocol.CredentialsResult, bool) {
	c.credentialsMu.Lock()
	defer c.credentialsMu.Unlock()
	last, ok := c.lastCredentials[host]
	if !ok || last.key != key {
		return agentprotocol.CredentialsResult{}, false
	}
	out := last.CredentialsResult
	out.GitHubApps = slices.Clone(out.GitHubApps)
	out.SSHKeys = slices.Clone(out.SSHKeys)
	if out.SSHAgent != nil {
		reason := *out.SSHAgent
		out.SSHAgent = &reason
	}
	return out, true
}

type credentialRoundKey struct{}

type credentialOffer struct {
	host    string
	session *agentsession.Session
	ready   chan struct{}
	keys    []agentprotocol.SSHKeyChoice
	refusal *agentprotocol.Error
}

// CredentialRound starts one concurrent discovery for a scheduled batch of
// SSH checks and logs each host that could not list keys once.
func (c *Controller) CredentialRound(ctx context.Context, logf func(string, ...any)) context.Context {
	return context.WithValue(ctx, credentialRoundKey{}, c.credentialOffers(ctx, logf))
}

func credentialsUnanswered(host string) *agentprotocol.Error {
	return &agentprotocol.Error{Kind: "host-unavailable", Message: fmt.Sprintf("host %s did not say in time which credentials it offers; try again", host)}
}

func (c *Controller) credentialOffers(ctx context.Context, logf func(string, ...any)) []*credentialOffer {
	var offers []*credentialOffer
	for _, host := range c.Hosts() {
		s, _ := c.sessions.Session(host)
		offer := &credentialOffer{host: host, session: s, ready: make(chan struct{})}
		offers = append(offers, offer)
		go func() {
			defer close(offer.ready)
			if s == nil {
				offer.refusal = credentialsUnanswered(host)
			} else {
				out, err := c.readCredentials(ctx, s)
				offer.keys = out.SSHKeys
				switch {
				case err != nil:
					offer.refusal = credentialsUnanswered(host)
				case out.SSHAgent != nil:
					offer.refusal = &agentprotocol.Error{Kind: "host-unavailable", Message: fmt.Sprintf("host %s listed no SSH keys: %s; try again", host, *out.SSHAgent)}
				}
			}
			if offer.refusal != nil && ctx.Err() == nil && logf != nil {
				logf("menagerie: %s", offer.refusal.Message)
			}
		}()
	}
	return offers
}

func (c *Controller) sshHost(ctx context.Context, credential store.Credential) (*agentsession.Session, error) {
	offers, batched := ctx.Value(credentialRoundKey{}).([]*credentialOffer)
	if !batched {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		offers = c.credentialOffers(ctx, nil)
	}
	var unanswered *agentprotocol.Error
	for _, offer := range offers {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-offer.ready:
		}
		session, _ := c.sessions.Session(offer.host)
		if offer.refusal != nil || session != offer.session {
			if unanswered == nil {
				unanswered = offer.refusal
				if unanswered == nil {
					unanswered = credentialsUnanswered(offer.host)
				}
			}
			continue
		}
		if slices.ContainsFunc(offer.keys, func(key agentprotocol.SSHKeyChoice) bool { return key.PublicKey == credential.Key }) {
			return session, nil
		}
	}
	if unanswered != nil {
		return nil, unanswered
	}
	return nil, unavailableHost(credential)
}

func (c *Controller) checkingHost(ctx context.Context, credential store.Credential, workspaces []string) (*agentsession.Session, error) {
	if credential.Key != "" {
		return c.sshHost(ctx, credential)
	}
	preferred := map[string]bool{}
	if credential.IsZero() {
		for _, workspace := range workspaces {
			host, err := c.WorkspaceHost(ctx, workspace)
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
		if credential.App != "" {
			if slices.ContainsFunc(session.Hello().Host.Credentials, func(offered agentprotocol.Credential) bool {
				return strings.EqualFold(offered.GitHubApp, credential.App)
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
	store.Rely(ctx, session.Host(), session.Key())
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
