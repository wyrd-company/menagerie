package gitcreds

import (
	"context"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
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
	for _, app := range source.AppChoices() {
		out.GitHubApps = append(out.GitHubApps, agentprotocol.GitHubAppChoice(app))
	}
	keys, err := source.Keys(ctx)
	if err != nil {
		reason := err.Error()
		out.SSHAgent = &reason
	}
	for _, key := range keys {
		out.SSHKeys = append(out.SSHKeys, agentprotocol.SSHKeyChoice(key))
	}
	return out
}
