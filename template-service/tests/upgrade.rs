//! Upgrades through the Unix socket, against Toha and two real template versions.
mod common;
use common::*;
use serde_json::{Value, json};

fn head(folder: &std::path::Path) -> (String, String) {
    (
        git(folder, &["rev-parse", "HEAD"]),
        git(folder, &["status", "--porcelain"]),
    )
}

#[tokio::test(flavor = "multi_thread")]
async fn an_upgrade_asks_only_the_new_question_and_keeps_local_edits() {
    let world = World::new();
    let service = Running::start(&world).await;
    let folder = create(&world, &service, "alpha", "sample-v1").await;
    let local = read(&folder, "local.txt").replace("third: stable", "third: operator");
    write(&folder, "local.txt", local);
    write(
        &folder,
        "catalog.json",
        json!({"$schema": CATALOG, "title": "second"}).to_string(),
    );
    commit_all(&folder, "operator edits");

    let selector = world.select("alpha", "sample-v2");
    let start = service.post("/v1/upgrades", &selector).await;
    assert_eq!(start.status, 200, "{}", start.json);
    assert_eq!(start.json["state"], "questions");
    assert_eq!(
        questions(&start),
        ["extra"],
        "recorded answers were asked again"
    );
    assert_eq!(
        start.json["document"]["schema"]["required"],
        json!(["extra"])
    );
    assert_eq!(
        start.json["document"]["context"]["commit"],
        world.v2.as_str()
    );
    let admitted = &start.record()["submissions"][0]["catalog"];
    assert_eq!(
        admitted["title"], "second",
        "the fresh document was not admitted"
    );

    // A later document change does not reach this session's admitted document.
    write(
        &folder,
        "catalog.json",
        json!({"$schema": CATALOG, "title": "third"}).to_string(),
    );
    commit_all(&folder, "later document");

    let done = service
        .post(
            "/v1/upgrades/answers",
            &with(
                selector.clone(),
                json!({"session": start.json["session"],
            "submission": submission(&start, json!({"extra": "added"}))}),
            ),
        )
        .await;
    assert_eq!(done.json["state"], "completed", "{}", done.json);
    let again = service
        .post(
            "/v1/upgrades/answers",
            &with(
                selector.clone(),
                json!({"session": done.json["session"],
            "submission": submission(&start, json!({}))}),
            ),
        )
        .await;
    assert_eq!((again.status, again.kind()), (409, "interview-complete"));

    let applied = service
        .post(
            "/v1/upgrades/apply",
            &with(selector, json!({"session": done.json["session"]})),
        )
        .await;
    assert_eq!(applied.status, 200, "{}", applied.json);
    assert_eq!(applied.json["outcome"], "written");
    assert_eq!(applied.json["recordPath"], ".toha.json");
    assert_eq!(applied.json["conflicts"], json!([]));
    assert_eq!(
        applied.json["hooks"],
        json!([{"id": null, "exitCode": 0, "success": true}])
    );
    let files = applied.json["files"].as_array().unwrap();
    assert!(
        files.contains(&json!({"path": "result.txt", "action": "merged"})),
        "{files:?}"
    );
    assert!(
        files.contains(&json!({"path": "local.txt", "action": "merged"})),
        "{files:?}"
    );

    let local = read(&folder, "local.txt");
    assert!(
        local.contains("third: operator"),
        "local edit lost: {local}"
    );
    assert!(
        local.contains("fifth: new"),
        "template change missing: {local}"
    );
    let result = read(&folder, "result.txt");
    assert!(
        result.contains("title: second\n"),
        "admitted document not kept: {result}"
    );
    assert!(result.contains("extra: added\n"), "{result}");
    assert!(
        result.contains(&format!("host: {}\n", hostname())),
        "{result}"
    );
    let application = application(&folder);
    assert_eq!(application["commit"], world.v2.as_str());
    assert_eq!(application["answers"]["extra"], "added");
    assert_eq!(application["answers"]["label"], "first");
    assert!(
        application["answers"]
            .as_object()
            .unwrap()
            .contains_key("note")
            && application["answers"]["note"] == Value::Null,
        "the optional null was not replayed: {application}"
    );
    assert_eq!(application["answers"]["catalog"]["title"], "second");
    // The upgrade's hook ran against Toha's candidate, a temporary folder
    // removed after the merge, and never against the workspace folder.
    let target = std::path::PathBuf::from(
        world.hooks.calls().last().unwrap()["target"]
            .as_str()
            .unwrap(),
    );
    assert!(
        !target.starts_with(folder.canonicalize().unwrap()) && !target.exists(),
        "upgrade hook target {}",
        target.display()
    );
    service.stop().await;
}

