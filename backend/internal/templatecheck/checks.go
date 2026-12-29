// ---
// relationships:
//   implements: [menagerie, admit-templates-through-the-workspace-service]
//   references: [workspace-api, template-service-api]
// ---

// Package templatecheck runs the checks of a template that need a host: with the
// template service beside the agent and the credentials the host has. It also says
// what a manager is told of one that failed.
package templatecheck

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/credential"
	"github.com/wyrd-company/menagerie/backend/internal/gitcreds"
	"github.com/wyrd-company/menagerie/backend/internal/templates"
)

// The registration checks, in the order they run.
const (
	CheckAddress    = "address"
	CheckCredential = "credential"
	CheckFetch      = "fetch"
	CheckVersion    = "version"
	CheckRead       = "read"
	CheckDefinition = "definition"
)

// KindServiceUnavailable is the kind of a check that the template service did not
// answer.
const KindServiceUnavailable = "template-service-unavailable"

// TemplateService is the template service. *templates.Client satisfies it.
type TemplateService interface {
	ReadAddress(ctx context.Context, address string) (*templates.Address, error)
	CheckSince(context.Context, string, string, string, *templates.Credential) (*templates.Checked, error)
	templates.RepositoryChecks
}

// Credentials checks that a credential fits a template's URL and
// authenticates to it. *gitcreds.Source satisfies it.
type Credentials interface {
	// Fit refuses, with a *gitcreds.FitError, a credential a template at
	// url cannot have.
	Fit(ctx context.Context, url string, c credential.Credential) error
	// Authenticate refuses, with a *gitcreds.FitError, a credential that
	// fits url but cannot authenticate to it: a GitHub App that cannot
	// mint a token for the repository, which a public repository's fetch
	// never asks it for.
	Authenticate(ctx context.Context, url string, c credential.Credential) error
}

// CheckError refuses a template that failed a check. Its message names what
// failed and never quotes the address.
type CheckError struct {
	Check   string
	Message string
}

func (e *CheckError) Error() string { return e.Message }

// Checks reads and checks templates with the agent's template service and credential source.
type Checks struct {
	Templates   TemplateService
	Credentials Credentials
}

func (a Checks) ReadAddress(ctx context.Context, p agentprotocol.ReadTemplateAddress) (agentprotocol.ReadTemplateAddressResult, error) {
	ctx, cancel := context.WithTimeout(ctx, agentsession.TemplateCheckWait+agentsession.AgentCheckGrace)
	defer cancel()
	address, err := a.Templates.ReadAddress(ctx, p.Address)
	if err != nil {
		return agentprotocol.ReadTemplateAddressResult{}, asked(CheckAddress, err, "")
	}
	return agentprotocol.ReadTemplateAddressResult{Source: address.Source, Ref: address.Reference, Base: address.Base, URL: address.URL}, nil
}

func (a Checks) CheckTemplate(ctx context.Context, p agentprotocol.CheckTemplate) (agentprotocol.CheckTemplateResult, error) {
	var out agentprotocol.CheckTemplateResult
	var chosen credential.Credential
	if p.Credential != nil {
		chosen = credential.Credential{App: p.Credential.GitHubApp, Key: p.Credential.SSHKey}
	}
	ctx, cancel := context.WithTimeout(ctx, agentsession.TemplateCheckWait+agentsession.AgentCheckGrace)
	defer cancel()
	address := p.Address
	if p.Registration {
		read, err := a.Templates.ReadAddress(ctx, address)
		if err != nil {
			return out, asked(CheckAddress, err, "")
		}
		address = read.Base
		if chosen, err = fit(ctx, a.Credentials, read.URL, chosen); err != nil {
			return out, asked(CheckCredential, err, "")
		}
	}
	phrase := gitcreds.Phrase(chosen)
	if p.Ref == nil {
		listed, err := a.Templates.ListVersions(ctx, address, Requested(chosen))
		if err != nil {
			return out, asked(CheckFetch, err, phrase)
		}
		out.Source = listed.Source
		for _, v := range listed.Versions {
			out.Versions = append(out.Versions, agentprotocol.FoundVersion(v))
		}
		return out, nil
	}
	var checked *templates.Checked
	var err error
	if p.Since == nil {
		checked, err = a.Templates.Check(ctx, address, *p.Ref, Requested(chosen))
	} else {
		checked, err = a.Templates.CheckSince(ctx, address, *p.Ref, *p.Since, Requested(chosen))
	}
	if err != nil {
		return out, asked(CheckFetch, err, phrase)
	}
	out.Source = checked.Source
	out.Check = &agentprotocol.VersionCheck{Commit: checked.Commit, Definition: checked.Definition, Descends: checked.Descends}
	return out, nil
}

