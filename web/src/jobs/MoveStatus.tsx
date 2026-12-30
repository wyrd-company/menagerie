import { useEffect, useId, useLayoutEffect, useRef, useState } from "react";
import { ApiError, cancelJob, confirmDestinationOff } from "../api/client.ts";
import type { CopyProgress, Host, Job } from "../api/types.ts";
import { moveFocusFrom } from "../hosts/focus.ts";
import { freeSpace as byteSize } from "../hosts/HostStatus.tsx";
import { hostErrorMessage } from "../hosts/hostErrors.ts";
import { formatElapsed, useNow } from "./JobClock.tsx";
import { canCancelMove, movePhaseLabel } from "./movePhases.ts";
import { useJob } from "./useJob.ts";
import { useJobSummary, useRestartOnNewHistory } from "./useJobSummary.ts";

interface Props {
  /** The move's summary, which names its hosts and what it waits for. */
  job: Job;
  phase: string;
  progress: CopyProgress | null;
  /** The approved hosts, when they have been read. */
  hosts?: Host[];
  /** Says how long the move has run, where no job clock does. */
  elapsed?: boolean;
}

/** Where a running move is, and what a manager can do about it. */
export function MoveStatus({ job, phase, progress, hosts, elapsed }: Props) {
  const move = job.move;
  const now = useNow(elapsed === true);
  const [cancel, setCancel] = useState<"idle" | "sending" | "sent">("idle");
  const [asking, setAsking] = useState(false);
  const [off, setOff] = useState<"idle" | "sending" | "sent">("idle");
  const [error, setError] = useState<string | null>(null);
  const status = useRef<HTMLParagraphElement>(null);
  const trigger = useRef<HTMLButtonElement>(null);
  const focusAfter = useRef<HTMLElement | null>(null);
  const hint = useId();
  // A control that leaves with its request's answer hands its focus to the phase.
  useLayoutEffect(() => {
    const from = focusAfter.current;
    if (!from) return;
    focusAfter.current = null;
    moveFocusFrom(from, status.current);
  }, [cancel, off]);
  const closed = useRef(false);
  useEffect(() => {
    if (!asking && closed.current) trigger.current?.focus();
    closed.current = asking;
  }, [asking]);
  if (!move) return null;

  const { from, to, waitingFor } = move;
  const name = job.workspace;
  const awaited = waitingFor === "source" ? from : waitingFor === "destination" ? to : null;
  const connected = hosts?.find((host) => host.name === awaited)?.connected;
  const undoWaits = phase === "undo" && waitingFor === "destination";

  async function request(
    element: HTMLElement,
    send: (jobId: string) => Promise<void>,
    set: (state: "idle" | "sending" | "sent") => void,
    refused: (error: ApiError) => string,
  ) {
    set("sending");
    setError(null);
    try {
      await send(job.jobId);
      focusAfter.current = element;
      set("sent");
      setAsking(false);
    } catch (e) {
      const failure = e instanceof ApiError ? e : new ApiError(0, null, String(e));
      setError(refused(failure));
      set("idle");
    }
  }

  return (
    <div className="move-status" role="group" aria-label={`Move of ${name}`}>
      <p className="move-route">
        From <span className="mono">{from}</span> to <span className="mono">{to}</span>
      </p>
      <p ref={status} tabIndex={-1} role="status" className="move-phase">
        {movePhaseLabel(phase, move)}
      </p>
      {awaited && !undoWaits ? (
        <p className="move-waiting">
          Waits for {awaited}
          {connected === false
            ? ", which is not connected"
            : connected === true
              ? ", which another move is using"
              : ": it is not connected, or another move is using it"}
          .
        </p>
      ) : null}
      {phase === "copy" && progress ? (
        <div className="move-progress">
          <progress
            max={100}
            value={progress.percent}
            aria-label={`Copy of ${name}`}
            aria-valuetext={`${progress.percent}%, ${byteSize(progress.bytes)} copied`}
          />
          <p>
            {progress.percent}% · {byteSize(progress.bytes)} copied of the folder or volume that the
            log names
          </p>
        </div>
      ) : null}
      {elapsed ? (
        <p className="muted">
          Running for <span className="mono">{formatElapsed(now - Date.parse(job.createdAt))}</span>
        </p>
      ) : null}
      {phase === "undo" && !undoWaits ? (
        <p>
          <span className="mono">{name}</span> starts again where it was, on {from}.
        </p>
      ) : null}
      {undoWaits ? (
        <div className="notice notice-warn move-off">
          <p>
            Waits for {to}, which is not connected. {name} may still run there, so it stays stopped
            on {from} until {to} answers.
          </p>
          {off === "sent" ? (
            <p role="status">
              Confirmed. {name} starts again on {from}.
            </p>
          ) : asking ? (
            <div role="group" aria-label={`Confirm that ${to} is off`} className="move-confirm">
              <p>
                Confirm only if {to} is switched off. If it is not, {name} runs on {from} and on{" "}
                {to} at once: two running copies that can both change files and push backups, until{" "}
                {to} is back and Menagerie removes its containers there.
              </p>
              <div className="form-actions">
                <button
                  type="button"
                  className="danger"
                  disabled={off === "sending"}
                  onClick={(event) =>
                    void request(event.currentTarget, confirmDestinationOff, setOff, (failure) =>
                      failure.kind === "job-not-waiting"
                        ? `The move no longer waits for ${to}.`
                        : (hostErrorMessage(failure.kind) ?? failure.message),
                    )
                  }
                >
                  {off === "sending" ? "Confirming…" : `Start ${name} on ${from}`}
                </button>
                <button
                  type="button"
                  className="ghost"
                  autoFocus
                  disabled={off === "sending"}
                  onClick={() => setAsking(false)}
                >
                  Keep waiting
                </button>
              </div>
            </div>
          ) : (
            <button type="button" ref={trigger} onClick={() => setAsking(true)}>
              {to} is off
            </button>
          )}
        </div>
      ) : null}
      {canCancelMove(phase) ? (
        <div className="move-cancel">
          <button
            type="button"
            aria-describedby={hint}
            aria-disabled={cancel !== "idle"}
            onClick={(event) => {
              if (cancel !== "idle") return;
              void request(
                event.currentTarget,
                cancelJob,
                setCancel,
                (failure) => hostErrorMessage(failure.kind) ?? failure.message,
              );
            }}
          >
            {cancel === "idle" ? "Cancel move" : "Cancelling…"}
          </button>
          <p id={hint} className="muted" role={cancel === "sent" ? "status" : undefined}>
            {cancel === "sent" ? "Cancelling. " : "If you cancel, "}
            {name} starts again where it was, on {from}.
          </p>
        </div>
      ) : null}
      {error ? (
        <p className="form-error" role="alert">
          {error}
        </p>
      ) : null}
    </div>
  );
}

/**
 * The move of a workspace's row. It opens the job's stream only during the
 * copy, which alone reports progress: a browser holds few streams open to one
 * service, and moves can queue for a host.
 */
export function RowMove({
  jobId,
  hostName,
  hosts,
  onChanged,
}: {
  jobId: string;
  /** The workspace's host as the list has it, which the move changes when it switches. */
  hostName: string;
  hosts?: Host[];
  onChanged: () => void;
}) {
  const job = useJobSummary(jobId, true);
  const { view, restart } = useJob(job?.phase === "copy" && job.state === "running" ? jobId : null);
  useRestartOnNewHistory(job, restart);
  const changed = job !== null && (job.state !== "running" || job.host !== hostName);

  useEffect(() => {
    if (changed) onChanged();
    // Only the transition matters; onChanged may change identity each render.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [changed]);

  if (!job || job.state !== "running") return null;
  return (
    <div className="entry-running-move">
      <MoveStatus job={job} phase={job.phase} progress={view.progress} hosts={hosts} elapsed />
    </div>
  );
}
