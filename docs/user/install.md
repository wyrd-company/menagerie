---
title: Install and upgrade Menagerie
order: 2
install: true
product: menagerie
---

Run Menagerie on one Linux host with Docker Engine on `amd64` or `arm64`. The image is `ghcr.io/wyrd-company/menagerie:<version>`. For several workspace hosts, [run a controller and add agents](add-hosts.md).

For a complete list of configuration keys, see the [Configuration reference](reference/configuration.md), or download the working [compose.yml](examples/compose.yml) and [config.yml](examples/config.yml) examples.

## Prerequisites

Before the container starts, prepare:

- An OpenID Connect provider with a public client for Menagerie and a group named `menagerie_managers`.
- A Git repository that Menagerie may push workspace backups to, and a Git identity held by Wyrwood as an OpenBao Transit key (a GitHub App, an SSH key, or both).
- A Wyrwood agent on the host (`0.7.1` or later for provisioning and restart recovery) and a policy for Menagerie.
- A workspace root folder on the host for all workspaces.

## Configure the identity provider

Register Menagerie as a **public** client (no client secret, authorization code flow with PKCE `S256`). Allow the redirect URI `https://<menagerie-host>/auth/callback`, where `<menagerie-host>` is the HTTPS hostname managers open in their browsers. Release the `groups` claim and create the fixed group `menagerie_managers` containing the operators who manage the fleet.

Pocket ID v3 enables PKCE for public clients and includes `groups` in the ID token automatically.

