import { useEffect, useId, useRef, useState, type FormEvent } from "react";
import { ApiError, listWorkspaces, planMove, startJob } from "../api/client.ts";
import type { Host, MovePlan, Workspace } from "../api/types.ts";
import { HostStatus, TakeoverStatus, freeSpace as byteSize } from "../hosts/HostStatus.tsx";
import { hostErrorMessage } from "../hosts/hostErrors.ts";
import type { useHosts } from "../hosts/useHosts.ts";
import { JobPanel } from "../jobs/JobPanel.tsx";
import { navigate, paths } from "../router.ts";
import { Link } from "../ui/Link.tsx";

type Hosts = ReturnType<typeof useHosts>;

/** Moves a workspace to another host: choose it, read the plan, then follow the move. */
export function MoveWorkspace({
  workspace,
  jobId,
  hosts,
}: {
  workspace: string;
  jobId: string | null;
  hosts: Hosts;
}) {
  return (
    <section className="screen upgrade move" aria-labelledby="move-title">
      <header className="screen-head">
        <div>
          <p className="eyebrow">
            <Link href={paths.list()}>Workspaces</Link> / <span className="mono">{workspace}</span>{" "}
            / move
          </p>
          <h1 id="move-title">
            Move <span className="mono">{workspace}</span> to another host
          </h1>
        </div>
      </header>
      {jobId ? (
        <>
          <JobPanel key={jobId} jobId={jobId} heading="Move job" hosts={hosts.data?.hosts} />
          <p className="after-job">
            <Link href={paths.list()}>Back to the workspace list</Link>
          </p>
        </>
      ) : (
        <StartMove workspace={workspace} hosts={hosts} />
      )}
    </section>
  );
}

const asApiError = (e: unknown) => (e instanceof ApiError ? e : new ApiError(0, null, String(e)));

type Planning =
  | { state: "measuring" }
  | { state: "planned"; plan: MovePlan }
  | { state: "refused"; refusals: MovePlan["refusals"] }
  | { state: "failed"; error: ApiError };

