import {
  useEffect,
  useId,
  useLayoutEffect,
  useRef,
  useState,
  type FormEvent,
  type ReactNode,
} from "react";
import { ApiError, confirmTakeover, startJob } from "../api/client.ts";
import type { Host, Job, Takeover, TakeoverContents, TakenName } from "../api/types.ts";
import { navigate, paths } from "../router.ts";
import { Link } from "../ui/Link.tsx";
import { moveFocusFrom } from "./focus.ts";
import { hostErrorMessage } from "./hostErrors.ts";
import { ReportTime, hostCanWork } from "./HostStatus.tsx";
import type { HostAction } from "../screens/Hosts.tsx";

type Waiting = Extract<Takeover, { state: "waiting" }>;
type Done = Extract<Takeover, { state: "done" }>;

function Items({ title, names }: { title: string; names: string[] }) {
  return names.length ? (
    <p>
      <strong>{title}:</strong> {names.join(", ")}
    </p>
  ) : null;
}

function Contents({ contents, policyText }: { contents: TakeoverContents; policyText: string }) {
  return (
    <>
      <Items title="Workspaces" names={contents.workspaces} />
      <Items title="Templates" names={contents.templates} />
      <Items title="Backup repositories" names={contents.backupRepositories} />
      {contents.policySettings ? <p>{policyText}</p> : null}
    </>
  );
}

export function TakeoverWaiting({
  host,
  takeover,
  perform,
  working,
}: {
  host: Host;
  takeover: Waiting;
  perform: (action: HostAction) => Promise<boolean>;
  working: string | null;
}) {
  const nameTaken = takeover.nameTaken;
  const [seen, setSeen] = useState(() => nameTaken.map(({ name }) => name));
  const added = nameTaken.filter(({ name }) => !seen.includes(name));
  const needsConfirmation = nameTaken.length > 0 && !takeover.confirmed;
  const id = `takeover:${takeover.offerId}`;
  const confirmation = useRef<HTMLButtonElement>(null);
  const acknowledge = useRef<HTMLButtonElement | null>(null);
  const [readUpdate, setReadUpdate] = useState(false);
  useLayoutEffect(() => {
    if (acknowledge.current && !added.length) {
      moveFocusFrom(acknowledge.current, confirmation.current);
      acknowledge.current = null;
    }
  }, [added.length]);

  function confirm(trigger: HTMLButtonElement) {
    if (added.length) return;
    void perform({
      id,
      trigger,
      run: () =>
        confirmTakeover(
          host.name,
          takeover.offerId,
          nameTaken.map((taken) => taken.name),
        ),
      success: `Names confirmed for ${host.name}. Waiting for this host to join.`,
      confirmed: {
        host: host.name,
        offerId: takeover.offerId,
        names: nameTaken.map(({ name }) => name),
      },
    });
  }

  return (
    <div className="notice notice-warn takeover">
      <h4>This host was a Menagerie of its own</h4>
      <p>It is waiting to join. Its workspaces keep running and backing up as before.</p>
      <p>
        <strong>What this host brings</strong>
      </p>
      <Contents contents={takeover.brings} policyText="This host brings its policy settings." />
      {nameTaken.length ? (
        <>
          <p>
            <strong>Folders whose backups will stop</strong>
          </p>
          <ul>
            {nameTaken.map(({ name, host: keeping }) => (
              <li key={name}>
                {!seen.includes(name) ? <strong>Newly taken. </strong> : null}
                <span className="mono">{name}</span> on {host.name} stays there and stops backing up
                when the takeover finishes. The workspace on {keeping} keeps the name.
              </li>
            ))}
          </ul>
          <p>
            After the takeover, this host’s card will offer Commit on each workspace that kept its
            name. Run it so each workspace has its own backup again.
          </p>
          <div role="status" aria-atomic="true">
            {added.length ? (
              <p>More names are taken. Read the marked folders before confirming.</p>
            ) : readUpdate ? (
              <p>Updated list read.</p>
            ) : null}
          </div>
          {added.length ? (
            <button
              type="button"
              disabled={working !== null}
              onClick={(event) => {
                acknowledge.current = event.currentTarget;
                setSeen(nameTaken.map(({ name }) => name));
                setReadUpdate(true);
              }}
            >
              I’ve read the updated list
            </button>
          ) : null}
        </>
      ) : null}
      {takeover.lacksCredentials.length ? (
        <>
          <p>
            Give this host the credentials below, or change the credentials on these registrations.
          </p>
          <ul>
            {takeover.lacksCredentials.map(({ kind, name, credential }) => (
              <li key={`${kind}:${name}`}>
                <Link href={kind === "template" ? paths.templates() : paths.backups()}>{name}</Link>
                {" · "}
                {"githubApp" in credential
                  ? `GitHub App ${credential.githubApp}`
                  : `SSH key ${credential.fingerprint}`}
              </li>
            ))}
          </ul>
        </>
      ) : null}
      {takeover.problem ? (
        <div>
          <p>Waiting to check this host's credentials.</p>
          <p>{takeover.problem.charAt(0).toUpperCase() + takeover.problem.slice(1)}</p>
        </div>
      ) : null}
      {!host.connected ? <p>The takeover can finish when this host connects again.</p> : null}
      {needsConfirmation ? (
        <button
          type="button"
          className="primary"
          disabled={working !== null || added.length > 0}
          ref={confirmation}
          onKeyDown={(event) => {
            // Acknowledging the list can move focus here while Enter is still held.
            if (event.key === "Enter" && event.repeat) event.preventDefault();
          }}
          onClick={(event) => confirm(event.currentTarget)}
        >
          {working === id ? "Confirming…" : "Take over the rest"}
        </button>
      ) : (
        <p role="status">
          {takeover.confirmed
            ? "Names confirmed. Waiting for the host to join."
            : "Waiting for this host to join."}
        </p>
      )}
    </div>
  );
}

