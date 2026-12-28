---
title: How credentials, backups, and provisioning work
order: 10
product: menagerie
---

This page explains why Menagerie delegates signing to Wyrwood, how per-repository credentials and force-pushed backup branches work, how provisioning declarations combine with operator-managed policy selections, and what happens when a job hits a time limit.

## Git keys and registry secrets

Agents use the credentials their own hosts offer. GitHub App names must match across the agents that use a shared registration. For SSH, each agent needs the public key named in the registration and the ability to sign with it. The controller directs repository checks to an agent that offers the credential.

- **GitHub Apps:** Menagerie signs short-lived App JWTs via OpenBao's Transit engine through Wyrwood's `vault.sock` and exchanges each JWT for an installation token scoped to one repository and one permission (`contents: write` for backups, `contents: read` for templates). Tokens live only in memory until five minutes before expiry, and Menagerie refuses redirects on authenticated Git transfers so tokens never leak to another host.
- **SSH identities:** Wyrwood's `ssh-agent.sock` signs Git SSH handshakes using OpenBao Transit keys. Each backup repository and template names the exact SSH key (or GitHub App) it authenticates with, so Menagerie offers only that credential—letting multiple organizations use separate GitHub Apps or per-repository deploy keys on one Menagerie host.
- **Registry and Xolotl secrets:** Menagerie reads registry passwords and Xolotl's scoped provisioner key on demand over `vault.sock` using its own Wyrwood binding token.
- **Menagerie keys:** The controller and remote agents store their own connection keys in their data volumes. The template service on a workspace host keeps `toha/session-key` to authenticate interview payloads between steps. See [Back up and recover Menagerie](backup-menagerie.md).

## Orphan backup branches and Apply branch

Each workspace is a Git repository whose history lives on an orphan branch named after its folder in its assigned backup repository. After every operation that modifies workspace files (create, upgrade, scheduled auto-commit, `workspace-commit`, or delete), Menagerie commits changes and force-pushes that orphan branch.

Because backups force-push, merging a pull request directly on the Git forge would be overwritten on the workspace's next backup. Instead, **Apply branch** fetches the pull request's head branch into Menagerie, commits local workspace edits first, fast-forwards or merges file by file while the devcontainer is stopped, and pushes the combined result to the workspace branch—causing the forge to mark the pull request merged without losing local work.

## Provisioning declarations and policy selections

Provisioning separates what a **template** needs structurally from what an **operator** authorizes on a host:

- **Templates declare only the container access group:** `.devcontainer/devcontainer.json` specifies `--name` in `runArgs` and `customizations.menagerie.wyrwood.accessGroup` (the numeric group ID that grants the container's user access to `/run/wyrwood` sockets). Templates do not choose Wyrwood policies or Xolotl key policies.
- **Operators govern policies centrally:** On **Policies**, managers mark required policies and single-select or multi-select groups drawn from the Wyrwood operator key grants on the workspace hosts. The options a workspace can use depend on its host's grant. Menagerie stores each workspace's selection and revision in SQLite, reconciles bindings on create, start, rebuild, and policy edits, and overwrites out-of-band Wyrwood edits on the next apply.
- **Xolotl key identity is immutable per workspace:** When `provisioning.xolotl` is configured, Menagerie issues one client key named `<key-policy>/<workspace-name>`, records it in SQLite, and injects `MENAGERIE_XOLOTL_KEY` into new or rebuilt containers (unless `containerEnv` explicitly overrides it).
- **Retirement prevents orphaned access:** Because Menagerie tracks every container name and Xolotl key it creates in SQLite rather than trusting the current `.devcontainer.json`, any job that starts a workspace ends with `retire` to unbind superseded container names and revoke unused Xolotl keys once Wyrwood or Xolotl confirms removal.

## Job time limits and cancellation boundaries

Configured `job-limits` measure only active service execution time; time spent in `waiting-for-answers` during an interview never counts, and interviews never expire.

When a job exceeds its operation, default, or phase limit, Menagerie cancels the job context, kills and removes any running throwaway hook container, fires Toha's stop signal, and marks the job `timed-out`. Two narrow background cleanup limits exist in upstream Toha/gix:

- An in-flight Git transfer waiting on an unresponsive remote finishes in the background without holding the job slot, worker, or workspace until the remote closes or Git's low-speed timeout fires.
- A pending DNS lookup during a document schema fetch aborts within 2 seconds while detached resolver threads finish when the system resolver returns (Menagerie's image builds `libcurl` with quick-exit support so neither blocks the workspace or request worker).
