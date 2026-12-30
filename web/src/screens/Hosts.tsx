import { useEffect, useId, useLayoutEffect, useRef, useState, type ReactNode } from "react";
import { ApiError, approveHost, listJobs, rejectHost, removeHost } from "../api/client.ts";
import type { Host, Hosts, Job, PendingHost } from "../api/types.ts";
import { paths } from "../router.ts";
import { Copy } from "../ui/Copies.tsx";
import { Link } from "../ui/Link.tsx";
import {
  HostStatus,
  ReportTime,
  TakeoverStatus,
  freeSpace,
  hostCanWork,
} from "../hosts/HostStatus.tsx";

import {
  pruneTakeoverFollowups,
  reportedAfter,
  RemoveCopy,
  TakeoverFollowup,
  TakeoverReport,
  TakeoverWaiting,
} from "../hosts/Takeover.tsx";
import { moveFocusFrom } from "../hosts/focus.ts";
import { hostErrorMessage } from "../hosts/hostErrors.ts";
import agentConfiguration from "../hosts/agent-config.yml?raw";
import controllerConfiguration from "../hosts/controller-config.yml?raw";

interface Props {
  data: Hosts | null;
  error: string | null;
  refresh: () => Promise<void>;
}

export interface HostAction {
  id: string;
  run: () => Promise<void>;
  success: string;
  trigger: HTMLButtonElement;
  pendingKey?: string;
  confirmed?: { host: string; offerId: string; names: string[] };
}

type Perform = (action: HostAction) => Promise<boolean>;
const noJobs: Job[] = [];

