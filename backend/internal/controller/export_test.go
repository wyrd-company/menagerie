package controller

import (
	"context"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
)

// Looking calls looking with the name of a workspace before the data is asked for its
// host, which is not known for the error that it returns, and what it returns once the
// host is known. It is set before an agent connects.
func Looking(c *Controller, looking func(workspace string) (found func(), err error)) {
	c.looking = looking
}

// Dials says whether an agent that dials is approved, as a session asks.
func Dials(ctx context.Context, c *Controller, peer agentsession.Peer) (bool, error) {
	return c.approved(ctx, peer)
}

// ProtocolDiffers has an agent be refused for its version of the protocol.
func ProtocolDiffers(c *Controller, peer agentsession.Peer, version int) {
	c.protocolDiffers(context.Background(), peer, version)
}

// Beginning calls beginning as each session is set up.
func Beginning(c *Controller, beginning func()) { c.beginning = beginning }

// Brings has a session bring what it was asked for, or sent, before it ended: which
// credentials its host offers, and that its first inventory was recorded.
func Brings(c *Controller, s *agentsession.Session, offers agentprotocol.CredentialsResult) {
	c.offers(s, offers)
	c.reports.first(s, nil)
}

// SessionOf is the session of a host.
func SessionOf(c *Controller, host string) *agentsession.Session {
	s, _ := c.sessions.Session(host)
	return s
}
