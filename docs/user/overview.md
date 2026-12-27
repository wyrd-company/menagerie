---
title: Overview and architecture
order: 9
product: menagerie
---

Menagerie manages **workspaces** and fleets of development containers through a web interface. A workspace is a folder directly under `workspace-root`, generated from a [Toha](https://wyrd.foo/docs/toha) template, together with the devcontainer defined in `.devcontainer/devcontainer.json`.

![The Menagerie workspace list](assets/list.png)

## One container, two services

Menagerie ships as a single container image running two cooperating processes under `s6-overlay`:

- **Workspace service (Go):** serves the web UI and JSON HTTP API, enforces OpenID Connect sign-in, manages Docker devcontainers through [devcontainer-builder](https://wyrd.foo/docs/dcbuild), pushes workspace backups with `go-git`, coordinates Wyrwood and Xolotl provisioning, and hosts per-workspace Unix commit sockets.
- **Template service (Rust):** wraps Toha over an internal Unix socket (`/run/menagerie/template.sock`) to resolve template repositories, list SemVer tags, run multi-step template interviews, and generate or upgrade workspace files.

The workspace service runs with access to the host Docker socket; the template service never touches Docker. When a template defines hooks, the template service calls back to the workspace service over `template-service.hook-runner-socket`, and the workspace service runs each hook in a short-lived throwaway container.

## Where state lives

Menagerie needs no external database server:

- **Workspace files and answers:** live in each workspace folder on the host, with template answers recorded in `.toha.json`.
- **Containers:** live in the host Docker Engine, matched to folders solely by Docker's `devcontainer.local_folder` label. Unrelated containers on the host never appear in Menagerie.
- **Persistent metadata:** registered templates, registered backup repositories, policy settings, workspace policy selections, and provisioned Wyrwood bindings and Xolotl keys live in SQLite in `/var/lib/menagerie/state`: `menagerie.db` holds what managers decided, and `agent.db` what this host holds for its workspaces.
- **Jobs and sessions:** live strictly in memory. Restarting Menagerie signs managers out and clears job history while keeping all workspaces, containers, and SQLite state intact.

## Throwaway container isolation

Template hooks, `initializeCommand`, bind-source checks, and workspace folder removal run in throwaway containers labelled `menagerie.throwaway` rather than inside Menagerie's own process:

- Each hook container mounts only the workspace folder at its own path (during create) or operates on a copied candidate directory with no host mount (during upgrade), runs as the workspace root's owner with no new privileges, and cannot reach `/var/run/docker.sock`, `/run/wyrwood`, or Menagerie's environment.
- Each throwaway container is removed as soon as its command exits, and Menagerie cleans up any leftover throwaway containers on startup.

## Host restarts and Wyrwood recovery

After a host reboot empties `/run`, Docker attempts to start bound containers before the Wyrwood agent has recreated `/run/wyrwood/containers/<name>`, so those starts fail cleanly when mounted with `type: bind` and `create_host_path: false` (never `-v`). Once the Wyrwood agent starts (Wyrwood `0.7.1` or later), it recreates each consumer directory and sockets from its cached policy and starts any bound container whose restart policy is `always`, `unless-stopped`, or `on-failure` and whose last start failed on the missing directory. Containers you explicitly stopped stay stopped.

See [Wyrwood's reboot recovery rules](https://wyrd.foo/docs/wyrwood/operations#after-a-host-reboot) for details.

## Security boundary on the host

Menagerie mounts the rootful host Docker socket so it can build and manage devcontainers, which means whoever controls Menagerie has the same host access as an operator running devcontainers directly on that host. Keep these boundaries in place:

- Restrict `menagerie_managers` group membership in your identity provider; restart Menagerie after removing someone to terminate active sessions immediately.
- Publish port `8080` only on a private interface behind an HTTPS reverse proxy matching `oidc.redirect-url`.
- Register only trusted templates, because hooks and `initializeCommand` can write to the workspace folder and reach the network from Docker's default bridge.
- Configure `job-limits` and `alerts` so runaway builds or hooks terminate automatically and notify operators.
- Keep `workspace-socket.min-interval` above `0` so a loop inside a devcontainer cannot flood its backup branch.

![Recording of creating a provisioned workspace, minting a T3 Code pairing token, upgrading its template and workspace, and deleting it](assets/demo.gif)

Ready to try it? Follow [Create your first workspace](first-workspace.md) or [Install and upgrade Menagerie](install.md).