export function HostsScreen({ data, error, refresh }: Props) {
  const [adding, setAdding] = useState(false);
  const [working, setWorking] = useState<string | null>(null);
  const [reviewKeys, setReviewKeys] = useState(false);
  const reviewKeysReason = useId();
  const [outcome, setOutcome] = useState<{
    text: string;
    failed?: boolean;
    staleKey?: boolean;
    trigger?: HTMLButtonElement;
    confirmed?: HostAction["confirmed"];
  } | null>(null);
  const [jobs, setJobs] = useState(noJobs);
  const active = useRef(false);
  const status = useRef<HTMLDivElement>(null);
  const hasFollowup = data?.hosts.some(
    (host) => host.takeover?.state === "done" && host.takeover.nameTaken.length > 0,
  );
  useEffect(() => {
    if (data) pruneTakeoverFollowups(data.hosts);
  }, [data]);
  useEffect(() => {
    if (!hasFollowup) return;
    let current = true;
    let loading = false;
    const read = async () => {
      if (loading || document.visibilityState !== "visible") return;
      loading = true;
      try {
        const listed = await listJobs();
        if (current) setJobs(listed);
      } catch {
        // Keep the previous job list when a read fails.
      } finally {
        loading = false;
      }
    };
    void read();
    const timer = window.setInterval(() => void read(), 5_000);
    return () => {
      current = false;
      window.clearInterval(timer);
    };
  }, [hasFollowup]);
  useLayoutEffect(() => {
    if (outcome?.trigger) moveFocusFrom(outcome.trigger, status.current);
  }, [outcome]);

  const perform: Perform = async (action) => {
    if (active.current || (action.pendingKey && reviewKeys)) return false;
    active.current = true;
    setWorking(action.id);
    let next;
    try {
      await action.run();
      next = { text: action.success, confirmed: action.confirmed };
    } catch (e) {
      const staleKey = action.pendingKey && e instanceof ApiError && e.kind === "unknown-host";
      if (staleKey) setReviewKeys(true);
      next = {
        text: staleKey
          ? `The key for ${action.pendingKey} is no longer waiting. If the host returns, compare its fingerprint again.`
          : e instanceof ApiError
            ? (hostErrorMessage(e.kind) ?? e.message)
            : String(e),
        failed: true,
        staleKey: !!staleKey,
      };
    }
    setOutcome({ ...next, trigger: action.trigger });
    await refresh();
    active.current = false;
    setWorking(null);
    return !next.failed;
  };

  const confirmed = outcome?.confirmed;
  const joining =
    confirmed &&
    data?.hosts.find(
      ({ name, takeover }) => name === confirmed.host && takeover?.offerId === confirmed.offerId,
    );
  let result = outcome?.text;
  if (confirmed && joining?.takeover?.state === "done") {
    result = reportedAfter(joining, joining.takeover)
      ? `${joining.name} joined. See the takeover on its host card.`
      : `Waiting for ${joining.name} to finish joining.`;
  } else if (
    confirmed &&
    joining?.takeover?.state === "waiting" &&
    joining.takeover.nameTaken.some(({ name }) => !confirmed.names.includes(name))
  ) {
    result = `More names are taken on ${joining.name}. Read the updated list on its host card.`;
  }

  return (
    <section className="screen hosts" aria-labelledby="hosts-title">
      <header className="screen-head">
        <h1 id="hosts-title">Hosts</h1>
        <button
          type="button"
          className={adding ? "ghost" : "primary"}
          disabled={!data}
          aria-expanded={adding}
          onClick={() => setAdding(!adding)}
        >
          {adding ? "Close setup" : "Add a host"}
        </button>
      </header>
      {error ? (
        <div className="notice notice-bad" role="alert">
          <p>{error}</p>
          <button type="button" onClick={() => void refresh()}>
            Retry
          </button>
        </div>
      ) : null}
      {!data && !error ? <p role="status">Reading hosts…</p> : null}
      {data && adding ? <AddHost hostKey={data.controllerHostKey} /> : null}
      <div
        ref={status}
        tabIndex={-1}
        role="status"
        aria-atomic="true"
        className={outcome ? `notice ${outcome.failed ? "notice-bad" : ""}` : undefined}
      >
        {result ? <p id={outcome?.staleKey ? reviewKeysReason : undefined}>{result}</p> : null}
      </div>
      {reviewKeys ? (
        <>
          {outcome?.staleKey ? null : (
            <p id={reviewKeysReason}>
              Approve and Reject are off because a pending key changed. Compare the keys again.
            </p>
          )}
          <button
            type="button"
            disabled={working !== null}
            onClick={(event) => {
              setReviewKeys(false);
              setOutcome({
                trigger: event.currentTarget,
                text: "Pending keys can be reviewed again. Compare the fingerprint before approving.",
              });
            }}
          >
            Review pending keys
          </button>
        </>
      ) : null}
      {data?.pending.length ? (
        <section className="host-section" aria-labelledby="waiting-hosts">
          <h2 id="waiting-hosts">Waiting for approval</h2>
          <ul className="ledger">
            {data.pending.map((pending) => (
              <PendingEntry
                key={pending.fingerprint}
                pending={pending}
                existing={data.hosts.find((host) => host.name === pending.name)}
                perform={perform}
                working={working}
                reviewReason={reviewKeys ? reviewKeysReason : undefined}
              />
            ))}
          </ul>
        </section>
      ) : null}
      {data ? (
        <section className="host-section" aria-labelledby="approved-hosts">
          <h2 id="approved-hosts">Approved</h2>
          {data.hosts.length ? (
            <ul className="ledger">
              {data.hosts.map((host) => (
                <HostEntry
                  key={host.name}
                  host={host}
                  hosts={data.hosts}
                  jobs={jobs}
                  announce={(text) => setOutcome({ text })}
                  perform={perform}
                  working={working}
                />
              ))}
            </ul>
          ) : (
            <div className="empty">No approved hosts. Add a host to create workspaces here.</div>
          )}
        </section>
      ) : null}
    </section>
  );
}

