---
menagerie: minor
---

End a job whose workspace root goes away while the job runs or waits for an answer, as when a disk is unmounted. The job fails with `workspace-root-unreadable`, nothing that Menagerie has of a workspace is lost, and the same request succeeds when the root is back. An operator who replaced the workspace root on purpose says so with an empty file `.menagerie-workspace-root` in it, and Menagerie then forgets the workspaces that are not there.
