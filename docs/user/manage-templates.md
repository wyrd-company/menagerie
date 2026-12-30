---
title: Register and upgrade templates and workspaces
order: 4
product: menagerie
---

Workspaces are created from registered Toha templates. Registering, checking for new release tags, upgrading, editing, and removing templates take effect immediately with no configuration edit or restart.

A template version is a Git release tag matching `MAJOR.MINOR.PATCH` with an optional leading `v` (such as `1.2.0` or `v1.2.0`). Pre-release tags such as `1.2.0-rc.1` are ignored, and `1.2.0` and `v1.2.0` count as the same version.

## Register a template

1. Open **Templates** and choose **Register template**.
2. Enter a display name (which generates the permanent template ID), the template's Git address, and optionally a custom runner image for its hooks. Accepted address forms:
   - `gh:<owner>/<repository>[@<ref>][#<folder>]` for public GitHub repositories over HTTPS.
   - `git@<host>:<path>.git[@<ref>][#<folder>]` or `ssh://git@<host>/<path>.git[@<ref>][#<folder>]` for SSH repositories using a Wyrwood SSH key.
   - `https://<host>/<path>.git[@<ref>][#<folder>]` for private GitHub repositories using a configured GitHub App (or public HTTPS repositories without a credential).
3. Verify the **Credential** that Menagerie selects once you pause typing. For an SSH address, copy the shown public key and add it as a read-only deploy key on the template repository. Note that an `https://` or `ssh://` URL with an explicit port cannot include `@<ref>`; register it without a ref to track the newest version.
4. Choose **Validate**. Menagerie runs `address`, `credential`, `fetch` (tag listing), `version`, `fetch` (checkout), `read` (Toha manifest), and `definition` (`.devcontainer/devcontainer.json`) without saving anything. Wait for `Checks passed` with the resolved version.
5. Choose **Save**. Registering a template automatically joins any existing unregistered workspaces whose `.toha.json` matches its repository and folder.

If validation fails, Menagerie stops at the first failing check (`address`, `credential`, `fetch`, `version`, `read`, or `definition`) and names it under the form without echoing the address.

## Change a template's credential, name, or runner image

- Choose **Change credential** on a template's row to switch to another SSH key or GitHub App. Choose **Validate** to verify fetching the current version with the new credential, then choose **Save**. Saving also updates the template's last version check. Templates imported from earlier releases show **Credential chosen by URL** until you save an explicit credential.
- Choose **Edit** to rename a template or change its runner image (its Git address does not change).
- Choose **Remove** to delete a template that no workspace uses. If workspaces still reference it, Menagerie refuses and names them.

## Check for new versions and recover a moved tag

Menagerie checks all registered templates at startup and on the `template-versions.every` schedule (default `1h`). To check immediately, choose **Check versions** on a template's row.

When a newer version tag exists, the row shows **Newest `<version>`** and **New version**. If a check fails, Menagerie retains previously found versions and shows the failure reason.

If someone repoints the current version's Git tag to a different commit, the row displays **Tag moved** and blocks new creates and workspace upgrades with `template-version-moved`. To accept the tag's new commit:

1. Choose **Update version** on the template's row.
2. Select the current version, choose **Validate**, and wait for `Checks passed`.
3. Choose **Save** to record the tag's new commit and clear **Tag moved**.

## Upgrade a template

1. Ensure **Check versions** has discovered the newer release tag.
2. Choose **Upgrade template** on the template's row and pick the target version (only versions newer than the current version are offered).
3. Choose **Validate** and confirm `Checks passed`.
4. Choose **Save**. Existing workspaces remain on their applied version until you upgrade them.

![The Templates screen with version 2.0.0 validated in a template upgrade form](assets/template-upgrade.png)

If the target tag moved since the last version check, validation fails under `version`; run **Check versions** again and retry the upgrade.

## Upgrade a workspace

Upgrade the workspace's template first so its current version is newer than the workspace's applied version. To change answers without an upgrade, [change the workspace's answers](manage-workspaces.md#change-a-workspaces-answers) instead.

1. On **Workspaces**, choose **Upgrade** on the workspace's row.
2. Check **Ask every question again** only if you want to revise previously answered questions (filled with recorded answers as defaults); otherwise leave it unchecked to answer only new questions.
3. Choose **Begin upgrade**. Menagerie commits tracked changes, backs up the pre-upgrade state, and presents any unanswered questions.

![The upgrade interview form asking one new question](assets/upgrade-interview.png)

4. Submit your answers and wait for the job console to report **Completed.** Toha renders the new version in an isolated candidate directory, runs upgrade hooks there, merges the result while keeping local edits, and Menagerie commits, backs up, and rebuilds the devcontainer while preserving the workspace's policy selection.

If a template change and a local edit modify the same lines, Menagerie commits and backs up the files with conflict markers and stops with `merge-conflicted`. Resolve the conflicts in the workspace folder, then choose **Rebuild**.
