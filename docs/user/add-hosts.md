---
title: Run a controller and add workspace hosts
product: menagerie
---

Use one controller to manage workspaces on several hosts. Each workspace host runs an agent. See the [installation guide](install.md) for the image and supported platforms.

## Choose where Menagerie runs

| Role | When to use it | What it needs |
| --- | --- | --- |
| Controller | One address for managers to sign in, operate workspaces, and register templates, backup repositories and policy settings. | An OpenID Connect client, HTTPS access for managers, an SSH port on a private network for agents, and one persistent data volume. |
| Agent | On every host that runs workspaces. The agent runs jobs against that host's files, containers and credentials. | A data volume, the workspace root, the host Docker socket and the Wyrwood sockets for the credentials and provisioning it uses. It connects out to the controller; it needs no published port or OpenID Connect client. |
| Single host | One host runs both roles in one container. The roles communicate inside Menagerie, so there is no SSH connection or key approval to set up. | The controller's web access and the agent's mounts and credentials, with one shared data volume. An existing single-host install can keep its configuration. [Install on one host](install.md). |

Put a separate controller on a host without workspaces. It runs as an unprivileged user and needs neither the Docker socket nor the Wyrwood sockets, workspace volume, or Git and registry credentials. Keeping workspace workloads on other hosts keeps them away from the controller's state and limits the access a controller compromise gives to the host it runs on. Managers can still ask connected agents to run jobs.

## Start a controller

