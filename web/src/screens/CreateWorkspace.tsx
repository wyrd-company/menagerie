import { hostErrorMessage } from "../hosts/hostErrors.ts";
import { useCallback, useEffect, useRef, useState, type FormEvent } from "react";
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
import { CheckNotice } from "../ui/CheckNotice.tsx";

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
        <ChooseHost requestedHost={requestedHost} hosts={hosts} />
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
  const [routeHost, setRouteHost] = useState(requestedHost);
  const [startedBeforeHosts, setStartedBeforeHosts] = useState(false);
  const [starting, setStarting] = useState(false);
  const [name, setName] = useState("");
  const approved = hosts.data?.hosts;
  if (routeHost !== requestedHost) {
    setRouteHost(requestedHost);
    setSelection(requestedHost);
  }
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
          {selection} is no longer approved.{" "}
          <Link href={paths.create()} onClick={() => setSelection(null)}>
            Choose a host
          </Link>
          .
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
      <div
        hidden={
          !host &&
          (approved !== undefined || selection !== null) &&
          !(startedBeforeHosts && selection === null && !!approved?.length)
        }
        onFocusCapture={() => {
          if (!approved && !startedBeforeHosts) setStartedBeforeHosts(true);
        }}
      >
        <StartCreate
          host={host}
          needsHost={approved !== undefined || selection !== null}
          connectedHosts={
            approved
              ? approved
                  .filter((h) => h.connected)
                  .map((h) => h.name)
                  .join(" ")
              : null
          }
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
  connectedHosts,
  name,
  onName,
  starting,
  onStarting,
}: {
  host?: Host;
  needsHost: boolean;
  connectedHosts: string | null;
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
    checking: checkingCredentials,
    load: loadRegistrations,
  } = useCredentialCatalog(listRegistrations, false);
  const hostName = host?.name;
  const online = host?.connected === true;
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
  const backupRepositoryId = chosenBackup
    ? (repositories.find((repo) => repo.id === chosenBackup)?.id ?? null)
    : repositories.length === 1
      ? repositories[0]!.id
      : null;
  const [checked, setChecked] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);

  const [catalog, setCatalog] = useState<Policies | null>(null);
  const [policies, setPolicies] = useState<string[]>([]);
  const [policyError, setPolicyError] = useState("");
  const [checkingPolicies, setCheckingPolicies] = useState(false);
  const policyRead = useRef(0);
  const invalidatePolicies = useCallback(() => ++policyRead.current, []);
  const readPolicies = useCallback(() => {
    const current = invalidatePolicies();
    void Promise.resolve().then(() => {
      if (current === policyRead.current) setCheckingPolicies(true);
    });
    return listPolicies()
      .then(
        (value) => {
          if (current !== policyRead.current) return;
          setCatalog(value);
          setPolicyError("");
        },
        (e: unknown) => {
          if (current === policyRead.current) setPolicyError(String(e));
        },
      )
      .finally(() => {
        if (current === policyRead.current) setCheckingPolicies(false);
      });
  }, [invalidatePolicies]);
  const previousHost = useRef<{ name?: string; online: boolean } | null>(null);
  useEffect(() => {
    return () => {
      invalidatePolicies();
      previousHost.current = null;
    };
  }, [invalidatePolicies]);
  const selectedUnavailable = !!hostName && !!catalog?.unavailableOn.includes(hostName);
  const checkedHosts = useRef<string[] | null>(null);
  const refreshChoices = useCallback(() => {
    checkedHosts.current = connectedHosts === null ? null : connectedHosts.split(" ");
    return {
      credentials: loadRegistrations({ keepCatalog: true }),
      policies: readPolicies(),
    };
  }, [connectedHosts, loadRegistrations, readPolicies]);
  useEffect(() => {
    const previous = previousHost.current;
    previousHost.current = { name: hostName, online };
    if (connectedHosts !== null) {
      const connected = connectedHosts.split(" ");
      checkedHosts.current = (checkedHosts.current ?? connected).filter((name) =>
        connected.includes(name),
      );
    }
    const reconnected = previous?.name === hostName && !previous?.online;
    const choseWithoutAnswer =
      hostName &&
      previous?.name !== hostName &&
      (!checkedHosts.current?.includes(hostName) ||
        didNotAnswer ||
        selectedUnavailable ||
        !!credentialsError ||
        !!policyError);
    if (!previous || (online && (reconnected || choseWithoutAnswer))) refreshChoices();
  }, [
    connectedHosts,
    credentialsError,
    didNotAnswer,
    hostName,
    online,
    policyError,
    refreshChoices,
    selectedUnavailable,
  ]);
  const problems = nameProblems(name.trim());
  const scopedPolicies = catalog && {
    ...catalog,
    policies: catalog.policies.map((policy) => ({
      ...policy,
      inGrant: policy.inGrant && (!hostName || !policy.notGrantedOn.includes(hostName)),
    })),
  };
  const required = catalog?.settings.required ?? [];
  const usablePolicies = [
    ...new Set([
      ...required,
      ...policies.filter((name) =>
        scopedPolicies?.policies.some((policy) => policy.name === name && policy.inGrant),
      ),
    ]),
  ];
  const chosenTemplate = registrations?.templates.find((item) => item.id === templateId);
  const chosenRepository = registrations?.repositories.find((item) => item.id === chosenBackup);
  const unavailablePolicies = catalog
    ? policies.filter((policy) => !usablePolicies.includes(policy))
    : [];
  const unavailableChoices = [
    ...(registrations && templateId && !templates.some(({ id }) => id === templateId)
      ? [
          chosenTemplate
            ? `${chosenTemplate.name} (template credential missing)`
            : `${templateId} (template not registered)`,
        ]
      : []),
    ...(registrations && chosenBackup && backupRepositoryId === null
      ? [
          chosenRepository
            ? `${chosenRepository.name} (backup repository credential missing)`
            : `${chosenBackup} (backup repository not registered)`,
        ]
      : []),
    ...unavailablePolicies.map(
      (name) =>
        `${name} (${selectedUnavailable ? "policy check unavailable" : "outside the policy grant"})`,
    ),
  ];
  const selectPolicies = (next: string[]) => {
    const added = next.filter((name) => !usablePolicies.includes(name));
    const replacedGroup = catalog?.settings.groups.find(
      (group) => group.mode === "single" && added.some((name) => group.policies.includes(name)),
    );
    setPolicies((previous) => [
      ...previous.filter(
        (name) =>
          !replacedGroup?.policies.includes(name) &&
          (!usablePolicies.includes(name) || next.includes(name)),
      ),
      ...added,
    ]);
  };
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
      {unavailableChoices.length ? (
        <p className="notice notice-warn" role="status">
          {hostName ? `${hostName} cannot use these choices.` : "These choices are unavailable."}{" "}
          {unavailableChoices.join(". ")}.
        </p>
      ) : null}
      {!registrations ? (
        <div role={registrationError ? "alert" : "status"}>
          <p>{registrationError || "Reading templates and backup repositories…"}</p>
          {registrationError ? (
            <button type="button" onClick={refreshChoices}>
              Retry choices
            </button>
          ) : null}
        </div>
      ) : (
        <>
          <CheckNotice
            message={
              didNotAnswer
                ? `${hostName} did not answer the credential check.`
                : credentialsError
                  ? "Could not check the host’s credentials."
                  : null
            }
            checking={checkingCredentials}
            retry="Check again"
            checkingText="Checking credentials…"
            checkedText="Credential check complete."
            onRetry={() => refreshChoices().credentials}
          />
          <TemplatePicker
            value={templateId}
            onChange={setTemplateId}
            legend="Template"
            templates={templates}
            disabled={starting}
            hiddenChoices={
              hiddenTemplates ? (
                <p>
                  {hiddenTemplates === 1 ? "1 template is" : `${hiddenTemplates} templates are`}{" "}
                  hidden because {hostName} lacks the credential.{" "}
                  <Link href={paths.templates()}>See Templates</Link>.
                </p>
              ) : null
            }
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
          disabled={starting}
          hiddenChoices={
            hiddenRepositories ? (
              <p>
                {hiddenRepositories === 1
                  ? "1 backup repository is"
                  : `${hiddenRepositories} backup repositories are`}{" "}
                hidden because {hostName} lacks the credential.{" "}
                <Link href={paths.backups()}>See Backup repositories</Link>.
              </p>
            ) : null
          }
        />
      ) : null}
      {checked && backupRepositoryId === null ? (
        <p className="field-errors" role="alert">
          Choose a backup repository.
        </p>
      ) : null}
      <fieldset className="create-policies">
        <legend>Policies</legend>
        <CheckNotice
          message={
            selectedUnavailable
              ? `${hostName} did not answer the policy check.`
              : policyError || null
          }
          alert={!selectedUnavailable && !!policyError}
          checking={checkingPolicies}
          retry="Retry policies"
          checkingText="Checking policies…"
          checkedText="Policy check complete."
          onRetry={() => refreshChoices().policies}
        />
        {scopedPolicies ? (
          <PolicyChoices
            catalog={scopedPolicies}
            selected={usablePolicies}
            onChange={selectPolicies}
            disabled={starting || !scopedPolicies.grant}
          />
        ) : !policyError ? (
          <p role="status">Loading policies…</p>
        ) : null}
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
