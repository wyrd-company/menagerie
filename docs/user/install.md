---
title: Installation
order: 2
install: true
product: menagerie
relationships:
  references:
    - menagerie
    - configuration
    - authentication
    - menagerie-has-host-root
---

Menagerie runs as one container on a Linux host with Docker Engine, on
`amd64` or `arm64`. The image is `ghcr.io/wyrd-company/menagerie:<version>`.
Both of its services use the host's Docker daemon and a Unix socket inside
the container, so there is no standalone service for macOS or Windows.

Before the container starts, you need:

- an OpenID Connect provider with a public client for Menagerie and a group
  named `menagerie_managers`;
- a Git repository that Menagerie may push workspace backups to, and a Git
  identity for it that Wyrwood holds as an OpenBao Transit key: a GitHub
  App, an SSH key, or both (see [Git identity](#git-identity));
- a Wyrwood agent on the host, and a policy for Menagerie;
- the workspace root: one folder on the host for every workspace.

## Identity provider

Register Menagerie as a **public** client: no client secret, authorization
code flow with PKCE (`S256`). Allow the redirect URI
`https://<menagerie host>/auth/callback`. Release the `groups` claim, and
create the group `menagerie_managers` with the people who manage the fleet.
The group name is fixed.

Pocket ID v3 enables PKCE for public clients and puts `groups` in the ID token.

Set `oidc.issuer`, `oidc.client-id` and `oidc.redirect-url` in the
configuration. See [Configuration](configuration.md#identity-provider).

## Wyrwood

SSH and GitHub App private keys stay in OpenBao; Menagerie uses Wyrwood for
signing and holds short-lived GitHub App installation tokens in memory.
Separately, it generates and stores the interview signing key at
`/var/lib/menagerie/toha/session-key` in its data volume. Wyrwood gives the
container a directory of sockets:

- `vault.sock` signs the GitHub App's JWTs with the App's Transit key, when
  `github-app` is configured, and reads registry credentials from OpenBao,
  when `registry-credentials` is configured. Both use the binding's own
  token.
- `ssh-agent.sock` signs Toha's SSH template fetches and Menagerie's SSH
  backup pushes with the SSH key each template or backup repository names,
  when the policy offers it. With
  [provisioning](#provisioning) it also signs with the operator key.

### Git identity

Choose how Menagerie authenticates to its Git hosts:

- **GitHub App**: the recommended way for GitHub. Install an App on the
  backup repositories and on each private template repository, with the
  Contents permission set to read and write. Each organization can have an
  App of its own; each backup repository and template names the App it
  uses. Menagerie
  mints a short-lived token for one repository at a time: write for
  backups, read for templates. No machine user is needed. Backups and
  private templates use `https://` URLs. See
  [Configuration](configuration.md#github-app).
- **SSH identity**: for other Git hosts, or for GitHub without an App. Each
  backup repository and template names the SSH key it uses; see below.
- **Both**: the App for repositories on GitHub, and SSH for other hosts.
  Each URL uses the identity its scheme and host select.

#### GitHub App

Create a GitHub App on the account that owns the repositories. Give it the
repository permission **Contents: Read and write** and no other permission,
and turn its webhook off. Install it on the backup repository and on each
private template repository. Generate a private key, then import it into
OpenBao's Transit engine as a key that cannot be exported. The import wraps
the key with Transit's wrapping key, so the key is never sent in clear:

```sh
openssl pkcs8 -topk8 -nocrypt -in app.private-key.pem -outform DER | base64 -w0 > app-key.b64
bao transit import transit/keys/menagerie-github-app @app-key.b64 type=rsa-2048
rm app-key.b64 app.private-key.pem
```

The `vault` CLI takes the same arguments. The importing token needs `read`
on `transit/wrapping_key` and `update` on
`transit/keys/menagerie-github-app/import`. If the key is lost, generate a
new one in the App's settings and import it again. Set the App's `name`,
`app-id` and `transit-key` in the configuration's `github-apps`, and repeat
these steps for each further App, under a Transit key of its own.

#### SSH identity

Each backup repository and each template names the key it is reached with,
chosen from the keys Wyrwood's agent offers, and Menagerie offers that
repository its key alone. So each repository can have a key of its own,
such as a deploy key with write access on a backup repository, or a read-only
deploy key on a template's: offer each key in the policy below, and choose it
when you register the repository or template. The registration form shows
the key's public key to give the Git host. GitHub accepts a deploy key on one
repository only, and the same key cannot be registered twice, so give each
repository its own Transit key. One key can also serve several repositories
as a machine user's SSH key, with the machine user given write access to the
backup repositories and read access to the template repositories.

A backup repository or template registered by an earlier release is offered
every key the agent holds until you choose its key. An SSH client offers its
keys in turn, and the Git host signs it in with the first key it knows,
whether or not that key can reach the repository. So while one remains, the
agent must offer one Git key, which reaches every such repository: a machine
user's key, not a deploy key.

Menagerie's template version check pins the template's key on the `ssh`
command itself, and does not check, as Toha's fetches do, that the SSH
configuration adds no other identity. Menagerie's image sets no SSH
configuration, so this holds unless you add one, such as an `IdentityFile`
in the container's SSH configuration.

### Policy

Write a Wyrwood policy for Menagerie. It grants `update` on
`transit/sign/<key>/sha2-256` for each GitHub App's key, offers the Transit
keys that are Menagerie's SSH keys, grants `read` on
`<kv-mount>/data/<path>` for each configured registry secret, and mounts the
consumer directory at `/run/wyrwood`. This example uses both identities:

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

With only the GitHub App, leave out the SSH key's two paths and the `ssh`
section. With only SSH, leave out the App key's path. For each further App,
add its key's `transit/sign` path; for each further SSH key, add its two
paths and list it under `transit-keys`.

You bind the container `menagerie` (the name `deploy/compose.yml` gives it) to
the policy as you [install it](#the-host). Give the binding an **access group**
that Menagerie's user has, for example the group that owns the workspace root:
Menagerie runs as the workspace root's owner, not as root, and without an access
group Wyrwood's sockets are open only to Wyrwood's own user.

### Provisioning

To let Menagerie provision workspaces, prepare the host once. After this, a
[create](usage.md#a-workspace-with-a-provisioning-declaration) needs no step in a
CLI or a web interface. Keep Menagerie's data volume in the host's backup:
Menagerie's data, in its `state` folder, holds each binding and key Menagerie
provisioned for a workspace, and what lost data named stays until an operator
removes it in the Wyrwood and Xolotl web interfaces.

1. Create an Ed25519 Transit key, here `menagerie-operator`, and offer it in
   Menagerie's policy beside any SSH key. Also grant `read` on the secret that
   holds Xolotl's scoped key:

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

   Add these lines to the policy above. `ssh-agent.sock` then offers the key to
   every SSH connection Menagerie makes. No Git host accepts it, because no Git
   host has its public key.

2. Write one Wyrwood policy that all this host's workspaces share. It reads a
   workspace's Xolotl key by a per-binding value, and its path fixes
   [the Xolotl key policy of this host](configuration.md#xolotl), so the value
   names only the key:

   ```yaml
   name: host-sample-workspace
   openbao:
     agent-token-renewal: true
     policy: |
       path "secret/data/xolotl/keys/host-sample/{{binding.xolotl_key_name}}" { capabilities = ["read"] }
   contract:
     mount-target: /run/wyrwood
   ```

   Use the path your Xolotl writes client keys to, and only this host's key
   policy in it. If it names a key policy other hosts use, one host can read the
   keys of another.

3. Configure [`provisioning.wyrwood`](configuration.md#wyrwood-operator-key) and
   restart Menagerie. Start a job on a workspace with a declaration. It fails and
   names the key's fingerprint, and the controller records the key as pending
   with the proposed label `menagerie-<agent>`.

4. In the Wyrwood web interface, open **Operator keys**, compare the fingerprint
   and approve the key with this grant:

   | Grant | Value |
   | --- | --- |
   | **Agents** | Only this host's agent |
   | **Policies** | Only the policies managers may select, such as `host-sample-workspace` |
   | **Read** and **Bind** | On |
   | **Policy write** | Off |

Approve the key once. It has no expiry, so that provisioning does not stop in
silence, and **Revoke** ends it. When Menagerie needs another policy, open
**Operator keys** in Wyrwood, choose **Edit grant** on Menagerie's key, add the
policy to **Policies**, and **Save**. The next job can bind it: no new Transit
key, Menagerie configuration change, restart or revocation is needed. A binding
that holds a policy outside the allowlist is outside the grant, so Menagerie
cannot change it.
Keep Menagerie's own policy out of the allowlist, so that Menagerie cannot change
its own binding.

Workspace policy changes require Wyrwood 0.7.1 or later, whose controller
supports `binding-change`. Configure `provisioning.xolotl.key-policy` with the
policy of this host's workspace client keys. Menagerie supplies the values and
key identity; templates declare only the binding's access group. New or rebuilt
containers get `MENAGERIE_XOLOTL_KEY` as `policy/name`; a start of an existing
container keeps its environment until rebuild, and an explicit `containerEnv`
value wins.

## The host

`deploy/compose.yml` is a complete example. Copy the `deploy` folder and
edit both files.

| Mount or setting | Why |
| --- | --- |
| The workspace root at the same path on the host and in the container | Devcontainers bind-mount their workspace folder. The host daemon resolves that path, so it must be the host path. Set `MENAGERIE_WORKSPACE_ROOT` and `workspace-root` to the same value. |
| The workspace socket folder at the same path on the host and in the container | Each devcontainer mounts its own socket folder from it, so it must be the host path. Set `MENAGERIE_WORKSPACE_SOCKETS` and `workspace-socket.folder` to the same value; leave both out to run without [workspace sockets](configuration.md#workspace-sockets). |
| `/var/run/docker.sock` | The workspace service drives the host Docker daemon: devcontainers, and the throwaway containers that run template hooks and `initializeCommand`. |
| The Wyrwood consumer directory at `/run/wyrwood` | `vault.sock` and `ssh-agent.sock`. `wyrwood-directory` names the mount target. The example's long form sets `create_host_path: false`, so that Docker never creates a missing directory as root. |
| `SSH_AUTH_SOCK=/run/wyrwood/ssh-agent.sock` | With an SSH identity: Toha's Git transport runs the image's `ssh` client with this agent. Leave it out with only a GitHub App. |
| `config.yml` at `/etc/menagerie/config.yml` | Both services read it. |
| `SSL_CERT_FILE` and the bundle it names | Optional: a Git server whose certificate a private authority signed. See [Git hosts](#git-hosts). |
| A volume at `/var/lib/menagerie` | Menagerie's data in `state/menagerie.db`: each binding and key Menagerie provisioned for a workspace. Also Toha's template cache, the template service's session key, the services' home and the folder Toha builds an upgrade's candidate in. Without it they are lost when the container is recreated. Keep the volume in the host's backup. |
| `restart: unless-stopped` | Docker restarts Menagerie after either service stops. After a host restart the Wyrwood agent starts it: see [After a host restart](#after-a-host-restart). |
| Port `8080` | The web UI and workspace API. Publish it on a private address only. |

Create the socket folder before the first start, owned by the workspace
root's owner; Docker would create a missing one owned by root, and
Menagerie then refuses to start:

```sh
sudo install -d -m 0700 -o "$(stat -c %u /srv/menagerie/workspaces)" -g "$(stat -c %g /srv/menagerie/workspaces)" /srv/menagerie/sockets
```

Then install in this order. `deploy/compose.yml` refuses a missing consumer
directory, so create it once, by hand, to create the container. The agent takes
it over at the binding, and recreates it after each host restart.

```sh
sudo install -d -o wyrwood -g wyrwood -m 0700 /run/wyrwood/containers/menagerie
cp -r deploy ~/menagerie && cd ~/menagerie
docker compose create
# In Wyrwood: Bindings, Add binding, on the row of "menagerie", with its policy and access group.
docker compose up -d
docker compose logs menagerie
```

The log names the user the services run as, for example:

```text
menagerie: services run as menagerie (uid 1000, gid 1000, groups 1000,998,999), the owner of /srv/menagerie/workspaces; the template service has groups 1000,998
```

### Who the services run as

Both services run as the owner of the workspace root. Everything Menagerie,
the template hooks and `initializeCommand` write into a workspace belongs to
that user: hooks and `initializeCommand` run in throwaway containers as
that uid and gid, with no other group. The devcontainer's remote user is
remapped to the same uid so it can edit the workspace. If root owns the
workspace root, the services run as root. When `workspace-root` or
`wyrwood-directory` is a symbolic link, its target's owner and group count.

The services' groups are the owner's group and the Wyrwood consumer
directory's group; the workspace service also has the Docker socket's
group. The template service never talks to Docker. For a non-root owner:

- the Wyrwood binding needs an access group this user has;
- `config.yml` must be readable by this user;
- `/var/lib/menagerie` must be a new, empty volume, or one this user's
  Menagerie wrote. Its `toha` and `home` folders must be real folders, not
  symbolic links, holding only files this user wrote. Otherwise Menagerie
  changes nothing, does not start and names the path. If the owner of the
  workspace root changes, remove the `menagerie-data` volume.

### Git hosts

| Host | Identity | What the container needs |
| --- | --- | --- |
| GitHub, `https://` | GitHub App | Nothing more: the image trusts GitHub's certificates. |
| GitHub Enterprise Server, `https://` | GitHub App, with the App's `server` | The server's certificate authority, when it is not a public one; see below. |
| GitHub, SSH | SSH identity | Nothing more: `/etc/ssh/ssh_known_hosts` holds GitHub's published SSH host keys. |
| Another host, SSH | SSH identity | A known hosts file that also names the host. |
| Another host, `https://` | None | Public templates only: Menagerie gives these URLs no credential. |

For other SSH hosts, mount a known hosts file that also names them:

```yaml
    volumes:
      - ./ssh_known_hosts:/etc/ssh/ssh_known_hosts:ro
```

For a server whose certificate a private authority signed, mount a bundle
that holds that authority and set `SSL_CERT_FILE` to it. The template
service then trusts only the certificates in that file, so build the bundle
from the image's own and the authority:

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

The workspace service reads the same file, beside the image's certificate
folder.

### Throwaway containers

Template hooks, `initializeCommand` and the check of a new workspace's bind
sources run in throwaway containers on the host daemon, which need no extra
mount or setting. By default they run
Menagerie's own image, which Menagerie finds by inspecting its own
container: by the container id in its mounts or, when they name none, by
its hostname, Docker's default. When it cannot, a job with a hook, an
`initializeCommand` or a bind source outside its folder fails as
`runner-image-unavailable`; set
[`runner-image`](configuration.md#runner-images). Each container carries
the label `menagerie.throwaway` and is removed when its command ends; any
left by a stopped Menagerie are removed when it starts. A bind source check
creates and removes its container and never starts it.

### Container registries

Menagerie pulls and builds devcontainer images anonymously unless
`registry-credentials` names a secret for the registry. It never reads a
Docker client configuration or credential helper. A private image, or a
Docker Hub base image on a host that reaches Docker Hub's anonymous pull
limit, needs an entry for that registry; for Docker Hub use `docker.io` and
a Docker Hub access token as the password. See
[Configuration](configuration.md#registry-credentials).

## After a host restart

Menagerie and its workspaces come back with no host unit and no step by hand.
This needs Wyrwood 0.7.1 or later. See the
[configuration guide](configuration.md#upgrading-wyrwood) for the stopped
rollout when upgrading from 0.6.1.

A host restart empties `/run`, and Docker starts containers before the Wyrwood
agent runs. Docker's start of a bound container fails on its missing consumer
directory, and Docker does not retry. The agent restores the directory and both
sockets from its cached policy, then starts the container. It starts a container
that a binding governs, whose restart policy is `always`, `unless-stopped` or
`on-failure`, and whose last start failed on that directory. A container you
stopped stays stopped.

So give a workspace a restart policy in its definition's `runArgs` if it must
come back, and mount its consumer directory with `--mount` or a definition's
`mounts`, never `-v`. With `-v`, Docker creates the missing directory as root and
starts the container with no sockets. To read the error Docker recorded:

```sh
docker inspect -f '{{.State.Error}}' <name>
```

The agent tries a failed start again at most once every five minutes. See
[Wyrwood](https://wyrd.foo/docs/wyrwood/operations#after-a-host-reboot) for its
rules.

## Upgrades

Pull the new image tag and recreate the container. Running jobs end with the
container, and job history starts empty; workspace folders, their answers in
`.toha.json`, their containers, Menagerie's data and the sign-in configuration
remain. Everyone signs in again.

Back up the `/var/lib/menagerie` volume before an upgrade, with the rest of the
host. Menagerie's data in it holds what Menagerie provisioned for each workspace,
and a release refuses to start on data that a newer release wrote, so going back
needs the backup. A start that finds no data takes back what the workspaces,
their definitions, their containers and Wyrwood still hold, as the first start
after an upgrade does.

### Rolling back from 0.6.0 to 0.5.x

<!-- markdownlint-disable MD013 -->

Before upgrading to 0.6.0, back up the workspace folders, including each workspace's `.toha.json`, along with the `/var/lib/menagerie` volume. When you create a workspace or upgrade its template, Toha can write `.toha.json` in a format that Menagerie 0.5.x cannot read. These files live in the workspace folders outside the volume.

To roll back, stop Menagerie and restore the pre-upgrade volume. Before starting 0.5.x, check each workspace's `.toha.json`. The newer format has a `$schema` ending in `/applied-record/2`.

For a workspace that existed before the upgrade and now has the newer format, restore just its pre-upgrade `.toha.json` if its template files still match that record. If a template upgrade changed those files, restore the matching template files and record together. Replacing the entire workspace folder overwrites commits and uncommitted work made since the backup, so save that work separately before replacing a folder.

A workspace created on 0.6.0 with the newer format has no pre-upgrade record to restore. Keep its folder intact and use it again when you return to 0.6.0 or later.

<!-- markdownlint-enable MD013 -->

### Upgrading to 0.6.0 with the templates key

<!-- markdownlint-disable MD013 -->

Remove the `templates` key and its entries before starting 0.6.0. If you still have the key on Menagerie 0.4.2 or earlier, follow [Upgrading from 0.4.2](#upgrading-from-042) to import your templates in 0.5.0 before removing the key. [The templates key](configuration.md#the-templates-key) explains the startup error.

<!-- markdownlint-enable MD013 -->

### Workspace deletion in 0.5.4

<!-- markdownlint-disable MD013 -->

When upgrading from 0.5.3 or earlier, review any automation that submits workspace delete jobs. Starting in 0.5.4, another container's bind mount no longer blocks deletion, even if it covers the workspace through a parent folder such as the host root. Docker can leave that container running while files it relies on disappear.

Before upgrading, update any caller that relied on the old refusal. Have it check for containers that depend on the workspace files and skip the delete until those dependencies are moved or removed. Menagerie treats `POST /api/jobs` with `"operation": "delete"` as confirmation. For manual deletes, review the warning before confirming in the [web interface](usage.md#delete-a-workspace).

<!-- markdownlint-enable MD013 -->

### Upgrading from 0.5.1

Release 0.5.2 lets each [backup repository](usage.md#backup-repositories) and
each [template](usage.md#register-a-template) name its own GitHub App or SSH
key. From 0.5.0, follow the next section first.

1. Back up the `/var/lib/menagerie` volume. Release 0.5.2 adds credentials to
   Menagerie's data, and 0.5.1 refuses to start on that data, so going back
   needs the backup.
2. Pull the image and recreate the container. The configuration needs no
   change: `github-app` keeps working as one App named `github-app`, and
   [`github-apps`](configuration.md#github-app) takes its place when you need
   more than one App.
3. Backup repositories and templates registered before the upgrade keep the
   credential their URL chooses. To give one its own App or deploy key, choose
   **Change credential** on its row.
4. Update any script that registers backup repositories or templates through
   the API. `POST /api/backup-repositories` and `POST /api/templates` now
   refuse a request without a `credential` for an SSH address, or for an
   `https` address on a GitHub App's server. The web UI always sends one.

### Upgrading from 0.5.0

Release 0.5.1 lets each workspace back up to its own [backup
repository](usage.md#backup-repositories). From 0.4.2, follow the next section
first.

1. Back up the `/var/lib/menagerie` volume. Release 0.5.1 adds backup
   repositories to Menagerie's data, and 0.5.0 refuses to start on that data,
   so going back needs the backup.
2. Pull the image and recreate the container, keeping `workspace-repository`
   in the configuration. The first start registers it as a backup repository
   and every existing workspace keeps backing up to it, as [the
   workspace-repository key](configuration.md#the-workspace-repository-key)
   says.
3. After that start, remove `workspace-repository` from the configuration.
   Menagerie no longer reads it, and every start that finds it logs a warning.

An install with no `workspace-repository` registers a backup repository on the
**Backups** screen before it creates its first workspace.

### Upgrading from 0.4.2

Release 0.5.0 changes what a 0.4.2 install relies on. Before you pull the
image:

1. Upgrade the Wyrwood controller and agents to 0.7.1 first, in Wyrwood's
   upgrade order; from 0.6.1 that is a [stopped
   rollout](configuration.md#upgrading-wyrwood).
2. Back up the `/var/lib/menagerie` volume. Going back needs it.
3. Repair every workspace whose definition no longer parses, as the section
   below says: the first start imports neither its policies nor a Xolotl key
   it declares.
4. With `provisioning.xolotl`, set
   [`provisioning.xolotl.key-policy`](configuration.md#xolotl) before the first
   start. A template's declaration no longer names the policy of a workspace's
   client key, and this covers your existing workspaces too: every workspace
   whose definition has a `customizations.menagerie` block and no Xolotl key
   gets a new client key `<key-policy>/<name>` at its next **Start** or
   **Rebuild**. 0.4.2 issued one only when the template declared `xolotl`,
   and the keys a 0.4.2 template declared are imported at the first start.
   Without `key-policy`, that **Start** or **Rebuild** fails as
   `provisioning-unavailable`. A create, an upgrade and an apply branch, which
   rebuild the devcontainer, go the same way. `provisioning.xolotl` still needs
   `provisioning.wyrwood`.
5. With `provisioning.xolotl`, list the workspaces with a
   `customizations.menagerie` block and no `customizations.menagerie.xolotl`
   whose names are not 1 to 63 lower case letters, digits, `_` or `-`,
   starting with a letter or digit. After the upgrade, and once `key-policy` is
   set, every **Start** and **Rebuild** of one fails as `provisioning-invalid`.
   Create each again under a valid name, move its work into the new workspace
   and delete the old one; **Delete** still works after the upgrade. Menagerie
   does not rename a workspace.

<!-- markdownlint-disable MD013 -->

6. If the configuration has a `templates` key, make each entry name a `MAJOR.MINOR.PATCH` tag, with an optional leading `v`. At startup, 0.5.0 imports one template per repository and folder, using the newest entry's `id`. Point clients and scripts at the retained ID. A create request using any other entry's ID fails with `unknown-template`.

After the first start of 0.5.0:

7. Read the start log for skipped template entries. For an entry pinned to a branch or commit, tag a version before registering it. For an address with a port and a ref, drop the ref when registering it. For an address Menagerie refuses, use an address it accepts. [Register each skipped template](usage.md#register-a-template) in the web interface, then remove the `templates` key.

<!-- markdownlint-enable MD013 -->

8. With `provisioning.wyrwood`, mark as required, or put in groups, on the
   [Policies](usage.md#policies) screen the policies your templates used to
   declare, before anyone creates a workspace. Menagerie no longer reads
   `policies`, `values` or `xolotl` from a template's
   `customizations.menagerie`, and a new workspace gets only the policies a
   manager chose or marked required.
9. Stop sending `templateId` on an upgrade. Menagerie refuses it with
   `invalid-request`; an upgrade without it applies the current version of the
   workspace's template.

On a host with provisioning, the name of a new workspace is 1 to 63 lower case
letters, digits, `_` or `-`, starting with a letter or digit.

### The first start that keeps Menagerie's data

The first start of a release that keeps Menagerie's data, after a release that
did not, takes over what the earlier release kept elsewhere, before it serves and
with no step by hand:

- every workspace folder;
- the container names and Xolotl keys in the retirement records of the volume's
  `provisioning` folder, which it then removes;
- the container name and the Xolotl key each workspace's definition declares in
  `customizations.menagerie`, a block that is not valid included. The declared
  name becomes the workspace's current one, unless a container outside the
  workspace has it.

When two workspaces would hold one name or key, the start log names both and
the one that has it, and a provisioning job of the other fails until it is gone.
Without [`provisioning.wyrwood`](configuration.md#wyrwood-operator-key), the names
are kept with no Wyrwood agent: a job that would bind or unbind one fails as
`provisioning-unavailable` until the first start with that section records the
agent.

Before the upgrade, repair every workspace whose `.devcontainer/devcontainer.json`
cannot be read, such as one edited by hand so that it no longer parses. At the
first start, such a workspace keeps the names of its containers,
when `provisioning.wyrwood` is configured, so that a later job or its delete
retires them, but its policies and a Xolotl key its definition declares are not
imported. If you upgrade without the repair, pick that workspace's policies again
in the interface once its definition is repaired; with `provisioning.xolotl`, its
next **Start** or **Rebuild** then issues it a new Xolotl key.

## What Menagerie can do to the host

Menagerie mounts the rootful Docker socket, so whoever controls Menagerie
controls the host: a manager and anyone who gets past sign-in. This is the
access a manager has when running devcontainers on the host by hand.
Template hooks and `initializeCommand` run in throwaway containers that
cannot reach the Docker socket, the Wyrwood sockets or Menagerie's
environment; they can write to their workspace folder and reach the
network. Keep these limits in place:

- Only members of `menagerie_managers` reach the UI. Membership is checked
  at every sign-in; remove someone from the group and restart Menagerie to
  end their session at once.
- Publish the UI on a private address behind your HTTPS reverse proxy, never
  on the public internet.
- Register only templates you trust: any manager can register a template from a
  Git address in the interface, and its hooks and `initializeCommand` run in
  throwaway containers on the host.
- Without `job-limits`, a job has no time limit, and a hook or build that
  never ends keeps its workspace busy until Menagerie restarts. Set
  [job time limits](configuration.md#job-time-limits) and an alert webhook
  to be told.
- A backup is a force-push of the workspace's own branch. Commits pushed to
  that branch from elsewhere are lost at the next backup unless
  [Apply branch](usage.md#apply-a-reviewed-branch) brings them in first;
  propose changes on another branch and apply that.
- With [workspace sockets](configuration.md#workspace-sockets), anything in
  a devcontainer can commit and back up its own workspace, and nothing
  more: the socket names no other workspace and its replies carry no
  message. Keep `min-interval` above `0` so a loop cannot fill the backup
  branch.
