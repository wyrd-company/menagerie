// Package specifications embeds the definitions the workspace service checks
// messages against as it runs, so that the published definition is the one in
// force and no copy of it can differ.
package specifications

import _ "embed"

// AgentProtocol is the JSON Schema of the messages an agent and the
// controller exchange.
//
//go:embed agent-protocol.message.schema.json
var AgentProtocol []byte
