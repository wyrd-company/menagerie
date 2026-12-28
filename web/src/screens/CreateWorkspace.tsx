import { hostErrorMessage } from "../hosts/hostErrors.ts";
import { useState, useEffect, type FormEvent } from "react";
import {
  ApiError,
  listBackupRepositories,
  listCredentials,
  listPolicies,
  listTemplates,
  startJob,
} from "../api/client.ts";
import type { BackupRepository, Credentials, Host, Policies, Template } from "../api/types.ts";
import { PolicyChoices, choiceProblems } from "../ui/PolicyChoices.tsx";
import { JobPanel } from "../jobs/JobPanel.tsx";
import { navigate, paths } from "../router.ts";
import { Link } from "../ui/Link.tsx";
import { TemplatePicker } from "../ui/TemplatePicker.tsx";
import { BackupPicker } from "../ui/BackupPicker.tsx";
import type { useHosts } from "../hosts/useHosts.ts";
import { HostStatus, TakeoverStatus, hostCanWork } from "../hosts/HostStatus.tsx";

/** Problems the browser can see in a folder name; the service checks the rest. */
export function nameProblems(name: string): string[] {
  if (name === "") return ["is required"];
  if (name.includes("/") || name.includes("\\"))
    return ["must be one folder name, without slashes"];
  if (name.startsWith(".")) return ["must not start with a dot"];
  return [];
}

export function CreateWorkspace({
  jobId,
  requestedHost,
  hosts,
}: {
  jobId: string | null;
  requestedHost: string | null;
  hosts: ReturnType<typeof useHosts>;
}) {
  return (
    <section className="screen create" aria-labelledby="create-title">
      <header className="screen-head">
        <div>
          <p className="eyebrow">
            <Link href={paths.list()}>Workspaces</Link> / new
          </p>
          <h1 id="create-title">New workspace</h1>
        </div>
      </header>
      {jobId ? (
        <>
          <JobPanel key={jobId} jobId={jobId} heading="Create job" />
          <p className="after-job">
            <Link href={paths.list()}>Back to the workspace list</Link>
          </p>
        </>
      ) : (
        <ChooseHost key={requestedHost} requestedHost={requestedHost} hosts={hosts} />
      )}
    </section>
  );
}

function ChooseHost({
  requestedHost,
  hosts,
}: {
  requestedHost: string | null;
  hosts: ReturnType<typeof useHosts>;
}) {
  const [selection, setSelection] = useState(requestedHost);
  const [starting, setStarting] = useState(false);
  const [name, setName] = useState("");
  const approved = hosts.data?.hosts;
  const host = selection
    ? approved?.find((h) => h.name === selection)
    : approved?.length === 1
      ? approved[0]
      : undefined;
  return (
    <>
      {hosts.error ? (
        <div className="notice notice-bad" role="alert">
          <p>{hosts.error}</p>
          <button type="button" onClick={() => void hosts.refresh()}>
            Retry hosts
          </button>
        </div>
      ) : null}
      {!approved && !hosts.error ? <p role="status">Reading hosts…</p> : null}
      {approved?.length === 0 ? (
        <p className="notice">
          Approve a host before creating a workspace. <Link href={paths.hosts()}>Go to Hosts</Link>
        </p>
      ) : null}
      {approved?.length && selection && !host ? (
        <p className="notice">
          {selection} is no longer approved. <Link href={paths.create()}>Choose a host</Link>.
        </p>
      ) : null}
      {approved && approved.length > 1 ? (
        <fieldset className="field template-picker host-picker">
          <legend className="field-label">Host</legend>
          <div className="template-cards">
            {approved.map((option) => (
              <label
                className={`template-card${host?.name === option.name ? " is-selected" : ""}`}
                key={option.name}
              >
                <input
                  type="radio"
                  name="host"
                  checked={host?.name === option.name}
                  disabled={!hostCanWork(option) || starting}
                  onChange={() => setSelection(option.name)}
                />
                <span className="template-name">{option.name}</span>
                <span className="host-choice-info">
                  <span className="mono">{option.architecture ?? "—"}</span>
                  <HostStatus host={option} />
                  <TakeoverStatus takeover={option.takeover} />
                </span>
              </label>
            ))}
          </div>
        </fieldset>
      ) : null}
      {approved && approved.length > 1 && !host && !selection ? (
        <p className="muted">Choose a host to continue.</p>
      ) : null}
      {host?.takeover?.state === "waiting" ? (
        <p className="notice">
          This host is waiting to join. <Link href={paths.hosts()}>See the takeover on Hosts</Link>.
        </p>
      ) : null}
      {(host && !host.connected) || (approved?.length && !approved.some((h) => h.connected)) ? (
        <p className="notice">
          Choose a connected host to create a workspace.{" "}
          <Link href={paths.hosts()}>Go to Hosts</Link>
        </p>
      ) : null}
      {host && (hostCanWork(host) || starting) ? (
        <StartCreate
          key={host.name}
          host={host}
          name={name}
          onName={setName}
          starting={starting}
          onStarting={setStarting}
        />
      ) : null}
    </>
  );
}

