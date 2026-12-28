---
title: Back up and recover Menagerie
product: menagerie
---

Back up the deployment files and data volume of each Menagerie container. The databases store metadata. Workspace files, including ignored files and local repositories, need their own backup on each workspace host.

## Choose what to copy

All paths in the table are relative to `/var/lib/menagerie`.

| Role | Files to keep | Without them |
| --- | --- | --- |
| Controller | `state/menagerie.db` | Lose approved hosts, their workspace records, templates, backup repository registrations, policy settings and workspace selections. Agents have their last assignments, but a new controller database requires you to approve remote agents again and restore registrations and assignments. |
| Controller | `state/controller-key` | The controller generates another key. Agents refuse to connect until their configurations pin the new fingerprint. |
| Agent | `state/agent.db` | Lose the host's recorded bindings and keys, pending cleanup, and the last assignments used for commits and backups. The controller can send its assignments again after reconnecting. The agent recovers binding and key information it can read from workspace definitions and containers. Remove any orphaned binding or key in Wyrwood or Xolotl. |
| Agent | `state/agent-key`, if present | An agent connecting over SSH generates another key that a manager must approve as a replacement for the same host. |
| Agent | `toha/session-key` | A new key invalidates earlier Toha interview sessions. Job consoles and sign-in sessions are held in memory. Database backups do not restore them. |
| Both roles | The files for both roles above | A single-host container keeps both databases in the same volume. |

Keep `state/menagerie.db.before-split` and `state/menagerie.db.taken-over*` archives wherever they exist. They are the database copies for the two rollback procedures. During a takeover that has not completed, also back up the agent's still-active `state/menagerie.db`: it holds what the agent has yet to hand over. Keep Compose, your configuration, any mounted CA or SSH known-hosts files, and backups of the external Wyrwood, OpenBao and Xolotl state you use.

## Copy the databases while Menagerie runs

Use SQLite's online backup command for each live database. It includes committed changes in the write-ahead log. A file copy of a live `.db` by itself can miss those changes.

For a normal local Docker volume, run the following on the Docker host with `sqlite3` installed. Set `volume` to the deployment's actual volume name. The sample Compose project uses `menagerie_menagerie-data`. Use a fresh backup directory with space for the databases.

```sh
volume=menagerie_menagerie-data
state="$(docker volume inspect --format '{{ .Mountpoint }}' "$volume")/state"
backup="$PWD/menagerie-state-backup"
mkdir -m 0700 "$backup"
sudo sqlite3 -readonly "$state/menagerie.db" ".backup '$backup/menagerie.db'"
sudo sqlite3 "$backup/menagerie.db" 'PRAGMA integrity_check;'
```

The final command prints `ok`. Run the two SQLite commands with `agent.db` in place of `menagerie.db` for each agent database. Use only the command for a database that exists on the host. Copy existing key files and completed rollback copies with permissions preserved. Protect the backup directory and any copies stored off-host: it contains private keys. For other volume drivers, run SQLite with the volume mounted and write the backup to a separate mount.

The databases are copied at different instants. Stop Menagerie to capture both databases at the same point or to back up an unfinished takeover or database split.

## Copy the volume and workspaces while Menagerie is stopped

Run this from the deployment's Compose folder. Set `volume` to its data volume name and use a fresh backup directory. The archive preserves owners and modes.

```sh
volume=menagerie_menagerie-data
image="$(docker compose images --quiet menagerie)"
backup="$PWD/menagerie-full-backup"
mkdir -m 0700 "$backup"
docker compose stop menagerie
docker run --rm --user 0:0 --entrypoint tar \
  --mount "type=volume,src=$volume,dst=/source,readonly" \
  --mount "type=bind,src=$backup,dst=/backup" \
  "$image" -C /source -cpf /backup/menagerie-data.tar .
```

On a workspace host, stop any workspace containers or other processes still writing files you want to copy. Set `workspace_root` to the host's configured path and archive it separately. This includes `.git` and ignored files. [Git backup branches](manage-backups.md#restore-a-workspace-from-a-backup-branch) contain only files that were committed.

```sh
workspace_root=/srv/menagerie/workspaces
sudo tar -C "$workspace_root" -cpf "$backup/workspaces.tar" .
```

For a local Docker volume, use its mount point to reach `/var/lib/menagerie/state` on the host while Menagerie is stopped. For another volume driver, run a temporary container with the volume mounted, as above.

```sh
state="$(docker volume inspect --format '{{ .Mountpoint }}' "$volume")/state"
sudo ls -l "$state"
```

## Recover a lost database

Stop the affected container and restore the volume from backup when possible. If you restore only a database, set aside the current file and any `-wal` and `-shm` files of that database before putting the backup in place. Match the original owner and mode before restarting. If you are also restoring the workspace root, finish restoring all workspace folders before starting the agent. Once the agent recognizes one workspace's Git repository, Menagerie can treat the workspaces still missing as deleted. Keep the volume and key files of the role you still have. Without an `agent.db` backup, keep the controller's data and let it send assignments to the agent again. Check which bindings and keys the agent could recover from the workspace definitions and containers.

An older controller database restores the host approvals from the time of the backup, including keys and hosts retired since then. Before starting the controller, block access to its agent port. Check **Hosts** against your records and allow connections only from hosts and keys that should still be approved. Check each host's workspace list once it reconnects. The controller discovers workspace folders created after the backup without their backup repository assignment. Reattach the right repository with **Move backups** and verify the next backup. Any edits to registrations, policies or selections since the snapshot also need to be reapplied.

### Recover without a controller database backup

The new database starts without remote host approvals, template and backup repository registrations, workspace policy settings, or repository assignments. On a single host it discovers the workspace folders and containers on its workspace root. Menagerie can recover a workspace's policy selection from its existing Wyrwood binding. Keep `agent.db` and workspace folders in place.

**Before approving an agent again**, have the list of which repository each workspace backs up to. Agents can use their last assignments while away. On rejoining, the empty controller sends assignments without those backup repositories, so that host's pushes stop until you reattach the repositories. Recover one host at a time to limit the interruption.

1. Start the controller. For a remote agent, verify its fingerprint and [approve it under the same name](add-hosts.md#add-a-workspace-host). Wait for its workspace list to appear. On a single-host install, the agent connects inside Menagerie.
2. Re-register the repositories that host needs in **Backups**. With every repository's credential in place, use **Move backups** on each workspace to reattach the right repository. Verify the job on each workspace and check its backup branch.
3. Repeat the approval and assignment steps for the other hosts. With the hosts connected, re-register templates in **Templates** and restore required policies and groups in **Policies**. Check the workspace selections against your records and reapply any that did not come back from their bindings.

A single-host install with a missing `menagerie.db` imports the legacy backup repository only if `workspace-repository` is still in its configuration. A standalone controller imports no legacy repository. Adding its own agent later does not trigger the import. If you removed the legacy key after the first import, register the repository in **Backups** during recovery.
