---
menagerie: minor
---

Before upgrading from 0.6.2, back up Menagerie's configuration and `/var/lib/menagerie` volume, and check that the workspace root is mounted at its configured path. Keep the existing configuration for a single host. The first start divides `menagerie.db` into controller and agent databases and saves `menagerie.db.before-split` for rollback. Bring the controller and every agent to the same image version. A host with an incompatible protocol continues running its containers and local backups, while manager operations on it wait for the upgrade.

Run one controller for several workspace hosts. Set `oidc` for the controller and `workspace-root` for an agent. A standalone controller uses one volume and no Docker or Wyrwood sockets. Expose `agents.listen` on a private network and configure `controller.address`, `controller.host-key` and a stable `controller.name` on each separate agent. In **Hosts**, compare each pending key fingerprint with the agent log before approval. Back up `state/controller-key` and each agent's `state/agent-key` with their databases.

Turn an existing install into an agent without recreating its workspaces. Check that the host offers the credentials on shared template and backup registrations before joining. Join the install whose workspace names and policy settings you want to keep first. A takeover with a name conflict waits for confirmation. After the joining host reports again, run **Commit** once on each workspace that kept its name so that its backup branch has its own files. The other folder can be removed through **Hosts** after you save any work you need. Keep `menagerie.db.taken-over` to return to an independent install on this version.

Choose a host when creating a workspace, browse workspaces by host or name, and see where jobs run and which hosts offer the credentials and policies they need. Keep working on connected hosts when another host is away. An agent can commit and back up locally from its own database while the controller is away.

API clients sending `POST /api/jobs` with `create` must supply `host` when more than one host is approved. Workspace responses and jobs now identify their host. The Host API lists agents, manages approval and takeover, and reports connectivity. A job that needs a missing credential returns `host-lacks-credential` before it starts.
