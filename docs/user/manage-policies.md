---
title: Configure workspace policies
order: 6
product: menagerie
---

When `provisioning.wyrwood` is configured, Menagerie manages each workspace's Wyrwood policy selection from the **Policies** screen and applies changes directly to Wyrwood without rebuilding containers or editing template files.

## Configure required policies and policy groups

1. Open **Policies** to see which policies are available. Each workspace host has its own Wyrwood operator key grant. **Inside grant** means at least one connected host's grant covers that policy. Check the hosts listed as lacking the policy before making it required or adding it to a group. A referenced policy that falls outside the available grants shows **Outside grant**.
2. Check **Required** on any policy that every workspace must include. Removing **Required** leaves the policy on existing workspaces while allowing managers to deselect it.
3. Choose **Add group** to define a choice rule:
   - Enter a unique group name.
   - Choose **Single-select** (workspaces must choose exactly one policy) or **Multi-select** (workspaces must choose at least one policy).
   - Select the policies belonging to the group. A policy can be required, in one group, or neither.
4. Choose **Save** to store all rule changes atomically.

![The Policies screen showing required policies and grant status](assets/policies.png)

If another manager saved settings after you opened the screen, Menagerie refuses the stale save and preserves your edits; choose **Reload settings** to fetch the latest revision and re-apply your changes. If a workspace needs a policy its host lacks, widen the Wyrwood operator key grant for that host (see [Prepare the host for workspace provisioning](install.md#prepare-the-host-for-workspace-provisioning)).

## Edit and apply a workspace's policies

1. On **Workspaces**, choose **Policies** on the workspace's row.
2. Adjust optional policies and group choices (required policies stay locked on).
3. Choose **Save**. Menagerie stores the new revision and immediately runs an `apply-policies` job (or queues it behind any active job on that workspace).

If the `apply-policies` job fails or remains pending, open its console from **Jobs since Menagerie started**, fix the cause, and choose **Apply again** on the workspace row. Note that Wyrwood refuses an empty policy selection for a bound container with `binding-refused`; add at least one policy and save again to recover. Any manual edit made directly in Wyrwood is overwritten by Menagerie's stored selection on the next apply, start, or rebuild.
