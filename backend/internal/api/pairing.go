// ---
// relationships:
//   implements: workspace-api
//   references: t3-code-pairing-token
// ---

package api

import (
	"context"
	"net/http"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/t3code"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// PairingTokens mints T3 Code pairing tokens. *t3code.Minter satisfies it.
type PairingTokens interface {
	Mint(ctx context.Context, containerID string) (t3code.PairingToken, error)
}

// mintPairingToken answers a pairing token from the workspace's running
// container. It is no job: job logs and events keep what they carry, and
// nothing here may keep the token. It takes no job slot, since it changes
// neither the workspace nor its container.
func (s *Server) mintPairingToken(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := workspace.ValidName(name); err != nil {
		writeError(w, http.StatusBadRequest, apiError{Kind: "invalid-workspace-name", Message: err.Error()})
		return
	}
	var token agentprotocol.PairingTokenResult
	var err error
	if s.opts.Hosts != nil {
		token, err = s.opts.Hosts.PairingToken(r.Context(), name)
	} else {
		local := agent.HostRequests{Root: s.opts.Root, Status: s.opts.Status, PairingTokens: s.opts.PairingTokens}
		token, err = local.MintWorkspaceToken(r.Context(), name)
	}
	if err != nil {
		writeHostError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, token)
}
