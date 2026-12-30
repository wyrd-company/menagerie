import { hostErrorMessage } from "../hosts/hostErrors.ts";
import { useCallback, useEffect, useRef, useState } from "react";
import {
  ApiError,
  listJobs,
  listTemplates,
  listWorkspaces,
  mintT3CodePairingToken,
  startJob,
} from "../api/client.ts";
import type {
  Host,
  Job,
  Operation,
  T3CodePairingToken,
  Template,
  Workspace,
} from "../api/types.ts";
import {
  HostStatus,
  ReportTime,
  TakeoverStatus,
  freeSpace,
  hostCanWork,
} from "../hosts/HostStatus.tsx";
import type { useHosts } from "../hosts/useHosts.ts";
import { JobPanel } from "../jobs/JobPanel.tsx";
import { WorkspacePolicies, policyStatus, policyStatusClass } from "./WorkspacePolicies.tsx";
import { own } from "../own.ts";
import { navigate, paths } from "../router.ts";
import { Link } from "../ui/Link.tsx";
import { StatusBadge } from "../ui/StatusBadge.tsx";
import { MoveBackup } from "../ui/MoveBackup.tsx";
import { Copy } from "../ui/Copies.tsx";
import { RowMove } from "../jobs/MoveStatus.tsx";

interface RowError {
  message: string;
  activeJobId?: string;
}

const operationLabel: Record<string, string> = {
  create: "creating",
  upgrade: "upgrading",
  "change-answers": "changing answers",
  start: "starting",
  stop: "stopping",
  rebuild: "rebuilding",
  commit: "committing",
  "apply-branch": "applying a branch",
  delete: "deleting",
  "apply-policies": "applying policies",
  "move-backup": "moving backups",
  move: "move",
};

function useFleet() {
  const [workspaces, setWorkspaces] = useState<Workspace[] | null>(null);
  const [templates, setTemplates] = useState<Template[]>([]);
  const [jobs, setJobs] = useState<Job[]>([]);
  const [error, setError] = useState<ApiError | null>(null);
  const [loading, setLoading] = useState(false);
  const read = useRef(0);
  const applied = useRef(0);

  // Reads the folders, containers and jobs again. State changes only after the reads.
  const refresh = useCallback(() => {
    const current = ++read.current;
    return Promise.all([
      listWorkspaces(),
      listJobs().catch(() => null),
      listTemplates().catch(() => null),
    ])
      .then(([ws, js, ts]) => {
        if (current < applied.current) return;
        applied.current = current;
        setWorkspaces(ws);
        if (js) setJobs(js);
        if (ts) setTemplates(ts);
        setError(null);
      })
      .catch((e: unknown) => {
        if (current < applied.current) return;
        applied.current = current;
        setError(e instanceof ApiError ? e : new ApiError(0, null, String(e)));
      })
      .finally(() => {
        if (current === read.current) setLoading(false);
      });
  }, []);

  useEffect(() => {
    void refresh();
    // The list is refreshed when the person returns to the tab, not on a timer.
    const onVisible = () => {
      if (document.visibilityState === "visible") void refresh();
    };
    document.addEventListener("visibilitychange", onVisible);
    return () => document.removeEventListener("visibilitychange", onVisible);
  }, [refresh]);

  const reload = useCallback(() => {
    setLoading(true);
    void refresh();
  }, [refresh]);

  return { workspaces, templates, jobs, error, loading, refresh, reload };
}

/**
 * The workspace's template and the version last applied to it, as the list
 * shows them: an unknown version shows so, with its commit on hover.
 */
function AppliedLine({ ws }: { ws: Workspace }) {
  const template = ws.template ? ws.template.name : "Unregistered template";
  if (ws.appliedVersion === null)
    return (
      <p
        className="entry-template"
        title={ws.appliedCommit ? `Applied commit ${ws.appliedCommit}` : undefined}
      >
        {template} · Unknown version
      </p>
    );
  return (
    <p className="entry-template">
      {template} · {ws.appliedVersion} applied
    </p>
  );
}

const workspaceViewKey = "menagerie.workspace-view";

