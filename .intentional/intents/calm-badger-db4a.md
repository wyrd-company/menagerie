---
menagerie: patch
---

Apply a branch while other containers mount the workspace. An apply no longer refuses for them: its console warns of each running container that can write to the workspace folder, and goes on.
