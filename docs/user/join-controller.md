---
title: Join an existing install to a controller
product: menagerie
---

Turn an existing single-host install into an agent to manage its workspaces from another Menagerie. The workspaces stay on their current host and keep their containers. Menagerie calls the import of an existing install a takeover, whether it completes automatically or waits for you to settle a name conflict. You can also split the two roles of an existing install and keep its controller.

## Join an existing install

### Before you connect

- [Back up both the configuration and data](backup-menagerie.md). Check that `workspace-root` is mounted, that it contains your workspace folders, and that the new container will use the same host paths and data volume. Let ongoing jobs finish so their results can be included.
- Compare the credentials on this host with the registrations already on the controller. A template with the same source or a backup repository with the same URL uses the controller's credential. Make sure this host can sign with each required SSH key and offers each GitHub App under the name the registration uses. If it does not, grant the credential on this host or change the registration to a credential the hosts that use it already offer.
- If two installs have a workspace with the same name, connect the install whose workspace should keep it first. A workspace on the controller already has its name. If you want to keep one install's policy settings, connect it while the controller's settings are untouched and no other host has any workspace, including a create in progress.
- Review the required policies on the controller and the joining host's Wyrwood operator key grant. When the controller keeps its settings, its required policies are added to every workspace that joins. Decide whether those workspaces should get the access those policies grant, and check that this host's grant covers them. If it does not, change the settings or the host's grant before connecting.
- Give this host a stable, unused `controller.name`. If you intentionally replace an approved agent for this same host, keep its existing name.
- If you turn the agent back into its own install after joining, its controller still shows the host as **Away** and reserves its workspace names. Decide whether you can leave those names reserved before you join. [Make the agent its own install again](#make-the-agent-its-own-install-again) explains how to release them.

### Connect and approve

1. On the controller, open **Hosts**, choose **Add a host**, and select **Existing Menagerie install**. Enter the stable host name and choose **Copy configuration**. This option gives only the `controller` block. Use the SSH address this host can reach and compare the displayed `controller.host-key` with the fingerprint in the controller's startup log.

   ![Existing install setup showing the controller block and the keys to remove](assets/hosts-add-existing.png)

2. On the workspace host, save its existing Compose and configuration files for rollback, then stop its Menagerie container with `docker compose stop menagerie`. Its workspace containers keep running. Keep the original data volume and mounts. In `config.yml` keep its `workspace-root`, `wyrwood-directory` and other agent settings. Remove `oidc`, `listen`, `agents`, `template-versions` and `alerts`, then add the copied `controller` block. Remove Menagerie's published ports from Compose.

3. Set `MENAGERIE_IMAGE` to the controller's image version. Run `docker compose pull`, `docker compose up -d` and `docker compose logs menagerie`. Under **Waiting for approval** on the controller, compare the agent fingerprint with the log on the workspace host, then choose **Approve host**. The first start on an install from 0.6.2 saves the database for rollback and divides it into controller and agent data.

4. On the joining host's card in **Hosts**, review **What this host brings**. The workspace containers keep running and local commits and backups continue while it waits. If the panel lists missing credentials, grant them on the host or update the shared registrations. The controller checks again every 30 seconds.

   If a name is taken, review **Folders whose backups will stop** and choose **Take over the rest**. If more names are taken while you read, check the **Newly taken** entries and choose **I’ve read the updated list** before confirming. Without a name conflict, a host with the required credentials joins automatically. To decline a waiting takeover, stop the agent, then choose **Remove host** on its card and confirm.

   ![A waiting takeover showing which folder will stop backing up and which host keeps the name](assets/hosts-takeover.png)

5. Once the host joins, open **What came with this host** on its card. The report lists the workspaces, templates, repositories and policy settings that came with the host, and what the controller kept. Templates with the same source share a registration with the newer current version and the controller's credential and runner image. Backup repositories with the same URL share the controller's registration. If the controller kept its own policy settings, the report lists the settings the host offered. An unfinished create can leave a folder that is discovered without its backup repository.

   On **Hosts**, check the card's **Workspaces** list to confirm which workspaces joined. The **Workspaces** page shows host names only when several hosts are approved. The agent archives its former controller database under `state/menagerie.db.taken-over` or a numbered variant.

6. If an imported template shows **Not checked yet**, choose **Check versions** in **Templates**. A new workspace from that template can show **Unknown version** until the controller finds the tag for its applied commit.

7. Verify a backup. [Commit from inside a workspace](manage-workspaces.md#commit-from-inside-a-workspace) if you configured its socket, or make a change and wait for the next scheduled commit if you use `auto-commit`. Check the workspace's branch on the Git server. If a name was taken, also run the **Commit** action for that name in **Hosts** as described below.

### Put the backup branch right after a name conflict

Wait for the joining host's first report after takeover and for the host that kept the workspace to be ready. On the joining host's card, choose **Commit** followed by the workspace name. Check that the job completes on the host that kept the workspace and that its files are on the backup branch.

If both folders used the same backup repository, the last push may have come from the folder that lost the name. **Commit** pushes the workspace that kept its name even if it has no changes. A scheduled commit skips an unchanged workspace.

![The joining host's card with a Commit shared reminder and the takeover report](assets/hosts-followup.png)

### Remove a folder that lost its name

Save anything you need from the folder outside `workspace-root` before you delete it. After takeover, it is no longer committed or backed up. In **Hosts**, find the folder on the host that lost the name. Choose **Remove copy**, type the folder's name, then choose **Delete this copy**. The job deletes that host's folder, containers and binding. The backup branch, the Xolotl key and named volumes stay. Check that the job succeeds and the folder disappears from **Hosts**.

### Example with two installs

You have a new controller, an install on `host-b` with `shared` and `harbour`, and an install on `host-a` with its own `shared` and `orchard`. Both `shared` folders back up to the same repository. You want `host-b` to keep the name and bring its policy settings.

1. Back up both installs. Verify both workspace roots and compare their credentials and policy grants.
2. Leave the new controller's policy settings alone. Make `host-b` an agent, approve its key and open **What came with this host**. In **Hosts**, the card for `host-b` lists `shared` and `harbour`.
3. Check that `host-a` offers the credentials on the shared registrations. Make it an agent and approve its key. The takeover shows that `shared` on `host-b` keeps the name.
4. Choose **Take over the rest**. The report shows that `orchard` joined and that the other `shared` folder stayed on disk. Once `host-a` has reported again, choose **Commit shared** on its host card. Verify that the job succeeds on `host-b` and the backup branch holds its files.
5. Save any work you need from the `host-a` folder. Choose **Remove copy**, type `shared` and choose **Delete this copy**. **Workspaces** shows `shared` and `harbour` on `host-b` and `orchard` on `host-a`.

![The Remove copy confirmation with shared typed as the folder name](assets/hosts-remove-copy.png)

The recording shows the existing install setup, approval and confirmation, workspaces grouped by host, a new workspace on the joining host, and the Commit and Remove copy jobs.

![Recording of enrolling an existing install, handling a taken workspace name, and removing its extra folder](assets/hosts-demo.gif)

## Make the agent its own install again

If you changed your mind before confirming a takeover that is waiting, stop the agent, remove the host from the controller, and restore the configuration that had both roles. After a completed takeover, returning to a standalone install leaves the host **Away** on the other controller. It keeps the workspace records and their names reserved. To manage the workspaces there again, reconnect under the same host name. To release their names and remove the host, reconnect it and delete its workspaces first. Back up any files you want to keep before deleting them. While the host is away, its controller has no action to release the names or remove the host. [Open issue about removing a lost host](https://github.com/wyrd-company/menagerie/issues/248).

### Protect shared backup branches before rolling back

Restoring either database can put a folder that lost its name back on the original backup repository. Its next commit can overwrite the backup branch of the workspace that kept the name.

If you no longer need the extra folder, save your work and [remove the copy](#remove-a-folder-that-lost-its-name) from the controller before rolling back. To keep the folder, leave `auto-commit` and `workspace-socket` out of the configuration you restore below.

After the install starts, [use **Move backups**](manage-backups.md#move-a-workspaces-backups) on each workspace that lost its name and move it to a separate repository. Until the move succeeds, leave scheduled commits and the workspace socket off. Avoid actions that can push to the shared branch, including **Commit**, **Delete**, **Upgrade** and **Apply branch**.

On each workspace that kept its name, [commit from inside the workspace](manage-workspaces.md#commit-from-inside-a-workspace) if its socket is enabled, or make a change and wait for the next scheduled commit. Check its files on the original backup branch.

### Restore the database

To go back after takeover, stop the agent and [back up its current state](backup-menagerie.md#copy-the-volume-and-workspaces-while-menagerie-is-stopped). Restore its previous Compose and configuration files, including `oidc`, the original mounts and ports, and remove `controller`. Then choose the database that matches the image:

- **Keep this version.** Use the newest takeover archive. On the agent, check `docker compose logs menagerie` for the last line that says `the database of the earlier install is kept as`. The path can be `menagerie.db.taken-over` or a numbered file such as `menagerie.db.taken-over-2` after another takeover. Record the path with your backups in case the log rotates. From `/var/lib/menagerie/state`, move any current `menagerie.db` and its `-wal` and `-shm` files to your backup folder outside the volume. Copy the archive to `menagerie.db` and any matching archive `-wal` and `-shm` files to `menagerie.db-wal` and `menagerie.db-shm`, preserving ownership and permissions. Keep `agent.db`. Start Menagerie, sign in at its own address, and check its workspace list and backup repositories. Registrations, settings and workspace selections changed on the other controller after takeover are absent from this copy.
- **Return to 0.6.2.** Follow [Return to 0.6.2](install.md#return-to-062) with `menagerie.db.before-split`. This also gives up metadata changes made after the original database split.

Files and containers remain as they were when you stopped the agent. [Check backup assignments for workspaces made after the restored database](backup-menagerie.md#recover-a-lost-database). If you already removed a folder that lost its name, restoring the database cannot bring its files back. Keep only one install operating the workspace folders. When you rejoin the controller, use the same host name so it can reconcile this host's workspaces with the records it kept.

## Split one install into a controller and an agent

Use this when you want the install's controller to keep its registrations and settings and its workspace host to have an agent of its own.

1. If the install is still on 0.6.2, upgrade it once with both roles so it splits the database. Get the name of the controller's own workspace host from **Hosts**.

2. Back up the combined container's configuration and data. Let its jobs finish before you stop it. Keep its original data volume for the controller, which already holds all the registrations and workspace settings. Create a new agent volume and copy only the agent's database, any SQLite sidecar files, and its agent key if present. Leave `menagerie.db` and `controller-key` in the controller's volume.

   Run these commands from the combined container's Compose folder on its Docker host. Set `source_volume` to the existing data volume name and `agent_volume` to a new name.

   ```sh
   source_volume=menagerie_menagerie-data
   agent_volume=menagerie_agent-data
   image="$(docker compose images --quiet menagerie)"
   docker compose stop
   docker volume create "$agent_volume"
   docker run --rm --user 0:0 --entrypoint sh \
     --mount "type=volume,src=$source_volume,dst=/source,readonly" \
     --mount "type=volume,src=$agent_volume,dst=/agent" \
     "$image" -ec '
       test -f /source/state/agent.db
       test -z "$(ls -A /agent)"
       mkdir /agent/state
       chown --reference=/source /agent
       chmod --reference=/source /agent
       chown --reference=/source/state /agent/state
       chmod --reference=/source/state /agent/state
       for file in agent.db agent.db-wal agent.db-shm agent-key; do
         if [ -f "/source/state/$file" ]; then
           cp -p "/source/state/$file" "/agent/state/$file"
         fi
       done
     '
   ```

3. Once the copy succeeds, run `docker compose rm -f menagerie` in the original deployment folder to free the stopped container's name. Keep both volumes. Start the controller with the controller configuration and its original volume. Set the Compose volume's `name` to the existing volume name if you change the Compose project name. Set `agents.listen`, publish its SSH port and take out the agent's mounts. The host shows as away until its agent connects. If the controller runs on a separate machine, copy its data and key there and point the web and agent addresses at it. If the SSH address changes, update `controller.address` on the agents that already connect to it. The controller must run as a non-root user. If the volume was owned by root, [transfer its ownership](troubleshooting.md#startup-log-errors) before starting the controller.

4. Start the separate agent with its copied volume named in Compose, the original workspace root, Docker socket, Wyrwood binding and other agent mounts. If both containers run on the same machine, give them different Compose project and container names. Keep the original agent's container name for its Wyrwood binding. Set `controller.name` to the name you recorded in **Hosts**. Compare and approve its key as the replacement for that host. Check that both the former local host and any other hosts are connected and still show their workspaces. [Commit from inside a workspace](manage-workspaces.md#commit-from-inside-a-workspace) on the former local host if its socket is enabled, or wait for a scheduled commit of changed files. Verify the commit in its backup repository.

Before approving the agent's key, you can stop the two containers and start one container with the original configuration and volume again. Once a key has been approved for the host, the controller refuses to start with both roles. Run the approved agent separately from then on.
