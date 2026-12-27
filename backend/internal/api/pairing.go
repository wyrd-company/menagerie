// ---
// relationships:
//   implements: workspace-api
//   references: t3-code-pairing-token
// ---

package api

import (
	"net/http"

	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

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
	token, err := s.opts.Hosts.PairingToken(r.Context(), name)
	if err != nil {
		writeHostError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, token)
}
