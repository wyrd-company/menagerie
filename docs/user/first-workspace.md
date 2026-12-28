---
title: Create your first workspace
order: 1
product: menagerie
---

In this tutorial, we sign in to a running Menagerie instance, register a backup repository and a template, create a workspace through its browser interview, watch the provisioning job complete, and stop and start the workspace.

## Prerequisites

- A single-host Menagerie configured with an OpenID Connect provider and a Wyrwood binding; see [Install and upgrade Menagerie](install.md).
- An account in the `menagerie_managers` group.
- A writable Git repository URL for workspace backups (with its deploy key or GitHub App access configured).
- A Git address for a Toha template that renders `.devcontainer/devcontainer.json` with a SemVer release tag such as `1.0.0`.

## 1. Sign in as a manager

Open Menagerie's address in your browser and sign in through your OpenID Connect provider. When sign-in succeeds, Menagerie opens the **Workspaces** list.

![The Menagerie workspace list with one stopped and two running workspaces](assets/list.png)

Notice the navigation links at the top (**Workspaces**, **Templates**, **Backups**, **Policies**, **Hosts**). After you run a job, its entry appears under **Recent jobs** below the workspace list.

## 2. Register a backup repository

Every workspace backs up to a registered backup repository. If your instance already has one registered, verify it on **Backups** and skip to Step 3.

1. Choose **Backups**, then choose **Register repository**.
2. Enter a **Display name** (for example `Example backups`) and the repository's **Git URL** (such as `ssh://git@git.example.com/example-org/backups.git` or an `https://` GitHub repository URL).
3. Confirm the **Credential** that Menagerie selects for the URL (an SSH key offered by Wyrwood's agent, or a configured GitHub App). For an SSH key, copy the displayed public key and add it as a deploy key with write access on the repository.
4. Choose **Validate**. Menagerie verifies that the credential fits the URL and pushes and deletes a temporary test ref under `refs/menagerie/`. Wait until the form reports `Checks passed`.
5. Choose **Save**.

![The Backups screen with a backup repository registration validated and ready to save](assets/backups-register.png)

## 3. Register a workspace template

Now we register the template that generates our workspace files.

1. Choose **Templates**, then choose **Register template**.
2. Enter a display name (for example `Workspace kit`) and the template's Git address (for example `ssh://git@git.example.com/example-org/workspace-kit.git` or `gh:example-org/workspace-kit`).
3. Confirm the **Credential** selected for the repository address.
4. Choose **Validate** and wait until the form shows `Checks passed` along with the template's version tag (for example `1.0.0`).
5. Choose **Save**. The template now appears on **Templates** with its current version.

## 4. Create a workspace through the browser interview

Now we create a synthetic workspace named `sample-space`.

1. Choose **Workspaces**, then choose **New workspace**.
2. Pick the registered template (`Workspace kit 1.0.0`), confirm the backup repository, and enter `sample-space` as the **Workspace name**.
3. If your host configures Wyrwood policies, review the required policies and select any required group choices.
4. Choose **Begin interview**. Menagerie loads the template's first batch of questions.

![The create-workspace form showing a template interview](assets/create-interview.png)

5. Answer the template's questions (for example set the label to `Sample project` and choose a size) and choose **Send answers**.

Nothing is written to disk until the interview completes. Once the last batch is accepted, Menagerie opens the job console and runs each phase in order: `initialize-repository`, `generate`, `host-prerequisites`, `commit`, `backup`, `initialize-command`, `build`, and `up` (plus `read-definition`, `issue-key`, `bind`, `create-container`, `wait-for-sockets`, and `verify` when the template declares provisioning).

![The job console of a completed create job with provisioning phases](assets/provisioning-console.png)

Wait until the job console shows **Completed.**

## 5. Stop and start the workspace

Now we verify that we can control the running workspace container.

1. Choose **Back to the workspace list**. Notice `sample-space` appears in the list with status **Running**, its applied template version, and its backup repository name.
2. On the `sample-space` row, choose **Stop**. Open the job console or watch the list until the `stop` job shows **Completed.** and the row status changes to **Stopped**.
3. On the `sample-space` row, choose **Start**. Wait until the `start` job shows **Completed.** and the row status returns to **Running**.

![Recording of creating a provisioned workspace, minting a T3 Code pairing token, upgrading its template and workspace, and deleting it](assets/demo.gif)

## What we built and next steps

We registered a backup repository and a template, created a working devcontainer workspace through its interview, verified its completed job console, and stopped and started the workspace.

From here:

- Learn daily operations (rebuilds, T3 Code pairing tokens, applying reviewed branches, and deletion) in [Create, operate, and delete workspaces](manage-workspaces.md).
- Upgrade templates and existing workspaces in [Register and upgrade templates and workspaces](manage-templates.md).
- Understand how Menagerie stores state and isolates credentials in [Overview and architecture](overview.md) and [How credentials, backups, and provisioning work](credentials-and-provisioning.md).
- Automate workspace operations through the HTTP API in [Call the Workspace API](api-quickstart.md).