// asked is the refusal of a request for a check.
func asked(check string, err error, phrase string) error {
	var refused *templates.Error
	kind := "template-check-failed"
	if errors.As(err, &refused) && refused.Status < http.StatusInternalServerError {
		kind = refused.Kind
	}
	var failed *CheckError
	var unavailable *templates.UnavailableError
	mapped := Refusal(check, err, phrase)
	switch {
	case errors.As(mapped, &failed):
		return &agentprotocol.Error{Kind: kind, Check: failed.Check, Message: failed.Message}
	case errors.As(mapped, &unavailable):
		message := "the template service could not be reached or failed the request; try again"
		if refused != nil {
			message = unavailable.Err.Error()
		}
		return &agentprotocol.Error{Kind: KindServiceUnavailable, Message: message}
	default:
		return &agentprotocol.Error{Kind: "internal-error", Message: "the template check could not be completed"}
	}
}

// NormalCredential is c in the form a template records, or a *CheckError.
func NormalCredential(c credential.Credential) (credential.Credential, error) {
	c, err := gitcreds.NormalCredential(c)
	var fit *gitcreds.FitError
	if errors.As(err, &fit) {
		return c, &CheckError{Check: CheckCredential, Message: fit.Message}
	}
	return c, err
}

// fit is credential in the form a template records, once it fits url, or
// a *CheckError of the credential check.
func fit(ctx context.Context, source Credentials, url string, c credential.Credential) (credential.Credential, error) {
	c, err := NormalCredential(c)
	if err != nil {
		return c, err
	}
	switch {
	case source != nil:
		if err = source.Fit(ctx, url, c); err == nil {
			err = source.Authenticate(ctx, url, c)
		}
	case !c.IsZero():
		err = &gitcreds.FitError{Message: "Menagerie cannot check credentials here"}
	}
	var fit *gitcreds.FitError
	if errors.As(err, &fit) {
		return c, &CheckError{Check: CheckCredential, Message: fit.Message}
	}
	return c, err
}

// Requested is c as the template service's requests name it.
func Requested(c credential.Credential) *templates.Credential {
	return templates.CredentialOf(c.App, c.Key)
}

// Refusal is the check a template service failure fails: a refused address
// fails address; a template Toha cannot load, or whose folder or link
// leaves its checkout, fails read; anything else the template service
// refuses fails check. Its message is chosen here for the refusal's kind,
// so it never quotes the address. An unreachable template service is its
// *templates.UnavailableError, unchanged, and a fault, a 5xx reply, is no
// failed check but one too, naming the status and kind alone. A refused
// fetch names the credential it used by phrase, gitcreds.Phrase's.
func Refusal(check string, err error, phrase string) error {
	var remote *agentprotocol.Error
	if errors.As(err, &remote) {
		if remote.Kind == KindServiceUnavailable {
			return &templates.UnavailableError{Err: remote}
		}
		if remote.Check != "" {
			return &CheckError{Check: remote.Check, Message: remote.Message}
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &templates.UnavailableError{Err: err}
	}
	var unavailable *templates.UnavailableError
	if errors.As(err, &unavailable) {
		return err
	}
	var refused *templates.Error
	if !errors.As(err, &refused) {
		return err
	}
	if refused.Status >= http.StatusInternalServerError {
		return &templates.UnavailableError{Err: fmt.Errorf("the template service failed the request (%d %s)", refused.Status, refused.Kind)}
	}
	switch refused.Kind {
	case templates.KindInvalidAddress:
		// The template service's admission refusals are fixed sentences
		// that never quote the address.
		return &CheckError{Check: CheckAddress, Message: "the address is refused: " + refused.Message}
	case "template-invalid":
		return &CheckError{Check: CheckRead, Message: "the template could not be read: Toha refused its manifest or its folder is not in its repository"}
	case "unsafe-template-link":
		return &CheckError{Check: CheckRead, Message: "the template could not be read: its folder, or a symbolic link in it, leads outside its repository"}
	case "template-not-found":
		return &CheckError{Check: check, Message: "the template could not be fetched" + phrase + ": the Git host has no such repository"}
	}
	if check == CheckAddress {
		return &CheckError{Check: CheckAddress, Message: "the address could not be read (" + refused.Kind + ")"}
	}
	return &CheckError{Check: check, Message: "the template could not be fetched" + phrase + ": the Git host refused or failed the request (" + refused.Kind + ")"}
}