#[tokio::test(flavor = "multi_thread")]
async fn a_reanswered_upgrade_asks_every_question_with_the_recorded_answers_as_defaults() {
    let world = World::new();
    let service = Running::start(&world).await;
    let folder = create(&world, &service, "alpha", "sample-v1").await;

    // A create start takes no reanswer member.
    let create = service
        .post(
            "/v1/interviews",
            &with(world.select("beta", "sample-v1"), json!({"reanswer": true})),
        )
        .await;
    assert_eq!((create.status, create.kind()), (400, "malformed-request"));

    let selector = world.select("alpha", "sample-v2");
    let start = service
        .post(
            "/v1/upgrades",
            &with(selector.clone(), json!({"reanswer": true})),
        )
        .await;
    assert_eq!(start.status, 200, "{}", start.json);
    assert_eq!(start.json["state"], "questions");
    // The catalog document is read from its input file in the workspace.
    assert_eq!(
        questions(&start),
        ["extra", "label", "note"],
        "a recorded answer was not asked again"
    );
    let properties = &start.json["document"]["schema"]["properties"];
    assert_eq!(properties["label"]["default"], "first", "{properties}");

    // Every later request rebuilds the session from its sealed record, which
    // keeps the re-answer and its defaults: the left-out label keeps its
    // recorded answer, the note takes the new one.
    let done = service
        .post(
            "/v1/upgrades/answers",
            &with(
                selector.clone(),
                json!({"session": start.json["session"],
            "submission": submission(&start, json!({"extra": "added", "note": "changed"}))}),
            ),
        )
        .await;
    assert_eq!(done.json["state"], "completed", "{}", done.json);
    let applied = service
        .post(
            "/v1/upgrades/apply",
            &with(selector, json!({"session": done.json["session"]})),
        )
        .await;
    assert_eq!(applied.status, 200, "{}", applied.json);
    assert_eq!(applied.json["outcome"], "written");
    let application = application(&folder);
    assert_eq!(application["commit"], world.v2.as_str());
    assert_eq!(application["answers"]["label"], "first");
    assert_eq!(application["answers"]["note"], "changed");
    assert_eq!(application["answers"]["extra"], "added");
    let result = read(&folder, "result.txt");
    assert!(result.contains("label: first\n"), "{result}");
    assert!(result.contains("note: changed\n"), "{result}");
    service.stop().await;
}

#[tokio::test(flavor = "multi_thread")]
async fn a_recorded_answer_the_new_version_rejects_is_asked_with_its_error_and_nothing_is_written()
{
    let world = World::new();
    let service = Running::start(&world).await;
    let folder = create(&world, &service, "alpha", "sample-v1").await;
    let before = head(&folder);
    let selector = world.select("alpha", "sample-v3");

    let start = service.post("/v1/upgrades", &selector).await;
    assert_eq!(start.json["state"], "questions", "{}", start.json);
    assert_eq!(questions(&start), ["label"]);
    assert!(
        start.json["document"]["errors"]["label"].is_array(),
        "{}",
        start.json
    );
    assert_eq!(
        head(&folder),
        before,
        "upgrade start wrote into the workspace"
    );

    let rejected = service
        .post(
            "/v1/upgrades/answers",
            &with(
                selector.clone(),
                json!({"session": start.json["session"],
            "submission": submission(&start, json!({"label": "still-letters"}))}),
            ),
        )
        .await;
    assert_eq!(rejected.json["state"], "questions");
    assert!(rejected.json["document"]["errors"]["label"].is_array());
    assert_eq!(
        rejected.session_bytes(),
        start.session_bytes(),
        "rejected batch changed the session"
    );
    let rebuilt = service
        .post(
            "/v1/upgrades/apply",
            &with(
                selector.clone(),
                json!({"session": rejected.json["session"]}),
            ),
        )
        .await;
    assert_eq!(
        (rebuilt.status, rebuilt.kind()),
        (409, "interview-not-complete")
    );
    assert_eq!(head(&folder), before);

    let done = service
        .post(
            "/v1/upgrades/answers",
            &with(
                selector.clone(),
                json!({"session": rejected.json["session"],
            "submission": submission(&start, json!({"label": "123"}))}),
            ),
        )
        .await;
    assert_eq!(done.json["state"], "completed", "{}", done.json);
    let applied = service
        .post(
            "/v1/upgrades/apply",
            &with(selector, json!({"session": done.json["session"]})),
        )
        .await;
    assert_eq!(applied.json["outcome"], "written", "{}", applied.json);
    assert_eq!(application(&folder)["answers"]["label"], "123");
    service.stop().await;
}

