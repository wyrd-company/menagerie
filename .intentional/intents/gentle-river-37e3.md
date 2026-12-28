---
menagerie: patch
---

Keep the container name, its binding and the key of a workspace whose definition cannot be read. A start fails in `read-definition` then. Before, it could take the workspace for one that declares nothing, and remove them.