function AddHost({ hostKey }: { hostKey: string }) {
  const [name, setName] = useState("");
  const [copyStatus, setCopyStatus] = useState("");
  const [existing, setExisting] = useState(false);
  const validName = !name || /^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$/.test(name);
  const config =
    (existing ? "" : agentConfiguration) +
    controllerConfiguration.replace("CONTROLLER_FINGERPRINT", () => JSON.stringify(hostKey)) +
    (name && validName ? `  name: ${JSON.stringify(name)}\n` : "");

  async function copy() {
    try {
      await navigator.clipboard.writeText(config);
      setCopyStatus("Copied");
    } catch {
      setCopyStatus("Select the configuration and copy it by hand.");
    }
  }

  return (
    <section className="template-panel" aria-labelledby="add-host-title">
      <h2 id="add-host-title">Add a host</h2>
      <fieldset className="field">
        <legend className="field-label">Host setup</legend>
        <label className="choice-line">
          <input
            type="radio"
            name="host-setup"
            checked={!existing}
            onChange={() => {
              setExisting(false);
              setCopyStatus("");
            }}
          />
          New machine
        </label>
        <label className="choice-line">
          <input
            type="radio"
            name="host-setup"
            checked={existing}
            onChange={() => {
              setExisting(true);
              setCopyStatus("");
            }}
          />
          Existing Menagerie install
        </label>
      </fieldset>
      <div className="field">
        <label htmlFor="host-name">Host name (optional)</label>
        <p id="host-name-help" className="field-description">
          Give the host a name that will stay the same. If left blank, Menagerie uses the name from
          Docker.
        </p>
        <input
          id="host-name"
          className="mono"
          autoComplete="off"
          spellCheck={false}
          maxLength={128}
          aria-describedby={validName ? "host-name-help" : "host-name-help host-name-problem"}
          aria-invalid={!validName}
          value={name}
          onChange={(event) => {
            setName(event.target.value);
            setCopyStatus("");
          }}
        />
        {!validName ? (
          <p id="host-name-problem" className="field-errors">
            Start with a letter or digit. Use only letters, digits, dots, underscores and hyphens.
          </p>
        ) : null}
      </div>
      <div className="field">
        <p>
          Set <code>agents.listen</code> on the controller to enable the SSH listener. Use the
          controller name and port the host can reach. If the address has no port, the host uses
          port 22.
        </p>
        {existing ? (
          <p>
            Keep the existing <code>workspace-root</code> and <code>wyrwood-directory</code>. Remove{" "}
            <code>oidc</code>, <code>listen</code>, <code>agents</code>,{" "}
            <code>template-versions</code> and <code>alerts</code>, then add this{" "}
            <code>controller</code> block to the host’s configuration.
          </p>
        ) : (
          <p>
            Copy this into Menagerie’s configuration on the new host. Replace the example paths with
            the workspace root and Wyrwood socket directory inside its container.
          </p>
        )}
        <pre className="host-config mono">{config}</pre>
        <div className="form-actions">
          <button type="button" disabled={!validName} onClick={() => void copy()}>
            Copy configuration
          </button>
          <span role="status">{copyStatus}</span>
        </div>
      </div>
      <p>
        The configuration shows the controller fingerprint. After starting Menagerie on the host,
        compare the agent fingerprint in its log with the one under{" "}
        <strong>Waiting for approval</strong>.
      </p>
    </section>
  );
}

