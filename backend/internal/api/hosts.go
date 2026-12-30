// ---
// relationships:
//   implements: workspace-api
//   references: [controller-and-agents, controller-commands-every-host]
// ---

package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

const (
	// KindUnknownHost refuses to approve or reject a key that is not pending for the host, and a
	// create for a host that is not approved.
	KindUnknownHost = "unknown-host"
	// KindHostInUse refuses to remove a host that has a workspace, and to remove or replace
	// that of the agent in the controller's process.
	KindHostInUse = "host-in-use"
	// KindUnknownOffer refuses to confirm an offer that the host does not make, and
	// KindTakeoverChanged one that would leave more names to other hosts than the manager has read.
	KindUnknownOffer    = "unknown-offer"
	KindTakeoverChanged = "takeover-changed"
)

// hostRow is a host of the list. What it has never said is null.
type hostRow struct {
	Name string `json:"name"`
	// Fingerprint is that of its key, null for the controller's own host.
	Fingerprint  *string    `json:"fingerprint"`
	Connected    bool       `json:"connected"`
	ReportedAt   *time.Time `json:"reportedAt"`
	UpdateNeeded bool       `json:"updateNeeded"`
	// MenagerieVersion, Architecture and FreeBytes are what it last said that it is.
	MenagerieVersion *string                          `json:"menagerieVersion"`
	Architecture     *string                          `json:"architecture"`
	FreeBytes        *int64                           `json:"freeBytes"`
	Credentials      *agentprotocol.CredentialsResult `json:"credentials"`
	Workspaces       []string                         `json:"workspaces"`
	NameTaken        []string                         `json:"nameTaken"`
	Copies           []hostCopy                       `json:"copies"`
	// Takeover is what became of what the host had registered as a Menagerie of its own, null for
	// one that was none.
	Takeover any `json:"takeover"`
}

// The states of a takeover.
const (
	takeoverWaiting = "waiting"
	takeoverDone    = "done"
)

// takeoverWaits is a takeover that has not been settled, with what it waits for. Each of the
// two last can be empty: the agent of the host asks again when it is connected.
type takeoverWaits struct {
	State   string       `json:"state"`
	OfferID string       `json:"offerId"`
	Brings  store.Brings `json:"brings"`
	// NameTaken are the names that workspaces of other hosts have now, and Confirmed says that a
	// manager has left all of them to those.
	NameTaken        []store.TakenName  `json:"nameTaken"`
	Confirmed        bool               `json:"confirmed"`
	LacksCredentials []lackedCredential `json:"lacksCredentials"`
	// Problem is why the host cannot say which credentials it offers, or null.
	Problem *string `json:"problem"`
}

// lackedCredential is a registration here whose credential the host does not offer.
type lackedCredential struct {
	Kind       string            `json:"kind"`
	Name       string            `json:"name"`
	Credential *BackupCredential `json:"credential"`
}

// takeoverReport is a takeover that was settled.
type takeoverReport struct {
	State   string    `json:"state"`
	OfferID string    `json:"offerId"`
	At      time.Time `json:"at"`
	store.TakeoverReport
}

func takeoverOf(t *controller.HostTakeover) any {
	if t == nil {
		return nil
	}
	if t.Report != nil {
		return takeoverReport{State: takeoverDone, OfferID: t.Offer, At: t.At, TakeoverReport: *t.Report}
	}
	out := takeoverWaits{State: takeoverWaiting, OfferID: t.Offer, Brings: t.Brings, NameTaken: t.NameTaken, Confirmed: t.IsConfirmed,
		LacksCredentials: []lackedCredential{}, Problem: optional(t.Problem)}
	for _, l := range t.Lacks {
		out.LacksCredentials = append(out.LacksCredentials, lackedCredential{l.Kind, l.Name, credentialOf(l.Credential)})
	}
	return out
}

// pendingRow is a key of the list that no manager has decided.
type pendingRow struct {
	Name        string `json:"name"`
	Fingerprint string `json:"fingerprint"`
	Address     string `json:"address"`
	Replaces    bool   `json:"replaces"`
}

// hostList is the answer of GET /api/hosts.
type hostList struct {
	ControllerHostKey string       `json:"controllerHostKey"`
	Hosts             []hostRow    `json:"hosts"`
	Pending           []pendingRow `json:"pending"`
}

