// ---
// relationships:
//   implements: workspace-moves
//   references: [moved-workspace-runs-on-two-hosts, provisioning-declaration]
// ---

package provisioning

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/gitcreds"
)

// StartMoved starts a workspace that was copied here, where it has no container. created runs once
// its containers are there and before any is started.
func (s *Steps) StartMoved(ctx context.Context, folder string, p devcontainer.Progress, created func(context.Context) error) error {
	return s.run(ctx, folder, p, bringKind{created: created})
}

// LetGo removes the containers of a workspace that is another host's, or is not to be this one's,
// and its bindings here. It leaves the key at Xolotl, which the workspace has on the other host, and
// forgets it here, and it leaves the folder and the volumes. What is gone already is done.
func (s *Steps) LetGo(ctx context.Context, folder string, p devcontainer.Progress) error {
	name := filepath.Base(folder)
	held, err := s.opts.Data.Held(ctx, name)
	if err != nil {
		return err
	}
	// The containers go first: from then on nothing of it can run here, whatever fails after.
	if err := s.opts.Runtime.RemoveContainers(ctx, folder, p); err != nil {
		return err
	}
	for _, bound := range held.Names {
		if err := p.Here(); err != nil {
			return err
		}
		if err := s.removeBinding(ctx, name, bound, p); err != nil {
			return err
		}
		fmt.Fprintf(p.Log(""), "binding of %s is gone\n", bound.Name)
	}
	for _, key := range held.Keys {
		if err := s.opts.Data.ForgetKey(ctx, name, key); err != nil {
			return err
		}
	}
	return s.opts.Runtime.RemoveSocket(folder)
}

// Lacks says what the provisioning of this host lacks for the workspace of the assignment, each as
// a refusal of its move here.
func (s *Steps) Lacks(ctx context.Context, choices agentprotocol.CredentialsResult) (out []agentprotocol.Error, err error) {
	a := s.assignment
	if t := a.Template; t != nil && gitcreds.Lacks(choices, gitcreds.Assigned(t.Credential)) {
		out = append(out, agentprotocol.Error{Kind: "host-lacks-credential", Message: "the host does not offer the credential of the workspace's template" + gitcreds.Phrase(gitcreds.Assigned(t.Credential))})
	}
	if b := a.BackupRepository; b != nil && gitcreds.Lacks(choices, gitcreds.Assigned(b.Credential)) {
		out = append(out, agentprotocol.Error{Kind: "host-lacks-credential", Message: "the host does not offer the credential of backup repository " + b.Name + gitcreds.Phrase(gitcreds.Assigned(b.Credential))})
	}
	if a.XolotlKey != nil && s.opts.Keys == nil {
		out = append(out, agentprotocol.Error{Kind: KindUnavailable, Message: "the workspace has a Xolotl key, and the host's configuration has no provisioning.xolotl"})
	}
	if len(a.Policies) == 0 {
		return out, nil
	}
	client, err := s.policyClient()
	if err != nil {
		return append(out, agentprotocol.Error{Kind: KindUnavailable, Message: "the workspace has policies, and the host's configuration has no provisioning.wyrwood"}), nil
	}
	_, policies, err := client.Policies(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the host's grant at Wyrwood: %w", err)
	}
	if err := covered(a.Policies, policies); err != nil {
		out = append(out, agentprotocol.Error{Kind: KindPolicyOutsideGrant, Message: err.Error()})
	}
	return out, nil
}