#[tokio::test(flavor = "multi_thread")]
async fn a_stale_application_or_dirty_workspace_is_refused() {
    let world = World::new();
    let service = Running::start(&world).await;
    let folder = create(&world, &service, "alpha", "sample-v1").await;
    let selector = world.select("alpha", "sample-v2");
    let first = service.post("/v1/upgrades", &selector).await;
    let second = service.post("/v1/upgrades", &selector).await;
    let done = service
        .post(
            "/v1/upgrades/answers",
            &with(
                selector.clone(),
                json!({"session": second.json["session"],
            "submission": submission(&second, json!({"extra": "one"}))}),
            ),
        )
        .await;
    let applied = service
        .post(
            "/v1/upgrades/apply",
            &with(selector.clone(), json!({"session": done.json["session"]})),
        )
        .await;
    assert_eq!(applied.json["outcome"], "written");
    commit_all(&folder, "upgraded");
    let before = head(&folder);

    let stale = service
        .post(
            "/v1/upgrades/answers",
            &with(
                selector.clone(),
                json!({"session": first.json["session"],
            "submission": submission(&first, json!({"extra": "two"}))}),
            ),
        )
        .await;
    assert_eq!(
        (stale.status, stale.kind()),
        (409, "stale-application"),
        "{}",
        stale.json
    );
    assert_eq!(head(&folder), before);

    let third = service
        .post("/v1/upgrades", &world.select("alpha", "sample-v1"))
        .await;
    assert_eq!(third.json["state"], "completed", "{}", third.json);
    write(&folder, "result.txt", "uncommitted\n");
    let dirty = service.post("/v1/upgrades", &selector).await;
    assert_eq!((dirty.status, dirty.kind()), (409, "dirty-target"));
    let resumed = service
        .post(
            "/v1/upgrades/apply",
            &with(
                world.select("alpha", "sample-v1"),
                json!({"session": third.json["session"]}),
            ),
        )
        .await;
    assert_eq!((resumed.status, resumed.kind()), (409, "dirty-target"));
    assert_eq!(read(&folder, "result.txt"), "uncommitted\n");
    service.stop().await;
}

#[tokio::test(flavor = "multi_thread")]
async fn an_invalid_document_file_refuses_the_upgrade_without_writes() {
    let world = World::new();
    let service = Running::start(&world).await;
    let folder = create(&world, &service, "alpha", "sample-v1").await;
    write(
        &folder,
        "catalog.json",
        json!({"$schema": CATALOG, "title": 42}).to_string(),
    );
    commit_all(&folder, "invalid document");
    let before = head(&folder);
    let refused = service
        .post("/v1/upgrades", &world.select("alpha", "sample-v2"))
        .await;
    assert_eq!(
        (refused.status, refused.kind()),
        (422, "document-invalid"),
        "{}",
        refused.json
    );
    assert_eq!(head(&folder), before);
    service.stop().await;
}

#[tokio::test(flavor = "multi_thread")]
async fn an_upgrade_needs_an_existing_workspace_of_the_same_template() {
    let world = World::new();
    let service = Running::start(&world).await;
    let missing = service
        .post("/v1/upgrades", &world.select("alpha", "sample-v2"))
        .await;
    assert_eq!(
        (missing.status, missing.kind()),
        (404, "workspace-not-found")
    );
    let folder = create(&world, &service, "alpha", "sample-v1").await;
    let before = head(&folder);
    let other = service
        .post("/v1/upgrades", &world.select("alpha", "flows"))
        .await;
    assert_eq!(
        (other.status, other.kind()),
        (422, "update-refused"),
        "{}",
        other.json
    );
    assert_eq!(head(&folder), before);
    service.stop().await;
}

