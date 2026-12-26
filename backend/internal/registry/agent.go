package registry

import (
	"context"
	"errors"
	"net/http"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/gitcreds"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/templates"
)

// AgentChecks reads and checks templates with the agent's template service and credential source.
type AgentChecks struct {
	Templates interface {
		TemplateService
		CheckSince(context.Context, string, string, string, *templates.Credential) (*templates.Checked, error)
	}
	Credentials Credentials
}

func (a AgentChecks) ReadAddress(ctx context.Context, p agentprotocol.ReadTemplateAddress) (agentprotocol.ReadTemplateAddressResult, error) {
	address, err := a.Templates.ReadAddress(ctx, p.Address)
	if err != nil {
		return agentprotocol.ReadTemplateAddressResult{}, templateRefusal(CheckAddress, err, "")
	}
	return agentprotocol.ReadTemplateAddressResult{Source: address.Source, Ref: address.Reference, Base: address.Base, URL: address.URL}, nil
}

func (a AgentChecks) CheckTemplate(ctx context.Context, p agentprotocol.CheckTemplate) (agentprotocol.CheckTemplateResult, error) {
	var out agentprotocol.CheckTemplateResult
	var credential store.Credential
	if p.Credential != nil {
		credential = store.Credential{App: p.Credential.GitHubApp, Key: p.Credential.SSHKey}
	}
	address, err := a.Templates.ReadAddress(ctx, p.Address)
	if err != nil {
		return out, templateRefusal(CheckAddress, err, "")
	}
	if p.Registration || p.Credential != nil {
		if credential, err = fit(ctx, a.Credentials, address.URL, credential); err != nil {
			return out, templateRefusal(CheckCredential, err, "")
		}
	}
	phrase := gitcreds.Phrase(credential)
	if p.Ref == nil {
		listed, err := a.Templates.ListVersions(ctx, address.Base, requested(credential))
		if err != nil {
			return out, templateRefusal(CheckFetch, err, phrase)
		}
		out.Source = listed.Source
		for _, v := range listed.Versions {
			out.Versions = append(out.Versions, agentprotocol.FoundVersion(v))
		}
		return out, nil
	}
	var checked *templates.Checked
	if p.Since == nil {
		checked, err = a.Templates.Check(ctx, address.Base, *p.Ref, requested(credential))
	} else {
		checked, err = a.Templates.CheckSince(ctx, address.Base, *p.Ref, *p.Since, requested(credential))
	}
	if err != nil {
		return out, templateRefusal(CheckFetch, err, phrase)
	}
	out.Source = checked.Source
	out.Check = &agentprotocol.VersionCheck{Commit: checked.Commit, Definition: checked.Definition, Descends: checked.Descends}
	return out, nil
}

func templateRefusal(check string, err error, phrase string) error {
	var refused *templates.Error
	kind := "template-check-failed"
	if errors.As(err, &refused) && refused.Status < http.StatusInternalServerError {
		kind = refused.Kind
	}
	var failed *CheckError
	var unavailable *templates.UnavailableError
	mapped := refusal(check, err, phrase)
	switch {
	case errors.As(mapped, &failed):
		return &agentprotocol.Error{Kind: kind, Check: failed.Check, Message: failed.Message}
	case errors.As(mapped, &unavailable):
		return &agentprotocol.Error{Kind: store.CheckServiceUnavailable, Message: "the template service could not be reached or failed the request; try again"}
	default:
		return &agentprotocol.Error{Kind: "internal-error", Message: "the template check could not be completed"}
	}
}
