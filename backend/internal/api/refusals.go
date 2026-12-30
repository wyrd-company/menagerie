// ---
// relationships:
//   implements: workspace-api
//   references: [agent-protocol, template-service-api]
// ---

package api

import (
	"errors"
	"net/http"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// RequestError refuses a request.
type RequestError struct {
	Status  int
	Kind    string
	Message string
}

func (e *RequestError) Error() string { return e.Message }

// KindHostOffline refuses a request for a workspace whose host is not connected.
const KindHostOffline = "host-offline"

// statusOf is the status of each kind of refusal that an agent answers with. The
// template service's keep the status it gives them. Any other kind is a failure
// of the host, 500.
var statusOf = map[string]int{
	"unknown-operation":      http.StatusBadRequest,
	"invalid-workspace-name": http.StatusBadRequest,
	"workspace-not-found":    http.StatusNotFound,
	"job-not-found":          http.StatusNotFound,
	"workspace-exists":       http.StatusConflict,
	"workspace-busy":         http.StatusConflict,
	"host-lacks-credential":  http.StatusConflict,
	// The host and the controller do not agree on the workspace, also once the command was
	// made anew. It reaches a manager only then.
	agentprotocol.KindAssignmentOutdated: http.StatusConflict,
	"job-not-waiting":                    http.StatusConflict,
	controller.KindTakeoverWaiting:       http.StatusConflict,
	controller.KindUnknownCopy:           http.StatusNotFound,
	controller.KindWorkspaceMoving:       http.StatusConflict,
	controller.KindMoveRefused:           http.StatusConflict,
	controller.KindHostUnchanged:         http.StatusConflict,

	"template-service-unavailable": http.StatusServiceUnavailable,

	KindInvalidRequest:         http.StatusBadRequest,
	"workspace-not-running":    http.StatusConflict,
	"t3-code-not-installed":    http.StatusConflict,
	"provisioning-unavailable": http.StatusConflict,
	KindBackupCheckFailed:      http.StatusUnprocessableEntity,
	"template-check-failed":    http.StatusUnprocessableEntity,
	"pairing-token-failed":     http.StatusBadGateway,
	"host-unavailable":         http.StatusServiceUnavailable,
	"docker-unavailable":       http.StatusServiceUnavailable,
	"wyrwood-unavailable":      http.StatusServiceUnavailable,

	"malformed-request":            http.StatusBadRequest,
	"malformed-session":            http.StatusBadRequest,
	"session-tampered":             http.StatusBadRequest,
	"malformed-submission":         http.StatusBadRequest,
	"submission-template-mismatch": http.StatusBadRequest,
	"number-not-representable":     http.StatusBadRequest,
	"nesting-too-deep":             http.StatusBadRequest,
	"invalid-address":              http.StatusBadRequest,
	"invalid-credential":           http.StatusBadRequest,
	"invalid-workspace":            http.StatusBadRequest,
	"target-mismatch":              http.StatusBadRequest,
	"not-found":                    http.StatusNotFound,
	"method-not-allowed":           http.StatusMethodNotAllowed,
	"target-outside-root":          http.StatusConflict,
	"session-mismatch":             http.StatusConflict,
	"interview-complete":           http.StatusConflict,
	"interview-ended":              http.StatusConflict,
	"interview-not-complete":       http.StatusConflict,
	"target-not-new":               http.StatusConflict,
	"not-git":                      http.StatusConflict,
	"dirty-target":                 http.StatusConflict,
	"stale-application":            http.StatusConflict,
	"stale-baseline":               http.StatusConflict,
	"target-conflict":              http.StatusConflict,
	"target-drift":                 http.StatusConflict,
	"target-symlink":               http.StatusConflict,
	"target-occupied":              http.StatusConflict,
	"target-changed":               http.StatusConflict,
	"request-ended":                http.StatusConflict,
	"template-cache-conflict":      http.StatusConflict,
	"template-not-found":           http.StatusUnprocessableEntity,
	"template-stale-revision":      http.StatusUnprocessableEntity,
	"template-version-downgrade":   http.StatusUnprocessableEntity,
	"template-version-mismatch":    http.StatusUnprocessableEntity,
	"template-ambiguous":           http.StatusUnprocessableEntity,
	"template-resolve-failed":      http.StatusUnprocessableEntity,
	"template-refresh-failed":      http.StatusUnprocessableEntity,
	"template-invalid":             http.StatusUnprocessableEntity,
	"unsafe-template-link":         http.StatusUnprocessableEntity,
	"missing-requirements":         http.StatusUnprocessableEntity,
	"document-invalid":             http.StatusUnprocessableEntity,
	"parts-invalid":                http.StatusUnprocessableEntity,
	"context-invalid":              http.StatusUnprocessableEntity,
	"environment-refused":          http.StatusUnprocessableEntity,
	"evaluation-failed":            http.StatusUnprocessableEntity,
	"plan-failed":                  http.StatusUnprocessableEntity,
	"record-invalid":               http.StatusUnprocessableEntity,
	"project-invalid":              http.StatusUnprocessableEntity,
	"merge-base-failed":            http.StatusUnprocessableEntity,
	"update-refused":               http.StatusUnprocessableEntity,
	"merge-failed":                 http.StatusUnprocessableEntity,
	"operation-refused":            http.StatusUnprocessableEntity,
	"apply-failed":                 http.StatusUnprocessableEntity,
	"hook-failed":                  http.StatusUnprocessableEntity,
	"io-failed":                    http.StatusInternalServerError,
	"hook-io-failed":               http.StatusInternalServerError,
	"record-failed":                http.StatusInternalServerError,
	"record-not-written":           http.StatusInternalServerError,
	"workspace-root-unavailable":   http.StatusInternalServerError,
	workspace.KindUnusable:         http.StatusInternalServerError,
	"internal-error":               http.StatusInternalServerError,
}

// writeRequestError answers a request that failed with err.
func (s *Server) writeRequestError(w http.ResponseWriter, err error) {
	var refused *RequestError
	if errors.As(err, &refused) {
		writeError(w, refused.Status, apiError{Kind: refused.Kind, Message: refused.Message})
		return
	}
	writeHostError(w, err)
}

// writeHostError answers a request that a workspace's host was asked for and that
// failed with err.
func writeHostError(w http.ResponseWriter, err error) {
	var byAgent *agentprotocol.Error
	switch {
	case errors.As(err, &byAgent):
		status, ok := statusOf[byAgent.Kind]
		if !ok {
			status = http.StatusInternalServerError
		}
		writeError(w, status, apiError{Kind: byAgent.Kind, Message: byAgent.Message, Check: byAgent.Check, ActiveJobID: byAgent.ActiveJobID})
	case errors.Is(err, controller.ErrOffline), errors.Is(err, store.ErrRetired):
		writeError(w, http.StatusServiceUnavailable, apiError{Kind: KindHostOffline, Message: err.Error()})
	case errors.Is(err, workspace.ErrNotFound):
		writeError(w, http.StatusNotFound, apiError{Kind: KindWorkspaceNotFound, Message: err.Error()})
	case errors.Is(err, controller.ErrUnknownHost):
		writeError(w, http.StatusNotFound, apiError{Kind: KindUnknownHost, Message: err.Error()})
	case errors.Is(err, controller.ErrNoJob):
		writeError(w, http.StatusNotFound, apiError{Kind: "job-not-found", Message: err.Error()})
	case errors.Is(err, controller.ErrNotWaiting):
		writeError(w, http.StatusConflict, apiError{Kind: "job-not-waiting", Message: err.Error()})
	default:
		writeError(w, http.StatusInternalServerError, apiError{Kind: "internal-error", Message: err.Error()})
	}
}