/// Measured limit, not a contract: Toha reads a workspace document file itself
/// at upgrade start, so the service cannot refuse a number in it that Toha's
/// number model changes. This test fails when Toha starts keeping it exactly.
#[tokio::test(flavor = "multi_thread")]
async fn toha_converts_a_large_number_in_a_workspace_document_file() {
    let world = World::new();
    let service = Running::start(&world).await;
    let folder = create(&world, &service, "alpha", "sample-v1").await;
    write(
        &folder,
        "catalog.json",
        format!(
            r#"{{"$schema":"{CATALOG}","title":"second","size":123456789012345678901234567890}}"#
        ),
    );
    commit_all(&folder, "large number");
    let start = service
        .post("/v1/upgrades", &world.select("alpha", "sample-v2"))
        .await;
    assert_eq!(start.json["state"], "questions", "{}", start.json);
    let text = String::from_utf8(start.session_bytes()).unwrap();
    assert!(text.contains("\"size\":1.2345678901234568e+29"), "{text}");
    service.stop().await;
}

#[tokio::test(flavor = "multi_thread")]
async fn an_overlapping_local_edit_is_reported_as_conflicted() {
    let world = World::new();
    let service = Running::start(&world).await;
    let folder = create(&world, &service, "alpha", "sample-v1").await;
    let local = read(&folder, "local.txt").replace("fifth: original", "fifth: operator");
    write(&folder, "local.txt", local);
    commit_all(&folder, "overlapping edit");
    let selector = world.select("alpha", "sample-v2");
    let start = service.post("/v1/upgrades", &selector).await;
    let done = service
        .post(
            "/v1/upgrades/answers",
            &with(
                selector.clone(),
                json!({"session": start.json["session"],
                "submission": submission(&start, json!({"extra": "added"}))}),
            ),
        )
        .await;
    let applied = service
        .post(
            "/v1/upgrades/apply",
            &with(selector, json!({"session": done.json["session"]})),
        )
        .await;
    assert_eq!(applied.status, 200, "{}", applied.json);
    assert_eq!(applied.json["outcome"], "conflicted");
    assert_eq!(applied.json["conflicts"], json!(["local.txt"]));
    assert!(
        applied.json["files"]
            .as_array()
            .unwrap()
            .contains(&json!({"path": "local.txt", "action": "conflicted"}))
    );
    assert_eq!(applied.json["recordPath"], ".toha.json");
    assert!(read(&folder, "local.txt").contains("<<<<<<<"));
    service.stop().await;
}

#[tokio::test(flavor = "multi_thread")]
async fn an_upgrade_to_the_recorded_version_is_already_current() {
    let world = World::new();
    let service = Running::start(&world).await;
    let folder = create(&world, &service, "alpha", "sample-v1").await;
    let before = head(&folder);
    let selector = world.select("alpha", "sample-v1");
    let start = service.post("/v1/upgrades", &selector).await;
    assert_eq!(start.json["state"], "completed", "{}", start.json);
    assert_eq!(start.json["document"], Value::Null);
    let applied = service
        .post(
            "/v1/upgrades/apply",
            &with(selector, json!({"session": start.json["session"]})),
        )
        .await;
    assert_eq!(
        applied.json["outcome"], "already-current",
        "{}",
        applied.json
    );
    assert_eq!(applied.json["recordPath"], Value::Null);
    assert_eq!(head(&folder), before);
    service.stop().await;
}

/// A workspace's answers change without another template version: a reanswered
/// upgrade to the recorded one writes what the new answers change, keeps a local
/// edit, and records the answers.
#[tokio::test(flavor = "multi_thread")]
async fn a_reanswered_upgrade_to_the_recorded_version_applies_the_new_answers() {
    let world = World::new();
    let service = Running::start(&world).await;
    let folder = create(&world, &service, "alpha", "sample-v1").await;
    let local = read(&folder, "local.txt").replace("fifth: original", "fifth: operator");
    write(&folder, "local.txt", local);
    commit_all(&folder, "local edit");
    let selector = world.select("alpha", "sample-v1");
    let start = service
        .post(
            "/v1/upgrades",
            &with(selector.clone(), json!({"reanswer": true})),
        )
        .await;
    assert_eq!(start.json["state"], "questions", "{}", start.json);
    let done = service
        .post(
            "/v1/upgrades/answers",
            &with(
                selector.clone(),
                json!({"session": start.json["session"],
                "submission": submission(&start, json!({"label": "changed"}))}),
            ),
        )
        .await;
    assert_eq!(done.json["state"], "completed", "{}", done.json);
    let applied = service
        .post(
            "/v1/upgrades/apply",
            &with(selector, json!({"session": done.json["session"]})),
        )
        .await;
    assert_eq!(applied.json["outcome"], "written", "{}", applied.json);
    assert_eq!(applied.json["recordPath"], ".toha.json");
    let record: Value = serde_json::from_str(&read(&folder, ".toha.json")).unwrap();
    assert!(record.to_string().contains("changed"), "{record}");
    assert!(record.to_string().contains(&world.v1), "{record}");
    assert!(read(&folder, "local.txt").contains("fifth: operator"));
    service.stop().await;
}

