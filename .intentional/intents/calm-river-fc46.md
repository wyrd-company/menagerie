---
menagerie: minor
---

Remove a folder whose name a workspace on another host has. `POST /api/jobs` with `remove-copy`, the name and the `host` removes the folder with its containers and its binding. It makes no backup, and leaves the backup branch and the Xolotl key, which the other workspace has, and named volumes. `job-limits.operations.remove-copy` limits its running time.
