// Scripted jobs. Container jobs walk the runtime's phases; create and upgrade
// replay the Toha-produced documents. Jobs on "sample-slow" wait at their
// slowest step until a test releases them.
import { document, finish, interview, log, setState } from "./events.ts";
import { commitOf, containerId, type FixtureJob, type World } from "./state.ts";

const tick = () => new Promise<void>((resolve) => setImmediate(resolve));
const hold = (job: FixtureJob) =>
  job.workspace === "sample-slow"
    ? new Promise<void>((resolve) => {
        job.release = resolve;
      })
    : tick();

const workspace = (world: World, name: string) => world.workspaces.find((w) => w.name === name);

async function runContainerJob(world: World, job: FixtureJob) {
  const ws = workspace(world, job.workspace);
  if (!ws) return;
  if (job.operation === "stop") {
    setState(job, "running", "stop");
    log(job, `stopping container ${ws.containerId?.slice(0, 12)}`);
    await hold(job);
    ws.state = "stopped";
    log(job, "container stopped");
    finish(job, "succeeded");
    return;
  }
  setState(job, "running", "read-definition");
  setState(job, "running", "initialize-command");
  log(job, "$ ./scripts/initialize.sh");
  if (ws.name === "sample-broken") {
    log(job, "initialize: missing sample marker");
    finish(job, "failed", {
      kind: "initialize-command-failed",
      message: "initializeCommand exited with status 3",
    });
    return;
  }
  log(job, "initialize: ok");
  if (job.operation === "rebuild") {
    setState(job, "running", "build");
    for (let n = 1; n <= 30; n++) log(job, `#${n} building layer ${n} of 30`);
    await hold(job);
    setState(job, "running", "remove-container");
    log(job, "removed previous container");
  }
  setState(job, "running", "up");
  if (job.operation === "start") await hold(job);
  ws.state = "running";
  ws.containerId ??= containerId(ws.name);
  log(job, `container ${ws.containerId.slice(0, 12)} running`);
  finish(job, "succeeded");
}

async function runCreate(job: FixtureJob) {
  setState(job, "running", "template");
  log(job, "resolving the approved template");
  await tick();
  setState(job, "waiting-for-answers", "interview");
  interview(job, "questions", document("create-batch-1.json"));
}

/** The questions of version 1, which the workspace has, with its recorded answers as the defaults. */
function recordedAnswers() {
  const batch = JSON.parse(document("create-batch-1.json")) as {
    schema: { properties: Record<string, { default?: unknown }> };
  };
  const { title, labels, settings } = batch.schema.properties;
  title!.default = "Sample project";
  labels!.default = ["one", "two"];
  settings!.default = {
    $schema: "https://schemas.example.test/sample-settings/1",
    name: "sample",
  };
  return JSON.stringify(batch);
}

async function runUpgrade(world: World, job: FixtureJob) {
  setState(job, "running", "backup");
  log(job, "committed tracked changes");
  log(job, "pushed backup branch");
  await tick();
  setState(job, "waiting-for-answers", "interview");
  if (job.operation === "change-answers") {
    interview(job, "questions", recordedAnswers());
    return;
  }
  const name =
    world.options.upgradeDocument === "raw"
      ? "upgrade-batch-1.json"
      : "upgrade-batch-uncovered.json";
  interview(job, "questions", document(name));
}

