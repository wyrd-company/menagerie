---
menagerie: minor
---

Move a workspace to another host, with its ignored files, cloned repositories and chosen volumes.

Choose **Move to another host** on a workspace's row. Menagerie shows a plan first, builds the image on the new host while the workspace runs, stops the workspace, copies it once and starts it there. When anything fails before that, the workspace starts again where it was, with the same container. The old host keeps the folder as an old copy until you remove it.

The controller and every agent have to be upgraded together: the protocol between them changed, and an agent of another version is shown as needing an update. Menagerie's image now has `rsync`, and a copy runs in a container of that image with the capability `SYS_ADMIN`. `job-limits.operations.move` limits a copy.