interface Registrations {
  templates: Template[];
  repositories: BackupRepository[];
  credentials: Credentials | null;
}

function StartCreate({
  host,
  name,
  onName,
  starting,
  onStarting,
}: {
  host: Host;
  name: string;
  onName: (name: string) => void;
  starting: boolean;
  onStarting: (starting: boolean) => void;
}) {
  const [templateId, setTemplateId] = useState<string | null>(null);
  const [chosenBackup, setBackupRepositoryId] = useState<string | null>(null);
  const [registrations, setRegistrations] = useState<Registrations | null>(null);
  const [registrationError, setRegistrationError] = useState("");
  const [registrationAttempt, setRegistrationAttempt] = useState(0);
  useEffect(() => {
    let live = true;
    void listCredentials()
      .catch(() => null)
      .then(async (credentials) => {
        const [templates, repositories] = await Promise.all([
          listTemplates(),
          listBackupRepositories(),
        ]);
        if (live) {
          setRegistrations({ credentials, templates, repositories });
          setRegistrationError("");
        }
      })
      .catch((e: unknown) => {
        if (live) setRegistrationError(e instanceof Error ? e.message : String(e));
      });
    return () => {
      live = false;
    };
  }, [registrationAttempt]);
  const canCheckCredential =
    !!registrations?.credentials && !registrations.credentials.unavailableOn.includes(host.name);
  const usable = (item: { unusableOn: string[] }) =>
    !canCheckCredential || !item.unusableOn.includes(host.name);
  const templates = registrations?.templates.filter(usable) ?? [];
  const repositories = registrations?.repositories.filter(usable) ?? [];
  const backupRepositoryId = repositories.some((repo) => repo.id === chosenBackup)
    ? chosenBackup
    : repositories.length === 1
      ? repositories[0]!.id
      : null;
  const retryRegistrations = () => {
    setRegistrationError("");
    setRegistrationAttempt((n) => n + 1);
  };
  const [checked, setChecked] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);

  const [catalog, setCatalog] = useState<Policies | null>(null);
  const [policies, setPolicies] = useState<string[]>([]);
  const [policyError, setPolicyError] = useState("");
  const [policyAttempt, setPolicyAttempt] = useState(0);
  useEffect(() => {
    let live = true;
    void listPolicies()
      .then((value) => {
        if (live) {
          setCatalog(value);
          setPolicies((previous) => [...new Set([...previous, ...value.settings.required])]);
          setPolicyError("");
        }
      })
      .catch((e: unknown) => {
        if (live) setPolicyError(String(e));
      });
    return () => {
      live = false;
    };
  }, [policyAttempt]);
  const problems = nameProblems(name.trim());
  const selectedUnavailable = catalog?.unavailableOn.includes(host.name) ?? false;
  const scopedPolicies = catalog && {
    ...catalog,
    policies: catalog.policies.map((policy) => ({
      ...policy,
      inGrant: policy.inGrant && !policy.notGrantedOn.includes(host.name),
    })),
  };
  const usablePolicies = policies.filter(
    (name) =>
      !catalog?.policies.some(
        (policy) => policy.name === name && policy.notGrantedOn.includes(host.name),
      ) || catalog.settings.required.includes(name),
  );
  const policyProblems = catalog ? choiceProblems(catalog, usablePolicies) : [];
  const submit = async (event: FormEvent) => {
    event.preventDefault();
    setChecked(true);
    if (
      problems.length > 0 ||
      starting ||
      templateId === null ||
      !templates.some((template) => template.id === templateId) ||
      backupRepositoryId === null ||
      !catalog ||
      policyProblems.length
    )
      return;
    onStarting(true);
    setError(null);
    try {
      const job = await startJob({
        operation: "create",
        workspace: name.trim(),
        templateId,
        backupRepositoryId,
        policies: usablePolicies,
        host: host.name,
      });
      navigate(paths.create(job.jobId), { replace: true });
    } catch (e) {
      setError(e instanceof ApiError ? e : new ApiError(0, null, String(e)));
      onStarting(false);
    }
  };

  const nameErrors = checked ? problems : [];
  return (
    <form className="start-form" noValidate onSubmit={(e) => void submit(e)}>
      {!registrations ? (
        <div role={registrationError ? "alert" : "status"}>
          <p>{registrationError || "Reading templates and backup repositories…"}</p>
          {registrationError ? (
            <button type="button" onClick={retryRegistrations}>
              Retry choices
            </button>
          ) : null}
        </div>
      ) : (
        <>
          {!canCheckCredential ? (
            <div className="notice notice-warn">
              <p>
                {registrations.credentials
                  ? `${host.name} did not answer the credential check.`
                  : "Could not check the host’s credentials."}
              </p>
              <button type="button" onClick={retryRegistrations}>
                Check again
              </button>
            </div>
          ) : null}
          <TemplatePicker
            value={templateId}
            onChange={setTemplateId}
            legend="Template"
            templates={templates}
            filtered={templates.length !== registrations.templates.length}
            disabled={starting}
          />
        </>
      )}
      {checked && !templates.some((template) => template.id === templateId) ? (
        <p className="field-errors" role="alert">
          Choose a template.
        </p>
      ) : null}
      <div className={`field${nameErrors.length ? " is-invalid" : ""}`}>
        <label className="field-label" htmlFor="workspace-name">
          <span className="field-title">Workspace name</span>
          <span className="required" aria-label="required">
            ✱
          </span>
        </label>
        <p className="field-description" id="workspace-name-desc">
          The folder under the workspace root, and the name of its backup branch.
        </p>
        <input
          id="workspace-name"
          className="mono"
          autoComplete="off"
          spellCheck={false}
          placeholder="sample-space"
          value={name}
          aria-describedby="workspace-name-desc"
          aria-invalid={nameErrors.length > 0 || undefined}
          onChange={(e) => onName(e.target.value)}
          disabled={starting}
        />
        {nameErrors.length ? (
          <ul className="field-errors">
            {nameErrors.map((p) => (
              <li key={p}>{p}</li>
            ))}
          </ul>
        ) : null}
      </div>
      {registrations ? (
        <BackupPicker
          value={backupRepositoryId}
          onChange={setBackupRepositoryId}
          repositories={repositories}
          filtered={repositories.length !== registrations.repositories.length}
          disabled={starting}
        />
      ) : null}
      {checked && backupRepositoryId === null ? (
        <p className="field-errors" role="alert">
          Choose a backup repository.
        </p>
      ) : null}
      <fieldset className="create-policies">
        <legend>Policies</legend>
        {scopedPolicies ? (
          <>
            {selectedUnavailable ? <p>{host.name} did not answer the policy check.</p> : null}
            <PolicyChoices
              catalog={scopedPolicies}
              selected={usablePolicies}
              onChange={setPolicies}
              disabled={starting || !scopedPolicies.grant}
            />
          </>
        ) : policyError ? (
          <div role="alert">
            <p>{policyError}</p>
            <button type="button" onClick={() => setPolicyAttempt((n) => n + 1)}>
              Retry policies
            </button>
          </div>
        ) : (
          <p role="status">Loading policies…</p>
        )}
        {checked && policyProblems.length ? (
          <ul className="field-errors" role="alert">
            {policyProblems.map((p) => (
              <li key={p}>{p}</li>
            ))}
          </ul>
        ) : null}
      </fieldset>
      {error ? (
        <div className="notice notice-bad" role="alert">
          <p>{hostErrorMessage(error.kind) ?? error.message}</p>
          {error.body?.activeJobId ? (
            <Link href={paths.list(error.body.activeJobId)}>Show the running job</Link>
          ) : null}
        </div>
      ) : null}
      <div className="interview-actions">
        <button type="submit" className="primary" disabled={starting || !catalog || !registrations}>
          {starting ? "Starting…" : "Begin interview"}
        </button>
      </div>
    </form>
  );
}
