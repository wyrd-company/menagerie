---
title: Overview and architecture
order: 9
product: menagerie
---

Menagerie manages **workspaces** and fleets of development containers through a web interface. A workspace is a folder directly under `workspace-root`, generated from a [Toha](https://wyrd.foo/docs/toha) template, together with the devcontainer defined in `.devcontainer/devcontainer.json`.

![The Menagerie workspace list](assets/list.png)

## Controller and agents

One controller serves the interface and Workspace API, signs in managers through OpenID Connect, and stores the registrations and settings for all hosts. Each agent runs jobs on its own host using that host's Docker Engine and credentials. Its template service runs Toha to fetch templates, run interviews and generate or upgrade files. The agent runs template hooks in short-lived containers when the template service calls its hook runner socket.

The controller and agent can run together in one container on a single host. For several workspace hosts, each agent connects to the controller over SSH. A workspace name is unique across the controller's hosts. The workspace's agent runs scheduled commits and backups from the assignments it last received, even while the controller is away. See [Run a controller and add workspace hosts](add-hosts.md).

## Where state lives

- **Workspace files and answers** live in the workspace folder on its host, with template answers recorded in `.toha.json`. Docker matches containers to their folders using the `devcontainer.local_folder` label.
- **Registrations and settings** live in the controller's SQLite database, `menagerie.db`. The agent's SQLite database, `agent.db`, records its local bindings and keys and the assignments it last received. See [Back up and recover Menagerie](backup-menagerie.md).
- **Jobs and sessions** live in memory. Restarting the controller signs managers out. A connected agent can replay its jobs and consoles to the restarted controller. Restarting the agent loses its in-memory job history.

## Throwaway container isolation

Template hooks, `initializeCommand`, bind-source checks, and workspace folder removal run in throwaway containers labelled `menagerie.throwaway` rather than inside Menagerie's own process:

- Each hook container mounts only the workspace folder at its own path (during create) or operates on a copied candidate directory with no host mount (during upgrade), runs as the workspace root's owner with no new privileges, and cannot reach `/var/run/docker.sock`, `/run/wyrwood`, or Menagerie's environment.
- Each throwaway container is removed as soon as its command exits, and Menagerie cleans up any leftover throwaway containers on startup.

## Host restarts and Wyrwood recovery

After a host reboot empties `/run`, Docker attempts to start bound containers before the Wyrwood agent has recreated `/run/wyrwood/containers/<name>`, so those starts fail cleanly when mounted with `type: bind` and `create_host_path: false` (never `-v`). Once the Wyrwood agent starts (Wyrwood `0.7.1` or later), it recreates each consumer directory and sockets from its cached policy and starts any bound container whose restart policy is `always`, `unless-stopped`, or `on-failure` and whose last start failed on the missing directory. Containers you explicitly stopped stay stopped.

See [Wyrwood's reboot recovery rules](https://wyrd.foo/docs/wyrwood/operations#after-a-host-reboot) for details.

## Security boundary on the host

A workspace host's agent mounts the rootful Docker socket to build and manage devcontainers. Managers can ask that agent to run jobs that use the socket. A standalone controller needs no host sockets.

- Restrict `menagerie_managers` group membership in your identity provider; restart the controller after removing someone to terminate active sessions immediately.
- Publish port `8080` only on a private interface behind an HTTPS reverse proxy matching `oidc.redirect-url`.
- Register only trusted templates, because hooks and `initializeCommand` can write to the workspace folder and reach the network from Docker's default bridge.
- Configure `job-limits` and `alerts` so runaway builds or hooks terminate automatically and notify operators.
- Keep `workspace-socket.min-interval` above `0` so a loop inside a devcontainer cannot flood its backup branch.

![Recording of creating a provisioned workspace, minting a T3 Code pairing token, upgrading its template and workspace, and deleting it](assets/demo.gif)

Ready to try it? Follow [Create your first workspace](first-workspace.md) or [Install and upgrade Menagerie](install.md).
