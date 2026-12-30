import { useId, useRef, useState, type FormEvent } from "react";
import type { CopyFacts, Host } from "../api/types.ts";
import { moveFocusFrom } from "../hosts/focus.ts";
import { ReportTime, freeSpace as byteSize, hostCanWork } from "../hosts/HostStatus.tsx";
import { JobError, useHostJob } from "../hosts/Takeover.tsx";

const stateLabel = (state: string) =>
  state === "old" ? "Old copy" : state === "incomplete" ? "Incomplete copy" : `${state} copy`;

/**
 * One copy that a move left, and its removal, which asks for the workspace's
 * name as deleting a workspace does.
 */
export function Copy({
  workspace,
  host,
  copy,
  where,
  holder,
  moving = false,
}: {
  workspace: string;
  /** The host that holds the copy, with what the controller knows of it. */
  host: { name: string; host?: Host };
  copy: CopyFacts;
  /** What the copy is listed by: its host in a workspace's row, its workspace on a host. */
  where: "host" | "workspace";
  /** The host that has a workspace of this name, when one does. */
  holder?: string | null;
  moving?: boolean;
}) {
  const [open, setOpen] = useState(false);
  const [typed, setTyped] = useState("");
  const trigger = useRef<HTMLButtonElement>(null);
  const id = useId();
  const reason = useId();
  const { working, error, run } = useHostJob();
  const away = host.host !== undefined && !hostCanWork(host.host);
  const blocked = moving
    ? `${workspace} is moving. Remove the copy when the move has ended.`
    : away
      ? `${host.name} has to be connected to remove it.`
      : null;
  const title = where === "host" ? host.name : workspace;
  const submit = (event: FormEvent) => {
    event.preventDefault();
    if (!blocked && typed === workspace)
      void run({ operation: "remove-copy", host: host.name, workspace });
  };

  return (
    <li className="copy" aria-label={`${stateLabel(copy.state)} of ${workspace} on ${host.name}`}>
      <div className="copy-line">
        <p>
          <span className="mono copy-title">{title}</span>
          <span>{stateLabel(copy.state)}</span>
          <span>{byteSize(copy.bytes)}</span>
          <ReportTime at={copy.at} />
          <span className="muted">
            {copy.volumes.length ? `Volumes: ${copy.volumes.join(", ")}` : "No volumes"}
          </span>
        </p>
        <button
          type="button"
          ref={trigger}
          aria-expanded={open}
          aria-describedby={blocked ? reason : undefined}
          disabled={!!blocked || working}
          onClick={() => {
            setOpen(!open);
            setTyped("");
          }}
        >
          Remove copy
        </button>
      </div>
      {where === "workspace" && holder !== undefined ? (
        <p className="muted">
          {holder ? `The workspace is on ${holder}.` : "No workspace has this name now."}
        </p>
      ) : null}
      {blocked ? (
        <p className="muted" id={reason}>
          {blocked}
        </p>
      ) : null}
      {open ? (
        <form
          className="copy-remove"
          aria-label={`Remove the copy of ${workspace} on ${host.name}`}
          onSubmit={submit}
        >
          <p>
            This deletes the folder of <span className="mono">{workspace}</span> on {host.name}
            {copy.volumes.length
              ? `, and those of its volumes (${copy.volumes.join(", ")}) that no container uses`
              : null}
            . Nothing is backed up first.
            {holder ? ` The workspace on ${holder} and its backups stay.` : null}
          </p>
          <label htmlFor={id}>Type the workspace's name</label>
          <input
            id={id}
            type="text"
            className="mono"
            placeholder={workspace}
            autoComplete="off"
            spellCheck={false}
            autoFocus
            disabled={working}
            value={typed}
            onChange={(event) => setTyped(event.target.value)}
          />
          <div className="form-actions">
            <button
              type="submit"
              className="danger"
              disabled={!!blocked || working || typed !== workspace}
            >
              {working ? "Removing…" : "Delete this copy"}
            </button>
            <button
              type="button"
              className="ghost"
              disabled={working}
              onClick={(event) => {
                moveFocusFrom(event.currentTarget, trigger.current);
                setOpen(false);
              }}
            >
              Keep copy
            </button>
          </div>
          <JobError error={error} />
        </form>
      ) : null}
    </li>
  );
}
