---
menagerie: patch
---

Keep workspace records when a disk or share containing the workspace root is missing. Jobs and commits wait for the host's root to be available, and a job already using the missing root fails as `workspace-root-unreadable`. A folder made independently during a create is discovered without inheriting that create's settings. If a workspace definition is unreadable, a start leaves its binding, key and container name intact.