function laterThan(at: string, since: string) {
  const delta = Date.parse(at) - Date.parse(since);
  // Go sends nanosecond precision, while Date.parse drops digits after milliseconds.
  const fraction = (timestamp: string) =>
    (timestamp.match(/\.\d{3}(\d+)/)?.[1] ?? "").padEnd(6, "0");
  return delta > 0 || (delta === 0 && fraction(at) > fraction(since));
}

export function reportedAfter(host: Host, report: Done) {
  // The host sends its first inventory after backups of the taken names stop.
  return host.reportedAt !== null && laterThan(host.reportedAt, report.at);
}

export function TakeoverReport({ takeover }: { takeover: Done }) {
  return (
    <details className="takeover-report">
      <summary>
        What came with this host · <ReportTime at={takeover.at} />
      </summary>
      <div className="takeover">
        <Contents contents={takeover} policyText="This host’s policy settings came with it." />
        <Items title="Replaced earlier workspaces" names={takeover.replaced} />
        <Items title="Unfinished creates left behind" names={takeover.unfinishedCreates} />
        {takeover.kept.length ? (
          <>
            <h4>Kept as it was here</h4>
            <ul>
              {takeover.kept.map((kept) => (
                <li key={`${kept.kind}:${kept.name}`}>
                  <strong>{kept.name}.</strong> {kept.message}
                </li>
              ))}
            </ul>
          </>
        ) : null}
        {takeover.nameTaken.length ? (
          <>
            <h4>Workspaces that kept their names</h4>
            <p>
              A Commit on each workspace below restores the backup to the workspace that kept the
              name. Any Commit still needed is offered on this host’s card.
            </p>
            <ul>
              {takeover.nameTaken.map(({ name, host }) => (
                <li key={name}>
                  <span className="mono">{name}</span> on {host}
                </li>
              ))}
            </ul>
          </>
        ) : null}
        {!takeover.workspaces.length &&
        !takeover.templates.length &&
        !takeover.backupRepositories.length &&
        !takeover.policySettings &&
        !takeover.kept.length &&
        !takeover.nameTaken.length &&
        !takeover.unfinishedCreates.length ? (
          <p>There were no workspaces or registrations to take over.</p>
        ) : null}
      </div>
    </details>
  );
}

interface RememberedCommits {
  reportedAt: string | null;
  handled: string[];
  started: { name: string; jobId: string }[];
}

const prefix = "menagerie.takeover.";
const visitCommits = new Map<string, RememberedCommits>();

function loadCommits(key: string): RememberedCommits {
  const inMemory = visitCommits.get(key);
  if (inMemory) return inMemory;
  try {
    const saved = localStorage.getItem(key);
    if (saved) return JSON.parse(saved) as RememberedCommits;
  } catch {
    // Keep the per-visit state when the browser does not provide storage.
  }
  return { reportedAt: null, handled: [], started: [] };
}