function PendingEntry({
  pending,
  existing,
  perform,
  working,
  reviewReason,
}: {
  pending: PendingHost;
  existing?: Host;
  perform: Perform;
  working: string | null;
  reviewReason?: string;
}) {
  const own = existing?.connected && existing.fingerprint === null;
  const id = (action: string) => `${action}:${pending.fingerprint}`;
  function decide(action: "approve" | "reject", trigger: HTMLButtonElement) {
    return perform({
      id: id(action),
      trigger,
      run: () =>
        (action === "approve" ? approveHost : rejectHost)(pending.name, pending.fingerprint),
      pendingKey: pending.name,
      success:
        action === "approve"
          ? `Approved the key for ${pending.name}.`
          : `Rejected the key for ${pending.name}.`,
    });
  }

  return (
    <li className="host-entry is-waiting" aria-label={pending.name}>
      <div className="host-main">
        <div className="host-title">
          <h3 className="mono">{pending.name}</h3>
          <span className="status status-host-update">
            {pending.replaces ? "Name already in use" : "New host"}
          </span>
        </div>
        <p className="muted">Asked from {pending.address}</p>
        <p className="fingerprint mono">{pending.fingerprint}</p>
        <p>
          Compare this fingerprint with the one in the Menagerie log on {pending.name}. Approve the
          host only when they match.
        </p>
        {pending.replaces ? (
          <>
            <p>
              {own
                ? `The controller is using ${pending.name} as its own host and will refuse a replacement.`
                : existing?.connected
                  ? `Approving this key immediately disconnects the current host ${pending.name} and replaces its key. Its workspaces stay registered.`
                  : `Approving this key retires the current key for ${pending.name}. Its workspaces stay registered.`}
            </p>
            <p>
              If this is another machine, reject the key, set a different{" "}
              <code>controller.name</code> on it and restart Menagerie there.
            </p>
          </>
        ) : null}
      </div>
      <div className="form-actions">
        <button
          type="button"
          className="primary"
          disabled={working !== null || reviewReason !== undefined}
          aria-describedby={reviewReason}
          onClick={(event) => void decide("approve", event.currentTarget)}
        >
          {working === id("approve") ? "Approving…" : "Approve host"}
        </button>
        <button
          type="button"
          disabled={working !== null || reviewReason !== undefined}
          aria-describedby={reviewReason}
          onClick={(event) => void decide("reject", event.currentTarget)}
        >
          {working === id("reject") ? "Rejecting…" : "Reject"}
        </button>
      </div>
    </li>
  );
}

export function HostFact({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div>
      <dt>{label}</dt>
      <dd>{children}</dd>
    </div>
  );
}