#[tokio::test(flavor = "multi_thread")]
async fn declared_versions_control_downgrades_and_round_trip_through_line_two() {
    const SCHEMA: &str = "https://wyrd.foo/toha/schemas/applied-record/2";
    let source = tempfile::tempdir().unwrap();
    let repo = source.path();
    git(repo, &["init", "-q", "-b", "main"]);
    let base =
        "name: versioned\ninterview:\n  - {id: label, type: text, prompt: Label, required: true}\n";
    write(
        repo,
        "template/out.txt",
        "{{ toha_template_version }}: {{ label }}\n",
    );
    write(repo, "template.yml", format!("{base}version: 1.0.0\n"));
    commit_all(repo, "initial version");
    git(repo, &["tag", "v1"]);
    write(repo, "template.yml", base);
    commit_all(repo, "undeclared version");
    git(repo, &["tag", "unversioned"]);
    write(repo, "template.yml", format!("{base}version: 0.9.0\n"));
    commit_all(repo, "older declaration on a higher tag");
    git(repo, &["tag", "v3"]);
    write(repo, "template.yml", format!("{base}version: 2.0.0\n"));
    write(
        repo,
        "template/out.txt",
        "{{ toha_template_version }}: {{ toha_previous.answers.label }}\n",
    );
    let upgraded_commit = commit_all(repo, "new version");
    git(repo, &["tag", "v2"]);
    let address = |tag| format!("{}@{tag}", served(repo));
    let world = World::with_templates(&[
        ("initial", &address("v1")),
        ("older", &address("v3")),
        ("undeclared", &address("unversioned")),
        ("newer", &address("v2")),
    ]);
    let service = Running::start(&world).await;
    let selector = world.select("alpha", "initial");
    let start = service.post("/v1/interviews", &selector).await;
    assert_eq!(start.json["state"], "questions", "{}", start.json);
    let done = service
        .post(
            "/v1/interviews/answers",
            &with(
                selector.clone(),
                json!({"session": start.json["session"],
                    "submission": submission(&start, json!({"label": "remembered"}))}),
            ),
        )
        .await;
    assert_eq!(done.json["state"], "completed", "{}", done.json);
    let folder = world.initialize("alpha");
    let generated = service
        .post(
            "/v1/workspaces/generate",
            &with(selector, json!({"session": done.json["session"]})),
        )
        .await;
    assert_eq!(generated.json["outcome"], "written", "{}", generated.json);
    commit_all(&folder, "generated");
    let record = || serde_json::from_str::<Value>(&read(&folder, ".toha.json")).unwrap();
    let initial = record();
    assert_eq!(initial["$schema"], SCHEMA);
    assert_eq!(initial["applications"][0]["template_version"], "1.0.0");
    assert_eq!(initial["applications"][0]["render_inputs"]["projection"], 2);
    assert_eq!(read(&folder, "out.txt").trim_end(), "1.0.0: remembered");

    for id in ["initial", "undeclared"] {
        let start = service
            .post("/v1/upgrades", &world.select("alpha", id))
            .await;
        assert_eq!(start.json["state"], "completed", "{id}: {}", start.json);
    }
    let before = head(&folder);
    let refused = service
        .post("/v1/upgrades", &world.select("alpha", "older"))
        .await;
    assert_eq!(
        (refused.status, refused.kind()),
        (422, "template-version-downgrade")
    );
    let reason = refused.json["error"]["message"].as_str().unwrap();
    assert!(
        reason.contains("recorded template version 1.0.0"),
        "{reason}"
    );
    assert!(reason.contains("declared version 0.9.0"), "{reason}");
    assert_eq!(head(&folder), before);

    let selector = world.select("alpha", "newer");
    let start = service.post("/v1/upgrades", &selector).await;
    assert_eq!(start.json["state"], "completed", "{}", start.json);
    let applied = service
        .post(
            "/v1/upgrades/apply",
            &with(selector, json!({"session": start.json["session"]})),
        )
        .await;
    assert_eq!(applied.json["outcome"], "written", "{}", applied.json);
    assert_eq!(read(&folder, "out.txt").trim_end(), "2.0.0: remembered");
    let upgraded = record();
    assert_eq!(upgraded["$schema"], SCHEMA);
    let app = &upgraded["applications"][0];
    assert_eq!(app["template_version"], "2.0.0");
    assert_eq!(app["commit"], upgraded_commit);
    assert_eq!(
        app["render_inputs"]["previous"]["answers"]["label"],
        "remembered"
    );
    service.stop().await;
}

