---
menagerie: minor
---

Run the controller and the agent of a host as separate processes. The configuration decides: `oidc` makes a process the controller, `workspace-root` the agent of its host, and a configuration of an earlier release, which has both, starts both as before. An agent alone names its controller with the new key `controller`, and gives its host a fixed name with `controller.name`. A controller alone runs as an unprivileged user, without a Docker socket, Wyrwood sockets or the template service. A key of a role that the process does not have is refused by name.
