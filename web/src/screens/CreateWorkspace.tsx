import { hostErrorMessage } from "../hosts/hostErrors.ts";
import { useState, useEffect, type FormEvent } from "react";
import {
  ApiError,
  listBackupRepositories,
  listPolicies,
  listTemplates,
  startJob,
} from "../api/client.ts";
import type { Host, Policies } from "../api/types.ts";
import { PolicyChoices, choiceProblems } from "../ui/PolicyChoices.tsx";
import { JobPanel } from "../jobs/JobPanel.tsx";
import { navigate, paths } from "../router.ts";
import { Link } from "../ui/Link.tsx";
import { TemplatePicker } from "../ui/TemplatePicker.tsx";
import { BackupPicker } from "../ui/BackupPicker.tsx";
import type { useHosts } from "../hosts/useHosts.ts";
import { HostStatus, TakeoverStatus, hostCanWork } from "../hosts/HostStatus.tsx";
import { useCredentialCatalog } from "../ui/credentials.ts";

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
      {host && !host.connected ? (
        <p className="notice">{host.name} is away. You can continue when it returns.</p>
      ) : null}
      {!host && approved?.length && !approved.some((h) => h.connected) ? (
        <p className="notice">All hosts are away. You can continue when a host returns.</p>
      ) : null}
      <div hidden={!host && (approved !== undefined || selection !== null)}>
        <StartCreate
          host={host}
          needsHost={approved !== undefined || selection !== null}
          name={name}
          onName={setName}
          starting={starting}
          onStarting={setStarting}
        />
      </div>
    </>
  );
}

async function listRegistrations() {
  const [templates, repositories] = await Promise.all([listTemplates(), listBackupRepositories()]);
  return { templates, repositories };
}

function StartCreate({
  host,
  needsHost,
  name,
  onName,
  starting,
  onStarting,
}: {
  host?: Host;
  needsHost: boolean;
  name: string;
  onName: (name: string) => void;
  starting: boolean;
  onStarting: (starting: boolean) => void;
}) {
  const [templateId, setTemplateId] = useState<string | null>(null);
  const [chosenBackup, setBackupRepositoryId] = useState<string | null>(null);
  const {
    items: registrations,
    error: registrationError,
    credentials,
    credentialsError,
    load: loadRegistrations,
  } = useCredentialCatalog(listRegistrations);
  const hostName = host?.name;
  const blocked = host ? !hostCanWork(host) : needsHost;
  const didNotAnswer = !!hostName && !!credentials?.unavailableOn.includes(hostName);
  const canCheckCredential = !!hostName && !!credentials && !didNotAnswer;
  const usable = (item: { unusableOn: string[] }) =>
    !canCheckCredential || !item.unusableOn.includes(hostName);
  const templates = registrations?.templates.filter(usable) ?? [];
  const repositories = registrations?.repositories.filter(usable) ?? [];
  const hiddenTemplates = registrations?.templates.length
    ? registrations.templates.length - templates.length
    : 0;
  const hiddenRepositories = registrations?.repositories.length
    ? registrations.repositories.length - repositories.length
    : 0;
  const backupRepositoryId = repositories.some((repo) => repo.id === chosenBackup)
    ? chosenBackup
    : repositories.length === 1
      ? repositories[0]!.id
      : null;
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
  const selectedUnavailable = !!hostName && !!catalog?.unavailableOn.includes(hostName);
  const scopedPolicies = catalog && {
    ...catalog,
    policies: catalog.policies.map((policy) => ({
      ...policy,
      inGrant: policy.inGrant && (!hostName || !policy.notGrantedOn.includes(hostName)),
    })),
  };
  const usablePolicies = policies.filter(
    (name) =>
      !catalog?.policies.some(
        (policy) => policy.name === name && hostName && policy.notGrantedOn.includes(hostName),
      ) || catalog.settings.required.includes(name),
  );
  const [removed, setRemoved] = useState<{ host: string; choices: string[] } | null>(null);
  const chosenTemplate = registrations?.templates.find((item) => item.id === templateId);
  const chosenRepository = registrations?.repositories.find((item) => item.id === chosenBackup);
  const droppedTemplate = chosenTemplate && !usable(chosenTemplate) ? chosenTemplate.name : null;
  const droppedBackup =
    chosenRepository && !usable(chosenRepository) ? chosenRepository.name : null;
  const droppedPolicies = policies.filter((policy) => !usablePolicies.includes(policy));
  // Discard only choices the catalog has ruled out for this host. A delayed or missing reply
  // leaves the form intact.
  if (hostName && (droppedTemplate || droppedBackup || droppedPolicies.length)) {
    const choices = removed?.host === hostName ? removed.choices : [];
    setRemoved({
      host: hostName,
      choices: [
        ...choices,
        ...(droppedTemplate ? [`${droppedTemplate} (template credential missing)`] : []),
        ...(droppedBackup ? [`${droppedBackup} (backup repository credential missing)`] : []),
        ...droppedPolicies.map((policy) => `${policy} (outside the policy grant)`),
      ],
    });
    if (droppedTemplate) setTemplateId(null);
    if (droppedBackup) setBackupRepositoryId(null);
    if (droppedPolicies.length) setPolicies(usablePolicies);
  } else if (removed && hostName && removed.host !== hostName) {
    setRemoved(null);
  }
  if (!chosenBackup && backupRepositoryId) setBackupRepositoryId(backupRepositoryId);
  const policyProblems = catalog ? choiceProblems(catalog, usablePolicies) : [];
  const submit = async (event: FormEvent) => {
    event.preventDefault();
    setChecked(true);
    if (
      problems.length > 0 ||
      blocked ||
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
        ...(hostName ? { host: hostName } : {}),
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
      {removed?.host === hostName && removed ? (
        <p className="notice notice-warn" role="status">
          These choices were removed on {hostName}. {removed.choices.join(". ")}.
        </p>
      ) : null}
      {!registrations ? (
        <div role={registrationError ? "alert" : "status"}>
          <p>{registrationError || "Reading templates and backup repositories…"}</p>
          {registrationError ? (
            <button type="button" onClick={() => void loadRegistrations()}>
              Retry choices
            </button>
          ) : null}
        </div>
      ) : (
        <>
          {didNotAnswer || credentialsError ? (
            <div className="notice notice-warn">
              <p>
                {didNotAnswer
                  ? `${hostName} did not answer the credential check.`
                  : "Could not check the host’s credentials."}
              </p>
              <button type="button" onClick={() => void loadRegistrations()}>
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
          {hiddenTemplates > 0 && templates.length > 0 ? (
            <p>
              {hiddenTemplates === 1 ? "1 template is" : `${hiddenTemplates} templates are`} hidden
              because {hostName} lacks the credential.{" "}
              <Link href={paths.templates()}>See Templates</Link>.
            </p>
          ) : null}
        </>
      )}
      {checked && !templates.some((template) => template.id === templateId) ? (
        <p className="field-errors" role="alert">
          Choose a template.
        </p>
      ) : null}
      {hiddenRepositories > 0 && repositories.length > 0 ? (
        <p>
          {hiddenRepositories === 1
            ? "1 backup repository is"
            : `${hiddenRepositories} backup repositories are`}{" "}
          hidden because {hostName} lacks the credential.{" "}
          <Link href={paths.backups()}>See Backup repositories</Link>.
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
            {selectedUnavailable ? <p>{hostName} did not answer the policy check.</p> : null}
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
        <button
          type="submit"
          className="primary"
          disabled={blocked || starting || !catalog || !registrations}
        >
          {starting ? "Starting…" : "Begin interview"}
        </button>
      </div>
    </form>
  );
}
