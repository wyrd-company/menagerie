---
title: Manage backup repositories and move workspace backups
order: 5
product: menagerie
---

A workspace with a backup repository backs up to a branch named after its folder. Use the **Backups** screen to register repositories, manage their credentials, and remove unused entries, and use **Move backups** on a workspace row to switch a workspace to another repository.

## Register a backup repository

1. Open **Backups** and choose **Register repository**.
2. Enter a **Display name** and the repository's **Git URL**:
   - `ssh://` or scp-like `git@host:path` (uses an SSH key offered by Wyrwood's agent and `/etc/ssh/ssh_known_hosts`).
   - `https://` on a configured GitHub App's server (uses an installation token for that App).
   - Another `https://` URL (no credential). Local paths, `file://`, plain `http://`, and embedded passwords are refused.
3. Select the **Credential**. When exactly one credential fits the URL, Menagerie selects it automatically; if you edit the URL so your chosen credential no longer fits, pick a matching credential before validating. For an SSH key, copy its public key with **Copy** and add it as a deploy key with write access on the repository.
4. Choose **Validate**. Menagerie checks `url`, `credential`, and `write` by pushing and deleting a temporary ref under `refs/menagerie/` (leaving an empty repository empty). Note that `write` verifies repository write permission, not branch protection rules on workspace branch names.
5. Wait for `Checks passed`, then choose **Save**. Check which hosts can use the registration. Validation uses a connected agent that offers the credential, and each host that uses the repository needs that credential.

![The Backups screen with a backup repository registration validated and ready to save](assets/backups-register.png)

## Change credentials or remove a repository

- Choose **Change credential** on a repository row to switch to a replacement SSH key or GitHub App. Choose **Validate** to prove write access with the new credential, then choose **Save**. Workspaces backing up to that repository use the new credential on their next backup.
- Repositories imported from earlier releases display **Credential chosen by URL** until you explicitly choose a credential with **Change credential**.
- Choose **Remove** to forget a repository that no workspace backs up to. The Git repository and its branches remain untouched.

## Move a workspace's backups

Use **Move backups** to move an existing workspace to another registered backup repository, or to assign a first backup repository to a manually copied workspace folder.

1. On **Workspaces**, choose **Move backups** on the workspace's row.
2. Select the destination backup repository from **Move backups to**.
3. Choose **Move backups** and follow the job console through four phases:
   - `verify`: verifies write access to the destination and checks that any existing branch with the workspace's name shares the workspace's commit history (a conflicting history fails as `backup-branch-conflict` with nothing pushed).
   - `commit`: commits all uncommitted changes in the workspace.
   - `backup`: pushes the workspace branch without force and reads back the destination commit to confirm it matches.
   - `switch`: updates Menagerie's state so all future backups, commits, and **Apply branch** operations use the destination.

![The Move backups job console showing verify, commit, backup, and switch completed](assets/move-backups.png)

The workflow recording below includes registering a backup repository (`Client backups`) and moving `sample-space`'s backups to it alongside workspace creation, upgrades, and deletion:

![Recording of Menagerie workflows including registering a backup repository and moving a workspace's backups](assets/demo.gif)

If a move fails or times out before `switch` records the change, the workspace continues backing up to its earlier repository. So does one whose new repository was removed, or removed and registered again, while the move ran. The earlier repository always retains its previous backup branch for recovery.

## Restore a workspace from a backup branch

If the workspace's name is available, restore the committed files from its backup branch by cloning it into `workspace-root` on a workspace host. A workspace on an offline host still holds its name.

```sh
git clone --branch <workspace-name> --single-branch <backup-repository-url> /srv/menagerie/workspaces/<workspace-name>
```

Replace `<workspace-name>` with the workspace's folder name and `<backup-repository-url>` with the backup repository URL. Ensure the cloned folder belongs to the workspace root's owner, then choose **Refresh** on **Workspaces** and start or rebuild the workspace. Its template shows within a minute, or as soon as that start or rebuild ends.
