//! Upgrade interviews and merges. Toha's update session holds a Git repository
//! that is not `Send`: each call builds, uses and drops it on the calling thread
//! (the server runs every call on a blocking worker) and returns only owned values.
use crate::Service;
use crate::api::{AnswerRequest, ApplyReply, ApplyRequest, InterviewReply, UpgradeRequest};
use crate::checks::{self, Operation};
use crate::credentials::Ended;
use crate::error::{ServiceError, ValueFree};
use crate::hooks::CallbackRunner;
use crate::host::{self, ProcessEnvironment};
use crate::reply;
use crate::seal::{self, Binding};
use toha::RawAnswers;
use toha::staging::{CanonicalTarget, StagedRecord};
use toha::updates::{self, Environment, PrepareMode, UpdateBase, UpdateSession};

/// Start an upgrade of an existing workspace to the template at a ref:
/// replay the workspace's recorded answers and ask only what they do not cover.
/// Current document inputs and defaults are admitted now and kept for the
/// session. With `reanswer` every question is asked again; Toha gives each the
/// recorded answer as its default.
pub fn start(service: &Service, request: UpgradeRequest) -> Result<InterviewReply, ServiceError> {
    let (mut config, mut registry, mut warnings) = service.host.context()?;
    let selected = checks::select(
        &service.settings,
        &service.host,
        &config,
        request.selector(),
    )?;
    if !selected.folder.is_dir() {
        return Err(ServiceError::new(
            404,
            "workspace-not-found",
            format!(
                "workspace folder {} does not exist",
                selected.folder.display()
            ),
        ));
    }
    if crate::revision::refresh(
        &selected.template.address,
        &service.host,
        &config,
        &registry,
    )? {
        (config, registry, warnings) = service.host.context()?;
    }
    // Toha's upgrade preparation reads the version's files as it resolves
    // it, so the version is resolved and checked first: its commit is the
    // recorded one and its links stay in its checkout.
    let checked = toha::resolve::resolve_template(
        &selected.template.address,
        &config,
        &registry,
        &service.host.paths,
        &service.host.cwd,
    )?;
    selected.template.current(&checked.commit)?;
    crate::links::check_resolved(&checked, &service.host, &config)?;
    let mut source = ProcessEnvironment;
    let mut environment = environment(service, &config, &registry, &mut source);
    let prepared = updates::prepare(
        &UpdateBase::Update,
        &selected.template.address,
        &selected.target,
        &service.host.paths,
        true,
        PrepareMode::Stage,
        host::INTERACTIVE,
        &mut environment,
    )?;
    // A tag that moved between the two resolutions brings another commit.
    selected.template.current(&prepared.resolved.commit)?;
    if prepared.resolved.commit != checked.commit {
        return Err(ServiceError::refused(
            "template-stale-revision",
            "the template's ref moved while the upgrade started",
        ));
    }
    warnings.extend(prepared.warnings.iter().cloned());
    let version = prepared.version_change();
    if version.comparison() == toha::VersionComparison::Downgrade
        && let (Some(installed), Some(incoming)) = (version.installed(), version.incoming())
    {
        return Err(ServiceError::refused(
            "template-version-downgrade",
            format!(
                "cannot downgrade the workspace from recorded template version {installed} to declared version {incoming}"
            ),
        )
        .with_warnings(warnings));
    }
    crate::revision::admit(
        &selected.template.address,
        &prepared.resolved.formal_name,
        &prepared.resolved.commit,
        &service.host,
        &config,
        &registry,
    )?;
    let session = UpdateSession::start(
        prepared,
        selected.target.clone(),
        UpdateBase::Update,
        request.reanswer,
        Default::default(),
        &[],
        &RawAnswers::new(),
    )
    .map_err(|e| ServiceError::from(e).with_warnings(warnings.clone()))?;
    let state = session.state()?;
    let sealed = seal::seal(
        &service.key,
        Binding::new(
            Operation::Upgrade,
            &request.workspace,
            &request.address,
            &request.reference,
        ),
        &session.record,
    )?;
    reply::interview(&session.record, sealed, &selected.target, state, warnings)
}

