package api

import (
	"errors"
	"net/http"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

func writeHostError(w http.ResponseWriter, err error) {
	if errors.Is(err, controller.ErrOffline) {
		writeError(w, http.StatusServiceUnavailable, apiError{Kind: "host-offline", Message: err.Error()})
		return
	}
	if errors.Is(err, workspace.ErrNotFound) {
		writeError(w, http.StatusNotFound, apiError{Kind: KindWorkspaceNotFound, Message: err.Error()})
		return
	}
	var refusal *agentprotocol.Error
	if !errors.As(err, &refusal) {
		writeError(w, http.StatusInternalServerError, apiError{Kind: "internal-error", Message: err.Error()})
		return
	}
	status := http.StatusInternalServerError
	switch refusal.Kind {
	case "invalid-workspace-name", "invalid-request":
		status = http.StatusBadRequest
	case "not-found", KindWorkspaceNotFound:
		status = http.StatusNotFound
	case "workspace-not-running", "t3-code-not-installed", "provisioning-unavailable":
		status = http.StatusConflict
	case KindBackupCheckFailed, "template-check-failed":
		status = http.StatusUnprocessableEntity
	case "pairing-token-failed":
		status = http.StatusBadGateway
	case "host-unavailable", "docker-unavailable", "wyrwood-unavailable", "template-service-unavailable":
		status = http.StatusServiceUnavailable
	}
	writeError(w, status, apiError{Kind: refusal.Kind, Message: refusal.Message, Check: refusal.Check})
}
