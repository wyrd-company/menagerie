package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/gitcreds"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/templates"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// PairingToken asks the workspace's host to mint a token once. A host whose offer waits is not
// asked, as for a job.
func (c *Controller) PairingToken(ctx context.Context, name string) (agentprotocol.PairingTokenResult, error) {
	host, err := c.WorkspaceHost(ctx, name)
	if err != nil {
		return agentprotocol.PairingTokenResult{}, err
	}
	if p := c.on(host); p != nil && !p.hasJoined() {
		return agentprotocol.PairingTokenResult{}, waits(host)
	}
	return Ask(ctx, c, host, agentprotocol.PairingToken{Workspace: name})
}

// Hosts returns the names of connected hosts in name order.
func (c *Controller) Hosts() []string { return c.sessions.Hosts() }

// WorkspaceHost gives the host that has a workspace. A name that none has is one for the only
// host to say what it has of it, while there is one. With several it is workspace.ErrNotFound.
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
func (c *Controller) Credentials(ctx context.Context, host string) (HostReply[agentprotocol.CredentialsResult], error) {
	s, ok := c.sessions.Session(host)
	if !ok {
		return HostReply[agentprotocol.CredentialsResult]{}, ErrOffline
	}
	out, err := c.readCredentials(ctx, s)
	if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		err = credentialsUnanswered(host)
	}
	return HostReply[agentprotocol.CredentialsResult]{Result: out, session: s}, err
}

// Allow the reply time to cross the session after SSH key listing ends.
const credentialReplyWait = gitcreds.DefaultListWait + time.Second

func (c *Controller) readCredentials(ctx context.Context, s *agentsession.Session) (agentprotocol.CredentialsResult, error) {
	ctx, cancel := context.WithTimeout(ctx, credentialReplyWait)
	defer cancel()
	out, err := agentsession.Call(ctx, s, agentprotocol.Credentials{})
	if errors.Is(err, agentsession.ErrEnded) || s.Over() {
		return agentprotocol.CredentialsResult{}, ErrOffline
	}
	if err == nil {
		c.offers(s, out)
	}
	return out, err
}

// offers takes what a host answered as its last answer. What a session that has ended still
// brings is not: another agent can have the host by now, or nobody.
func (c *Controller) offers(s *agentsession.Session, out agentprotocol.CredentialsResult) {
	c.credentialsMu.Lock()
	defer c.credentialsMu.Unlock()
	if !s.Over() {
		c.lastCredentials[s.Host()] = out
	}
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

// UnusableOn names hosts whose last credential answer establishes that they lack it.
func (c *Controller) UnusableOn(credential store.Credential) []string {
	out := []string{}
	if credential.IsZero() {
		return out
	}
	c.enrollment.mu.Lock()
	defer c.enrollment.mu.Unlock()
	c.credentialsMu.Lock()
	defer c.credentialsMu.Unlock()
	for host, choices := range c.lastCredentials {
		if gitcreds.Lacks(choices, credential) {
			out = append(out, host)
		}
	}
	slices.Sort(out)
	return out
}

type credentialRoundKey struct{}

type credentialRound struct {
	ctx    context.Context
	logf   func(string, ...any)
	mu     sync.Mutex
	hosts  map[string]*credentialOffer
	logged map[string]bool
}

type credentialOffer struct {
	host    string
	session *agentsession.Session
	ready   chan struct{}
	keys    []agentprotocol.SSHKeyChoice
	refusal *agentprotocol.Error
}

// CredentialRound shares the SSH lookups of a scheduled batch. A new session
// must answer for itself, even if its host already answered in this round.
func (c *Controller) CredentialRound(ctx context.Context, logf func(string, ...any)) context.Context {
	round := &credentialRound{ctx: ctx, logf: logf, hosts: map[string]*credentialOffer{}, logged: map[string]bool{}}
	c.credentialOffers(round)
	return context.WithValue(ctx, credentialRoundKey{}, round)
}

func credentialsUnanswered(host string) *agentprotocol.Error {
	return &agentprotocol.Error{Kind: "host-unavailable", Message: fmt.Sprintf("host %s did not say in time which credentials it offers; try again", host)}
}

func (c *Controller) credentialOffers(round *credentialRound) []*credentialOffer {
	for _, host := range c.Hosts() {
		c.credentialOffer(round, host)
	}
	round.mu.Lock()
	defer round.mu.Unlock()
	offers := make([]*credentialOffer, 0, len(round.hosts))
	for _, offer := range round.hosts {
		offers = append(offers, offer)
	}
	slices.SortFunc(offers, func(a, b *credentialOffer) int { return strings.Compare(a.host, b.host) })
	return offers
}

func (c *Controller) credentialOffer(round *credentialRound, host string) *credentialOffer {
	round.mu.Lock()
	defer round.mu.Unlock()
	session, _ := c.sessions.Session(host)
	if previous := round.hosts[host]; previous != nil && (previous.session == session || session == nil) {
		return previous
	}
	offer := &credentialOffer{host: host, session: session, ready: make(chan struct{})}
	round.hosts[host] = offer
	go func() {
		defer close(offer.ready)
		if session == nil {
			offer.refusal = credentialsUnanswered(host)
		} else {
			out, err := c.readCredentials(round.ctx, session)
			offer.keys = out.SSHKeys
			switch {
			case err != nil:
				offer.refusal = credentialsUnanswered(host)
			case out.SSHAgent != nil:
				offer.refusal = &agentprotocol.Error{Kind: "host-unavailable", Message: fmt.Sprintf("host %s listed no SSH keys: %s; try again", host, *out.SSHAgent)}
			}
		}
		if offer.refusal != nil && round.ctx.Err() == nil && round.logf != nil {
			round.mu.Lock()
			first := !round.logged[host]
			round.logged[host] = true
			round.mu.Unlock()
			if first {
				round.logf("menagerie: %s", offer.refusal.Message)
			}
		}
	}()
	return offer
}

func (c *Controller) sshHost(ctx context.Context, credential store.Credential) (*agentsession.Session, error) {
	round, batched := ctx.Value(credentialRoundKey{}).(*credentialRound)
	if !batched {
		lookup, cancel := context.WithCancel(ctx)
		defer cancel()
		round = &credentialRound{ctx: lookup, hosts: map[string]*credentialOffer{}}
	}
	var unanswered []string
	for _, offer := range c.credentialOffers(round) {
		host := offer.host
		for {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-offer.ready:
			}
			session, _ := c.sessions.Session(host)
			if batched && session != nil && session != offer.session {
				if newer := c.credentialOffer(round, host); newer != offer {
					offer = newer
					continue
				}
			}
			switch {
			case offer.refusal != nil:
				unanswered = append(unanswered, offer.refusal.Message)
			case session == nil || session != offer.session:
				unanswered = append(unanswered, credentialsUnanswered(host).Message)
			case slices.ContainsFunc(offer.keys, func(key agentprotocol.SSHKeyChoice) bool { return key.PublicKey == credential.Key }):
				return session, nil
			}
			break
		}
	}
	if len(unanswered) > 0 {
		return nil, &agentprotocol.Error{Kind: "host-unavailable", Message: strings.Join(unanswered, ". ")}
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
