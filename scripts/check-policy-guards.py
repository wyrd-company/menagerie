#!/usr/bin/env python3
"""Prove the policy guards by breaking them one at a time (run on Boat).

Each mutation must make its focused behavioral test fail. The original file is
restored even on interruption; an unexpected crash or a non-running test never
counts as a killed mutation. Uses only Python and the project's Go toolchain.
"""
import os
from pathlib import Path
import subprocess

root = Path(__file__).resolve().parent.parent
mutations = [
    ("grant-before-mutation", "if e = covered(wanted.Policies, policies); e != nil {", "if e = covered(nil, policies); e != nil {", "TestPolicyApplyRefreshesGrantBeforeMutation"),
    ("confirmed-selection-and-applied", "if found && matches(binding, wanted) && binding.Applied {", "if found {", "TestPolicyApplyFinishesPendingAndBoundsRetries"),
    ("missing-declaration-empty", "if declaration == nil || declaration.ContainerName != name {", "if len(wanted.Policies) != 0 && (declaration == nil || declaration.ContainerName != name) {", "TestMissingEmptyBindingWithoutCurrentDeclarationSendsNothing"),
    ("once-only-stale-retry", "if changed >= 1 {", "if changed >= 0 {", "TestSuccessfulChangeWithMissingConfirmingReadResolvesAgain"),
    ("matching-values", " && maps.Equal(binding.Settings.Values, wanted.Values)", "", "TestProvisioningConvergesMatchingPoliciesWithChangedSettings"),
    ("matching-access-group", " && sameAccessGroup(binding.Settings.AccessGroup, wanted.AccessGroup)", "", "TestProvisioningConvergesMatchingPoliciesWithChangedSettings"),
    ("unshown-binding-gives-what-was-declared", "\tif !found {\n\t\treturn declared, nil\n\t}\n", "\tif !found {\n\t\treturn agentprotocol.Binding{}, nil\n\t}\n", "TestABindingIsReadForTheController"),
    ("unapplied-before-write", "if e = s.opts.Data.Applying(ctx, workspace, revision); e != nil {", "if false {", "TestInterruptedPolicyWriteIsUnappliedBeforeMutation"),
]
mutations = [
    (name, "backend/internal/provisioning/policies.go", before, after, "provisioning", test)
    for name, before, after, test in mutations
] + [
    ("failed-revision-cleared", "backend/internal/agentstore/workspaces.go", "CASE WHEN applied_revision = ? THEN NULL ELSE applied_revision END", "CASE WHEN applied_revision = ? THEN applied_revision ELSE applied_revision END", "agentstore", "TestTheLastApplyDecidesWhatIsApplied"),
    ("import-before-retirement", "backend/internal/provisioning/steps.go", "if err := s.imported(ctx, filepath.Base(folder)); err != nil {", "if false {", "provisioning", "TestNoJobChangesABindingWhoseSelectionIsNotImported"),
    ("stored-key-to-bringup", "backend/internal/provisioning/steps.go", "naming.SetXolotlKey(d.Xolotl.String())", "_ = naming", "provisioning", "TestProvisioningPassesStoredXolotlKeyToBringUp"),
    ("plain-job-applied", "backend/internal/provisioning/steps.go", "return s.opts.Data.AppliedWithoutName(ctx, workspace, s.assignment.SelectionRevision)", "return nil", "provisioning", "TestPlainJobsRecordNamelessSelectionImmediately"),
    ("look-preserves-failure", "backend/internal/agent/looks.go", " || h.Failure != nil", "", "agent", "TestASelectionThatNoBindingHasToHoldIsApplied"),
    ("look-applies-only-an-imported-selection", "backend/internal/agent/looks.go", " || !h.Imported || h.AppliedRevision", " || h.AppliedRevision", "agent", "TestASelectionThatNoBindingHasToHoldIsApplied"),
    ("nameless-observation-only", "backend/internal/agentstore/workspaces.go", "if err != nil || held.Current() != \"\" {", "if err != nil || false && held.Current() != \"\" {", "agentstore", "TestTheLastApplyDecidesWhatIsApplied"),
    ("invalidate-with-current-name", "backend/internal/agentstore/workspaces.go", "SET applied_revision = NULL WHERE name = ?\n", "SET applied_revision = applied_revision WHERE name = ?\n", "provisioning", "TestInterruptedCurrentNameChangeIsUnappliedBeforeNetwork"),
    ("no-folder-settings-apply", "backend/internal/api/selection.go", "refused.Kind == KindWorkspaceNotFound", "refused.Kind == \"\"", "api", "TestSettingsApplySkipsWorkspacesWithNoFolder"),
]
for name, relative, before, after, package, test in mutations:
    source = root / relative
    original = source.read_text()
    # The stale retry occurs in several branches; mutate its first occurrence.
    if before not in original:
        raise SystemExit(f"FAIL {name}: source marker absent")
    try:
        source.write_text(original.replace(before, after, 1))
        result = subprocess.run(
            ["nice", "-n", "15", "go", "test", "-p", "2", "-count=1", "./backend/" + (package if "/" in package else "internal/" + package), "-run", "^" + test + "$", "-v"],
            cwd=root, env={**os.environ, "GOFLAGS": "-p=2"},
            capture_output=True, text=True, check=False,
        )
        output = result.stdout + result.stderr
        print(output, end="")
        if result.returncode == 0 or f"--- FAIL: {test}" not in output:
            raise SystemExit(f"FAIL {name}: mutation survived or check did not run")
        print(f"KILLED {name}")
    finally:
        source.write_text(original)
print(f"PASS: {len(mutations)} policy guards killed by behavioral tests")