function saveCommits(key: string, value: RememberedCommits) {
  visitCommits.set(key, value);
  try {
    localStorage.setItem(key, JSON.stringify(value));
  } catch {
    // The in-memory state still applies for this visit.
  }
}

export function pruneTakeoverFollowups(hosts: Host[]) {
  const active = new Set(
    hosts.flatMap((host) => (host.takeover ? [prefix + host.takeover.offerId] : [])),
  );
  for (const key of visitCommits.keys()) {
    if (!active.has(key)) visitCommits.delete(key);
  }
  try {
    for (let index = localStorage.length - 1; index >= 0; index--) {
      const key = localStorage.key(index);
      if (key?.startsWith(prefix) && !active.has(key)) localStorage.removeItem(key);
    }
  } catch {
    // There is no persisted state to prune when storage is unavailable.
  }
}

export function TakeoverFollowup({
  host,
  takeover,
  hosts,
  jobs,
  onDismiss,
}: {
  host: Host;
  takeover: Done;
  hosts: Host[];
  jobs: Job[];
  onDismiss: (trigger: HTMLButtonElement, name: string) => void;
}) {
  const key = prefix + takeover.offerId;
  const [remembered, setRemembered] = useState(() => loadCommits(key));
  const reported = reportedAfter(host, takeover);
  // Keep the first report we see for this offer. A later inventory cannot undo a successful Commit.
  const reportedAt = remembered.reportedAt ?? (reported ? host.reportedAt : null);
  const handled = new Set(remembered.handled);
  for (const taken of takeover.nameTaken) {
    if (
      jobs.some(
        (job) =>
          job.operation === "commit" &&
          job.state === "succeeded" &&
          job.host === taken.host &&
          job.workspace === taken.name &&
          (remembered.started.some(
            (entry) => entry.name === taken.name && entry.jobId === job.jobId,
          ) ||
            (reportedAt !== null && laterThan(job.createdAt, reportedAt))),
      )
    )
      handled.add(taken.name);
  }
  if (reportedAt !== remembered.reportedAt || handled.size !== remembered.handled.length) {
    setRemembered({ ...remembered, reportedAt, handled: [...handled] });
  }
  useEffect(() => {
    saveCommits(key, remembered);
  }, [key, remembered]);

  const names = new Set([...host.nameTaken, ...takeover.nameTaken.map(({ name }) => name)]);
  return [...names].map((name) => {
    const taken = takeover.nameTaken.find((entry) => entry.name === name);
    const holder = hosts.find((candidate) => candidate.workspaces.includes(name));
    const running = jobs.find(
      (job) =>
        taken &&
        job.operation === "commit" &&
        job.host === taken.host &&
        job.workspace === name &&
        job.state === "running",
    );
    const followup =
      taken && !handled.has(name) ? (
        <CommitWorkspace
          taken={taken}
          joining={host}
          holder={holder?.name === taken.host ? holder : undefined}
          reported={reported}
          running={running}
          dismiss={(trigger) => {
            onDismiss(trigger, name);
            setRemembered({ ...remembered, handled: [...handled, name] });
          }}
          onStarted={(jobId) =>
            saveCommits(key, {
              ...remembered,
              started: [
                ...remembered.started.filter((entry) => entry.name !== name),
                { name, jobId },
              ],
            })
          }
        />
      ) : null;
    return host.nameTaken.includes(name) ? (
      <RemoveCopy key={name} name={name} host={host} holder={holder}>
        {followup}
      </RemoveCopy>
    ) : followup ? (
      <div className="notice notice-warn takeover" key={name}>
        {followup}
      </div>
    ) : null;
  });
}