export function WorkspaceList({
  jobId,
  hostFilter,
  hosts,
}: {
  jobId: string | null;
  hostFilter: string | null;
  hosts: ReturnType<typeof useHosts>;
}) {
  const { workspaces, templates, jobs, error, loading, refresh, reload } = useFleet();
  const [view, setView] = useState(() =>
    localStorage.getItem(workspaceViewKey) === "name" ? "name" : "host",
  );
  const approved = hosts.data?.hosts ?? [];
  const noHosts = hosts.data !== null && approved.length === 0;
  const waitingKeys = hosts.data?.pending.length ?? 0;
  const inventory =
    hosts.data &&
    JSON.stringify(
      approved.map((host) => [
        host.name,
        host.connected,
        host.workspaces,
        host.takeover?.state,
        host.takeover?.offerId,
      ]),
    );
  const previousInventory = useRef(inventory);
  const mayHaveNewInventory = approved.length > 1 || approved.some((host) => host.takeover);
  useEffect(() => {
    const previous = previousInventory.current;
    previousInventory.current = inventory;
    if (inventory !== null && previous !== inventory && (previous !== null || mayHaveNewInventory))
      void refresh();
  }, [inventory, mayHaveNewInventory, refresh]);
  const lastConnectionCheck = useRef<typeof hosts.data>(null);
  useEffect(() => {
    if (!hosts.data || !workspaces || lastConnectionCheck.current === hosts.data) return;
    lastConnectionCheck.current = hosts.data;
    if (
      workspaces.some(
        (ws) =>
          !ws.host.connected &&
          hosts.data?.hosts.some((host) => host.name === ws.host.name && host.connected),
      )
    ) {
      void refresh();
    }
  }, [hosts.data, workspaces, refresh]);
  const showHosts = approved.length > 1 || new Set(workspaces?.map((ws) => ws.host.name)).size > 1;
  const grouped = showHosts && view === "host" && !hostFilter;
  const sorted = showHosts
    ? [...(workspaces ?? [])].sort((a, b) => a.name.localeCompare(b.name))
    : (workspaces ?? []);
  const byHost = new Map(approved.map((host) => [host.name, [] as Workspace[]]));
  for (const workspace of sorted) {
    const group = byHost.get(workspace.host.name);
    if (group) group.push(workspace);
    else byHost.set(workspace.host.name, [workspace]);
  }
  const filtered = showHosts && hostFilter ? (byHost.get(hostFilter) ?? []) : sorted;
  const setWorkspaceView = (next: "host" | "name") => {
    setView(next);
    localStorage.setItem(workspaceViewKey, next);
    if (next === "host" && hostFilter) navigate(paths.list(jobId ?? undefined), { replace: true });
  };
  const [policyWorkspace, setPolicyWorkspace] = useState<string | null>(null);
  const [pending, setPending] = useState<Record<string, Operation>>({});
  const [rowErrors, setRowErrors] = useState<Record<string, RowError>>({});
  const [confirming, setConfirming] = useState<string | null>(null);
  const [applying, setApplying] = useState<string | null>(null);
  const [moving, setMoving] = useState<string | null>(null);
  const [branch, setBranch] = useState("");
  const [deleting, setDeleting] = useState<string | null>(null);
  const [typedName, setTypedName] = useState("");
  const [minting, setMinting] = useState<Record<string, true>>({});
  const [tokens, setTokens] = useState<Record<string, T3CodePairingToken>>({});

  const mint = async (workspace: string) => {
    setMinting((m) => ({ ...m, [workspace]: true }));
    setRowErrors(({ [workspace]: _, ...rest }) => rest);
    setTokens(({ [workspace]: _, ...rest }) => rest);
    try {
      const token = await mintT3CodePairingToken(workspace);
      setTokens((t) => ({ ...t, [workspace]: token }));
    } catch (e) {
      const err = e instanceof ApiError ? e : new ApiError(0, null, String(e));
      setRowErrors((r) => ({
        ...r,
        [workspace]: { message: hostErrorMessage(err.kind) ?? err.message },
      }));
    } finally {
      setMinting(({ [workspace]: _, ...rest }) => rest);
    }
  };

  const openDelete = (workspace: string) => {
    setConfirming(null);
    setApplying(null);
    setMoving(null);
    setTypedName("");
    setDeleting(workspace);
  };

  const openApply = (workspace: string) => {
    setConfirming(null);
    setDeleting(null);
    setMoving(null);
    setBranch("");
    setApplying(workspace);
  };

  // The current version of a workspace's template, from the templates list.
  const current = (ws: Workspace) =>
    templates.find((t) => t.id === ws.template?.id)?.currentVersion ?? null;

  const openMove = (workspace: string) => {
    setConfirming(null);
    setDeleting(null);
    setApplying(null);
    setMoving(workspace);
  };

  const run = async (
    workspace: string,
    operation: Operation,
    branchName?: string,
    backupRepositoryId?: string,
  ) => {
    setConfirming(null);
    setApplying(null);
    setDeleting(null);
    setMoving(null);
    setPending((p) => ({ ...p, [workspace]: operation }));
    setRowErrors(({ [workspace]: _, ...rest }) => rest);
    try {
      const job = await startJob({
        operation,
        workspace,
        ...(branchName === undefined ? {} : { branch: branchName }),
        ...(backupRepositoryId === undefined ? {} : { backupRepositoryId }),
      });
      navigate(paths.list(job.jobId, hostFilter ?? undefined));
    } catch (e) {
      const err = e instanceof ApiError ? e : new ApiError(0, null, String(e));
      const rowError: RowError = { message: hostErrorMessage(err.kind) ?? err.message };
      if (err.body?.activeJobId) rowError.activeJobId = err.body.activeJobId;
      setRowErrors((r) => ({ ...r, [workspace]: rowError }));
    } finally {
      setPending(({ [workspace]: _, ...rest }) => rest);
      void refresh();
    }
  };

  const renderWorkspace = (ws: Workspace) => {
    const active = ws.activeJob;
    const host = approved.find((host) => host.name === ws.host.name);
    const away = !ws.host.connected || host?.connected === false;
    const busy = active !== null || own(pending, ws.name) !== undefined;
    const isMoving = active?.operation === "move";
    const unavailable = away || host?.takeover?.state === "waiting";
    const blocked = unavailable || busy;
    const Heading = grouped ? "h3" : "h2";
    // A workspace whose folder is gone still holds a binding or a key, and
    // only a delete runs on it.
    const gone = ws.state === "no-folder";
    const rowError = own(rowErrors, ws.name);
    const token = own(tokens, ws.name);
    const isMinting = own(minting, ws.name) !== undefined;
    return (
      <li key={ws.name} className={`entry${busy ? " is-busy" : ""}`}>
        <div className="entry-name">
          <Heading className="entry-heading mono">{ws.name}</Heading>
          <p className="entry-container mono" title={ws.containerId ?? undefined}>
            {ws.containerId
              ? `container ${ws.containerId.slice(0, 12)}`
              : gone
                ? "folder gone"
                : "no container"}
          </p>
          <AppliedLine ws={ws} />
          <p
            className="entry-backup"
            title={ws.backupRepository ? ws.backupRepository.url : undefined}
          >
            {ws.backupRepository
              ? `Backs up to ${ws.backupRepository.name}`
              : "No backup repository"}
          </p>
          {ws.needsUpgrade ? (
            <p className="entry-upgrade">
              Needs upgrade
              {current(ws) ? ` · ${current(ws)} current` : null}
            </p>
          ) : null}
          <p className="entry-policies mono" aria-label={`Policies for ${ws.name}`}>
            {ws.policies.length ? ws.policies.join(" · ") : "No policies"}
          </p>
        </div>
        {showHosts && !grouped ? (
          <div className="entry-host">
            <span className="mono">{ws.host.name}</span>
            <HostStatus host={host ?? { connected: ws.host.connected, updateNeeded: false }} />
            <TakeoverStatus takeover={host?.takeover ?? null} />
          </div>
        ) : null}
        <div className="entry-state">
          {away ? (
            <>
              <StatusBadge state="stopped" label="Not known" />
              {ws.host.reportedAt ? (
                <span className="muted">
                  Last report: <StatusBadge state={ws.state} />{" "}
                  <ReportTime at={ws.host.reportedAt} />
                </span>
              ) : (
                <span className="muted">No report yet</span>
              )}
            </>
          ) : (
            <StatusBadge state={ws.state} />
          )}
          <span className={policyStatusClass(ws)}>{policyStatus(ws)}</span>
          {ws.needsChoice.length ? (
            <p className="entry-choice">Needs a choice: {ws.needsChoice.join(", ")}</p>
          ) : null}
          {active ? (
            <Link className="busy-link" href={paths.list(active.jobId, hostFilter ?? undefined)}>
              {own(operationLabel, active.operation) ?? active.operation} · {active.state}
            </Link>
          ) : null}
        </div>
        <div className="entry-actions" role="group" aria-label={`Actions for ${ws.name}`}>
          <button
            type="button"
            disabled={unavailable || gone || isMoving}
            aria-expanded={policyWorkspace === ws.name}
            onClick={() => setPolicyWorkspace((current) => (current === ws.name ? null : ws.name))}
          >
            {policyWorkspace === ws.name ? "Close policies" : "Policies"}
          </button>
          <button
            type="button"
            disabled={blocked || gone || ws.state === "running"}
            onClick={() => void run(ws.name, "start")}
          >
            Start
          </button>
          <button
            type="button"
            disabled={blocked || ws.state !== "running"}
            onClick={() => void run(ws.name, "stop")}
          >
            Stop
          </button>
          {confirming === ws.name ? (
            <span className="confirm">
              <button
                type="button"
                className="danger"
                disabled={blocked}
                autoFocus
                onClick={() => void run(ws.name, "rebuild")}
              >
                Confirm rebuild
              </button>
              <button type="button" className="ghost" onClick={() => setConfirming(null)}>
                Keep
              </button>
            </span>
          ) : (
            <button
              type="button"
              disabled={blocked || gone}
              onClick={() => {
                setApplying(null);
                setDeleting(null);
                setConfirming(ws.name);
              }}
            >
              Rebuild
            </button>
          )}
          {applying === ws.name ? (
            <form
              className="apply-branch"
              aria-label={`Apply a branch to ${ws.name}`}
              onSubmit={(e) => {
                e.preventDefault();
                if (!blocked && branch.trim()) void run(ws.name, "apply-branch", branch.trim());
              }}
            >
              <input
                type="text"
                className="mono"
                name="branch"
                aria-label="Branch"
                placeholder="branch"
                autoComplete="off"
                spellCheck={false}
                autoFocus
                value={branch}
                onChange={(e) => setBranch(e.target.value)}
              />
              <button type="submit" className="primary" disabled={blocked || !branch.trim()}>
                Apply
              </button>
              <button type="button" className="ghost" onClick={() => setApplying(null)}>
                Cancel
              </button>
            </form>
          ) : (
            <button type="button" disabled={blocked || gone} onClick={() => openApply(ws.name)}>
              Apply branch
            </button>
          )}
          {blocked || gone || (!ws.needsUpgrade && ws.appliedVersion !== null) ? (
            <span className="button disabled" aria-disabled="true">
              Upgrade
            </span>
          ) : (
            <Link className="button" href={paths.upgrade(ws.name)}>
              Upgrade
            </Link>
          )}
          {blocked || gone || ws.template === null || ws.appliedVersion === null ? (
            <span className="button disabled" aria-disabled="true">
              Change answers
            </span>
          ) : (
            <Link className="button" href={paths.answers(ws.name)}>
              Change answers
            </Link>
          )}
          <button
            type="button"
            disabled={unavailable || isMoving || isMinting || ws.state !== "running"}
            onClick={() => void mint(ws.name)}
          >
            {isMinting ? "Minting…" : "T3 Code token"}
          </button>
          {approved.length > 1 ? (
            blocked || gone ? (
              <span className="button disabled" aria-disabled="true">
                Move to another host
              </span>
            ) : (
              <Link className="button" href={paths.move(ws.name)}>
                Move to another host
              </Link>
            )
          ) : null}
          <button
            type="button"
            disabled={blocked || gone || moving === ws.name}
            onClick={() => openMove(ws.name)}
          >
            Move backups
          </button>
          <button
            type="button"
            disabled={blocked || deleting === ws.name}
            onClick={() => openDelete(ws.name)}
          >
            Delete
          </button>
        </div>
        {moving === ws.name ? (
          <MoveBackup
            workspace={ws}
            busy={blocked}
            onMove={(id) => void run(ws.name, "move-backup", undefined, id)}
            onCancel={() => setMoving(null)}
          />
        ) : null}
        {deleting === ws.name ? (
          <form
            className="entry-delete"
            aria-label={`Delete ${ws.name}`}
            onSubmit={(e) => {
              e.preventDefault();
              if (!blocked && typedName === ws.name) void run(ws.name, "delete");
            }}
          >
            {gone ? (
              <p>
                The folder of <span className="mono">{ws.name}</span> is gone. Delete removes the
                Wyrwood binding and the Xolotl key that Menagerie holds for it, and any container
                left of it.
              </p>
            ) : (
              <p>
                Delete removes the container and the folder of{" "}
                <span className="mono">{ws.name}</span>. Tracked and new files are backed up first.
                Ignored files, such as cloned repositories, are not backed up and are lost. Other
                containers that use files in this folder may stop working after deletion.
              </p>
            )}
            <input
              type="text"
              className="mono"
              name="workspace-name"
              aria-label="Type the workspace's name"
              placeholder={ws.name}
              autoComplete="off"
              spellCheck={false}
              autoFocus
              value={typedName}
              onChange={(e) => setTypedName(e.target.value)}
            />
            <span className="entry-delete-actions">
              <button type="submit" className="danger" disabled={blocked || typedName !== ws.name}>
                Delete workspace
              </button>
              <button type="button" className="ghost" onClick={() => setDeleting(null)}>
                Keep
              </button>
            </span>
          </form>
        ) : null}
        {active && isMoving ? (
          <RowMove
            key={active.jobId}
            jobId={active.jobId}
            hostName={ws.host.name}
            hosts={hosts.data?.hosts}
            onChanged={() => void refresh()}
          />
        ) : null}
        {ws.copies.length ? (
          <div className="entry-copies">
            <p className="copies-title">Copies left by moves</p>
            <ul className="copies" aria-label={`Copies of ${ws.name}`}>
              {ws.copies.map((copy) => {
                const where = approved.find((h) => h.name === copy.host);
                return (
                  <Copy
                    key={copy.host}
                    workspace={ws.name}
                    host={{ name: copy.host, host: where }}
                    copy={copy}
                    where="host"
                    holder={ws.host.name}
                    moving={isMoving}
                  />
                );
              })}
            </ul>
          </div>
        ) : null}
        {!unavailable && !isMoving && policyWorkspace === ws.name ? (
          <WorkspacePolicies workspace={ws} onSaved={refresh} />
        ) : null}
        {ws.applyFailure && policyWorkspace !== ws.name ? (
          <p className="entry-error">{ws.applyFailure.message}</p>
        ) : null}
        {token ? (
          <PairingToken
            token={token}
            onDismiss={() => setTokens(({ [ws.name]: _, ...rest }) => rest)}
          />
        ) : null}
        {rowError ? (
          <p className="entry-error" role="alert">
            {rowError.message}
            {rowError.activeJobId ? (
              <>
                {" "}
                <Link href={paths.list(rowError.activeJobId, hostFilter ?? undefined)}>
                  Show the running job
                </Link>
              </>
            ) : null}
          </p>
        ) : null}
      </li>
    );
  };

  return (
    <div className={`fleet${jobId ? " has-console" : ""}`}>
      <section className="register" aria-labelledby="register-title">
        <header className="screen-head">
          <h1 id="register-title">Workspaces</h1>
          <div className="screen-actions">
            <button
              type="button"
              className="ghost"
              onClick={() => {
                reload();
                void hosts.refresh();
              }}
              disabled={loading}
            >
              {loading ? "Refreshing…" : "Refresh"}
            </button>
            {!noHosts && (
              <Link className="button primary" href={paths.create()}>
                New workspace
              </Link>
            )}
          </div>
        </header>

        {error ? (
          <div className="notice notice-bad" role="alert">
            <p>
              <span className="mono">{error.kind}</span> {error.message}
            </p>
          </div>
        ) : null}

        {hosts.error ? (
          <div className="notice notice-warn" role="alert">
            <p>Could not read hosts. {hosts.data ? "Host details may be out of date." : ""}</p>
            <button type="button" onClick={() => void hosts.refresh()}>
              Retry hosts
            </button>
          </div>
        ) : null}
        {workspaces === null && !error && !noHosts ? (
          <p className="muted">Reading the workspace root…</p>
        ) : null}
        {noHosts ? (
          <div className="empty">
            <p>No approved hosts. Approve a host before creating a workspace.</p>
            <Link className="button primary" href={paths.hosts()}>
              Go to Hosts{waitingKeys ? ` (${waitingKeys} waiting for approval)` : ""}
            </Link>
          </div>
        ) : workspaces !== null && workspaces.length === 0 && !showHosts ? (
          <div className="empty">
            <p>The workspace root has no folders yet.</p>
            <Link className="button primary" href={paths.create()}>
              Create the first workspace
            </Link>
          </div>
        ) : null}

        {showHosts ? (
          <div className="workspace-views">
            <div className="workspace-toggle" role="group" aria-label="Workspace view">
              <button type="button" aria-pressed={grouped} onClick={() => setWorkspaceView("host")}>
                By host
              </button>
              <button
                type="button"
                aria-pressed={!grouped}
                onClick={() => setWorkspaceView("name")}
              >
                By name
              </button>
            </div>
            {!grouped ? (
              <label className="host-filter">
                Host
                <select
                  value={hostFilter ?? ""}
                  onChange={(event) => {
                    setWorkspaceView("name");
                    navigate(paths.list(jobId ?? undefined, event.target.value || undefined), {
                      replace: true,
                    });
                  }}
                >
                  <option value="">All hosts</option>
                  {hostFilter && !byHost.has(hostFilter) ? <option>{hostFilter}</option> : null}
                  {[...byHost.keys()].map((name) => (
                    <option key={name}>{name}</option>
                  ))}
                </select>
              </label>
            ) : null}
          </div>
        ) : null}
        {workspaces !== null && grouped ? (
          <div className="workspace-groups">
            {[...byHost].map(([name, group]) => {
              const host = approved.find((host) => host.name === name);
              return (
                <section key={name} aria-labelledby={`workspaces-on-${name}`}>
                  <WorkspaceGroupHeader name={name} host={host} />
                  {group.length ? (
                    <ol className="ledger" aria-label={`Workspaces on ${name}`}>
                      {group.map(renderWorkspace)}
                    </ol>
                  ) : host?.takeover?.state === "waiting" ? (
                    <WaitingForWorkspaces />
                  ) : (
                    <p className="empty">No workspaces on this host.</p>
                  )}
                </section>
              );
            })}
          </div>
        ) : workspaces !== null && filtered.length ? (
          <ol className={`ledger${showHosts ? " with-hosts" : ""}`} aria-label="Workspaces">
            {filtered.map(renderWorkspace)}
          </ol>
        ) : workspaces !== null && hostFilter && showHosts ? (
          approved.find((host) => host.name === hostFilter)?.takeover?.state === "waiting" ? (
            <WaitingForWorkspaces />
          ) : (
            <p className="empty">
              No workspaces on {hostFilter}. Choose All hosts to see other workspaces.
            </p>
          )
        ) : workspaces !== null && showHosts ? (
          <div className="empty">
            <p>No workspaces on any host yet.</p>
            <Link href={paths.create()}>Create the first workspace</Link>
          </div>
        ) : null}

        <RecentJobs
          jobs={jobs}
          openJobId={jobId}
          hostFilter={hostFilter}
          showHosts={showHosts || new Set(jobs.map((job) => job.host)).size > 1}
        />
      </section>

      {jobId ? (
        <aside className="console-dock" aria-label="Selected job">
          <div className="dock-close">
            <Link href={paths.list(undefined, hostFilter ?? undefined)} className="ghost button">
              Close
            </Link>
          </div>
          <JobPanel
            key={jobId}
            jobId={jobId}
            hosts={hosts.data?.hosts}
            onFinished={() => void refresh()}
          />
        </aside>
      ) : null}
    </div>
  );
}

