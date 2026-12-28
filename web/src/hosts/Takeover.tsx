import { useId, useRef, useState, type FormEvent } from "react";
import { ApiError, confirmTakeover, startJob } from "../api/client.ts";
import type { Host, Takeover, TakeoverContents, TakenName } from "../api/types.ts";
import { navigate, paths } from "../router.ts";
import { Link } from "../ui/Link.tsx";
import { ReportTime, hostCanWork } from "./HostStatus.tsx";

type Waiting = Extract<Takeover, { state: "waiting" }>;
type Done = Extract<Takeover, { state: "done" }>;

function Items({ title, names }: { title: string; names: string[] }) {
  return names.length ? (
    <p>
      <strong>{title}:</strong> {names.join(", ")}
    </p>
  ) : null;
}

function Contents({ contents }: { contents: TakeoverContents }) {
  return (
    <>
      <Items title="Workspaces" names={contents.workspaces} />
      <Items title="Templates" names={contents.templates} />
      <Items title="Backup repositories" names={contents.backupRepositories} />
      {contents.policySettings ? <p>Policy settings</p> : null}
    </>
  );
}

export function TakeoverWaiting({
  host,
  takeover,
  refresh,
}: {
  host: Host;
  takeover: Waiting;
  refresh: () => Promise<void>;
}) {
  const [submitting, setSubmitting] = useState(false);
  const [failure, setFailure] = useState("");
  const inFlight = useRef(false);
  const nameTaken = takeover.nameTaken;
  const needsConfirmation = nameTaken.length > 0 && !takeover.confirmed;

  async function confirm() {
    if (inFlight.current) return;
    inFlight.current = true;
    setSubmitting(true);
    setFailure("");
    try {
      await confirmTakeover(
        host.name,
        takeover.offerId,
        nameTaken.map((taken) => taken.name),
      );
    } catch (e) {
      if (e instanceof ApiError && e.kind === "takeover-changed") {
        setFailure("More names are taken. Read the updated list before confirming.");
      } else if (e instanceof ApiError && e.kind === "unknown-offer") {
        setFailure("This host's takeover changed. Read the updated details before confirming.");
      } else {
        setFailure(e instanceof Error ? e.message : String(e));
      }
    } finally {
      await refresh();
      inFlight.current = false;
      setSubmitting(false);
    }
  }

  return (
    <div className="notice notice-warn takeover">
      <h4>This host was a Menagerie of its own</h4>
      <p>It is waiting to join. Its workspaces keep running and backing up as before.</p>
      <Contents contents={takeover.brings} />
      {nameTaken.length ? (
        <>
          <p>These folders stay on {host.name}. Their backups stop when the takeover finishes.</p>
          <ul>
            {nameTaken.map(({ name, host }) => (
              <li key={name}>
                <span className="mono">{name}</span> keeps its name on {host}.
              </li>
            ))}
          </ul>
          <p>
            After takeover, run Commit on each workspace that keeps its name to put its files at the
            tip of its backup branch.
          </p>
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
        <p>Waiting to check this host's credentials. {takeover.problem}</p>
      ) : null}
      {!host.connected ? <p>The takeover can finish when this host connects again.</p> : null}
      {failure ? (
        <p role="alert" className="form-error">
          {failure}
        </p>
      ) : null}
      {needsConfirmation ? (
        <button
          type="button"
          className="primary"
          disabled={submitting}
          onClick={() => void confirm()}
        >
          {submitting ? "Confirming…" : "Take over the rest"}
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

function reportedAfter(host: Host, report: Done) {
  // The host sends its first inventory after backups of the taken names stop.
  if (host.reportedAt === null) return false;
  const delta = Date.parse(host.reportedAt) - Date.parse(report.at);
  // Go sends nanosecond precision, while Date.parse drops digits after milliseconds.
  const fraction = (timestamp: string) =>
    (timestamp.match(/\.\d{3}(\d+)/)?.[1] ?? "").padEnd(6, "0");
  return delta > 0 || (delta === 0 && fraction(host.reportedAt) > fraction(report.at));
}

export function TakeoverReport({
  host,
  takeover,
  hosts,
}: {
  host: Host;
  takeover: Done;
  hosts: Host[];
}) {
  const reported = reportedAfter(host, takeover);
  return (
    <details className="takeover-report">
      <summary>
        What came with this host · <ReportTime at={takeover.at} />
      </summary>
      <div className="takeover">
        <Contents contents={takeover} />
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
              Run Commit once on each workspace below so its backup branch holds the files from the
              host that kept the name.
            </p>
            {!reported ? (
              <p role="status">
                {host.connected
                  ? `Waiting for ${host.name} to report once more.`
                  : `Waiting for ${host.name} to connect and report again.`}
              </p>
            ) : null}
            <ul className="takeover-commits">
              {takeover.nameTaken.map((taken) => (
                <CommitWorkspace
                  key={taken.name}
                  taken={taken}
                  holder={hosts.find(
                    (host) => host.name === taken.host && host.workspaces.includes(taken.name),
                  )}
                  reported={reported}
                />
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

function CommitWorkspace({
  taken,
  holder,
  reported,
}: {
  taken: TakenName;
  holder?: Host;
  reported: boolean;
}) {
  const { working, error, run } = useHostJob();
  return (
    <li>
      <div className="form-actions">
        <span>
          <span className="mono">{taken.name}</span> on {taken.host}
        </span>
        <button
          type="button"
          disabled={!reported || !holder || !hostCanWork(holder) || working}
          onClick={() => void run({ operation: "commit", workspace: taken.name })}
        >
          {working ? "Starting…" : `Commit ${taken.name}`}
        </button>
      </div>
      {reported && !holder ? <p>This workspace is no longer on {taken.host}.</p> : null}
      {reported && holder && !hostCanWork(holder) ? (
        <p>Commit is available when {taken.host} is ready.</p>
      ) : null}
      <JobError error={error} />
    </li>
  );
}

export function RemoveCopy({ name, host, holder }: { name: string; host: Host; holder?: Host }) {
  const [open, setOpen] = useState(false);
  const [typedName, setTypedName] = useState("");
  const trigger = useRef<HTMLButtonElement>(null);
  const id = useId();
  const { working, error, run } = useHostJob();
  const finishedJoining = host.takeover?.state !== "done" || reportedAfter(host, host.takeover);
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
              onClick={() => {
                setOpen(false);
                setTypedName("");
                trigger.current?.focus();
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

function useHostJob() {
  const [working, setWorking] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const inFlight = useRef(false);

  async function run(job: Parameters<typeof startJob>[0]) {
    if (inFlight.current) return;
    inFlight.current = true;
    setWorking(true);
    setError(null);
    try {
      const started = await startJob(job);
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

function JobError({ error }: { error: ApiError | null }) {
  return error ? (
    <p className="form-error" role="alert">
      {error.message}
      {error.body?.activeJobId ? (
        <>
          {" "}
          <Link href={paths.list(error.body.activeJobId)}>Show the running job</Link>
        </>
      ) : null}
    </p>
  ) : null;
}
