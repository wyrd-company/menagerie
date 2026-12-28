import { useState, type ReactNode } from "react";
import { approveHost, rejectHost, removeHost } from "../api/client.ts";
import type { Host, Hosts, PendingHost } from "../api/types.ts";
import { paths } from "../router.ts";
import { Link } from "../ui/Link.tsx";
import {
  HostStatus,
  ReportTime,
  TakeoverStatus,
  freeSpace,
  hostCanWork,
} from "../hosts/HostStatus.tsx";

import { RemoveCopy, TakeoverReport, TakeoverWaiting } from "../hosts/Takeover.tsx";

interface Props {
  data: Hosts | null;
  error: string | null;
  refresh: () => Promise<void>;
}

export function HostsScreen({ data, error, refresh }: Props) {
  const [adding, setAdding] = useState(false);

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
      {data?.pending.length ? (
        <section className="host-section" aria-labelledby="waiting-hosts">
          <h2 id="waiting-hosts">Waiting for approval</h2>
          <ul className="ledger">
            {data.pending.map((pending) => (
              <PendingEntry
                key={pending.fingerprint}
                pending={pending}
                existing={data.hosts.find((host) => host.name === pending.name)}
                refresh={refresh}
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
                <HostEntry key={host.name} host={host} hosts={data.hosts} refresh={refresh} />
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
  const validName = !name || /^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$/.test(name);
  const config = `controller:\n  address: ssh://controller.example:8022\n  host-key: ${JSON.stringify(hostKey)}${name && validName ? `\n  name: ${JSON.stringify(name)}` : ""}`;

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
          Copy this into Menagerie's configuration on the host. Set the address to the name and SSH
          port the host uses to reach the controller. The controller listens on the port in{" "}
          <code>agents.listen</code>. If you leave out the port in this address, the host uses port
          22.
        </p>
        <pre className="host-config mono">{config}</pre>
        <div className="form-actions">
          <button type="button" disabled={!validName} onClick={() => void copy()}>
            Copy configuration
          </button>
          <span role="status">{copyStatus}</span>
        </div>
      </div>
      <p>
        The host needs its own <code>workspace-root</code>. Sign-in is configured on the controller.
        Start Menagerie on the host, then compare the fingerprint it logs with the one shown here.
      </p>
    </section>
  );
}

function PendingEntry({
  pending,
  existing,
  refresh,
}: {
  pending: PendingHost;
  existing?: Host;
  refresh: Props["refresh"];
}) {
  const [working, setWorking] = useState<"approve" | "reject" | null>(null);
  const [failure, setFailure] = useState("");
  const own = existing?.connected && existing.fingerprint === null;

  async function decide(action: "approve" | "reject") {
    setWorking(action);
    setFailure("");
    try {
      await (action === "approve" ? approveHost : rejectHost)(pending.name, pending.fingerprint);
    } catch (e) {
      setFailure(e instanceof Error ? e.message : String(e));
    } finally {
      await refresh();
      setWorking(null);
    }
  }

  return (
    <li className="host-entry is-waiting" aria-label={pending.name}>
      <div className="host-main">
        <div className="host-title">
          <h3 className="mono">{pending.name}</h3>
          <span className="status status-host-update">
            {pending.replaces ? "Replacement key" : "New host"}
          </span>
        </div>
        <p className="muted">Asked from {pending.address}</p>
        <p className="fingerprint mono">{pending.fingerprint}</p>
        <p>
          Compare this fingerprint with the one in the Menagerie log on {pending.name}. Approve the
          host only when they match.
        </p>
        {pending.replaces ? (
          <p>
            {own
              ? `The controller is using ${pending.name} as its own host and will refuse a replacement.`
              : `Approving this key replaces the key for ${pending.name} and keeps its workspaces.`}
          </p>
        ) : null}
        {failure ? (
          <p className="form-error" role="alert">
            {failure}
          </p>
        ) : null}
      </div>
      <div className="form-actions">
        <button
          type="button"
          className="primary"
          disabled={working !== null}
          onClick={() => void decide("approve")}
        >
          {working === "approve" ? "Approving…" : "Approve host"}
        </button>
        <button type="button" disabled={working !== null} onClick={() => void decide("reject")}>
          {working === "reject" ? "Rejecting…" : "Reject"}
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
  refresh,
}: {
  host: Host;
  hosts: Host[];
  refresh: Props["refresh"];
}) {
  const [removing, setRemoving] = useState(false);
  const [working, setWorking] = useState(false);
  const [failure, setFailure] = useState("");
  const own = host.connected && host.fingerprint === null;

  async function remove() {
    setWorking(true);
    setFailure("");
    try {
      await removeHost(host.name);
      setRemoving(false);
    } catch (e) {
      setFailure(e instanceof Error ? e.message : String(e));
    } finally {
      await refresh();
      setWorking(false);
    }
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
          <h3 className="mono">{host.name}</h3>
          <HostStatus host={host} />
          <TakeoverStatus takeover={host.takeover} />
          {own ? <span className="muted">This Menagerie's own host</span> : null}
        </div>
        {host.updateNeeded ? <p>Update Menagerie on this host to connect it again.</p> : null}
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
            refresh={refresh}
          />
        ) : null}
        {host.nameTaken.map((name) => (
          <RemoveCopy
            key={name}
            name={name}
            host={host}
            holder={hosts.find((candidate) => candidate.workspaces.includes(name))}
          />
        ))}
        {host.takeover?.state === "done" ? (
          <TakeoverReport
            key={host.takeover.offerId}
            host={host}
            takeover={host.takeover}
            hosts={hosts}
          />
        ) : null}
        {removing ? (
          <div className="notice notice-warn" role="group" aria-label={`Remove ${host.name}`}>
            {host.takeover?.state === "waiting" ? (
              <p>This declines the takeover. To connect the host again, approve its key.</p>
            ) : (
              <p>Menagerie forgets this host and its key. To connect it again, approve its key.</p>
            )}
            <div className="form-actions">
              <button
                type="button"
                className="danger"
                disabled={working}
                onClick={() => void remove()}
              >
                {working ? "Removing…" : "Remove host"}
              </button>
              <button
                type="button"
                className="ghost"
                autoFocus
                disabled={working}
                onClick={() => {
                  setRemoving(false);
                  setFailure("");
                }}
              >
                Keep host
              </button>
            </div>
            {failure ? (
              <p className="form-error" role="alert">
                {failure}
              </p>
            ) : null}
          </div>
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
            disabled={host.workspaces.length > 0 || host.nameTaken.length > 0}
            onClick={() => setRemoving(true)}
          >
            Remove host
          </button>
        ) : null}
      </div>
    </li>
  );
}