function StartMove({ workspace, hosts }: { workspace: string; hosts: Hosts }) {
  const [current, setCurrent] = useState<Workspace | null | undefined>(undefined);
  const [readError, setReadError] = useState<ApiError | null>(null);
  const [chosen, setChosen] = useState<string | null>(null);
  const [planning, setPlanning] = useState<Planning | null>(null);
  const [volumes, setVolumes] = useState<string[]>([]);
  const [starting, setStarting] = useState(false);
  const [startError, setStartError] = useState<ApiError | null>(null);
  // Only the latest plan counts: an answer for a host chosen earlier is dropped.
  const asked = useRef(0);
  const request = useRef<AbortController | null>(null);
  const reasonId = useId();

  useEffect(() => {
    listWorkspaces()
      .then((all) => setCurrent(all.find((w) => w.name === workspace) ?? null))
      .catch((e: unknown) => setReadError(asApiError(e)));
  }, [workspace]);
  useEffect(
    () => () => {
      asked.current++;
      request.current?.abort();
    },
    [],
  );

  async function measure(host: string) {
    const ticket = ++asked.current;
    request.current?.abort();
    request.current = new AbortController();
    setChosen(host);
    setStartError(null);
    setPlanning({ state: "measuring" });
    try {
      const plan = await planMove(workspace, host, request.current.signal);
      if (ticket !== asked.current) return;
      setVolumes(plan.volumes.filter((v) => v.selected).map((v) => v.name));
      setPlanning({ state: "planned", plan });
    } catch (e) {
      if (ticket === asked.current) setPlanning({ state: "failed", error: asApiError(e) });
    }
  }

  async function submit(event: FormEvent) {
    event.preventDefault();
    if (!chosen) return;
    setStarting(true);
    setStartError(null);
    try {
      const job = await startJob({ operation: "move", workspace, host: chosen, volumes });
      navigate(paths.move(workspace, job.jobId), { replace: true });
    } catch (e) {
      const error = asApiError(e);
      // The service made the plan again and found reasons that the shown one lacks.
      if (error.kind === "move-refused") {
        setPlanning({
          state: "refused",
          refusals: [{ kind: error.kind, message: error.message }],
        });
      } else setStartError(error);
      setStarting(false);
    }
  }

  if (current === null) {
    return (
      <div className="notice notice-bad" role="alert">
        <p>
          No folder named <span className="mono">{workspace}</span> is under the workspace root.
        </p>
        <Link href={paths.list()}>Back to the workspace list</Link>
      </div>
    );
  }
  if (readError) {
    return (
      <div className="notice notice-bad" role="alert">
        <p>{hostErrorMessage(readError.kind) ?? readError.message}</p>
        <Link href={paths.list()}>Back to the workspace list</Link>
      </div>
    );
  }
  if (!current || !hosts.data) {
    return hosts.error ? (
      <div className="notice notice-bad" role="alert">
        <p>Could not read hosts. {hosts.error}</p>
        <button type="button" onClick={() => void hosts.refresh()}>
          Retry hosts
        </button>
      </div>
    ) : (
      <p className="muted" role="status">
        Reading…
      </p>
    );
  }

  const source = hosts.data.hosts.find((h) => h.name === current.host.name);
  const sourceAway = source ? !source.connected : !current.host.connected;
  const others = hosts.data.hosts.filter((h) => h.name !== current.host.name);
  const destination = others.find((h) => h.name === chosen);
  const active = current.activeJob;
  const blockedReason = active
    ? active.operation === "move"
      ? "This workspace is already moving."
      : `This workspace has a ${active.operation} job (${active.state}). One job runs per workspace.`
    : sourceAway
      ? `${current.host.name} is not connected, and a move needs both hosts.`
      : destination && unavailable(destination)
        ? `${destination.name} can no longer be chosen. ${unavailable(destination)}`
        : null;

  return (
    <form className="start-form" noValidate onSubmit={(e) => void submit(e)}>
      <div className="upgrade-current">
        <span>Now on</span>
        <strong>
          <span className="mono">{current.host.name}</span>
          {source?.architecture ? ` · ${source.architecture}` : null}
        </strong>
      </div>
      {blockedReason ? (
        <div className="notice notice-warn" role="status" id={reasonId}>
          <p>{blockedReason}</p>
          {active ? (
            <Link
              href={
                active.operation === "move"
                  ? paths.move(workspace, active.jobId)
                  : paths.list(active.jobId)
              }
            >
              Show the running job
            </Link>
          ) : null}
        </div>
      ) : null}
      {others.length ? (
        <fieldset className="field host-picker move-hosts">
          <legend className="field-label">Move to</legend>
          <div className="template-cards">
            {others.map((host) => {
              const why = unavailable(host);
              return (
                <label
                  className={`template-card${chosen === host.name ? " is-selected" : ""}${why ? " is-unavailable" : ""}`}
                  key={host.name}
                >
                  <input
                    type="radio"
                    name="host"
                    checked={chosen === host.name}
                    disabled={!!why || sourceAway || starting}
                    onChange={() => void measure(host.name)}
                  />
                  <span className="template-name">{host.name}</span>
                  <span className="host-choice-info">
                    <span className="mono">{host.architecture ?? "—"}</span>
                    <HostStatus host={host} />
                    <TakeoverStatus takeover={host.takeover} />
                    {host.freeBytes !== null ? (
                      <span className="muted">{byteSize(host.freeBytes)} free</span>
                    ) : null}
                    {why ? <span className="host-why">{why}</span> : null}
                  </span>
                </label>
              );
            })}
          </div>
        </fieldset>
      ) : (
        <p>
          There is no other host to move to. <Link href={paths.hosts()}>Add a host</Link>.
        </p>
      )}

      {/* Present before its text, so that a screen reader reads each change. */}
      <div role="status" className={planning?.state === "measuring" ? undefined : "sr-only"}>
        {planning?.state === "measuring" ? (
          <p>
            Measuring <span className="mono">{workspace}</span> for a move to {chosen}. A large
            workspace can take a minute or more. You can choose another host meanwhile.
          </p>
        ) : planning?.state === "planned" && !planning.plan.refusals.length ? (
          <p>The plan for {chosen} is ready.</p>
        ) : null}
      </div>

      {planning?.state === "failed" ? (
        <div className="notice notice-bad" role="alert">
          <p>{hostErrorMessage(planning.error.kind) ?? planning.error.message}</p>
          {planning.error.body?.activeJobId ? (
            <Link href={paths.list(planning.error.body.activeJobId)}>Show the running job</Link>
          ) : null}
        </div>
      ) : null}
      {planning?.state === "refused" ? (
        <Refusals workspace={workspace} host={chosen!} refusals={planning.refusals} />
      ) : null}
      {planning?.state === "planned" && planning.plan.refusals.length ? (
        <Refusals workspace={workspace} host={chosen!} refusals={planning.plan.refusals} />
      ) : null}
      {planning?.state === "planned" && !planning.plan.refusals.length ? (
        <Plan
          workspace={workspace}
          host={chosen!}
          plan={planning.plan}
          volumes={volumes}
          disabled={starting}
          onVolumes={setVolumes}
        />
      ) : null}

      {startError ? (
        <div className="notice notice-bad" role="alert">
          <p>{hostErrorMessage(startError.kind) ?? startError.message}</p>
          {startError.body?.activeJobId ? (
            <Link href={paths.list(startError.body.activeJobId)}>Show the running job</Link>
          ) : null}
        </div>
      ) : null}

      {planning && planning.state !== "measuring" ? (
        <div className="interview-actions">
          {planning.state === "planned" && !planning.plan.refusals.length ? (
            <button
              type="submit"
              className="primary"
              disabled={starting || blockedReason !== null}
              aria-describedby={blockedReason ? reasonId : undefined}
            >
              {starting ? "Starting…" : "Move workspace"}
            </button>
          ) : null}
          <button
            type="button"
            disabled={starting || sourceAway || !destination || !!unavailable(destination)}
            onClick={() => void measure(chosen!)}
          >
            Check again
          </button>
        </div>
      ) : null}
    </form>
  );
}

