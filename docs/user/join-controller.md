---
title: Join an existing install to a controller
product: menagerie
---

Turn an existing single-host install into an agent to manage its workspaces from another Menagerie. The workspaces stay on their current host and keep their containers. You can also split the two roles of an existing install and keep its controller.

## Join an existing install

### Before you connect

- [Back up both the configuration and data](backup-menagerie.md). Check that `workspace-root` is mounted, that it contains your workspace folders, and that the new container will use the same host paths and data volume. Let ongoing jobs finish so their results can be included.
- Compare the credentials on this host with the registrations already on the controller. A template with the same source or a backup repository with the same URL uses the controller's credential. Make sure this host can sign with each required SSH key and offers each GitHub App under the name the registration uses. If it does not, grant the credential on this host or change the registration to a credential the hosts that use it already offer.
- If two installs have a workspace with the same name, connect the install whose workspace should keep it first. A workspace on the controller already has its name. If you want to keep one install's policy settings, connect it while the controller's settings are untouched and no other host has any workspace, including a create in progress.
- Give this host a stable, unused `controller.name`. If you intentionally replace an approved agent for this same host, keep its existing name.

### Connect and approve

1. Stop Menagerie on the workspace host with `docker compose stop`. Save its current Compose and configuration files for rollback.
2. Keep its data volume, mounts and agent settings. Use the controller's image version. In `config.yml` remove `oidc`, `listen`, `agents`, `template-versions` and `alerts`. Add the `controller` block and remove the published ports from Compose. [Add a workspace host](add-hosts.md#add-a-workspace-host) shows where to get the address and fingerprint.
3. Run `docker compose up -d` and read the agent log with `docker compose logs menagerie`. Compare and approve the pending key on the controller as for a new host.
4. In **Hosts**, open the joining host and read its takeover details. The workspace containers keep running, and the agent continues local commits and backups during the wait. Managers can operate the host's workspaces and mint pairing tokens once it has joined. If a credential is missing, add it on the host or change the shared registration. The controller checks again every 30 seconds. If a name is taken, review the affected folders and choose **Take over the rest**. Without a name conflict, an offer with the required credentials completes automatically. To decline a waiting offer, stop the agent and remove the host from the controller.
5. Read the takeover report. It lists the workspaces that joined, templates and repositories that were added, and what the controller kept. Templates with the same source share a registration with the newer current version and the controller's credential and runner image. Backup repositories with the same URL share the controller's registration. If the controller kept its own policy settings, the report lists the settings the host offered. An unfinished create can leave a folder that is discovered without its backup repository.

Check that the joined workspaces appear under this host in **Workspaces**. The agent puts its former controller database away as `state/menagerie.db.taken-over`. If a name was taken, finish the backup step below.

### Put the backup branch right after a name conflict

Wait until the joining host has reported again. The takeover report then offers **Commit** for the workspace that kept the name when that workspace's host is ready. Run it once on each workspace that kept its name. If both folders used the same backup repository, the last push may have been from the folder that lost the name. **Commit** pushes from the workspace that kept it even if it has no changes. A scheduled commit skips an unchanged workspace.

### Remove a folder that lost its name

Save anything you need from the folder outside `workspace-root` before you delete it. After takeover, it is no longer committed or backed up. In **Hosts**, find the folder on the host that lost the name. Choose **Remove copy**, type the folder's name, then choose **Delete this copy**. The job deletes that host's folder, containers and binding. The backup branch, the Xolotl key and named volumes stay. Check that the job succeeds and the folder disappears from **Hosts**.

### Example with two installs

You have a new controller, an install on `build-east` with `project` and `tools`, and an install on `build-west` with its own `project` and `scratch`. Both `project` folders back up to the same repository, and you want to keep the `build-east` workspace and policy settings.

1. Take backups of both installs. Verify both workspace roots and compare the SSH keys and GitHub Apps with the registrations they will use.
2. Leave the new controller's policy settings alone. Change `build-east` to an agent, approve its key and read the report. **Workspaces** shows `project` and `tools` on `build-east`.
3. On `build-west`, make sure it offers the credentials that the controller now lists on the shared registrations. Change it to an agent, approve its key and verify that the takeover names `project` on `build-east` as the workspace that keeps the name.
4. Choose **Take over the rest**. The report shows `scratch` joined and the `build-west` folder `project` left on disk. Once the host reports again, choose **Commit project** in the report and check that the job succeeds on `build-east` and its commit is on the backup branch.
5. Save any work you need from the `build-west` folder. Remove that folder from its host entry. **Workspaces** shows `project` and `tools` on `build-east` and `scratch` on `build-west`.

## Make the agent its own install again

If you changed your mind before confirming a takeover that is waiting, stop the agent, remove the host from the controller, and restore the configuration that had both roles. Once a takeover has completed, the host and its workspaces stay on the other controller as away. It cannot remove the host while those workspaces hold their names. The records remain until the host joins again. See [recovery for a lost host](https://github.com/wyrd-company/menagerie/issues/248).

To go back after takeover, stop the agent. Keep a current backup before restoring an earlier database. Restore its previous Compose and configuration files, including `oidc`, the original mounts and ports, and remove `controller`. Then choose the database that matches the image:

- **Keep this version.** In `/var/lib/menagerie/state`, set aside any `menagerie.db` and its `-wal` and `-shm` files. Copy `menagerie.db.taken-over` to `menagerie.db`, preserving owner and mode. Keep `agent.db`. Start Menagerie, sign in at its own address, and check its workspace list and backup repositories. Registrations, settings and workspace selections changed on the other controller after takeover are absent from this copy.
- **Return to 0.6.2.** Follow [Return to 0.6.2](install.md#return-to-062) with `menagerie.db.before-split`. This also gives up metadata changes made after the original database split.

Files and containers remain as they were when you stopped the agent. If you already removed a folder that lost its name, restoring the database cannot bring its files back. Keep only one install operating the workspace folders. When you rejoin the controller, use the same host name so it can reconcile this host's workspaces with the records it kept.

## Split one install into a controller and an agent

Use this when you want the install's controller to keep its registrations and settings and its workspace host to have an agent of its own.

1. If the install is still on 0.6.2, upgrade it once with both roles so it splits the database. Get the workspace host name from **Hosts**.
2. Stop the combined container and back up its volume and configuration. Make a separate copy of its data volume for the agent, preserving ownership and permissions. Keep the original volume for the controller. Keep `agent.db` and the copy of `menagerie.db` together in the agent's volume. The agent uses the copy of `menagerie.db` to hand over the same workspaces. Keep `controller-key` only in the controller's volume.
3. Start the controller with the controller configuration and its original volume. Set the Compose volume's `name` to the existing volume name if you change the Compose project name. Set `agents.listen`, publish its SSH port and take out the agent's mounts. The host shows as away until its agent connects. If the controller runs on a separate machine, copy its data and key there and point the web address at it. The controller must run as a non-root user. If the volume was owned by root, [transfer its ownership](troubleshooting.md#startup-log-errors) before starting the controller.
4. Start the separate agent with its copied volume named in Compose, the original workspace root, Docker socket, Wyrwood binding and other agent mounts. If both containers run on the same machine, give them different Compose project and container names. Keep the original agent's container name for its Wyrwood binding. Set `controller.name` to the name you recorded in **Hosts**. Compare and approve its key as the replacement for that host. Check that the host is connected and shows the same workspaces.

Before approving the agent's key, you can stop the two containers and start one container with the original configuration and volume again. Once a key has been approved for the host, the controller refuses to start with both roles. Run the approved agent separately from then on.