function CommitWorkspace({
  taken,
  joining,
  holder,
  reported,
  running,
  dismiss,
  onStarted,
}: {
  taken: TakenName;
  joining: Host;
  holder?: Host;
  reported: boolean;
  running?: Job;
  dismiss: (trigger: HTMLButtonElement) => void;
  onStarted: (jobId: string) => void;
}) {
  const { working, error, run } = useHostJob();
  return (
    <div className="takeover">
      {running ? (
        <p>
          Commit for <span className="mono">{taken.name}</span> on {taken.host} is underway.{" "}
          <Link href={paths.list(running.jobId)}>Show the running job</Link>.
        </p>
      ) : (
        <p>
          Run Commit on <span className="mono">{taken.name}</span> on {taken.host} so its backup
          holds its own files again{reported ? "." : ` after ${joining.name} joins.`}
        </p>
      )}
      {!reported ? (
        <p role="status">
          {joining.connected
            ? `Waiting for ${joining.name} to report once more.`
            : `Waiting for ${joining.name} to connect and report again.`}
        </p>
      ) : null}
      <div className="form-actions">
        {running ? null : (
          <button
            type="button"
            disabled={!reported || !holder || !hostCanWork(holder) || working}
            onClick={() => void run({ operation: "commit", workspace: taken.name }, onStarted)}
          >
            {working ? "Starting…" : `Commit ${taken.name}`}
          </button>
        )}
        <button type="button" className="ghost" onClick={(event) => dismiss(event.currentTarget)}>
          Dismiss reminder
        </button>
      </div>
      {reported && !holder ? <p>This workspace is no longer on {taken.host}.</p> : null}
      {reported && holder && !hostCanWork(holder) ? (
        <p>Commit is available when {taken.host} is ready.</p>
      ) : null}
      <JobError error={error} />
    </div>
  );
}

export function RemoveCopy({
  name,
  host,
  holder,
  children,
}: {
  name: string;
  host: Host;
  holder?: Host;
  children?: ReactNode;
}) {
  const [open, setOpen] = useState(false);
  const [typedName, setTypedName] = useState("");
  const trigger = useRef<HTMLButtonElement>(null);
  const id = useId();
  const { working, error, run } = useHostJob();
  const finishedJoining =
    host.takeover === null ||
    (host.takeover.state === "done" && reportedAfter(host, host.takeover));
  const ready = hostCanWork(host) && finishedJoining;
  const remove = (event: FormEvent) => {
    event.preventDefault();
    if (ready && typedName === name)
      void run({ operation: "remove-copy", host: host.name, workspace: name });
  };

  return (
    <div className="notice notice-warn takeover">
      <p>
        The folder <span className="mono">{name}</span>{" "}
        {finishedJoining
          ? "is not backed up."
          : "stops backing up when this host finishes joining."}
        {holder ? ` The workspace with that name is on ${holder.name}.` : null}
      </p>
      {children}
      <button
        type="button"
        ref={trigger}
        aria-expanded={open}
        disabled={!ready || working}
        onClick={() => {
          setOpen(!open);
          setTypedName("");
        }}
      >
        Remove copy
      </button>
      {open ? (
        <form className="takeover" onSubmit={remove}>
          <p>
            This deletes the folder and its container on {host.name}. Its files are lost.
            {holder ? ` The workspace on ${holder.name} and its backups stay.` : null}
          </p>
          <label htmlFor={id}>Type the folder name</label>
          <input
            id={id}
            type="text"
            className="mono"
            placeholder={name}
            autoComplete="off"
            spellCheck={false}
            disabled={working}
            value={typedName}
            onChange={(event) => setTypedName(event.target.value)}
          />
          <div className="form-actions">
            <button
              type="submit"
              className="danger"
              disabled={!ready || working || typedName !== name}
            >
              {working ? "Removing…" : "Delete this copy"}
            </button>
            <button
              type="button"
              className="ghost"
              autoFocus
              disabled={working}
              onClick={(event) => {
                moveFocusFrom(event.currentTarget, trigger.current);
                setOpen(false);
                setTypedName("");
              }}
            >
              Keep copy
            </button>
          </div>
          <JobError error={error} />
        </form>
      ) : null}
    </div>
  );
}

export function useHostJob() {
  const [working, setWorking] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const inFlight = useRef(false);

  async function run(job: Parameters<typeof startJob>[0], onStarted?: (jobId: string) => void) {
    if (inFlight.current) return;
    inFlight.current = true;
    setWorking(true);
    setError(null);
    try {
      const started = await startJob(job);
      onStarted?.(started.jobId);
      navigate(paths.list(started.jobId));
    } catch (e) {
      setError(e instanceof ApiError ? e : new ApiError(0, null, String(e)));
    } finally {
      inFlight.current = false;
      setWorking(false);
    }
  }

  return { working, error, run };
}

export function JobError({ error }: { error: ApiError | null }) {
  return error ? (
    <p className="form-error" role="alert">
      {hostErrorMessage(error.kind) ?? error.message}
      {error.body?.activeJobId ? (
        <>
          {" "}
          <Link href={paths.list(error.body.activeJobId)}>Show the running job</Link>
        </>
      ) : null}
    </p>
  ) : null;
}