async function complete(world: World, job: FixtureJob) {
  setState(job, "running", job.operation === "create" ? "generate" : "apply");
  log(job, "template generation started");
  await tick();
  const files = [{ path: "README.md", action: job.operation === "create" ? "create" : "update" }];
  log(job, "template generation finished: 1 file");
  if (job.operation === "upgrade" && job.workspace === "sample-beta") {
    finish(
      job,
      "failed",
      { kind: "merge-conflicted", message: "The upgrade left 1 path with conflicts" },
      {
        outcome: "conflicted",
        files,
        recordPath: ".toha.json",
        messages: [],
        hooks: [],
        conflicts: ["README.md"],
      },
    );
    return;
  }
  setState(job, "running", "backup");
  log(job, `pushed refs/heads/${job.workspace}`);
  setState(job, "running", "initialize-command");
  log(job, "initialize: ok");
  setState(job, "running", job.operation === "create" ? "up" : "rebuild");
  let ws = workspace(world, job.workspace);
  // A create generates, and an upgrade applies, the current version of its template. A
  // change of answers keeps the version the workspace has.
  const template = world.templates.find(
    (t) => t.id === (job.operation === "create" ? job.templateId : ws?.template),
  );
  if (!ws) {
    ws = {
      name: job.workspace,
      state: "running",
      containerId: null,
      template: null,
      applied: null,
    };
    world.workspaces.push(ws);
    world.workspaces.sort((a, b) => a.name.localeCompare(b.name));
  }
  if (job.backupRepositoryId) ws.backups = job.backupRepositoryId;
  if (template) {
    ws.template = template.id;
    if (job.operation !== "change-answers") {
      ws.applied = template.currentVersion;
      ws.appliedCommit = commitOf(template.id, template.currentVersion);
    }
  }
  ws.state = "running";
  ws.containerId = containerId(job.workspace);
  log(job, `container ${ws.containerId.slice(0, 12)} running`);
  finish(job, "succeeded", null, {
    outcome: "written",
    files,
    recordPath: ".toha.json",
    messages: ["Sample kit for Sample project."],
    hooks: [{ id: "sample-hook", exitCode: 0, success: true }],
    conflicts: [],
  });
}

/** Applies a branch: "missing" is not in the workspace repository, "conflicting" is not applicable. */
async function runApplyBranch(world: World, job: FixtureJob) {
  const ws = workspace(world, job.workspace);
  if (!ws) return;
  setState(job, "running", "fetch");
  if (job.branch === "missing") {
    finish(job, "failed", {
      kind: "branch-not-found",
      message: `the workspace repository has no branch ${job.branch}; nothing was changed`,
    });
    return;
  }
  log(job, `fetched branch ${job.branch} at 5c0ffee`);
  setState(job, "running", "backup-local-changes");
  log(job, `no local changes; branch ${ws.name} is at 0decade`);
  setState(job, "running", "backup");
  log(job, `branch ${ws.name} in the workspace repository is already up to date`);
  setState(job, "running", "apply");
  if (job.branch === "conflicting") {
    log(job, "not applicable: README.md");
    finish(job, "failed", {
      kind: "not-applicable",
      message: `branch ${job.branch} at 5c0ffee cannot be applied: both the workspace branch and ${job.branch} changed these paths [paths: README.md]; nothing was applied; the workspace branch is at 0decade`,
    });
    return;
  }
  log(job, "apply: wrote: .devcontainer/devcontainer.json");
  log(job, `applied branch ${job.branch} (fast-forward)`);
  setState(job, "running", "backup");
  log(job, `pushed branch ${ws.name} to the workspace repository`);
  await tick();
  setState(job, "running", "rebuild");
  ws.state = "running";
  ws.containerId ??= containerId(ws.name);
  log(job, `container ${ws.containerId.slice(0, 12)} running`);
  finish(job, "succeeded");
}

/**
 * Moves a workspace's backups: a destination whose URL names "conflict" has
 * another workspace's branch of that name, and the move fails before it
 * pushes, keeping the workspace's repository.
 */
