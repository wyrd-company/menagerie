---
title: Declare provisioning in a workspace template
order: 21
product: menagerie
---

Templates that need a Wyrwood binding and Xolotl client key declare their access group inside `.devcontainer/devcontainer.json` under `customizations.menagerie`. Menagerie supplies the operator-selected Wyrwood policies, per-binding values, and immutable Xolotl key identity automatically at create, start, and rebuild time.

See the [Provisioning declaration reference](reference/provisioning-declaration.md) for the generated schema table and download the JSON Schema directly from [provisioning-declaration.schema.json](reference/provisioning-declaration.schema.json).

## 1. Set a deterministic container name in `runArgs`

Menagerie binds the container by its Docker `--name`. Add `--name` (or `--name=<value>`) in `runArgs`, using a template variable for the workspace name so every workspace gets a unique container name, and mount the Wyrwood consumer directory using `mounts` (never `-v`):

```json
{
  "name": "Sample workspace",
  "image": "mcr.microsoft.com/devcontainers/base:trixie",
  "runArgs": [
    "--name",
    "devcontainer-{{ workspace_name }}",
    "--restart=unless-stopped"
  ],
  "mounts": [
    "type=bind,source=/run/wyrwood/containers/devcontainer-{{ workspace_name }},target=/run/wyrwood"
  ],
  "customizations": {
    "menagerie": {
      "wyrwood": {
        "accessGroup": 1000
      }
    }
  }
}
```

Requirements enforced by `read-definition`:

- Do not use Docker Compose (`dockerComposeFile`) with `customizations.menagerie`; Compose definitions are refused as `provisioning-invalid`.
- Do not add SELinux `z`/`Z` options or `bind-create-src` on bind mounts, which fail `create-container`.
- Set `wyrwood.accessGroup` to a whole number from `0` to `4294967294` matching a numeric group the container user belongs to so the container can access `/run/wyrwood/vault.sock` and `/run/wyrwood/ssh-agent.sock`.
- Do not include legacy `wyrwood.policies`, `wyrwood.values`, or `xolotl` keys in new templates; Menagerie ignores them and logs a warning.

## 2. Validate your rendered declaration against the schema

Download the valid sample [provisioning-declaration.json](examples/provisioning-declaration.json) and the JSON Schema [provisioning-declaration.schema.json](reference/provisioning-declaration.schema.json), and validate the `customizations.menagerie` object rendered by your template in CI:

```json
{
  "wyrwood": {
    "accessGroup": 1000
  }
}
```

## 3. Consume provisioned credentials and verify in a lifecycle command

When `provisioning.xolotl` is configured on the host, Menagerie sets `MENAGERIE_XOLOTL_KEY` (`<key-policy>/<workspace-name>`) in the container environment on create and rebuild unless your definition explicitly overrides `MENAGERIE_XOLOTL_KEY` in `containerEnv`.

Add a `postCreateCommand` or `postStartCommand` in `.devcontainer/devcontainer.json` that checks `/run/wyrwood/vault.sock` and `/run/wyrwood/ssh-agent.sock` (and reads the Xolotl key if your template uses it). A non-zero exit from a lifecycle command fails the create or rebuild job cleanly during `up` so misconfigured policies or groups surface immediately.
