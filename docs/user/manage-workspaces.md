---
title: Create, operate, and delete workspaces
order: 3
product: menagerie
---

Use the **Workspaces** screen to inspect your fleet, create workspaces, control containers, mint T3 Code pairing tokens, commit from inside containers, apply reviewed pull request branches, and delete workspaces.

## Inspect the workspace list

**Workspaces** shows workspaces across approved hosts. With several hosts, use **By host** to see each host's workspaces, status, architecture and free space. Choose **By name** for an alphabetical list and use **Host** to filter it. The browser remembers your view. Each workspace row shows:

- **Container state:** **Running**, **Stopped**, **No container**, or **No folder** (a deleted folder that still holds a Wyrwood binding or Xolotl key, offering only **Delete**).
- **Backup repository:** **Backs up to `<name>`** (hover for the URL) or **No backup repository**.
- **Template and version:** the registered template name (or **Unregistered template**), the applied version (such as **1.0.0 applied** or **Unknown version**), and **Needs upgrade** when the template's current version is newer.
- **Policies:** selected policy names (or **No policies**), **Needs choice** for incomplete policy groups, and apply status (**Policies applied**, **Policies pending**, **Policies failed**, or **Policy import pending**).

An agent notices changes you make by hand to workspace folders and containers on its host. A folder whose name is already held by a workspace on another host appears on **Hosts** instead. While its host is away, a workspace shows **Not known** alongside its last report when there is one. Each workspace runs one job at a time. Open an entry in **Recent jobs** to see its host and live console.

![Workspaces grouped by host with the By host and By name views above the list](assets/workspaces-by-host.png)

## Create a workspace

1. Choose **New workspace**. If there is more than one approved host, choose the host first.
2. Pick a registered template (shown with its current version) and a registered backup repository (selected automatically when only one exists).
3. Enter the workspace name, which must be available across all hosts and becomes its folder name. On a host with provisioning, use 1 to 63 lowercase letters, digits, `_`, or `-`, starting with a letter or digit.
4. Select a policy in every required group (single-select groups take one choice; multi-select groups take at least one) and any optional policies. Required policies are pre-selected.
5. Choose **Begin interview** and answer each batch of template questions. Invalid answers return marked on their fields with your inputs preserved. Nothing is written until the interview completes.

![The New workspace page asking you to choose a host before continuing](assets/workspace-choose-host.png)

The form hides templates and backup repositories when it knows the host lacks their credentials. If you change hosts, it keeps choices the new host can use and names the ones it cannot use. Pick the missing choices again, choose another host, or give this host the required credential or policy grant. A notice that the host did not answer means the check is unavailable. Use **Check again** for credentials or **Retry policies** for policies.

![A template interview form when creating a workspace](assets/create-interview.png)

To abandon an unanswered create interview and free the workspace name, choose **Cancel create** while the job shows **Awaiting answers** (or reopen the create job from **Recent jobs** and cancel it there).

After the interview, a create without a provisioning declaration runs `initialize-repository`, `generate`, `host-prerequisites`, `commit`, `backup`, `read-definition`, and `up`. Before `up`, the console adds `initialize-command` if the definition has one and `build` if it uses a Compose service or requires a build. A template with `customizations.menagerie` reads the definition before provisioning and can also run `issue-key`, `bind`, `create-container`, `wait-for-sockets`, `verify`, and `retire`.

![The job console of a completed create job with provisioning phases](assets/provisioning-console.png)

If a create fails after `generate`, fix the cause and choose **Start** on the workspace row to finish committing, backing up, and starting the container. If a branch with the workspace's name already exists in the backup repository from an earlier deleted workspace, `backup` copies it to `archive/<name>-<UTC-stamp>` first and names the copy in the console.

If Menagerie stops just as a create makes its folder, or someone else makes a folder of that name while the create runs, the folder is listed as a workspace of its own, without a template and without a backup repository. When it is empty, choose **Delete** on its row and create the workspace again.

## Stop, start, and rebuild a workspace

- Choose **Stop** to stop the workspace's devcontainer (and all Compose services if applicable).
- Choose **Start** to create any missing in-workspace bind source folders, run `initializeCommand`, and start the container. If `initializeCommand` fails, the job fails as `initialize-command-failed` and the container stays stopped.
- Choose **Rebuild** and confirm to remove and recreate the container from `.devcontainer/devcontainer.json`. Rebuild also attaches `/run/menagerie` workspace sockets to containers originally created before `workspace-socket` was enabled.

