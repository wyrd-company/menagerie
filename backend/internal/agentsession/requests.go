// ---
// relationships:
//   implements: [agent-protocol, controller-and-agents]
// ---

package agentsession

import (
	"context"
	"fmt"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
)

// Requests are the functions that answer the other side's requests, by method.
// Answers gives a kind of request its function, and Answer is a Handler's.
type Requests map[string]func(ctx context.Context, s *Session, params agentprotocol.Params) (agentprotocol.Result, error)

// Answers makes answer the function of the requests with parameters of type P.
// It is called as Handler.Answer is.
func Answers[P agentprotocol.ParamsFor[R], R agentprotocol.Result](requests Requests, answer func(ctx context.Context, s *Session, params P) (R, error)) {
	var kind P
	requests[kind.Method()] = func(ctx context.Context, s *Session, params agentprotocol.Params) (agentprotocol.Result, error) {
		return answer(ctx, s, params.(P))
	}
}

// Answer answers a request with the function of its kind. A kind without one is
// refused.
func (r Requests) Answer(ctx context.Context, s *Session, params agentprotocol.Params) (agentprotocol.Result, error) {
	answer, ok := r[params.Method()]
	if !ok {
		return nil, fmt.Errorf("this Menagerie does not answer %s", params.Method())
	}
	return answer(ctx, s, params)
}