/// Rebuild the upgrade session and submit one batch.
pub fn answer(service: &Service, request: AnswerRequest) -> Result<InterviewReply, ServiceError> {
    let (config, registry, _) = service.host.context()?;
    let selected = checks::select(
        &service.settings,
        &service.host,
        &config,
        request.selector(),
    )?;
    let binding = Binding::new(
        Operation::Upgrade,
        &request.workspace,
        &request.address,
        &request.reference,
    );
    let record = seal::open(&service.key, binding, request.session)?;
    let expected = checks::identity(&selected.template, &service.host, &config, &registry)?;
    checks::pinned(&record, &expected, &selected.target, Operation::Upgrade)?;
    crate::revision::check(
        &record,
        &expected.formal_name,
        &selected.template.address,
        &service.host,
        &config,
        &registry,
    )?;
    selected.template.current(&record.commit)?;
    let answers = checks::submission(&record, &request.submission)?;
    let mut source = ProcessEnvironment;
    let mut environment = environment(service, &config, &registry, &mut source);
    let mut session = resume(service, record, &selected.target, &mut environment)?;
    let warnings = session.prepared.warnings.clone();
    let shown = session.state()?;
    reply::asking(&shown)?;
    let state = session.answer(crate::blanks::filled(&shown, answers))?;
    let sealed = seal::seal(&service.key, binding, &session.record)?;
    reply::interview(&session.record, sealed, &selected.target, state, warnings)
}

/// Rebuild a completed upgrade session and merge it into the workspace.
/// Writes nothing when the caller went away before the first write.
pub fn apply(
    service: &Service,
    request: ApplyRequest,
    ended: &Ended,
) -> Result<ApplyReply, ServiceError> {
    let (config, registry, _) = service.host.context()?;
    let selected = checks::select(
        &service.settings,
        &service.host,
        &config,
        request.selector(),
    )?;
    let binding = Binding::new(
        Operation::Upgrade,
        &request.workspace,
        &request.address,
        &request.reference,
    );
    let record = seal::open(&service.key, binding, request.session)?;
    let expected = checks::identity(&selected.template, &service.host, &config, &registry)?;
    checks::pinned(&record, &expected, &selected.target, Operation::Upgrade)?;
    crate::revision::check(
        &record,
        &expected.formal_name,
        &selected.template.address,
        &service.host,
        &config,
        &registry,
    )?;
    selected.template.current(&record.commit)?;
    crate::links::check_session(&record, &service.host, &config, &registry)?;
    let mut source = ProcessEnvironment;
    let mut environment = environment(service, &config, &registry, &mut source);
    // From here Toha renders the template and runs its hooks, so every
    // refusal is value-free.
    let session = resume(service, record, &selected.target, &mut environment)
        .map_err(ValueFree::value_free)?;
    let done = reply::completed(session.state().map_err(ValueFree::value_free)?)?;
    let runner = CallbackRunner {
        socket: &service.settings.hook_runner_socket,
        token: request.hook_token.as_deref(),
    };
    ended.check()?;
    let (merged, report) = session
        .apply(&done, false, &runner, None)
        .map_err(ValueFree::value_free)?;
    Ok(reply::merged(merged, report))
}

fn environment<'a>(
    service: &'a Service,
    config: &'a toha::config::Config,
    registry: &'a toha::registry::Registry,
    source: &'a mut ProcessEnvironment,
) -> Environment<'a, ProcessEnvironment> {
    Environment {
        config,
        registry,
        cwd: &service.host.cwd,
        now: host::now(),
        host: host::host_facts(),
        is_admin: host::is_admin(),
        source,
    }
}

fn resume(
    service: &Service,
    record: StagedRecord,
    target: &CanonicalTarget,
    environment: &mut Environment<'_, ProcessEnvironment>,
) -> Result<UpdateSession, toha::updates::SessionError> {
    UpdateSession::resume(
        record,
        target.clone(),
        &service.host.paths,
        true,
        environment,
    )
}