// listHosts asks no host for anything, so that one that does not answer never keeps managers
// from seeing that.
func (s *Server) listHosts(w http.ResponseWriter, r *http.Request) {
	hosts, pending, err := s.opts.Hosts.Enrolled(r.Context())
	if err != nil {
		s.writeRequestError(w, err)
		return
	}
	out := hostList{ControllerHostKey: s.opts.Hosts.HostKey(), Hosts: []hostRow{}, Pending: []pendingRow{}}
	for _, h := range hosts {
		row := hostRow{Name: h.Name, Fingerprint: optional(h.Key), Connected: h.Connected, UpdateNeeded: h.UpdateNeeded, Credentials: h.Credentials,
			Workspaces: append([]string{}, h.Workspaces...), NameTaken: append([]string{}, h.NamesTaken...), Copies: copiesOn(h.Copies), Takeover: takeoverOf(h.Takeover)}
		if !h.ReportedAt.IsZero() {
			row.ReportedAt = &h.ReportedAt
		}
		if is := h.Described; is != nil {
			row.MenagerieVersion, row.Architecture, row.FreeBytes = &is.MenagerieVersion, &is.Architecture, &is.FreeBytes
		}
		if row.Credentials != nil {
			row.Credentials.GitHubApps = append([]agentprotocol.GitHubAppChoice{}, row.Credentials.GitHubApps...)
			row.Credentials.SSHKeys = append([]agentprotocol.SSHKeyChoice{}, row.Credentials.SSHKeys...)
		}
		out.Hosts = append(out.Hosts, row)
	}
	for _, p := range pending {
		out.Pending = append(out.Pending, pendingRow(p))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) approveHost(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Fingerprint string `json:"fingerprint"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, apiError{Kind: KindInvalidRequest, Message: err.Error()})
		return
	}
	if err := dec.Decode(&json.RawMessage{}); !errors.Is(err, io.EOF) || req.Fingerprint == "" {
		writeError(w, http.StatusBadRequest, apiError{Kind: KindInvalidRequest, Message: "send the fingerprint of the key in one JSON document"})
		return
	}
	s.enrolled(w, s.opts.Hosts.Approve(r.Context(), r.PathValue("name"), req.Fingerprint))
}

// confirmTakeover has a manager leave names to the workspaces of other hosts that have them.
func (s *Server) confirmTakeover(w http.ResponseWriter, r *http.Request) {
	var req struct {
		OfferID   string    `json:"offerId"`
		NameTaken *[]string `json:"nameTaken"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, apiError{Kind: KindInvalidRequest, Message: err.Error()})
		return
	}
	if err := dec.Decode(&json.RawMessage{}); !errors.Is(err, io.EOF) || req.OfferID == "" || req.NameTaken == nil {
		writeError(w, http.StatusBadRequest, apiError{Kind: KindInvalidRequest, Message: "send offerId, and nameTaken with the names that you have read, in one JSON document"})
		return
	}
	s.enrolled(w, s.opts.Hosts.ConfirmTakeover(r.Context(), r.PathValue("name"), req.OfferID, *req.NameTaken))
}

func (s *Server) rejectHost(w http.ResponseWriter, r *http.Request) {
	s.enrolled(w, s.opts.Hosts.Reject(r.Context(), r.PathValue("name"), r.PathValue("fingerprint")))
}

func (s *Server) removeHost(w http.ResponseWriter, r *http.Request) {
	s.enrolled(w, s.opts.Hosts.RemoveHost(r.Context(), r.PathValue("name")))
}

// enrolled answers a decision about a key or a host.
func (s *Server) enrolled(w http.ResponseWriter, err error) {
	var inUse *controller.HostInUseError
	var changed *controller.TakeoverChangedError
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, controller.ErrUnknownKey), errors.Is(err, controller.ErrUnknownHost):
		writeError(w, http.StatusNotFound, apiError{Kind: KindUnknownHost, Message: err.Error()})
	case errors.Is(err, controller.ErrUnknownOffer):
		writeError(w, http.StatusNotFound, apiError{Kind: KindUnknownOffer, Message: err.Error()})
	case errors.As(err, &changed):
		writeError(w, http.StatusConflict, apiError{Kind: KindTakeoverChanged, Message: err.Error()})
	case errors.As(err, &inUse):
		writeError(w, http.StatusConflict, apiError{Kind: KindHostInUse, Message: inUse.Message})
	default:
		s.writeRequestError(w, err)
	}
}

type hostAnswer[T any] struct {
	host   string
	result T
	err    error
}

// hostAnswers starts bounded host questions together, keeping the input name order.
func hostAnswers[T any](hosts []string, ask func(string) (T, error)) []hostAnswer[T] {
	answers := make([]hostAnswer[T], len(hosts))
	var waiting sync.WaitGroup
	for i, host := range hosts {
		waiting.Go(func() {
			result, err := ask(host)
			answers[i] = hostAnswer[T]{host: host, result: result, err: err}
		})
	}
	waiting.Wait()
	return answers
}
