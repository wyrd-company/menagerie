---
title: Move a workspace to another host
order: 4
product: menagerie
---

Move a workspace with everything in its folder: cloned repositories, ignored files and agent state included. Menagerie stops the workspace, copies it to the other host, and starts it there. If anything fails before that, the workspace starts again where it was.

## Before you start

- Both hosts are connected and use the same path for their workspace root.
- The workspace has a backup repository, and both hosts can reach it.
- Nothing but the workspace writes to its folder during the move. Stop scheduled jobs and other containers that use it. Menagerie refuses the move while another running container mounts the folder, but it can't see a script on the host.
- You can do without the workspace for a while. It is stopped for the whole copy: seconds for a small workspace, an hour or more for one with over 100 GB.

## Move it

1. Choose **Move to another host** on the workspace's row, and choose the host.
2. Read the plan. Menagerie measures the workspace, which can take a minute or more for a large one, and shows its size, both architectures, and what is not copied.
3. Choose which volumes to copy. All are chosen when both hosts have the same architecture. None are when they differ, because a volume can hold images or programs of the old one.
4. Choose **Move workspace**.

![The plan of a move with the size, the number of files and both architectures](assets/move-plan.png)

The workspace's row shows each step:

![A move that builds the image on the new host, with the button that cancels it](assets/move-running.png)

| Step | What happens | The workspace |
| --- | --- | --- |
| **Checking** | Menagerie makes the plan again. | Runs |
| **Building** | The new host builds the devcontainer's image from the backup branch, to find out early whether it can. | Runs |
| **Stopping** | The old host stops the workspace and keeps it stopped. | Stopped |
| **Copying** | The folder and the chosen volumes go to the new host, through the controller. | Stopped |
| **Starting** | The new host starts the workspace from the copy. | Starts on the new host |
| **Cleaning up** | The old host removes the old container and its Wyrwood binding, and keeps the folder. | Runs on the new host |

A stopped workspace moves in the same way: Menagerie starts it once on the new host to show that it works, then stops it again.

**Cancel move** works until the workspace has switched to the new host. The workspace then starts again on the old one.

## After the move

- **Different architecture:** dependencies and build output in the folder were copied as they were. Install or build them again, for example `node_modules`, Python virtual environments and compiled binaries.
- **Addresses:** a name that a proxy such as caddy-docker-proxy reads from the container's labels follows the workspace when the new host has that proxy. Change any address that names the old host yourself.
- **Folders outside the workspace** and external volumes aren't copied. The plan lists them, and the new host must have the folders before the move.

## Remove the old copy

The old host keeps the folder and the copied volumes as an **Old copy**, so you can check the workspace before you delete anything. Find it on the workspace's row or on **Hosts**, choose **Remove copy**, and type the workspace's name. Menagerie deletes it without a backup, together with the volumes that are listed with it. These include the ones you chose not to copy, so save anything you still need from them first. The workspace itself, its backups and its Xolotl key stay.

Moving the workspace back to that host uses the old copy, so only what changed is sent. Every file is still read on both hosts.

A move that failed can leave an **Incomplete copy** on the new host. A later move to that host continues from it. Remove it if you don't plan one.

## When the plan refuses

The plan lists every reason at once. Fix them and choose **Check again**.

| Reason | What to do |
| --- | --- |
| A host isn't connected | See [When a host is away](troubleshooting.md#when-a-host-is-away). |
| The workspace roots differ | Give both hosts the same `workspace-root` path. A devcontainer's mounts depend on it. |
| The workspace has no backup repository | Choose **Move backups** and give it one. |
| Not enough space | Free space on the new host, or remove copies there. |
| A folder of that name exists | Rename or remove it on the new host. Menagerie replaces only its own copies. |
| A container mounts the folder or a volume | Stop the container that the message names. |
| A bind source or network is missing | Create it on the new host, or change the definition and rebuild. |
| A policy or credential is missing | Widen the new host's [Wyrwood grant](install.md#write-the-wyrwood-policy) or configure the credential there. |
| A mount can't be made before a start | Remove the SELinux option `z` or `Z`, or `bind-create-src`, from the definition. |

## When a host goes away during a move

- **Before the switch:** the move waits a while, then goes back to the old host.
- **After the switch:** the workspace already runs on the new host. The old host cleans up when it returns, and doesn't start its old container.
- **The new host is away while the move is undone:** the workspace may still be running there, so Menagerie keeps it stopped on the old host. If you know that the new host is off, choose **`<host>` is off**. The workspace then starts on the old host. When the new host returns, Menagerie first removes what the move had started there.

Only confirm that a host is off when it is. Otherwise the workspace runs twice, and both copies push to the same backup branch.