async function runMoveBackup(world: World, job: FixtureJob) {
  const ws = workspace(world, job.workspace);
  const to = world.backupRepositories.find((r) => r.id === job.backupRepositoryId);
  if (!ws || !to) return;
  const from = world.backupRepositories.find(
    (r) => r.id === (ws.backups ?? world.backupRepositories[0]?.id),
  );
  const stays = from
    ? `the workspace still backs up to ${from.name}`
    : "the workspace has no backup repository yet";
  setState(job, "running", "verify");
  log(
    job,
    `moving the backups of ${ws.name} from ${from?.name} (${from?.id}) to ${to.name} (${to.id})`,
  );
  log(job, `Menagerie can write to ${to.name}`);
  if (to.url.includes("conflict")) {
    finish(job, "failed", {
      kind: "backup-branch-conflict",
      message: `${to.name} already has a branch ${ws.name}, at 5c0ffee, which is not in the workspace's history; nothing was pushed: rename or remove that branch, or choose another repository; ${stays}`,
    });
    return;
  }
  setState(job, "running", "commit");
  log(job, `nothing to commit; branch ${ws.name} is at 0decade`);
  setState(job, "running", "backup");
  log(job, `pushed refs/heads/${ws.name}`);
  log(job, `branch ${ws.name} in ${to.name} is at 0decade`);
  await tick();
  setState(job, "running", "switch");
  ws.backups = to.id;
  log(
    job,
    `workspace ${ws.name} now backs up to ${to.name}; its earlier backups stay on branch ${ws.name} in ${from?.name}`,
  );
  finish(job, "succeeded");
}

/** Replays a delete; its folder goes last. One with no folder removes only what Menagerie's data holds. */
async function runDelete(world: World, job: FixtureJob) {
  const ws = workspace(world, job.workspace);
  if (!ws) return;
  setState(job, "running", "read-definition");
  if (ws.state === "no-folder") {
    log(
      job,
      "the workspace's folder is gone, so only what Menagerie's data holds for it is removed",
    );
    setState(job, "running", "unbind");
    log(job, `binding of devcontainer-${ws.name} is gone`);
    setState(job, "running", "remove-container");
    setState(job, "running", "revoke-key");
    log(job, `revoked Xolotl key host-sample/${ws.name}`);
    setState(job, "running", "remove-folder");
    world.workspaces.splice(world.workspaces.indexOf(ws), 1);
    finish(job, "succeeded");
    return;
  }
  setState(job, "running", "stop");
  ws.state = "stopped";
  setState(job, "running", "commit");
  log(job, `nothing to commit; branch ${ws.name} is at 0decade`);
  setState(job, "running", "backup");
  log(job, `branch ${ws.name} in the workspace repository is already up to date`);
  await tick();
  setState(job, "running", "remove-container");
  setState(job, "running", "remove-folder");
  world.workspaces.splice(world.workspaces.indexOf(ws), 1);
  finish(job, "succeeded");
}

/** Replays the create interview: batch 1 (or its rejection, or a flow stop), then batch 2. */
export function answer(
  world: World,
  job: FixtureJob,
  submission: { template: string; answers: Record<string, unknown> },
): string {
  job.answerCount += 1;
  job.lastSubmission = JSON.stringify(submission);
  const { answers } = submission;
  if (job.operation === "create" && job.stage === "first") {
    // The producer rejected a label off its pattern and a settings document without "name".
    const labels = Array.isArray(answers.labels) ? answers.labels : [];
    const settings = answers.settings as Record<string, unknown> | undefined;
    if (
      labels.some((l) => !/^[a-z0-9-]+$/.test(String(l))) ||
      (settings && !("name" in settings))
    ) {
      return interview(job, "questions", document("create-batch-1-rejected.json"));
    }
    if (answers.size === "halt") {
      const reply = interview(job, "ended", document("create-ended.json"));
      finish(job, "ended");
      return reply;
    }
    job.stage = "second";
    return interview(job, "questions", document("create-batch-2.json"));
  }
  setState(job, "running", job.operation === "create" ? "generate" : "apply");
  const reply = interview(job, "completed", null);
  void complete(world, job);
  return reply;
}

/** Runs a job's script after its start request has been answered. */
export function run(world: World, job: FixtureJob) {
  if (job.operation === "create") void runCreate(job);
  else if (job.operation === "upgrade" || job.operation === "change-answers")
    void runUpgrade(world, job);
  else if (job.operation === "apply-branch") void runApplyBranch(world, job);
  else if (job.operation === "delete") void runDelete(world, job);
  else if (job.operation === "move-backup") void runMoveBackup(world, job);
  else void runContainerJob(world, job);
}
