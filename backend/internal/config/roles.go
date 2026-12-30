// ---
// relationships:
//   implements: [configuration, controller-and-agents]
// ---

package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"

	"gopkg.in/yaml.v3"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/wyrwood"
)

// The keys that make a process the controller and an agent.
const (
	controllerRole = "oidc"
	agentRole      = "workspace-root"
)

// The keys of each role, and those that both have. Every key of the document is in one of the
// three.
var (
	controllerKeys = []string{controllerRole, "listen", "agents", "template-versions", "alerts"}
	agentKeys      = []string{"controller", agentRole, "wyrwood-directory", "template-service", "runner-image", "registry-credentials", "local-env",
		"workspace-socket", "auto-commit", "github-apps", "github-app", "provisioning", "workspace-repository"}
	// The controller limits a move, whose steps are jobs of two hosts, and an agent all its other
	// jobs. A process with one role does not read the limits of the other.
	sharedKeys = []string{"job-limits"}
)

// roles are those of a process. The keys that the document gives decide them, also one
// without a value: a value that was lost is an error, and never another role.
type roles struct{ controller, agent bool }

// IsController says that the process is the controller.
func (c *Config) IsController() bool { return c.roles.controller }

// IsAgent says that the process is the agent of its host.
func (c *Config) IsAgent() bool { return c.roles.agent }

// decideRoles reads the roles from the keys of the document, and refuses a document that gives
// none and each key of a role that the process does not have.
func decideRoles(data []byte) (roles, []error) {
	var given map[string]yaml.Node
	if err := yaml.Unmarshal(data, &given); err != nil {
		return roles{}, []error{decodeError(data, err)}
	}
	has := func(key string) bool { _, ok := given[key]; return ok }
	r := roles{controller: has(controllerRole), agent: has(agentRole)}
	if !r.controller && !r.agent {
		return r, []error{fmt.Errorf("the document gives this process no role: %s makes it the controller, and %s an agent", controllerRole, agentRole)}
	}
	var errs []error
	if r.controller && has("controller") {
		errs = append(errs, fmt.Errorf("controller is for an agent alone: with %s this process is the controller", controllerRole))
	}
	refuse := func(keys []string, of, by, is string) {
		for _, key := range slices.DeleteFunc(slices.Clone(keys), func(key string) bool { return key == "controller" || !has(key) }) {
			errs = append(errs, fmt.Errorf("%s is a key of %s, and without %s this process is only %s", key, of, by, is))
		}
	}
	if !r.controller {
		refuse(controllerKeys, "the controller", controllerRole, "an agent")
	}
	if !r.agent {
		refuse(agentKeys, "an agent", agentRole, "the controller")
	}
	return r, errs
}

// Controller is the controller that an agent alone belongs to.
type Controller struct {
	// Address is the ssh://host[:port] at which the controller waits for agents. The port is
	// 22 when it is absent.
	Address string `yaml:"address"`
	// HostKey is the SHA256 fingerprint of the controller's host key, which the controller
	// shows managers. An agent speaks to no other.
	HostKey string `yaml:"host-key"`
	// Name is what the host is called. Absent, it is the name that Docker Engine gives it. A
	// host whose name changes is another host to the controller.
	Name string `yaml:"name"`
}

// HostPort is the address to dial.
func (c *Controller) HostPort() string {
	u, err := url.Parse(c.Address)
	if err != nil {
		return ""
	}
	if u.Port() == "" {
		return net.JoinHostPort(u.Hostname(), "22")
	}
	return u.Host
}

// validate checks the section of an agent alone, nil for one without it or without a value.
func (c *Controller) validate() []error {
	if c == nil {
		return []error{fmt.Errorf("controller is required in an agent without %s: it says which controller the agent belongs to", controllerRole)}
	}
	var errs []error
	if c.Address == "" {
		errs = append(errs, errors.New("controller.address is required"))
	} else if err := wyrwood.ValidController(c.Address); err != nil {
		errs = append(errs, fmt.Errorf("controller.address %w", err))
	}
	if c.HostKey == "" {
		errs = append(errs, errors.New("controller.host-key is required"))
	} else if err := wyrwood.ValidHostKey(c.HostKey); err != nil {
		errs = append(errs, errors.New("controller.host-key must be the SHA256 fingerprint that the controller shows for its host key"))
	}
	if c.Name != "" && !agentprotocol.ValidName(c.Name) {
		errs = append(errs, errors.New("controller.name must be 1 to 128 letters, digits, dots, hyphens and underscores, starting with a letter or digit"))
	}
	return errs
}
