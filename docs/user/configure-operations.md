---
title: Configure limits, alerts, commits, and sockets
order: 7
product: menagerie
---

Each Menagerie container reads one strict YAML file at `/etc/menagerie/config.yml` (or the path passed to `-config`). This guide covers configuring operational features; see the [Configuration reference](reference/configuration.md) for every key, default, and validation pattern, and download [config.yml](examples/config.yml) for a complete valid sample.

## Configure runner images and local environment variables

Configure runner images, local environment variables, Git and registry credentials, provisioning, job limits, scheduled commits and workspace sockets on each agent that uses them. Configure alerts and template version checks on the controller. An install with both roles sets them in the same file.

Template hooks and `initializeCommand` run inside isolated throwaway containers.

- Set top-level `runner-image` when `initializeCommand` or templates without their own runner image need tools beyond Menagerie's image (`sh`, `git`, `ssh`, `curl`). To override the runner image for one template's hooks, use **Edit** on **Templates**.
- Set `local-env` to allow specific environment variables from Menagerie's container to resolve in `${localEnv:NAME}`, `${env:NAME}`, Compose `${VAR}` interpolation, and `initializeCommand` (except `PATH`, which always comes from the runner image). Variables omitted from `local-env` resolve to their fallback or an empty string and log a note in the job console.

```yaml
runner-image: ghcr.io/example-org/workspace-runner:1.0.0
local-env:
  - TZ
  - LANG
```

## Configure registry credentials

Add `registry-credentials` to authenticate container pulls and builds through OpenBao secrets read over Wyrwood's `vault.sock`. Each OpenBao KV v2 secret must hold string fields `username` and `password`, and Menagerie's Wyrwood policy must grant `read` on `<kv-mount>/data/<path>`.

```yaml
registry-credentials:
  kv-mount: kv
  registries:
    - registry: ghcr.io
      path: menagerie/ghcr
    - registry: docker.io
      path: menagerie/docker-hub
```

Registries omitted from `registries` pull anonymously. For Docker Hub, use `docker.io` with a Docker Hub access token as `password`.

## Configure GitHub Apps

List one entry per GitHub organization under `github-apps` (or use `github-app` for a single App; do not set both). Each entry's `transit-key` must exist in OpenBao's `transit` mount and be permitted in Menagerie's Wyrwood policy.

```yaml
github-apps:
  - name: example-org
    app-id: 123456
    transit-key: example-org-github-app
    installations:
      example-org: 7890
  - name: client-org
    app-id: 654321
    transit-key: client-org-github-app
```

For GitHub Enterprise Server, add `server: https://<ghes-host>` to the App entry and configure `SSL_CERT_FILE` if signed by a private CA.

## Configure workspace provisioning

Add `provisioning.wyrwood` to let Menagerie bind workspaces and `provisioning.xolotl` to issue and revoke per-workspace Xolotl client keys (`<key-policy>/<workspace-name>`).

```yaml
provisioning:
  readiness-wait: 2m
  wyrwood:
    controller: ssh://wyrwood-controller:2222
    host-key: SHA256:<wyrwood-controller-host-key>
    agent: sample-host
    operator-key: menagerie-operator
  xolotl:
    url: http://xolotl:8317
    key-policy: host-sample
    key-secret:
      kv-mount: kv
      path: menagerie/xolotl
```

Replace `<wyrwood-controller-host-key>` with the output of `wyrwood controller host-key`.

Prepare a client key policy and a scoped provisioner policy for this host and store the issued provisioner key in OpenBao's `api_key` field at `key-secret.path`:

```toml
# Workspace client key policy for this host
name = "host-sample"
description = "Client keys of this host's workspaces"
scopes = ["proxy", "mcp"]
providers = ["*"]
```

```toml
# Scoped provisioner policy for Menagerie on this host
name = "host-sample-provisioner"
description = "Issues keys for this host's workspaces"
scopes = ["keys"]
key_policies = ["host-sample"]
```

Issue Menagerie's scoped key with `xolotl keys issue --policy host-sample-provisioner --name menagerie` and store it in the OpenBao secret named by `key-secret`.

### Upgrade Wyrwood

Menagerie requires Wyrwood `0.7.1` or later for `binding-change` policy updates and reboot recovery.

- When upgrading from Wyrwood `0.6.1`, follow Wyrwood's [upgrade order](https://wyrd.foo/docs/wyrwood/install/#upgrade-order) and [backup procedure](https://wyrd.foo/docs/wyrwood/install/#back-up-before-an-upgrade) because `0.7.0` migrates the controller database to schema 5.
- When upgrading from `0.7.0` to `0.7.1`, upgrade the controller before Menagerie, then upgrade agents in Wyrwood's documented order.

## Configure job time limits and webhook alerts

Set `job-limits` on each workspace host to cancel jobs that run past a duration. Time spent waiting for interview answers does not count. A [move of a workspace](move-workspaces.md) runs on two hosts, so the controller limits it: set `job-limits.operations.move` in the controller's configuration. Without it a move has no limit, whatever `default` is.

```yaml
job-limits:
  default: 2h
  operations:
    rebuild: 1h
  phases:
    initialize-command: 10m
    build: 45m
```

Set `alerts` on the controller to send JSON POST notifications for failed or long-running jobs across all hosts, and for each workspace that has moved to another host.

```yaml
alerts:
  webhook: https://ntfy.example.test/menagerie
  long-running: 45m
```

Each alert posts JSON with `event` (`job-failed`, `job-long-running` or `workspace-moved`, which also has the hosts as `from` and `to`), `jobId`, `workspace`, `host` (the workspace host's name), `operation`, `phase`, `state`, `error`, and `console` (linking to the job console at the origin of `oidc.redirect-url`). Menagerie attempts delivery once with a 10-second timeout, refuses redirects, buffers up to 64 alerts in order, and never logs the webhook URL.

## Configure automatic commits and workspace sockets

- Add `auto-commit` to periodically commit and back up idle workspaces that have uncommitted changes (respecting `.gitignore`, `.git/info/exclude`, and workspace-local `core.excludesFile` up to 1 MiB, skipping nested Git repositories).
- Add `workspace-socket` to mount `/run/menagerie/workspace.sock` and `/run/menagerie/bin/workspace-commit` read-only into each devcontainer (mount `folder` at the exact same host and container path, owned by the workspace root's owner with mode `0700`).

```yaml
auto-commit:
  every: 1h

workspace-socket:
  folder: /srv/menagerie/sockets
  min-interval: 1m
```

## Change listen address or template service paths

If you override `listen` (default `:8080`) or `template-service.socket` (default `/run/menagerie/template.sock`), set `MENAGERIE_HEALTH_URL` or `MENAGERIE_TEMPLATE_SOCKET` in the container environment to match so the container health check probes the configured endpoint. An agent without `oidc` has no HTTP listener, and its health check uses `template-service.hook-runner-socket` (default `/run/menagerie/hook-runner.sock`) instead; when you override that, set `MENAGERIE_HOOK_RUNNER_SOCKET`. To move Toha's temporary upgrade candidate directory, set `template-service.candidate-folder` (default `/var/lib/menagerie/candidates`) to an absolute path outside `workspace-root` owned by the services' user.

## Configure template version checks

Add `template-versions.every` on the controller to adjust how often it asks an agent to look for new template release tags. The default is `1h`.
