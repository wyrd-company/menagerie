# Deployment examples

Each example contains a `compose.yml` and a `config.yml`. Copy the pair to a deployment folder and edit both before starting. Set `MENAGERIE_IMAGE` to pin a release or use a locally built image.

| Files | Use |
| --- | --- |
| [compose.yml](compose.yml) and [config.yml](config.yml) | [Run Menagerie on one host](../docs/user/install.md). |
| [controller/](controller/) | [Run a controller on a host without workspaces](../docs/user/add-hosts.md#start-a-controller). |
| [agent/](agent/) | [Add a workspace host to a controller](../docs/user/add-hosts.md#add-a-workspace-host). |

The guides cover OpenID Connect, the host mounts, Wyrwood credentials and key approval. The [configuration reference](../docs/user/reference/configuration.md) describes each key.