Set `oidc.issuer`, `oidc.client-id`, and `oidc.redirect-url` in `/etc/menagerie/config.yml`. See the [Configuration reference](reference/configuration.md#settings) for `oidc.scopes`.

## Configure Wyrwood and Git identities

SSH and GitHub App private keys stay in OpenBao; Menagerie uses Wyrwood's sockets (`vault.sock` and `ssh-agent.sock`) for signing and holds short-lived GitHub App installation tokens in memory. See [How credentials, backups, and provisioning work](credentials-and-provisioning.md) for the security model.

### GitHub App

Create a GitHub App on the account that owns the repositories. Grant it **Contents: Read and write** and no other permission, and disable its webhook. Install it on each backup repository and private template repository. Generate a private key, then import it into OpenBao's Transit engine as a non-exportable RSA key:

```sh
openssl pkcs8 -topk8 -nocrypt -in app.private-key.pem -outform DER | base64 -w0 > app-key.b64
bao transit import transit/keys/menagerie-github-app @app-key.b64 type=rsa-2048
rm app-key.b64 app.private-key.pem
```

The `vault` CLI takes the same arguments. The importing token needs `read` on `transit/wrapping_key` and `update` on `transit/keys/menagerie-github-app/import`. If the key is lost, generate a new key in the App's settings and import it again. Set the App's `name`, `app-id`, and `transit-key` under `github-apps` in `config.yml`, repeating for each additional App under its own Transit key.

### SSH identity

Each backup repository and each template names the SSH key it authenticates with from the keys Wyrwood's agent offers, and Menagerie offers that repository its key alone. Offer each key in Menagerie's Wyrwood policy below, then choose it when registering the repository or template. The registration form shows the key's public key to add to the Git host.

GitHub accepts a deploy key on one repository only, so give each repository its own Transit key, or share one machine user's SSH key with write access to backup repositories and read access to template repositories.

### Write the Wyrwood policy

Write a Wyrwood policy for Menagerie that grants `update` on `transit/sign/<key>/sha2-256` for each GitHub App key, offers each SSH Transit key, grants `read` on `<kv-mount>/data/<path>` for each configured registry secret, and mounts the consumer directory at `/run/wyrwood`:

```yaml
name: menagerie
openbao:
  agent-token-renewal: true
  policy: |
    path "transit/sign/menagerie-github-app/sha2-256" { capabilities = ["update"] }
    path "transit/keys/menagerie-ssh" { capabilities = ["read"] }
    path "transit/sign/menagerie-ssh" { capabilities = ["update"] }
    path "kv/data/menagerie/ghcr" { capabilities = ["read"] }
ssh:
  transit-keys:
    - menagerie-ssh
contract:
  mount-target: /run/wyrwood
```

Omit the SSH lines when using only a GitHub App, or omit the App key line when using only SSH. Add extra `transit/sign` paths for additional Apps and extra key paths plus `transit-keys` entries for additional SSH keys.

Bind the container `menagerie` to this policy during host installation below, giving the binding an **access group** that Menagerie's user has (for example the group owning the workspace root).

### Prepare the host for workspace provisioning

To let Menagerie automatically provision Wyrwood bindings and Xolotl client keys for templates that declare `customizations.menagerie`, prepare the host once. Keep [the agent's data](backup-menagerie.md) with your host backups because it records the bindings and keys Menagerie provisioned.

1. Create an Ed25519 Transit key (for example `menagerie-operator`) and add it plus read access for Xolotl's scoped key secret to Menagerie's Wyrwood policy:

```yaml
openbao:
  policy: |
    path "transit/keys/menagerie-operator" { capabilities = ["read"] }
    path "transit/sign/menagerie-operator" { capabilities = ["update"] }
    path "kv/data/menagerie/xolotl" { capabilities = ["read"] }
ssh:
  transit-keys:
    - menagerie-operator
```

2. Write a shared Wyrwood policy for this host's workspaces that scopes Xolotl client key reads to this host's key policy:

```yaml
name: host-sample-workspace
openbao:
  agent-token-renewal: true
  policy: |
    path "secret/data/xolotl/keys/host-sample/{{binding.xolotl_key_name}}" { capabilities = ["read"] }
contract:
  mount-target: /run/wyrwood
```

3. Configure `provisioning.wyrwood` and `provisioning.xolotl` as shown in [Configure limits, alerts, commits, and sockets](configure-operations.md#configure-workspace-provisioning) and restart Menagerie.
4. Start a job on a workspace with a provisioning declaration. It fails and reports the operator key's fingerprint while Wyrwood records the key as pending under `menagerie-<agent>`.
5. In the Wyrwood web interface, open **Operator keys**, verify the fingerprint, and approve the key with:

| Grant | Value |
| --- | --- |
| **Agents** | Only this host's agent |
| **Policies** | Only the policies managers may select, such as `host-sample-workspace` (never Menagerie's own policy) |
| **Read** and **Bind** | On |
| **Policy write** | Off |

When Menagerie later needs another workspace policy, choose **Edit grant** on its operator key in Wyrwood, add the policy to **Policies**, and choose **Save**. No new Transit key, Menagerie configuration change, or restart is required.

## Prepare the host and start Menagerie

Download both [compose.yml](examples/compose.yml) and [config.yml](examples/config.yml) into a deployment folder on the host (for example `~/menagerie`). Set `MENAGERIE_IMAGE` in Compose's `.env` file to pin the image you want to run. Edit `config.yml` with your OIDC provider, workspace root, Wyrwood directory, and GitHub Apps, and edit `compose.yml` (or set `MENAGERIE_WORKSPACE_ROOT`, `MENAGERIE_WORKSPACE_SOCKETS`, and `WYRWOOD_CONSUMER_DIRECTORY`) so the host mounts match your paths:

| Mount or setting | Purpose |
| --- | --- |
| Workspace root mounted at the same path on host and container | Devcontainers bind-mount their workspace folder through the host Docker daemon, so the host and container paths must match `workspace-root`. |
| Workspace socket folder mounted at the same path on host and container | Each devcontainer mounts its own socket subfolder from `workspace-socket.folder`. Omit both the mount and config key to run without workspace sockets. |
| Seccomp profiles that templates name, at the path in the template | Needed when a template's `securityOpt`, or `--security-opt` in its `runArgs`, names a profile file outside the workspace root (`seccomp=/path/to/profile.json`). Menagerie reads the file inside its own container and sends its content to Docker. On every workspace host, mount the file's folder read-only at that path and make the file readable by the workspace root's owner. |
| `/var/run/docker.sock` | Allows the workspace service to manage devcontainers and throwaway containers for hooks and `initializeCommand`. |
| Wyrwood consumer directory at `/run/wyrwood` | Provides `vault.sock` and `ssh-agent.sock` at `wyrwood-directory`. Use long-form `type: bind` with `create_host_path: false` so Docker never creates a missing directory as root. |
| `SSH_AUTH_SOCK=/run/wyrwood/ssh-agent.sock` | Required when using an SSH Git identity; omit when using only GitHub Apps. |
| `config.yml` mounted read-only at `/etc/menagerie/config.yml` | Configuration read by both services. |
| `SSL_CERT_FILE` and CA bundle mount | Optional; required for private Git servers signed by a private CA. |
| Volume at `/var/lib/menagerie` | Stores `state/menagerie.db` and `state/agent.db`, Toha's template cache, `/var/lib/menagerie/toha/session-key`, service home, and upgrade candidates. Back up this volume with the host. |
| `restart: unless-stopped` | Restarts Menagerie when either service exits and lets Wyrwood recover it after host reboots. |
| Port `8080` | Web UI and Workspace API; bind to a private address behind your HTTPS reverse proxy. |

If you enabled `workspace-socket`, create its folder before the first start, owned by the workspace root's owner:

```sh
sudo install -d -m 0700 -o "$(stat -c %u /srv/menagerie/workspaces)" -g "$(stat -c %g /srv/menagerie/workspaces)" /srv/menagerie/sockets
```

### Create and bind the workspace host container

Create the consumer directory with the user and group of the running Wyrwood agent. On the host, use `ps -eo user,group,args | grep '[w]yrwood agent daemon'` to find them. Replace `wyrwood` below if the process runs as another account, and use your configured consumer path if it differs.

```sh
wyrwood_user=wyrwood
wyrwood_group=wyrwood
consumer=/run/wyrwood/containers/menagerie
sudo install -d -m 0700 -o "$wyrwood_user" -g "$wyrwood_group" "$consumer"
docker compose create
```

In Wyrwood, open **Bindings** and choose **Add binding** for Menagerie. Choose the `name` key for a fixed container name, including `menagerie` in these examples. If your deployment uses Compose-generated names, choose the `compose` key for the project and service and use the consumer directory Wyrwood shows as the bind source. Select the policy and access group. For a group outside the list, choose **Another numeric GID** if offered and enter its host GID. Otherwise choose a group the Wyrwood agent can assign.

Check **Ready** on the binding's **Status** tab. The **Bindings** list shows **Conforms**. Confirm both host sockets before starting Menagerie:

```sh
consumer=/run/wyrwood/containers/menagerie
sudo ls -l "$consumer/vault.sock" "$consumer/ssh-agent.sock"
sudo test -S "$consumer/vault.sock" && sudo test -S "$consumer/ssh-agent.sock" &&
  docker compose up -d
docker compose logs menagerie
```

If the sockets are missing, correct the directory owner or binding access group. Wyrwood checks again on Docker events and periodically. If Menagerie is already running and **Hosts** still shows stale credentials once the sockets are ready, restart Menagerie to reconnect. If you changed its mounts, use `docker compose up -d` to recreate it with the new mounts.

Verify that the startup log prints the non-root user matching the workspace root's owner:

```text
menagerie: services run as menagerie (uid 1000, gid 1000, groups 1000,998,999), the owner of /srv/menagerie/workspaces; the template service has groups 1000,998
```

### Service user and volume ownership

Both services run as the owner of `workspace-root` (following symlinks if `workspace-root` or `wyrwood-directory` is a link). For a workspace host with a non-root owner:

- The Wyrwood binding must grant an access group that this user belongs to.
- `/etc/menagerie/config.yml` must be readable by this user.
- `/var/lib/menagerie` must be a fresh empty volume or one written by this user, with real directories (not symlinks) for `toha`, `home`, `candidates`, `state`, and `provisioning`. If the owner of `workspace-root` changes, stop Menagerie and change ownership of `/var/lib/menagerie` and its contents to the new UID and GID (for example using `chown -R <uid>:<gid>` from a temporary container mounting `menagerie-data`) rather than removing the volume. Removing `menagerie-data` deletes `state/menagerie.db` and `state/agent.db`, discarding registered templates, backup repository assignments, policy selections, and recorded Wyrwood bindings and Xolotl keys.

### Custom Git hosts and private certificates

| Host | Identity | Container requirement |
| --- | --- | --- |
| GitHub (`https://`) | GitHub App | None; the image trusts GitHub's certificates. |
| GitHub Enterprise Server (`https://`) | GitHub App with `server` | Custom CA bundle when signed by a private authority. |
| GitHub (SSH) | SSH identity | None; `/etc/ssh/ssh_known_hosts` includes GitHub's host keys. |
| Other host (SSH) | SSH identity | Mount a `known_hosts` file at `/etc/ssh/ssh_known_hosts:ro` on every workspace host that uses it. Add the verified key for the Git server and port. Include GitHub's host keys in the file if you also use GitHub over SSH. |
| Other host (`https://`) | None | Public templates only. |

For a non-default SSH port, put the host in brackets and put the port after it. Replace the sample host, port and key with the ones you verified for your server.

```text
[git.example.test]:2222 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIK+M2+QSZbv+We2bYCa8ZiwOCLYJShmyLJFYwvGgc3Si
```

To trust a private certificate authority, append it to the image's CA bundle and set `SSL_CERT_FILE`:

```sh
docker run --rm --entrypoint cat ghcr.io/wyrd-company/menagerie:<version> /etc/ssl/certs/ca-certificates.crt > ca-bundle.pem
cat private-authority.pem >> ca-bundle.pem
```

```yaml
environment:
  SSL_CERT_FILE: /etc/menagerie/ca-bundle.pem
volumes:
  - ./ca-bundle.pem:/etc/menagerie/ca-bundle.pem:ro
```

## Upgrade Menagerie

[Back up each host's data and configuration](backup-menagerie.md) first. On a workspace host, check that the workspace root is mounted at its configured path. Let running Menagerie jobs finish before you recreate the container. An older release refuses to start on a database with a schema it cannot read. To roll back across a schema change, restore the database or volume you backed up before the upgrade.

Set `MENAGERIE_IMAGE` to the target release tag and run:

```sh
docker compose pull
docker compose up -d
docker compose logs menagerie
```

A single-host install can keep its configuration. When upgrading a controller and agents, upgrade them in any order. Use the same target image version for every container. When two sides use different protocol versions, **Hosts** shows that the host needs an update. Its containers and local commits and backups continue, but managers cannot run jobs, answer interviews or mint pairing tokens on that host until its agent and controller can connect again. Check **Hosts** after the upgrade to see that each agent has reconnected and reported its workspaces.

### Upgrade from 0.6.2

The first start divides `state/menagerie.db` into a controller database of the same name and an agent database named `state/agent.db`. It saves the original as `state/menagerie.db.before-split`. This step does not restart workspace containers. If interrupted, it completes at the next successful start. Upgrade with the existing configuration before splitting one install into a separate controller and agent. If Menagerie cannot recognize the workspace root, [check the mount and startup log](troubleshooting.md#the-workspace-root-is-not-the-one-it-was).

### Return to 0.6.2

If this host joined another controller and lost a workspace name, [protect the shared backup branch](join-controller.md#protect-shared-backup-branches-before-rolling-back) before restoring the database.

1. Stop Menagerie and [back up the current state](backup-menagerie.md#copy-the-volume-and-workspaces-while-menagerie-is-stopped). Keep a copy of the configuration you used on 0.6.2.

2. From `/var/lib/menagerie/state`, move any current `menagerie.db`, `menagerie.db-wal` and `menagerie.db-shm` to your backup folder outside the volume. Copy the archived database while keeping its owner and mode. For a local Docker volume, use your deployment's data volume name in this command:

   ```sh
   volume=menagerie_menagerie-data
   state="$(docker volume inspect --format '{{ .Mountpoint }}' "$volume")/state" &&
     sudo cp -p "$state/menagerie.db.before-split" "$state/menagerie.db"
   ```

3. Restore the 0.6.2 configuration with both roles and set `MENAGERIE_IMAGE` to `ghcr.io/wyrd-company/menagerie:0.6.2`. Start it with `docker compose up -d`. Sign in and verify that your workspaces and backup repository registrations are present.

The old database lacks later registrations and policy selections. Workspace folders and containers stay on the host. Check for workspaces created after the restored database and reattach their backup repositories with **Move backups** if they have no assignment. When you upgrade again, Menagerie divides the database anew and keeps the newer release's earlier `agent.db` as `agent.db.replaced`. See [Make the agent its own install again](join-controller.md#make-the-agent-its-own-install-again) for the effect on a controller that took over this host.

### Roll back from 0.6.0 to 0.5.x

Before upgrading to `0.6.0`, back up the workspace folders (including each workspace's `.toha.json`) along with the `/var/lib/menagerie` volume. Creating or upgrading a workspace on `0.6.0` writes `.toha.json` with a `$schema` ending in `/applied-record/2`, which Menagerie `0.5.x` cannot read.

1. Stop Menagerie and restore the pre-upgrade `/var/lib/menagerie` volume.
2. Check each workspace's `.toha.json` for `/applied-record/2`.
3. For a pre-existing workspace whose template files still match its pre-upgrade record, restore its pre-upgrade `.toha.json`. If a template upgrade changed template files, save any commits and uncommitted work made since the backup, then restore the matching template files and record together.
4. Keep any workspace created on `0.6.0` intact for when you return to `0.6.0` or later.

### Upgrade to 0.6.0 with the templates key

Menagerie `0.6.0` refuses to start if `config.yml` still contains a `templates` key (even an empty list). Remove `templates` before starting `0.6.0`. If you are still on `0.4.2` or earlier with templates in `config.yml`, upgrade to `0.5.0` first to import them.

### Upgrade across earlier 0.5.x and 0.4.2 releases

- **From 0.5.3 or earlier (workspace deletion):** Starting in `0.5.4`, another container's bind mount no longer blocks deletion. Update any API automation sending `POST /api/jobs` with `"operation": "delete"` to check for dependent containers before deleting.
- **From 0.5.1:** Back up `/var/lib/menagerie`, upgrade the container (`github-app` keeps working as an App named `github-app`), optionally switch existing entries to explicit credentials via **Change credential**, and update API clients calling `POST /api/backup-repositories` or `POST /api/templates` to send `credential` for SSH and App-served HTTPS URLs.
- **From 0.5.0:** Back up `/var/lib/menagerie`, start the new release once with `workspace-repository` still present so it imports once as a backup repository, then remove `workspace-repository` from `config.yml`.
- **From 0.4.2:** Upgrade Wyrwood controller and agents to `0.7.1` first (see [Upgrade Wyrwood](configure-operations.md#upgrade-wyrwood)), back up `/var/lib/menagerie`, repair any unparseable `.devcontainer/devcontainer.json`, set `provisioning.xolotl.key-policy` if using Xolotl, verify workspace names match `^[a-z0-9][a-z0-9_-]{0,62}$`, ensure `templates` entries point to SemVer tags, run `0.5.0` once to import templates, configure required policies and groups on **Policies**, and stop passing `templateId` on upgrade API requests.