/** Why a host cannot be chosen as a destination, or null when it can. */
function unavailable(host: Host): string | null {
  if (host.updateNeeded) return "It needs an update before it can connect.";
  if (!host.connected) return "It is not connected.";
  if (host.takeover?.state === "waiting") return "It is waiting to join.";
  return null;
}

function Refusals({
  workspace,
  host,
  refusals,
}: {
  workspace: string;
  host: string;
  refusals: MovePlan["refusals"];
}) {
  return (
    <div className="notice notice-bad move-refusals" role="alert">
      <p>
        <strong>
          {workspace} cannot move to {host}.
        </strong>
      </p>
      <ul>
        {refusals.map((refusal, index) => (
          <li key={index}>{refusal.message}</li>
        ))}
      </ul>
    </div>
  );
}

const count = (n: number) => new Intl.NumberFormat().format(n);

function Plan({
  workspace,
  host,
  plan,
  volumes,
  disabled,
  onVolumes,
}: {
  workspace: string;
  host: string;
  plan: MovePlan;
  volumes: string[];
  disabled: boolean;
  onVolumes: (volumes: string[]) => void;
}) {
  const { sourceArchitecture, architecture } = plan;
  const differs =
    sourceArchitecture !== null && architecture !== null && sourceArchitecture !== architecture;
  return (
    <div className="move-plan">
      <h2>
        Plan for the move to <span className="mono">{host}</span>
      </h2>
      <dl className="host-facts">
        <div>
          <dt>Folder size</dt>
          <dd>{byteSize(plan.bytes)}</dd>
        </div>
        <div>
          <dt>Files</dt>
          <dd>{plan.files === null ? "—" : count(plan.files)}</dd>
        </div>
        <div>
          <dt>Architecture</dt>
          <dd>
            {sourceArchitecture ?? "—"} → {architecture ?? "—"}
          </dd>
        </div>
      </dl>
      <p>
        <span className="mono">{workspace}</span> is stopped until the copy is done and it has
        started on {host}.
      </p>
      {plan.hasCopy ? (
        <p>
          {host} has some of it from an earlier move, so only what changed is copied. Every file is
          still read on both hosts.
        </p>
      ) : null}

      {plan.volumes.length ? (
        <fieldset className="field">
          <legend className="field-label">Volumes to copy</legend>
          {differs ? (
            <p className="field-description">
              None is chosen at first, because a volume can hold images or programs built for{" "}
              {sourceArchitecture}.
            </p>
          ) : null}
          <ul className="move-volumes">
            {plan.volumes.map((volume) => (
              <li key={volume.name}>
                <label className="choice-line">
                  <input
                    type="checkbox"
                    checked={volumes.includes(volume.name)}
                    disabled={disabled}
                    onChange={(event) =>
                      onVolumes(
                        plan.volumes
                          .map((v) => v.name)
                          .filter((name) =>
                            name === volume.name ? event.target.checked : volumes.includes(name),
                          ),
                      )
                    }
                  />
                  <span className="mono">{volume.name}</span>{" "}
                  <span className="muted">{byteSize(volume.bytes)}</span>
                </label>
              </li>
            ))}
          </ul>
        </fieldset>
      ) : (
        <p>There is no volume of its own to copy.</p>
      )}

      {plan.externalVolumes.length || plan.bindSources.length ? (
        <div className="move-not-copied">
          <h3>Not copied</h3>
          {plan.externalVolumes.length ? (
            <>
              <p>External volumes:</p>
              <ul className="mono">
                {plan.externalVolumes.map((name) => (
                  <li key={name}>{name}</li>
                ))}
              </ul>
            </>
          ) : null}
          {plan.bindSources.length ? (
            <>
              <p>Folders mounted from outside the workspace's folder:</p>
              <ul className="mono">
                {plan.bindSources.map((path) => (
                  <li key={path}>{path}</li>
                ))}
              </ul>
            </>
          ) : null}
        </div>
      ) : null}

      <div className="notice notice-warn">
        <p>
          Until <span className="mono">{workspace}</span> has started on {host}, nothing else may
          write to its folder or a chosen volume. That includes scheduled jobs and containers that
          run for a moment.
        </p>
        {differs ? (
          <p>
            The hosts differ in architecture ({sourceArchitecture} and {architecture}). Dependencies
            and build output in the folder are copied as they are and have to be installed or built
            again.
          </p>
        ) : null}
      </div>
    </div>
  );
}
