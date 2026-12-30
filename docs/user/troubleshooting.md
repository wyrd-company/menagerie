---
title: Troubleshoot failed jobs and credentials
order: 8
product: menagerie
---

A failed job displays its stable error `kind` and descriptive message at the end of its console. Use the tables below to diagnose failed jobs, credential refusals, API errors, sign-in failures, and startup errors.

## Failed jobs

| Kind | Meaning and recovery |
| --- | --- |
| `template-refused` | Toha could not fetch the template (`template-resolve-failed`), the template is no longer registered, the current tag moved, or an upgrade would not move the workspace forward. Check [Template credentials](#template-credentials) or update the moved tag on **Templates**. |
| `template-service-unavailable` | The template service did not answer. Inspect the Menagerie container logs for `menagerie-template-service`. |
| `workspace-exists` | Someone else made the folder during the interview, or Menagerie still holds a record (`no-folder`) for a binding or key of that name. Delete the leftover row on **Workspaces** first. |
| `generation-failed` | Toha or a template hook failed while generating a new workspace. Check `hook:` console lines; if a hook lacked a program, configure a [runner image](configure-operations.md#configure-runner-images-and-local-environment-variables). |
| `not-applied` | Toha reported writing nothing (`planned` or `needs-trust`). The workspace is unchanged. |
| `upgrade-failed` | Toha or a hook failed during upgrade. Pre-upgrade state is preserved on the backup branch named in the message; upgrade hooks run in a candidate copy so failed hooks do not touch the workspace folder. |
| `merge-conflicted` | The upgrade wrote conflict markers and backed them up. Resolve the conflicts in the named files, then choose **Rebuild**. |
| `backup-failed` | Committing or pushing the workspace branch failed. Check the backup repository URL, credential, and branch rules; see [Backup repository credentials](#backup-repository-credentials). |
| `name-taken` | The job ended because a workspace on another host has this folder's name after takeover. [Put the backup branch right](join-controller.md#put-the-backup-branch-right-after-a-name-conflict). |
| `agent-restarted` | The agent process ended before the controller got the job result. Once the host reconnects, check the workspace and job console before retrying. |
| `backup-move-failed` | Moving a workspace's backups failed during `verify`, `commit`, or `backup`, or the workspace's create has not finished. The workspace remains on its earlier repository; fix the reported step and retry. |
| `backup-branch-conflict` | The destination backup repository already has a branch with the workspace's name from another history. Nothing was pushed; rename or remove that branch, or pick another repository. |
| `timed-out` | The job passed a configured [time limit](configure-operations.md#configure-job-time-limits-and-webhook-alerts). Any running hook container was killed and removed. Choose **Start** to reuse or **Rebuild** to recreate a half-built container. |
| `host-prerequisites-missing` | The host lacks bind sources outside the workspace folder or Docker networks listed in `runArgs`. Create the listed prerequisites on the host, then choose **Start** to finish the create. |
| `provisioning-invalid` | The `customizations.menagerie` block is invalid, lacks `--name` in `runArgs`, uses Compose, collides with another workspace's container name or Xolotl key, or violates workspace name rules. Fix the template or recreate under a valid name; see the [Provisioning declaration reference](reference/provisioning-declaration.md). |
| `provisioning-unavailable` | Provisioning configuration lacks `wyrwood`, `xolotl`, or `xolotl.key-policy`, or Wyrwood could not be read. Update the workspace agent's `config.yml`, restart that agent, and retry **Start** or **Delete**. |
| `binding-outside-grant` | Wyrwood refused to manage or remove a binding outside the operator key's grant. Widen the operator key's grant or remove the binding in Wyrwood, then retry **Start**, **Apply again**, or **Delete**. |
| `policy-outside-grant` | A selected policy is outside the operator key's grant. Widen the grant in Wyrwood or remove the policy from the workspace's selection. |
| `binding-changed` | Wyrwood reported concurrent edits to the binding across retries. Retry **Apply again** or **Start**. |
| `binding-pending` | Wyrwood kept the binding assignment pending across retries. Retry **Apply again** or inspect Wyrwood agent status. |
| `binding-refused` | Wyrwood refused the binding (for example an empty policy selection). Add at least one policy on **Policies** and save again. |
| `provisioning-not-ready` | The Wyrwood agent did not report ready sockets within `provisioning.readiness-wait`, or reported an error (such as an invalid access group or denied OpenBao login). Inspect the agent error in the message, fix the Wyrwood policy or access group, and choose **Start**. |
| `initialize-command-failed` | The devcontainer's `initializeCommand` exited non-zero; the container was not started. |
| `registry-credentials-unavailable` | A registry credential could not be read from OpenBao; see [Registry credentials](#registry-credentials). |
| `runner-image-unavailable` | No throwaway container image could be inspected or pulled. Configure the template's runner image or top-level `runner-image` in `config.yml`. |
| `branch-not-found` | **Apply branch** could not find the named branch in the backup repository. Nothing changed. |
| `fetch-failed` | **Apply branch** could not reach the backup repository. Check [Backup repository credentials](#backup-repository-credentials). |
| `not-applicable` | **Apply branch** refused a non-clean merge, missing history, overlapping untracked/ignored files, another container mounting the workspace, or an invalid `.toha.json` downgrade. Check `not applicable:` console lines, rebase the branch, and retry. |
| `apply-failed` | Writing files during **Apply branch** failed partway. The devcontainer remains stopped; recover from the commit and `.menagerie-apply-…` paths named in the console. |
| `commit-failed` | Staging or committing workspace files failed. Inspect the console message for filesystem or Git errors. |
| `delete-unfinished` | A previous delete already removed the workspace folder; choose **Delete** again to finish cleanup. |
| `workspace-root-unreadable` | The workspace root went away or was replaced while the job ran or waited for an answer. Nothing that Menagerie has of a workspace was removed. Bring the root back as [The workspace root is not the one it was](#the-workspace-root-is-not-the-one-it-was) says, then run the job again. When the message names a folder in the folder that was there instead, it holds only what the job or Docker wrote meanwhile. |
| `operation-failed` | Another Docker, Wyrwood, or Xolotl failure occurred; inspect the console message for the underlying cause. |
| `internal-error` | Unexpected Menagerie defect; inspect container logs and report an issue. |

Without `job-limits`, a hung job keeps its workspace busy until it ends or the agent restarts. Check the job console after that host reconnects.

## Registry credentials

`registry-credentials-unavailable` reports one fixed reason without exposing secret values or raw OpenBao replies:

| Reason | What to check |
| --- | --- |
| `the secret does not exist` | Secret path `<kv-mount>/<path>` in OpenBao. |
| `OpenBao denied reading the secret` | Menagerie's Wyrwood policy grants `read` on `<kv-mount>/data/<path>`. |
| `Wyrwood holds no OpenBao token for Menagerie (state not-bound)` | Container `menagerie` is bound in Wyrwood. |
| `Wyrwood holds no OpenBao token for Menagerie (state no-token)` | Token expired and agent could not renew (check Wyrwood controller). |
| `the secret has no current version` | Latest version of the KV v2 secret was deleted. |
| `the secret needs non-empty string fields username and password` | Secret fields `username` and `password`. |
| `OpenBao returned a malformed response` | OpenBao and Wyrwood agent health. |
| `OpenBao answered status N` | OpenBao server log for status `N`. |
| `the Wyrwood vault socket could not be reached` | Binding exists and consumer directory is mounted at `wyrwood-directory`. |
| `the operation ended before OpenBao answered` | Job ended or Menagerie restarted during the request. |
| `the credential source failed` | Other credential source error in container logs. |

## Backup repository credentials

**Validate** on registration or **Change credential** reports a mismatched credential under check `credential` and an unavailable host under `host-unavailable`:

| Refusal | What to do |
| --- | --- |
| `choose the SSH key that reaches the repository` | Select an SSH key offered by Wyrwood's agent (add one to Menagerie's [Wyrwood policy](install.md#write-the-wyrwood-policy) if none appear). |
| `an SSH URL takes an SSH key as its credential, not a GitHub App` | Choose an SSH key, or register the repository's `https://` URL for a GitHub App. |
| `choose the GitHub App for the repository` | Select the configured GitHub App installed on that server. |
| `an https URL takes a GitHub App as its credential, not an SSH key` | Choose a GitHub App, or register the SSH URL to use an SSH key. |
| `GitHub App NAME does not serve the URL` | Pick an App whose `server` matches the repository host. |
| `no connected host offers GitHub App NAME` | Check that the App is configured under `github-apps` in `config.yml`, or choose another App. |
| `no connected host offers SSH key SHA256:…` | Check that Menagerie's Wyrwood policy offers that key, or choose another Git key. The provisioning operator key is reserved for Wyrwood. |
| `host NAME did not say in time which credentials it offers; try again` | Retry the check. If the host still does not answer, check that Menagerie and Wyrwood's SSH agent are reachable. |
| `host NAME listed no SSH keys: REASON; try again` | Check that Wyrwood's SSH agent is reachable and can list its keys, then retry. |

Runtime backup or move failures for broken credentials:

| Message | What to check |
| --- | --- |
| `ssh agent: the agent does not offer the repository's key SHA256:…` | Ensure Menagerie's Wyrwood policy still offers that Transit key, or switch keys with **Change credential**. |
| `ssh: handshake failed: ssh: unable to authenticate, attempted methods [none publickey]` | Add the public key shown in **Change credential** as a deploy key with write access on the Git host. |
| `workspace repository credentials: no GitHub App named NAME is configured` | Restore the App in `config.yml` or choose another via **Change credential**. |
| `workspace repository credentials: GitHub App NAME does not serve the repository's URL` | Update `server` or switch credentials via **Change credential**. |

If **Apply branch** fails with `fetching branch BRANCH from the workspace repository failed; nothing was changed`, open **Backups**, choose **Change credential** on that repository, keep the saved credential, and choose **Validate** to reveal the exact refusal without modifying stored state.

## Template credentials

**Validate** on **Register template** or **Change credential** can return the same credential and host refusals as [Backup repository credentials](#backup-repository-credentials). Runtime fetch refusals name the credential used:

| Message | What to check |
| --- | --- |
| `the template could not be fetched with SSH key SHA256:…` | Verify the public key is added as a read-only deploy key on the template repository, the Wyrwood policy offers the key, and `known_hosts` includes the host. |
| `template-resolve-failed` with `Transport handshake failed` or `failed to fill whole buffer` on a custom SSH Git server | The workspace host may be missing the Git server's SSH host key. Check the server and port against the agent's [mounted `known_hosts` file](install.md#custom-git-hosts-and-private-certificates). Recreate Menagerie if you add the mount, then retry. |
| `the template could not be fetched with GitHub App NAME` | Verify the App is installed with Contents read access and listed in `github-apps`; see [GitHub App credentials](#github-app-credentials). |
| `GitHub App NAME could not get a token for the repository: REASON` | Check `REASON` in [GitHub App credentials](#github-app-credentials) below. |
| `the template could not be fetched (no credential named)` | Legacy template showing **Credential chosen by URL**; select an explicit credential with **Change credential**. |

## GitHub App credentials

Failures minting GitHub App tokens report `GitHub App credentials are unavailable:` with one fixed reason (tokens, JWTs, URLs, and raw upstream text are never exposed):

| Reason | What to check |
| --- | --- |
| `OpenBao denied signing with the Transit key` | Wyrwood policy grants `update` on `transit/sign/<transit-key>/sha2-256`. |
| `OpenBao answered status N to the signing request` | Transit key exists and is an RSA key. |
| `OpenBao returned a malformed signature` | OpenBao and Wyrwood agent health. |
| `Wyrwood holds no OpenBao token for Menagerie (state …)` | Same checks as [Registry credentials](#registry-credentials). |
| `the Wyrwood vault socket could not be reached` | Binding exists and consumer directory is mounted at `wyrwood-directory`. |
| `GitHub refused the App's JWT` | `app-id`, imported private key in Transit, and host clock synchronization. |
| `the App is not installed for the repository` | Install the App on the owning account with repository access. |
| `the App's installation was not found` | Verify the `installations` mapping ID for that owner. |
| `GitHub refused the token: the App lacks the permission` | Enable the repository **Contents** permission on the App. |
| `GitHub refused the token: the repository is not in the installation, or the permission is not granted` | Include the repository in the installation with Contents read/write for backups. |
| `GitHub answered status N to the installation lookup or the token request` | Check GitHub status and API error `N`. |
| `GitHub could not be reached` | Network connectivity, `server`, and custom CA bundle (`SSL_CERT_FILE`). |
| `GitHub returned a malformed response` | Confirm `server` points to a GitHub instance. |
| `the operation ended before GitHub answered` / `before OpenBao answered` | Job ended or timed out during token minting. |
| `the workspace service's credential route could not be reached` / unexpected status / malformed answer | Verify `template-service.hook-runner-socket` and that both services run from the same Menagerie image. |
| `no GitHub App named NAME is configured` / `does not serve the URL` | Restore the App in `config.yml` or update it via **Change credential**. |
| `the token could not be minted` / `the operation ended before credentials arrived` | Check workspace service logs or job time limits. |

HTTPS push/fetch transport reasons:

| Reason | What to check |
| --- | --- |
| `the workspace repository did not accept the credentials` | App installation and permissions. |
| `the workspace repository denied access` | App has Contents read and write. |
| `the workspace repository was not found` | Backup repository URL on **Backups**. |
| `the workspace repository answered status N` | Git host status for code `N`. |
| `the workspace repository answered with a redirect; register the repository at its current address` | Register the repository's new canonical URL (Menagerie does not follow authenticated redirects). |
| `the workspace repository address is not a valid Git URL` | Backup repository URL syntax. |
| `the workspace repository's credentials could not be prepared` | Credential source for that URL. |
| `the workspace repository could not be reached or refused the transfer` | Network reachability and `[redacted]` remote output in the job console. |

## API, sign-in, and startup errors

### Requests the API refuses

See the [Workspace HTTP API reference](reference/workspace-api.md#errorenvelope-schema) for the full list of error kinds. Common immediate refusals:

| Kind | Meaning |
| --- | --- |
| `workspace-busy` | Another job is running on the workspace (`activeJobId` names it). |
| `workspace-moving` | The workspace is being moved to another host. The move is the workspace's job. See [Move a workspace](move-workspaces.md). |
| `move-refused` | Something prevents the move. The message has every reason. See [When the plan refuses](move-workspaces.md#when-the-plan-refuses). |
| `unknown-template` | Template ID is not registered. |
| `invalid-workspace-name` | Illegal folder name, dot-prefixed name, or invalid provisioning workspace name. |
| `workspace-not-found` | No folder or record for that workspace. |
| `docker-unavailable` | The host's Docker daemon did not answer. |
| `workspace-root-unreadable` | The host cannot use its workspace root. See [The workspace root is not the one it was](#the-workspace-root-is-not-the-one-it-was). |
| `assignment-outdated` | The host has the workspace in another state than Menagerie's data. Nothing was run. The message says what differs. Wait until the workspace list shows the change, then retry. |
| `host-offline` | The host needed for the request disconnected or could not answer. See [When a host is away](#when-a-host-is-away). |
| `answer-too-large` | The interview answer and its session exceed the 64 MiB message limit. Shorten the answer and send it again. The job is still waiting. If the session itself is too large, use a template that splits the input into smaller steps. |
| `host-lacks-credential` | The workspace host does not offer the GitHub App or SSH key named in the message. No job started. Configure the App or grant the key in [that host's Wyrwood policy](install.md#write-the-wyrwood-policy), or select a template or backup repository with a credential the host offers. When creating a workspace, you can instead choose a host that offers both credentials. |
| `unknown-host` | For an approval or a rejection: the key is not pending for this host. Read the list of hosts again: the agent may not have dialed since Menagerie started, or somebody decided already. For a create: no approved host has the name in `host`. |
| `takeover-waiting` | The host has not joined yet. Check its takeover details on **Hosts** or in `GET /api/hosts`. See [Connect and approve](join-controller.md#connect-and-approve). |
| `takeover-changed` | Since you read the list of hosts, more names of this host belong to workspaces of other hosts. Nothing was confirmed. Read the list again. |
| `unknown-offer` | The host does not make the offer that you confirm. Read the list of hosts again. |
| `unknown-copy` | The host has no folder of that name that you can remove so: there is none, or its name is that of one of the host's own workspaces, which you delete instead. |
| `host-in-use` | The host still has a workspace, or it is the host of the Menagerie that you are signed in to, which is neither removed nor replaced while that Menagerie also works on its workspaces. |
| `host-unavailable` | No connected host could run the repository check. Follow the message to check the credential or retry when the host answers. |
| `unauthenticated` | Missing or cleared session cookie. Restarting the controller signs all users out. |
| `cross-origin-request` | State-changing request failed `Sec-Fetch-Site` or `Origin` verification. |

### When a host is away

The controller shows the host's last reported state and keeps its workspace names reserved. It cannot start a job or issue a pairing token on that host until the agent returns. Running containers, scheduled commits, commits through the workspace socket and their backups can continue on the host while its agent is running and has its workspace root. A running job can continue while disconnected, but answering an interview or recording a change of backup repository needs the controller connection.

Check **Hosts** for the host's status. If it needs an update, [upgrade the controller and agent](install.md#upgrade-menagerie) to the same image version. Otherwise check the agent container and its logs, the private network path to `controller.address` and the pinned fingerprint. A refused fingerprint means the agent could not verify the controller. Compare it with the controller's log on that host before updating the pin. When the agent reconnects, check the job and its console before retrying a request.

### The workspace root is not the one it was

Menagerie remembers which folder `workspace-root` is and which workspaces were in it. When it finds another folder there in which none of these workspaces has its Git repository, it does not take them for deleted. It keeps all their settings, runs no job and makes no commit on that host, and answers requests with `workspace-root-unreadable`. The log has a line that begins:

```text
menagerie: the workspace root /srv/menagerie/workspaces is another folder than before, and none of the 3 workspaces that were in it has its repository there
```

When Menagerie has not recorded the folder yet, as after the loss of its data on this host, the line says that the workspace root `is not known to be this host's`. The same steps help.

This usually means that a disk or share is not mounted, so that Docker made an empty folder in its place. Stop Menagerie, mount the original disk or share again, and verify the workspace folders before you start Menagerie so that its container sees the mount. If you need to restore the workspace root from backup, keep Menagerie stopped until the restore is complete. Once the agent recognizes one workspace's Git repository, Menagerie can treat the workspaces still missing as deleted.

Docker starts containers that have a restart policy by itself, also when the disk is not mounted yet. A workspace that it started that way has an empty folder instead of its files, and keeps it when the disk is back. Choose **Stop** and then **Start** for each of these workspaces. Docker may also have made empty folders with the names of your workspaces. Once the disk is mounted, they are hidden below it. You may leave them there: they are harmless.

#### Accept another folder as the workspace root

**Accepting a folder gives up workspaces.** Menagerie then forgets every workspace that is not in the new folder, with its settings, its policies and the backup repository that it uses. Its branch in the backup repository stays. Do this only when those workspaces are gone for good.

If you replaced the folder on purpose, make an empty file `.menagerie-workspace-root` in the new one:

```bash
touch /srv/menagerie/workspaces/.menagerie-workspace-root
```

Within seconds Menagerie accepts the folder as its workspace root and removes the file. The file counts only when you make it after Menagerie last saw the right folder. When the message says that the file is older, remove it, wait a few seconds, and make a new one. The new one counts whatever the clock says. The file counts only once the host has heard from Menagerie which workspaces it has: when a host has a new data volume, wait until it is connected before you make the file. An earlier workspace that still has a container name or a key is listed as **No folder**. Delete each of these to release what it holds.

You do not need the file to move your workspaces to another disk. Stop Menagerie, copy the whole folder with every `.git` folder in it, mount the new disk at the same path, and start Menagerie again. It knows the workspaces by their repositories. Only when none of your workspaces has a repository do you need the file: when you move them, at the upgrade from 0.6.2, and after a restart of the host that gives the disk another device number.

When the message says instead that the folder cannot be read or does not answer, check that the disk or share works and that the owner of `workspace-root` may list it.

### Sign-in pages

| Page | Meaning |
| --- | --- |
| **Not a manager** | Signed in, but `groups` claim lacks `menagerie_managers`. |
| **Sign-in expired** | Sign-in began in another browser or callback was replayed; sign in again. |
| **Sign-in refused** | Identity provider returned an error. |
| **Sign-in rejected** | ID token, code exchange, `iss`, or `groups` claim failed verification; check `oidc` settings. |
| **Identity provider unavailable** | Menagerie could not reach `oidc.issuer`. |

### Startup log errors

| Log line | What to do |
| --- | --- |
| `the workspace root ... is not mounted` | Mount `workspace-root` at the same host and container path. |
| `this start has to read what the workspaces have, and nothing was changed: ...` | The [workspace root is not the one it was](#the-workspace-root-is-not-the-one-it-was). Mount the right folder and start Menagerie again. |
| `... is not readable by uid N` | Make `/etc/menagerie/config.yml` readable by the UID that the log names. |
| `/var/lib/menagerie belongs to uid N ...` | Stop Menagerie and transfer ownership of the volume and its contents with `chown -R <uid>:<gid>`. On an agent, use the workspace root's owner. On a controller, use the non-root UID in the log and a group that lets it read the configuration. |
| `/var/lib/menagerie/... is a symbolic link` / `is not a folder` | Replace the invalid entry with a real folder owned by the workspace root's owner. |
| `... belongs to uid N, but Menagerie runs as uid M` | Stop Menagerie and transfer ownership of `/var/lib/menagerie` and its contents to UID `M` so `state/menagerie.db` and `state/agent.db` are preserved; only recreate the volume if discarding existing Menagerie state is intentional. |
| `the configuration in /etc/menagerie/config.yml is not valid` | Check the preceding `menagerie:` log line for the invalid key. |

The keys of the configuration decide whether a Menagerie is the controller, an agent or both. These lines come when they do not fit, or no longer fit the data in `state/`. The start changed nothing.

| Log line | What to do |
| --- | --- |
| `the document gives this process no role` | Give `oidc` for the controller, `workspace-root` for the agent of this host, or both. |
| `... is a key of an agent, and without workspace-root this process is only the controller` | Remove the key, or give `workspace-root`. The same line exists for a key of the controller and `oidc`. |
| `controller is required in an agent without oidc` | Name the controller that the agent belongs to, or give `oidc` when this Menagerie is the controller. |
| `.../menagerie.db is the database of an earlier release` | Start this release once with the earlier configuration, which has both roles, before you take `workspace-root` out. |
| `.../menagerie.db is the data of a controller with the workspaces of other hosts` | This Menagerie is the controller of the hosts that the line names. Start it with `oidc` and without `controller`, as before, or give the agent of this host a data volume of its own. |
| `what managers had registered in this install is still to be handed over, and its database ... is gone` | This install was about to join another Menagerie. Put `state/menagerie.db` back from a backup, or copy `state/menagerie.db.before-split` to that name. Without either, move `state/agent.db` away too. The workspaces and their containers then stay, but the other Menagerie finds them without a backup repository and without their template. Register the backup repository there and choose **Move backups** for each workspace. |
| A SQLite open or integrity error naming `menagerie.db` or `agent.db.new` | Preserve the damaged file and restore a readable backup. See [Recover a lost database](backup-menagerie.md#recover-a-lost-database). |
| `the host NAME has an agent of its own` | A manager approved a separate agent for this host. Take `workspace-root` and the agent's other keys out of this configuration, and run that agent beside this Menagerie. |
| `this host has no name that a manager could approve its key for` | Set `controller.name`. |

When one of the services exits unexpectedly, the container stops with that exit code (`menagerie: <service> stopped (...); stopping the container`) and Docker's restart policy can start the container again. An agent with a custom hook runner socket also needs [`MENAGERIE_HOOK_RUNNER_SOCKET`](configure-operations.md#change-listen-address-or-template-service-paths) for the container health check.
