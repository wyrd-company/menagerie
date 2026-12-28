---
menagerie: minor
---

Let the agents of other hosts connect at the address that the new `agents.listen` gives. An agent that connects waits until a manager approves its key, and `/api/hosts` lists the hosts, approves or rejects a key, replaces the key of a host, and removes a host that has no workspace. Without `agents.listen` nothing listens, and an install with one host works as before.
