// ---
// relationships:
//   implements: workspace-api
//   references: [menagerie, browser-session-value-tampering]
// ---

package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
)

// AnswerRequest is the body of POST /api/jobs/{id}/answers. Both members
// are opaque JSON objects, forwarded as received.
type AnswerRequest struct {
	Session    json.RawMessage `json:"session"`
	Submission json.RawMessage `json:"submission"`
}

func (s *Server) answerJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.opts.Hosts.Get(id); !ok {
		s.writeRequestError(w, controller.ErrNoJob)
		return
	}
	// The body carries the whole interview session, so its only bound is that of
	// the message it becomes, not that of a job request.
	var req AnswerRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, apiError{Kind: "invalid-request", Message: err.Error()})
		return
	}
	if err := dec.Decode(&json.RawMessage{}); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, apiError{Kind: "invalid-request", Message: "request body must hold exactly one JSON document"})
		return
	}
	if !isObject(req.Session) || !isObject(req.Submission) {
		writeError(w, http.StatusBadRequest, apiError{Kind: "invalid-request", Message: "session and submission must be JSON objects"})
		return
	}
	reply, err := s.opts.Hosts.Answer(r.Context(), id, req.Session, req.Submission)
	var invalid *agentprotocol.InvalidError
	switch {
	case errors.Is(err, agentprotocol.ErrTooLarge):
		writeError(w, http.StatusRequestEntityTooLarge, apiError{Kind: "answer-too-large", Message: "the answer, which carries the whole interview, is larger than the 64 MiB that a message to the workspace's host can have; the job is still waiting"})
		return
	case errors.As(err, &invalid):
		writeError(w, http.StatusBadRequest, apiError{Kind: KindInvalidRequest, Message: "the answer cannot be sent to the workspace's host: " + invalid.Error()})
		return
	case err != nil:
		s.writeRequestError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(reply)
}

func isObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimLeft(raw, " \t\r\n")
	return len(trimmed) > 0 && trimmed[0] == '{'
}

func (s *Server) cancelJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	job, ok := s.opts.Hosts.Get(id)
	if !ok {
		s.writeRequestError(w, controller.ErrNoJob)
		return
	}
	if job.Operation() == controller.OperationMove {
		s.cancelMove(w, r)
		return
	}
	err := controller.ErrNotWaiting
	if job.Operation() == agentprotocol.OperationCreate {
		err = s.opts.Hosts.Cancel(r.Context(), id)
	}
	var refused *agentprotocol.Error
	switch {
	case errors.Is(err, controller.ErrNotWaiting), errors.As(err, &refused) && refused.Kind == "job-not-waiting":
		writeError(w, http.StatusConflict, apiError{Kind: "job-not-waiting", Message: "only a create waiting for answers and a move can be cancelled"})
	case err != nil:
		s.writeRequestError(w, err)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}
