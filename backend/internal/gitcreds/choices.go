package gitcreds

import (
	"context"
	"slices"
	"strings"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/credential"
)

// ChoiceSource lists the public credential choices of one host.
type ChoiceSource interface {
	AppChoices() []App
	Keys(context.Context) ([]Key, error)
}

// Choices reads the public information a manager uses to choose a credential.
func Choices(ctx context.Context, source ChoiceSource) agentprotocol.CredentialsResult {
	out := agentprotocol.CredentialsResult{GitHubApps: []agentprotocol.GitHubAppChoice{}, SSHKeys: []agentprotocol.SSHKeyChoice{}}
	if source == nil {
		return out
	}
	out.GitHubApps = AppChoices(source)
	ctx, cancel := context.WithTimeout(ctx, DefaultListWait)
	defer cancel()
	keys, err := source.Keys(ctx)
	if err != nil {
		reason := err.Error()
		out.SSHAgent = &reason
	}
	for _, key := range keys {
		key.Name = strings.ToValidUTF8(key.Name, "\uFFFD")
		out.SSHKeys = append(out.SSHKeys, agentprotocol.SSHKeyChoice(key))
	}
	return out
}

// AppChoices reads the configured GitHub App names and servers without asking the SSH agent.
func AppChoices(source ChoiceSource) []agentprotocol.GitHubAppChoice {
	out := []agentprotocol.GitHubAppChoice{}
	if source != nil {
		for _, app := range source.AppChoices() {
			out = append(out, agentprotocol.GitHubAppChoice(app))
		}
	}
	return out
}

// Lacks reports a definite absence. A failed listing says nothing about absent SSH keys.
func Lacks(choices agentprotocol.CredentialsResult, c credential.Credential) bool {
	switch {
	case c.App != "":
		return !slices.ContainsFunc(choices.GitHubApps, func(a agentprotocol.GitHubAppChoice) bool { return strings.EqualFold(a.Name, c.App) })
	case c.Key != "" && choices.SSHAgent == nil:
		return !slices.ContainsFunc(choices.SSHKeys, func(k agentprotocol.SSHKeyChoice) bool { return k.PublicKey == c.Key })
	default:
		return false
	}
}