function HostEntry({
  host,
  hosts,
  jobs,
  announce,
  perform,
  working,
}: {
  host: Host;
  hosts: Host[];
  jobs: Job[];
  announce: (text: string) => void;
  perform: Perform;
  working: string | null;
}) {
  const [removing, setRemoving] = useState(false);
  const heading = useRef<HTMLHeadingElement>(null);
  const own = host.connected && host.fingerprint === null;
  // A host with a workspace or a copy on it cannot be removed.
  const holds = host.workspaces.length > 0 || host.copies.length > 0;
  const removingId = `remove:${host.name}`;

  async function remove(trigger: HTMLButtonElement) {
    const removed = await perform({
      id: removingId,
      trigger,
      run: () => removeHost(host.name),
      success: `Removed ${host.name}.`,
    });
    if (removed) setRemoving(false);
  }

  const credentials = host.credentials;
  const names = [
    ...(credentials?.githubApps.map((app) => app.name) ?? []),
    ...(credentials?.sshKeys.map((key) => key.name) ?? []),
  ];
  return (
    <li className="host-entry" aria-label={host.name}>
      <div className="host-main">
        <div className="host-title">
          <h3 ref={heading} tabIndex={-1} className="mono">
            {host.name}
          </h3>
          <HostStatus host={host} />
          <TakeoverStatus takeover={host.takeover} />
          {own ? <span className="muted">This Menagerie's own host</span> : null}
        </div>
        {host.updateNeeded ? (
          <p>
            This host and the controller run versions that cannot connect. Update whichever is
            older.
          </p>
        ) : null}
        {!host.connected ? (
          <p>
            {host.reportedAt ? (
              <>
                Last report: <ReportTime at={host.reportedAt} />.{" "}
              </>
            ) : (
              "This host has yet to report. "
            )}
            While it runs, it keeps its workspaces running and backed up. You can change them here
            when it returns.
          </p>
        ) : null}
        <dl className="host-facts">
          <HostFact label="Architecture">{host.architecture ?? "—"}</HostFact>
          <HostFact label="Free space">{freeSpace(host.freeBytes)}</HostFact>
          <HostFact label="Menagerie">{host.menagerieVersion || "—"}</HostFact>
          <HostFact label="Credentials">
            {names.join(", ") || (credentials && !credentials.sshAgent ? "None" : "Unknown")}
            {credentials?.sshAgent ? <p>Could not read SSH keys.</p> : null}
          </HostFact>
          <HostFact label="Workspaces">
            {host.workspaces.length ? (
              <Link href={paths.list(undefined, host.name)}>{host.workspaces.join(", ")}</Link>
            ) : (
              "None yet"
            )}
          </HostFact>
        </dl>
        {host.takeover?.state === "waiting" ? (
          <TakeoverWaiting
            key={host.takeover.offerId}
            host={host}
            takeover={host.takeover}
            perform={perform}
            working={working}
          />
        ) : null}
        {host.takeover?.state === "done" ? (
          <TakeoverFollowup
            key={host.takeover.offerId}
            host={host}
            takeover={host.takeover}
            hosts={hosts}
            jobs={jobs}
            onDismiss={(trigger, name) => {
              moveFocusFrom(trigger, heading.current);
              announce(`Commit reminder dismissed for ${name}.`);
            }}
          />
        ) : (
          host.nameTaken.map((name) => (
            <RemoveCopy
              key={name}
              name={name}
              host={host}
              holder={hosts.find((candidate) => candidate.workspaces.includes(name))}
            />
          ))
        )}
        {host.takeover?.state === "done" ? (
          <TakeoverReport key={`report:${host.takeover.offerId}`} takeover={host.takeover} />
        ) : null}
        {host.copies.length ? (
          <div className="host-copies">
            <h4 className="copies-title">Copies left by moves</h4>
            <ul className="copies" aria-label={`Copies on ${host.name}`}>
              {host.copies.map((copy) => (
                <Copy
                  key={copy.workspace}
                  workspace={copy.workspace}
                  host={{ name: host.name, host }}
                  copy={copy}
                  where="workspace"
                  holder={
                    hosts.find((candidate) => candidate.workspaces.includes(copy.workspace))
                      ?.name ?? null
                  }
                />
              ))}
            </ul>
          </div>
        ) : null}
        {removing ? (
          <div className="notice notice-warn" role="group" aria-label={`Remove ${host.name}`}>
            {host.takeover?.state === "waiting" ? (
              <p>This declines the takeover. To connect the host again, approve its key.</p>
            ) : (
              <p>Menagerie forgets this host and its key. To connect it again, approve its key.</p>
            )}
            {host.nameTaken.length ? (
              <p>
                {host.nameTaken.length === 1
                  ? `The folder ${host.nameTaken[0]} stays`
                  : `The folders ${host.nameTaken.join(", ")} stay`}{" "}
                on {host.name}. After you remove this host, Menagerie can no longer back up or
                delete the files there.
              </p>
            ) : null}
            <div className="form-actions">
              <button
                type="button"
                className="danger"
                disabled={working !== null}
                onClick={(event) => void remove(event.currentTarget)}
              >
                {working === removingId ? "Removing…" : "Remove host"}
              </button>
              <button
                type="button"
                className="ghost"
                autoFocus
                disabled={working !== null}
                onClick={(event) => {
                  moveFocusFrom(event.currentTarget, heading.current);
                  setRemoving(false);
                  announce(`Kept ${host.name}.`);
                }}
              >
                Keep host
              </button>
            </div>
          </div>
        ) : null}
        {!own && holds ? (
          <p id={`remove-${host.name}-help`}>
            {!host.copies.length
              ? "Delete this host’s workspaces before removing the host."
              : host.workspaces.length
                ? "Delete this host’s workspaces and remove its copies before removing the host."
                : "Remove this host’s copies before removing the host."}
          </p>
        ) : null}
      </div>
      <div className="form-actions">
        {hostCanWork(host) ? (
          <Link className="button" href={paths.create(undefined, host.name)}>
            New workspace
          </Link>
        ) : null}
        {!own && !removing ? (
          <button
            type="button"
            disabled={holds || working !== null}
            aria-describedby={holds ? `remove-${host.name}-help` : undefined}
            onClick={() => setRemoving(true)}
          >
            Remove host
          </button>
        ) : null}
      </div>
    </li>
  );
}