function WaitingForWorkspaces() {
  return (
    <div className="empty">
      <p>
        This host's workspaces will show here once it joins.{" "}
        <Link href={paths.hosts()}>See the takeover on Hosts</Link>.
      </p>
    </div>
  );
}

function WorkspaceGroupHeader({ name, host }: { name: string; host?: Host }) {
  return (
    <header className="workspace-group-head">
      <div className="host-title">
        <h2 id={`workspaces-on-${name}`} className="mono">
          {name}
        </h2>
        {host ? (
          <>
            <HostStatus host={host} />
            <TakeoverStatus takeover={host.takeover} />
            <span className="group-figures">
              {host.architecture ? <span>{host.architecture}</span> : null}
              {host.freeBytes !== null ? <span>{freeSpace(host.freeBytes)} free</span> : null}
            </span>
            {!host.connected && host.reportedAt ? (
              <span className="muted">
                Last report: <ReportTime at={host.reportedAt} />
              </span>
            ) : null}
          </>
        ) : null}
      </div>
      {host && hostCanWork(host) ? (
        <Link className="button" href={paths.create(undefined, name)}>
          New workspace
        </Link>
      ) : null}
    </header>
  );
}

function PairingToken({ token, onDismiss }: { token: T3CodePairingToken; onDismiss: () => void }) {
  const [copied, setCopied] = useState<string | null>(null);
  // The clipboard needs a secure context. Without one the text stays selectable.
  const copy = (text: string) => {
    void navigator.clipboard?.writeText(text).then(
      () => setCopied(text),
      () => undefined,
    );
  };
  return (
    <div className="entry-token" role="group" aria-label="T3 Code pairing token">
      <p>
        Pair a T3 Code client with this {token.url ? "URL or token" : "token"} before{" "}
        <time dateTime={token.expiresAt}>{new Date(token.expiresAt).toLocaleTimeString()}</time>. It
        is shown once.
      </p>
      {token.url ? (
        <span className="entry-token-value">
          <code className="mono">{token.url}</code>
          <button type="button" onClick={() => copy(token.url!)}>
            {copied === token.url ? "Copied" : "Copy URL"}
          </button>
        </span>
      ) : null}
      <span className="entry-token-value">
        <code className="mono">{token.token}</code>
        <button type="button" onClick={() => copy(token.token)}>
          {copied === token.token ? "Copied" : "Copy token"}
        </button>
      </span>
      <button type="button" className="ghost" onClick={onDismiss}>
        Dismiss
      </button>
    </div>
  );
}

function RecentJobs({
  jobs,
  openJobId,
  showHosts,
  hostFilter,
}: {
  jobs: Job[];
  openJobId: string | null;
  showHosts: boolean;
  hostFilter: string | null;
}) {
  if (jobs.length === 0) return null;
  return (
    <section className="recent" aria-labelledby="recent-title">
      <h2 id="recent-title" className="eyebrow">
        Recent jobs
      </h2>
      <ol>
        {jobs.map((job) => (
          <li key={job.jobId} className={job.jobId === openJobId ? "is-open" : undefined}>
            <Link href={paths.list(job.jobId, hostFilter ?? undefined)}>
              <span className="mono">{job.workspace}</span>{" "}
              {job.operation === "remove-copy" ? "remove copy" : job.operation}
              {showHosts && job.host ? <span className="muted"> on {job.host}</span> : null}
            </Link>
            <StatusBadge state={job.state} />
            <time className="mono" dateTime={job.createdAt}>
              {new Date(job.createdAt).toLocaleTimeString()}
            </time>
          </li>
        ))}
      </ol>
    </section>
  );
}