When a configured [job time limit](configure-operations.md#configure-job-time-limits-and-webhook-alerts) expires, the job cancels and fails as `timed-out`, naming the phase and limit.

## Connect T3 Code to a workspace

On any running workspace whose devcontainer includes the [t3code-server Feature](https://github.com/wyrd-company/devcontainers/tree/main/src/features/t3code-server):

1. Choose **T3 Code token** on the workspace's row (available even while a job is running).
2. Copy the pairing URL or the token and pair your T3 Code client before the displayed expiry time. The URL holds the token, so treat it as a secret. Menagerie shows both once, keeps no copy, and grants T3 Code's default scopes under the `menagerie` connection label.
3. Choose **Dismiss** to clear the token from the page.

![A T3 Code pairing token on a workspace row with the token text hidden](assets/t3-code-token.png)

Menagerie reads the workspace's T3 Code address from the labels that [caddy-docker-proxy](https://github.com/lucaslorentz/caddy-docker-proxy) routes by. A container needs a site label with a host name and, directly in that site, a `reverse_proxy` that sends every path to the port T3 Code listens on, for example `caddy=t3.example.com` and `caddy.reverse_proxy={{upstreams 3773}}`. A workspace without such labels, or whose site also routes to another app, shows the token alone.

## Change a workspace's answers

Answer the template's questions again without upgrading the workspace:

1. Choose **Change answers** on the workspace's row, then **Begin interview**. Menagerie commits tracked changes and backs the workspace up first.
2. Change the answers you want. Every question is asked, with your current answers filled in.
3. Submit the answers. Menagerie merges what they change with your local edits, commits, backs up and rebuilds the container.

The workspace keeps its template version, also when the template has a newer one. Resolve merge conflicts as [after an upgrade](manage-templates.md#upgrade-a-workspace). If the button is unavailable because the applied version is unknown, upgrade the workspace with **Ask every question again** checked.

## Move a workspace to another host

Choose **Move to another host** on the workspace's row. See [Move a workspace](move-workspaces.md).

## Commit from inside a workspace

When `workspace-socket` is configured, run `/run/menagerie/bin/workspace-commit` inside any workspace devcontainer to stage all non-ignored changes, commit them, and push the workspace's backup branch:

```sh
/run/menagerie/bin/workspace-commit -m "feat: add the build scripts"
```

The command waits for the commit job and prints the job ID, commit hash, and whether the backup pushed changes. See the [workspace-commit CLI reference](reference/workspace-commit.md) for exit statuses (`0`–`4`) and environment variables, or [Commit a workspace over its Unix socket](automate-workspace-commits.md) to call the socket API directly.

## Apply a reviewed branch

Bring changes reviewed on a pull request into a running workspace without losing them to the next backup force-push:

1. Push the proposed changes to a non-workspace branch of the backup repository (for example `review/devcontainer`) and open a pull request targeting the workspace's branch.
2. Complete review, but **do not merge** the pull request on the Git forge (the workspace's next backup would overwrite a forge merge).
3. On the workspace's row, choose **Apply branch**, enter the branch name (such as `review/devcontainer`), and choose **Apply**.

Menagerie runs `fetch`, `backup-local-changes`, `backup`, `plan`, `stop`, `apply`, `backup`, and rebuilds the devcontainer. Once the final backup pushes, the forge marks the pull request merged. If `plan` refuses a conflict, missing history, an invalid `.toha.json` downgrade, or an overlapping file, nothing is applied and the devcontainer stays in its previous state.

Other containers don't stop an apply. The console warns of each running one that can write to the workspace's folder.

## Delete a workspace

Deleting a workspace backs up tracked and new files (ignored files such as cloned repositories are lost), unbinds Wyrwood bindings, removes containers, revokes Xolotl keys, and deletes the workspace folder. Its backup branch remains in the backup repository.

> Deleting workspace files can disrupt other containers that bind-mount those files or a parent folder. Review the warning before confirming.

1. Choose **Delete** on the workspace's row.
2. Type the exact workspace name into the confirmation field.
3. Choose **Delete workspace**.

![The delete confirmation form on a workspace row with the workspace name typed](assets/delete-workspace.png)

Watch the console complete `read-definition`, `stop`, `commit`, `backup`, `unbind`, `remove-container`, `revoke-key`, and `remove-folder`. If deletion fails partway, fix the reported cause (see [Troubleshoot failed jobs and credentials](troubleshooting.md)) and choose **Delete** again to resume from the remaining phases.