1. [Configure the identity provider](install.md#configure-the-identity-provider). Put the controller behind a private HTTPS address that matches `oidc.redirect-url`.

2. Download the controller's [compose.yml](examples/controller/compose.yml) and [config.yml](examples/controller/config.yml) into a deployment folder. Set `oidc.issuer`, `oidc.client-id` and `oidc.redirect-url`. Make this file readable by UID 10001 for a new controller, or by the existing data volume's owner for a controller that already has data. Keep `workspace-root`, `controller` and all other agent settings out of this file. The controller's optional settings are `listen` for HTTP, `agents.listen` for agent connections, `template-versions` for template version checks, and `alerts` for notifications.

3. The example publishes port 8080 on loopback for your reverse proxy. It uses `agents.listen: ":8022"` inside the container. In Compose's `.env` file, set `MENAGERIE_IMAGE` to the release image you want to run (for example, `ghcr.io/wyrd-company/menagerie:0.6.3`) and set `MENAGERIE_AGENT_BIND` to a private IP address on the controller host that the agents can reach. Allow TCP port 8022 from those hosts. Keep that port off the public internet.

4. Start Menagerie and check its log:

   ```sh
   docker compose up -d
   docker compose logs menagerie
   ```

5. Sign in at the controller's HTTPS address and open **Hosts**. There are no approved hosts yet. The controller makes `state/controller-key` in its data volume and logs its SHA256 fingerprint when it starts listening for agents. Keep the private key in the volume backup. If it is lost, the controller makes another and every agent refuses it until you set `controller.host-key` to the new fingerprint and restart that agent. Verify the new fingerprint in the controller's own log before changing the agents.

## Read the Hosts page

| Field | What it shows |
| --- | --- |
| Status | **Connected** while the agent has a session, **Away** when it has none, or **Needs an update** for an incompatible agent version. **Waiting to join** means the controller has yet to finish importing an existing install. |
| Last report | Shown on an away host's card. It is when the controller last received a workspace report or inventory from that agent. An agent can stay connected long after that report. |
| Architecture | The architecture the agent runs on, such as `amd64` or `arm64`. |
| Free space | Space available on the filesystem containing `workspace-root` at the last inventory. |
| Menagerie | The version the agent reports. |
| Credentials | The GitHub Apps and SSH keys the host last offered. **Unknown** can mean no answer yet or a failed SSH key read. Check that the host is **Connected** and [check its Wyrwood binding and sockets](install.md#create-and-bind-the-workspace-host-container) if it still cannot read the keys. |
| Workspaces | The names this host holds. Follow the link to see those workspaces. |

## Add agents to an existing single-host install

Keep `oidc`, `workspace-root` and the existing mounts. Add the SSH listener to `config.yml`:

```yaml
agents:
  listen: ":8022"
```

In `compose.yml`, add this entry to the Menagerie service's existing `ports` list. Set `MENAGERIE_AGENT_BIND` in Compose's `.env` file to the host's private address that the new agents can reach.

```yaml
- "${MENAGERIE_AGENT_BIND:?set it to a private address}:8022:8022"
```

Run `docker compose up -d` and check the controller log for the listener and fingerprint. The local workspaces stay on the existing host and its agent needs no approval. Follow the next section to add each other host.

## Add a workspace host

For a host that already runs Menagerie, use [Join an existing install to a controller](join-controller.md#join-an-existing-install) to keep its workspaces and settings.

1. On the workspace host, mount the disk or share that will hold the workspace root. Create the root as the non-root user that will own the workspaces, or set its owner explicitly. The agent and its template service run as that owner. For a fresh host, replace `alice` with the workspace user's account and run:

   ```sh
   workspace_user=alice
   sudo install -d -m 0700 -o "$workspace_user" -g "$(id -gn "$workspace_user")" /srv/menagerie/workspaces
   ```

   If you keep `workspace-socket`, [create its folder](install.md#prepare-the-host-and-start-menagerie) as well. Run Wyrwood 0.7.1 or later on this host. On the controller, check the credential on each registration the host will use in **Templates** and **Backups**. Reuse a Wyrwood policy that grants those credentials on this host, or [configure one](install.md#configure-wyrwood-and-git-identities) and select it when binding the container below.

2. Download the agent's [compose.yml](examples/agent/compose.yml) and [config.yml](examples/agent/config.yml) into a deployment folder. Set `MENAGERIE_IMAGE` in its `.env` to the controller's image. On the controller host, run `docker inspect --type container --format '{{.Config.Image}}' menagerie` to see its active image reference. Use [the host mount table](install.md#prepare-the-host-and-start-menagerie) for the workspace root, optional workspace sockets, and Wyrwood consumer directory. Use the same absolute workspace root path on the host and in the container, and make `config.yml` readable by the workspace root's owner. For a custom SSH Git server, [mount its verified host key in `known_hosts`](install.md#custom-git-hosts-and-private-certificates) using the commented line in Compose.

3. On the controller, open **Hosts** and choose **Add a host**. Select **New machine**. Enter a stable name in **Host name (optional)**, then choose **Copy configuration**. Paste the `workspace-root`, `wyrwood-directory`, and `controller` settings into the downloaded `config.yml`, replacing those keys. Use the paths inside the agent container that match your mounts. An agent alone has no `oidc`, `listen`, `agents`, `template-versions` or `alerts` settings.

   ![New machine setup with the workspace root, Wyrwood directory, controller address and fingerprint](assets/hosts-add.png)

4. Set `controller.address` to the private SSH address the agent can reach. With the controller Compose example, use the IP in `MENAGERIE_AGENT_BIND` and port 8022. Before using `controller.host-key`, compare the fingerprint shown in the configuration with the fingerprint in the controller's startup log. Use it only when they match. Keep the agent's stable `controller.name`. Without it Menagerie uses the name from Docker Engine. A name already in use proposes replacing that host's key. Changing the name later makes a different host that needs its own approval.

5. [Create the container, bind it in Wyrwood, check its sockets, and start it](install.md#create-and-bind-the-workspace-host-container). Read the agent's fingerprint on the workspace host:

   ```sh
   docker compose logs menagerie
   ```

   Look for `this host made the key SHA256:...` or `this host has the key SHA256:...`. The private key is `state/agent-key` in the data volume. Keep it when you recreate the container.

6. In **Hosts**, find the host under **Waiting for approval**. Compare its entire fingerprint with the one in the agent log. Choose **Approve host** only when they match and the entry describes the intended host. The agent retries within a minute. Check that it appears as **Connected** under **Approved** and offers the credentials it needs. If the key changes during approval, choose **Review pending keys** and compare the fingerprint again.

   ![A pending host entry showing the agent fingerprint and the Approve host and Reject buttons](assets/hosts-approval.png)

If the name or fingerprint is wrong, choose **Reject**. An agent that keeps calling will appear again as pending. Stop it while you correct the configuration. If you see **Name already in use** for a different machine, give the agent another `controller.name` before restarting it.

[Create a workspace](manage-workspaces.md#create-a-workspace) on the new host to verify it can use the template and backup credentials. When the job succeeds, check the backup branch with `git ls-remote <backup-url> refs/heads/<name>`. Use the backup repository URL and the workspace name from a shell with access to that repository.

## Replace an agent's key

Use this when the agent's key has been lost or you need to retire it. Keep the workspace root and the agent's database and use the same `controller.name`.

1. Stop the agent and move `state/agent-key` out of its data volume if it still exists. Start the agent. It generates a key and logs the new fingerprint.
2. On **Hosts**, look for **Name already in use** beside the intended host. Compare the new fingerprint with its agent log, then choose **Approve host**. The controller ends the old key's session, retires that key, and keeps the host and its workspace records.
3. Check that the host is connected again. An agent running in the controller's own process has no key to replace.

## Remove a host

Delete the host's workspaces before removing it. Removal is refused while it has a workspace, including a create in progress. If the host also has folders whose names belong to workspaces elsewhere, [remove those folders first](join-controller.md#remove-a-folder-that-lost-its-name) if you want Menagerie to delete them. Otherwise they stay on the host without backups.

Stop the agent. In **Hosts**, choose **Remove host** on its card, read the confirmation, and choose **Remove host** again to confirm. Check that the host is gone from **Approved**. The controller's own host has no **Remove host** button while both roles run together. If you start its agent again, its key needs approval again. To see what a disconnected host retains, see [When a host is away](troubleshooting.md#when-a-host-is-away).

### Replace a host that will not return

An away host keeps its workspace names, and you cannot remove the host while it has any workspaces. Prepare the replacement with its own Docker Engine, Wyrwood binding and credentials. Set the agent's `controller.name` to the old host's name and keep the agent stopped. Restore the agent's data and the whole workspace root from host backups if available. Finish restoring every workspace, including any you restore from Git branches, before you start the agent and approve its key as a replacement. As soon as the agent recognizes one workspace's Git repository in the restored root, Menagerie can treat workspaces still missing as deleted and drop their records. Git branches hold only committed files.

If the replacement has an empty root, the controller keeps the old records until the agent can verify the root or you accept it. Accepting a replacement root gives up the records and settings of the workspaces still missing. Follow [Accept another folder as the workspace root](troubleshooting.md#accept-another-folder-as-the-workspace-root) only after deciding which data to restore. See the [open issue about recovering a lost host](https://github.com/wyrd-company/menagerie/issues/248).