#[tokio::test(flavor = "multi_thread")]
async fn git_user_name_warnings_reach_create_and_upgrade_interviews() {
    let source = tempfile::tempdir().unwrap();
    let repo = source.path();
    git(repo, &["init", "-q", "-b", "main"]);
    write(
        repo,
        "template.yml",
        "name: remote\ninterview:\n  - {id: repository, type: git, prompt: Repository, required: true}\n",
    );
    write(repo, "template/out.txt", "initial\n");
    commit_all(repo, "initial");
    git(repo, &["tag", "v1"]);
    write(repo, "template/out.txt", "updated\n");
    commit_all(repo, "updated");
    git(repo, &["tag", "v2"]);
    let world = World::with_templates(&[
        ("initial", &format!("{}@v1", served(repo))),
        ("newer", &format!("{}@v2", served(repo))),
    ]);
    let service = Running::start(&world).await;
    let selector = world.select("alpha", "initial");
    let start = service.post("/v1/interviews", &selector).await;
    assert_eq!(questions(&start), ["repository"]);
    let done = service
        .post(
            "/v1/interviews/answers",
            &with(
                selector.clone(),
                json!({"session": start.json["session"], "submission": submission(
                    &start, json!({"repository": "https://sample-user@example.invalid/repo.git"})
                )}),
            ),
        )
        .await;
    assert_eq!(done.json["state"], "completed", "{}", done.json);
    let warnings = done.json["warnings"].as_array().unwrap();
    assert_eq!(warnings.len(), 1, "{warnings:?}");
    let warning = warnings[0].as_str().unwrap();
    assert!(warning.starts_with("warning: the git URL for \"repository\" includes a user name"));
    assert!(!warning.contains("sample-user"));
    assert!(!warning.contains("example.invalid"));

    let folder = world.initialize("alpha");
    let generated = service
        .post(
            "/v1/workspaces/generate",
            &with(selector, json!({"session": done.json["session"]})),
        )
        .await;
    assert_eq!(generated.json["outcome"], "written", "{}", generated.json);
    assert_eq!(generated.json["messages"], json!([warning]));
    commit_all(&folder, "generated");

    let selector = world.select("alpha", "newer");
    let start = service.post("/v1/upgrades", &selector).await;
    assert_eq!(start.json["state"], "completed", "{}", start.json);
    assert_eq!(start.json["warnings"], json!([warning]));
    let applied = service
        .post(
            "/v1/upgrades/apply",
            &with(selector, json!({"session": start.json["session"]})),
        )
        .await;
    assert_eq!(applied.json["outcome"], "written", "{}", applied.json);
    assert_eq!(applied.json["messages"], json!([warning]));
    service.stop().await;
}

/// A template of two batches, the second asked after the first's answer; its
/// second version adds an option to the first batch's multiselect.
fn tiered_world() -> World {
    let holder = tempfile::tempdir().unwrap().keep();
    let source = holder.join("tiered");
    let version = |options: &str| {
        format!(
            "name: tiered\ninterview:\n  - {{id: tools, type: multiselect, prompt: Tools, options: [{options}], required: true}}\n  - {{id: detail, type: text, prompt: Detail, required: true, default: fallback, when: \"'a' in tools\"}}\n"
        )
    };
    write(&source, "template.yml", version("a, b"));
    write(
        &source,
        "template/out.txt",
        "tools: {{ tools | join(',') }}\ndetail: {{ detail }}\n",
    );
    git(&source, &["init", "-q", "-b", "main"]);
    commit_all(&source, "v1");
    git(&source, &["tag", "v1"]);
    write(&source, "template.yml", version("a, b, c"));
    commit_all(&source, "v2");
    git(&source, &["tag", "v2"]);
    let address = |tag: &str| format!("{}@{tag}", served(&source));
    World::with_templates(&[("tiered-v1", &address("v1")), ("tiered-v2", &address("v2"))])
}

