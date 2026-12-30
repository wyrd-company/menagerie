import { useEffect, useState, type FormEvent } from "react";
import { ApiError, listWorkspaces, startJob } from "../api/client.ts";
import type { Workspace } from "../api/types.ts";
import { hostErrorMessage } from "../hosts/hostErrors.ts";
import { JobPanel } from "../jobs/JobPanel.tsx";
import { navigate, paths } from "../router.ts";
import { Link } from "../ui/Link.tsx";

/** Asks a workspace's template questions again, at the version it has. */
export function ChangeAnswers({ workspace, jobId }: { workspace: string; jobId: string | null }) {
  return (
    <section className="screen upgrade" aria-labelledby="answers-title">
      <header className="screen-head">
        <div>
          <p className="eyebrow">
            <Link href={paths.list()}>Workspaces</Link> / <span className="mono">{workspace}</span>{" "}
            / answers
          </p>
          <h1 id="answers-title">
            Change answers of <span className="mono">{workspace}</span>
          </h1>
        </div>
      </header>
      {jobId ? (
        <>
          <JobPanel key={jobId} jobId={jobId} heading="Change answers job" />
          <p className="after-job">
            <Link href={paths.list()}>Back to the workspace list</Link>
          </p>
        </>
      ) : (
        <StartChange workspace={workspace} />
      )}
    </section>
  );
}

function StartChange({ workspace }: { workspace: string }) {
  const [current, setCurrent] = useState<Workspace | null | undefined>(undefined);
  const [error, setError] = useState<ApiError | null>(null);
  const [starting, setStarting] = useState(false);

  useEffect(() => {
    listWorkspaces()
      .then((all) => setCurrent(all.find((w) => w.name === workspace) ?? null))
      .catch((e: unknown) =>
        setError(e instanceof ApiError ? e : new ApiError(0, null, String(e))),
      );
  }, [workspace]);

  const submit = async (event: FormEvent) => {
    event.preventDefault();
    setStarting(true);
    setError(null);
    try {
      const job = await startJob({ operation: "change-answers", workspace });
      navigate(paths.answers(workspace, job.jobId), { replace: true });
    } catch (e) {
      setError(e instanceof ApiError ? e : new ApiError(0, null, String(e)));
      setStarting(false);
    }
  };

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

  const active = current?.activeJob ?? null;
  const unregistered = current !== undefined && current.template === null;
  const unknown = current != null && !unregistered && current.appliedVersion === null;
  return (
    <form className="start-form" noValidate onSubmit={(e) => void submit(e)}>
      {current ? (
        <div className="upgrade-current">
          <span>Template</span>
          <strong>
            {current.template ? current.template.name : "Unregistered"}{" "}
            {current.appliedVersion ?? null}
          </strong>
        </div>
      ) : (
        <p className="muted">Reading…</p>
      )}
      <p>
        Every question of this template version is asked again with your current answers filled in.
        The workspace keeps its version. When you finish, its container is rebuilt.
      </p>
      {active ? (
        <div className="notice notice-warn" role="status">
          <p>
            {active.operation === "move"
              ? hostErrorMessage("workspace-moving")
              : `This workspace already has a ${active.operation} job (${active.state}). One job runs per workspace.`}
          </p>
          <Link href={paths.list(active.jobId)}>Show the running job</Link>
        </div>
      ) : null}
      {unregistered ? (
        <p className="upgrade-note is-error" role="alert">
          Register this workspace's template before changing its answers.
        </p>
      ) : unknown ? (
        <p className="upgrade-note is-error" role="alert">
          The template version of this workspace is unknown. Upgrade it and choose Ask every
          question again.
        </p>
      ) : null}
      {error ? (
        <div className="notice notice-bad" role="alert">
          <p>{hostErrorMessage(error.kind) ?? error.message}</p>
          {error.body?.activeJobId ? (
            <Link href={paths.list(error.body.activeJobId)}>Show the running job</Link>
          ) : null}
        </div>
      ) : null}
      <div className="interview-actions">
        <button
          type="submit"
          className="primary"
          disabled={starting || !current || active !== null || unregistered || unknown}
        >
          {starting ? "Starting…" : "Begin interview"}
        </button>
      </div>
    </form>
  );
}