#[tokio::test(flavor = "multi_thread")]
async fn a_batch_accepted_as_shown_moves_on_in_a_create_and_a_reanswered_upgrade() {
    let world = tiered_world();
    let service = Running::start(&world).await;
    let selector = world.select("alpha", "tiered-v1");
    let mut reply = service.post("/v1/interviews", &selector).await;
    // The second batch is accepted with its template default.
    for answers in [json!({"tools": ["a"]}), json!({})] {
        assert_eq!(reply.json["state"], "questions", "{}", reply.json);
        reply = service
            .post(
                "/v1/interviews/answers",
                &with(
                    selector.clone(),
                    json!({"session": reply.json["session"], "submission": submission(&reply, answers)}),
                ),
            )
            .await;
    }
    assert_eq!(reply.json["state"], "completed", "{}", reply.json);
    let folder = world.initialize("alpha");
    let generated = service
        .post(
            "/v1/workspaces/generate",
            &with(selector, json!({"session": reply.json["session"]})),
        )
        .await;
    assert_eq!(generated.status, 200, "{}", generated.json);
    commit_all(&folder, "generated");

    let selector = world.select("alpha", "tiered-v2");
    let mut reply = service
        .post(
            "/v1/upgrades",
            &with(selector.clone(), json!({"reanswer": true})),
        )
        .await;
    // The first batch takes the new option; the second is left as it was.
    let mut asked = Vec::new();
    for answers in [json!({"tools": ["a", "c"]}), json!({})] {
        assert_eq!(reply.json["state"], "questions", "{}", reply.json);
        asked.push(questions(&reply));
        reply = service
            .post(
                "/v1/upgrades/answers",
                &with(
                    selector.clone(),
                    json!({"session": reply.json["session"], "submission": submission(&reply, answers)}),
                ),
            )
            .await;
    }
    assert_eq!(asked, [vec!["tools"], vec!["detail"]]);
    assert_eq!(reply.json["state"], "completed", "{}", reply.json);
    let applied = service
        .post(
            "/v1/upgrades/apply",
            &with(selector, json!({"session": reply.json["session"]})),
        )
        .await;
    assert_eq!(applied.status, 200, "{}", applied.json);
    assert_eq!(read(&folder, "out.txt"), "tools: a,c\ndetail: fallback\n");
    service.stop().await;
}

/// A tag that moves after an upgrade start's first resolution, which was
/// checked, and before its second, which Toha's preparation reads, is
/// refused as stale, also with no commit recorded, as for an imported
/// template: content no check saw never reaches the workspace.
#[tokio::test(flavor = "multi_thread")]
async fn a_tag_moved_between_the_upgrade_starts_two_fetches_is_stale() {
    let host = GitHost::anonymous();
    let kit = |tag: &str| format!("{}@{tag}", host.url("example-org/kit.git"));
    let world = World::with_templates(&[("kit-1", &kit("1.0.0")), ("kit-2", &kit("2.0.0"))]);
    host.publish("example-org/kit.git", &world.sample);
    let bare = host.root.join("example-org/kit.git");
    git(&bare, &["tag", "1.0.0", &world.v1]);
    git(&bare, &["tag", "2.0.0", &world.v2]);
    let service = Running::start(&world).await;
    let folder = create(&world, &service, "alpha", "kit-1").await;
    let before = head(&folder);
    let selector = world.select("alpha", "kit-2");
    assert!(selector.get("commit").is_none(), "{selector}");
    let (moved, v3) = (bare.clone(), world.v3.clone());
    host.after_next_fetch(move || {
        git(&moved, &["tag", "-f", "2.0.0", &v3]);
    });
    let reply = service.post("/v1/upgrades", &selector).await;
    assert_eq!(
        (reply.status, reply.kind()),
        (422, "template-stale-revision"),
        "{}",
        reply.json
    );
    assert_eq!(head(&folder), before);
    service.stop().await;
}
