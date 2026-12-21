use super::*;
use crate::git::tests::{Scratch, write_program};
use image::{Rgba, RgbaImage};
use serde_json::{Value, json};
use std::fs;

fn fixture(s: &Scratch) -> (Source, Value) {
    let repo = s.dir.join("project");
    let fork = s.dir.join("workspace");
    let task = fork.join(".coop/task-executions/generation/assignment/tasks/99_done/one");
    let images = task.join("screenshots/login");
    fs::create_dir_all(&images).unwrap();
    for (file, color) in [("before", 0), ("v2", 10), ("v10", 200)] {
        RgbaImage::from_pixel(12, 6, Rgba([color, 70, 40, 255u8])).save(images.join(format!("{file}.png"))).unwrap();
    }
    std::os::unix::fs::symlink(images.join("v2.png"), images.join("outside.png")).unwrap();
    s.ok(&s.dir, &["init", "-q", "project"]);
    s.ok(&s.dir, &["init", "-q", "workspace"]);
    s.ok(&s.dir, &["init", "-q", "--bare", "remote.git"]);
    s.ok(&repo, &["commit", "--allow-empty", "-qm", "base"]);
    s.ok(&repo, &["push", "../remote.git", "HEAD:refs/heads/main"]);
    s.ok(&repo, &["remote", "add", "origin", "git@github.com:example/product.git"]);
    s.ok(&repo, &["switch", "-qc", "review/fix-login"]);
    fs::write(repo.join("login"), "fixed").unwrap();
    s.ok(&repo, &["add", "login"]);
    s.ok(&repo, &["commit", "-qm", "Fix login", "-m", "Coop-Task: one\nCoop-Task: one"]);
    let head = s.ok(&repo, &["rev-parse", "HEAD"]);
    s.ok(&repo, &["switch", "-q", "main"]);
    let source = Source {
        tracked: None,
        project: "project".into(),
        dir: repo.to_str().unwrap().into(),
        workspace: fork.to_str().unwrap().into(),
        fork: "fix-login".into(),
        head: head.clone(),
        base: "main".into(),
        isolated: false,
        done: 2,
    };
    let doc = json!({"fork":"fix-login", "into":"main", "isolated":false, "uncommitted":false,
        "commits":[{"id":head,"subject":"Fix login"}],
        "tasks":[{"task_id":"one","title":"Sign in with email", "dir":task,
            "completed":["Keep users signed in", "Test </details> @people ![leak](https://example.com)"],
            "screenshots":["login/before.png","login/v2.png","login/v10.png","login/outside.png","../state.md"]},
            {"task_id":"two","title":"Fix navigation","dir":fork.join("other")}],
        "notes":[{"notes":"private diagnostic"}]});
    (source, doc)
}

fn make(s: &Scratch) -> Draft {
    let (source, doc) = fixture(s);
    let review = validate_review(&source, &serde_json::to_vec(&doc).unwrap()).unwrap();
    Draft::from_review(source, review, s.dir.join("fake-gh")).unwrap()
}

#[test]
fn complete_task_sections_use_only_latest_safe_images() {
    let s = Scratch::new("pr-sections");
    let draft = make(&s);
    assert_eq!(draft.gallery.count, 3);
    assert_eq!(draft.gallery.skipped, 2);
    let body = draft.body("Keep sessions active.\n\n</details> @people ![track](./file)", true).unwrap();
    assert!(body.starts_with("Keep sessions active.\n\n&lt;/details&gt;"));
    assert!(!body.contains("![track]"));
    assert!(!body.contains("Task &#183;"));
    assert!(body.contains("- [x] Keep users signed in"));
    let request = draft.summary_input("codex");
    assert_eq!(request["pr"]["commits"][0], "Fix login");
    assert_eq!(request["pr"]["tasks"][0]["title"], "Sign in with email");
    assert!(!request.to_string().contains("screenshots") && !request.to_string().contains(&draft.source.workspace));
    assert!(draft.body(&"x".repeat(65536), true).is_err());
    assert!(!body.contains("<details>") && !body.contains("<summary>"));
    assert!(body.contains("### Sign in with email\n\n- [x] Keep users signed in"));
    assert!(body.contains("### Fix navigation"));
    assert_eq!(body.matches(&format!("/commit/{}", draft.source.head)).count(), 1);
    assert_eq!(body.matches("![").count(), 3);
    assert!(body.contains("Fix navigation") && body.contains("Keep users signed in"));
    assert!(body.contains("![Comparison](") && body.contains("| Before | After |") && body.contains(draft.evidence.as_ref().unwrap()));
    assert!(
        !body.contains("private diagnostic") && !body.contains("@people") && !body.contains("![leak]") && !body.contains(&draft.source.dir)
    );
    assert!(!draft.body("", false).unwrap().contains("?raw=true"));
    let pictures = &draft.gallery.tasks[0][0].pictures;
    assert_eq!(pictures[0].stage.as_deref(), Some("Before"));
    assert_eq!(pictures[1].stage.as_deref(), Some("After, 10th version"));
    assert!(pictures[..2].iter().all(|p| p.thumbnail.as_ref().is_some_and(|f| f.is_file())));
    assert!(pictures[2].thumbnail.is_none());
    let after = image::open(&pictures[1].path).unwrap().into_rgba8();
    assert_eq!(after.get_pixel(0, 0)[0], 200);
    let diff = image::open(&pictures[2].path).unwrap().into_rgba8();
    assert_eq!(diff.dimensions(), (36, 6));
    assert_eq!(diff.get_pixel(5, 3)[0], 0);
    assert_eq!(diff.get_pixel(29, 3)[0], 200);
}

#[test]
fn a_demo_draft_is_built_in_memory_and_names_no_folder() {
    let source = Source {
        tracked: None,
        project: "atlas-api".into(),
        dir: "/nowhere/atlas-api".into(),
        workspace: "/nowhere/quota".into(),
        fork: "quota".into(),
        head: "a".repeat(40),
        base: "main".into(),
        isolated: false,
        done: 2,
    };
    let commits = [("a".repeat(40), "Return 429".to_string()), ("b".repeat(40), "Cover it".to_string()), ("c".repeat(40), "Document it".to_string())];
    let tasks: [(&str, &[&str]); 2] = [("Return 429 over quota", &["Map the error"]), ("Cover the error path", &[])];
    let draft = Draft::demo(source.clone(), "acme/atlas-api", &commits, &tasks, None, 0);
    assert_eq!(draft.branch, "coop/quota-aaaaaaaaaaaa");
    assert!(draft.edit_body && draft.existing.is_none() && draft.outgoing.is_empty());
    assert_eq!(draft.title, "Return 429 over quota and 1 more");
    // Commits belong to the tasks in turn, and each task has its (empty) list of pictures.
    assert_eq!(draft.commits_for(&draft.tasks()[0]), [commits[0].0.clone(), commits[2].0.clone()]);
    assert_eq!(draft.gallery.tasks.len(), 2);
    assert!(draft.view.dir.starts_with("/dev/null"));
    let merged = Draft::demo(source.clone(), "acme/atlas-api", &commits, &tasks, Some((7, "Return 429", PrState::Merged)), 0);
    assert!(!merged.edit_body && merged.existing.as_ref().is_some_and(|pr| pr.number == 7));
    let push = Draft::demo(source, "acme/atlas-api", &commits, &[], Some((7, "Return 429", PrState::Open)), 2);
    assert!(!push.edit_body && push.outgoing == [commits[0].0.clone(), commits[1].0.clone()] && push.title == "Return 429");
    let pr = Incoming::demo(&push, 7, "Return 429", PrState::Merged, &"b".repeat(40), &"b".repeat(40));
    assert!(pr.merged_at_tip() && pr.link.url() == "https://github.com/acme/atlas-api/pull/7");
}

#[test]
fn summary_without_task_records_keeps_the_commit_list() {
    let s = Scratch::new("pr-commits-only");
    let (mut source, mut doc) = fixture(&s);
    source.done = 0;
    doc["tasks"] = json!([]);
    let review = validate_review(&source, &serde_json::to_vec(&doc).unwrap()).unwrap();
    let draft = Draft::from_review(source, review, s.dir.join("fake-gh")).unwrap();
    assert_eq!(
        draft.body("Sign in with email.", true).unwrap(),
        format!("Sign in with email.\n\n{START}\n## Changes\n\n- Fix login\n{END}")
    );
    assert_eq!(draft.body("", false).unwrap(), format!("{START}\n## Changes\n\n- Fix login\n{END}"));
}

#[test]
fn a_new_draft_is_titled_after_its_first_task_and_counts_the_rest() {
    let s = Scratch::new("pr-default-title");
    let (mut source, doc) = fixture(&s);
    source.done = 0;
    let titled = |count: usize| {
        let mut doc = doc.clone();
        doc["tasks"] = json!((0..count)
            .map(|i| json!({"task_id":format!("t{i}"),"title":format!("Task number {i}"),"dir":s.dir.join(format!("t{i}"))}))
            .collect::<Vec<_>>());
        let review = validate_review(&source, &serde_json::to_vec(&doc).unwrap()).unwrap();
        Draft::from_review(source.clone(), review, s.dir.join("fake-gh")).unwrap().title
    };
    assert_eq!(titled(1), "Task number 0");
    assert_eq!(titled(2), "Task number 0 and 1 more");
    assert_eq!(titled(5), "Task number 0 and 4 more");
    // A long first title is shortened, never its count, and the whole stays within 120 characters.
    let mut long = doc.clone();
    long["tasks"][0]["title"] = json!("word ".repeat(40));
    let review = validate_review(&source, &serde_json::to_vec(&long).unwrap()).unwrap();
    let title = Draft::from_review(source.clone(), review, s.dir.join("fake-gh")).unwrap().title;
    assert!(title.ends_with("… and 1 more") && title.chars().count() <= 120, "{title}");
}

#[test]
fn stale_or_partial_reviews_and_redirected_pushes_are_refused() {
    let s = Scratch::new("pr-stale");
    let (source, doc) = fixture(&s);
    let read = |doc: &Value| validate_review(&source, &serde_json::to_vec(doc).unwrap());
    let mut reviewed = doc.clone();
    reviewed["reviewed"] = json!({"commit":source.head});
    assert!(read(&reviewed).is_ok());
    reviewed["reviewed"]["commit"] = json!("different");
    assert!(matches!(read(&reviewed).err().unwrap().downcast_ref::<PreviewIssue>(), Some(PreviewIssue::Changed(_))));
    reviewed["reviewed"] = json!({"commit":source.head,"unreviewed_fork_commit":"new"});
    assert!(read(&reviewed).is_err());
    for key in ["fork", "into", "uncommitted", "commits", "tasks"] {
        let mut changed = doc.clone();
        changed[key] = match key {
            "uncommitted" => json!(true),
            "commits" | "tasks" => json!([]),
            _ => json!("changed"),
        };
        assert!(read(&changed).is_err(), "{key}");
    }
    s.ok(Path::new(&source.dir), &["remote", "set-url", "--push", "origin", "https://github.com/other/target"]);
    assert!(Draft::from_review(source.clone(), read(&doc).unwrap(), s.dir.join("fake-gh")).is_err());
}

fn closed_pr(draft: &Draft) -> Value {
    json!({"number":32,"title":"Keep the original title","state":"closed","merged":false,"merged_at":null,
        "base":{"ref":"main","sha":draft.parent,"repo":{"full_name":"example/product"}},
        "head":{"sha":draft.source.head,"ref":draft.branch,"repo":{"full_name":"example/product"}}})
}

#[test]
fn finding_a_closed_pr_offers_reopen_without_publishing() {
    let s = Scratch::new("pr-closed");
    let draft = make(&s);
    let remote = s.dir.join("remote.git");
    let pr = closed_pr(&draft);
    let mut other = pr.clone();
    other["base"]["ref"] = json!("other");
    other["state"] = json!("open");
    write_program(
        &draft.gh,
        &format!(
            r#"
test "$1" = api && test "$#" = 4 || exit 1
case "$4" in
  */pulls/32) echo '{pr}';;
  */pulls\?*) echo '[{other},{pr}]';;
  *) exit 1;;
esac"#
        ),
    );
    let err = draft.send("New title", "New summary", true, remote.to_str().unwrap()).unwrap_err();
    assert!(
        matches!(err.downcast::<PreviewIssue>().unwrap(), PreviewIssue::Existing(pr) if pr.state == PrState::Closed && pr.number == 32)
    );
    assert_eq!(s.ok(&remote, &["for-each-ref", "--format=%(refname)"]), "refs/heads/main");
}

#[test]
fn reopen_keeps_the_number_and_recovers_a_lost_reply_without_writing_twice() {
    let s = Scratch::new("pr-reopen");
    let mut draft = make(&s);
    draft.branch = "coop/fix-login-abcdef123456".to_owned();
    let remote = s.dir.join("remote.git");
    let url = remote.to_str().unwrap();
    s.ok(&s.dir.join("project"), &["push", url, &format!("{}:refs/heads/{}", draft.source.head, draft.branch)]);
    let before = s.ok(&remote, &["show-ref"]);
    s.ok(&remote, &["update-ref", "-d", &format!("refs/heads/{}", draft.branch)]);
    let closed = closed_pr(&draft);
    let mut open = closed.clone();
    open["state"] = json!("open");
    let log = s.dir.join("writes");
    write_program(
        &draft.gh,
        &format!(
            r#"
if [ "$*" = "api --hostname github.com repos/example/product/pulls/32" ]; then
    if [ -f '{}' ]; then echo '{open}'; else echo '{closed}'; fi
    exit 0
fi
if [ "$*" = "pr edit --help" ]; then exit 1; fi
echo "$*" >> '{}'
exit 1"#,
            log.display(),
            log.display()
        ),
    );
    sync::remember(&draft, 32).unwrap();
    let draft = Draft::from_review(draft.source, draft.review, draft.gh).unwrap();
    let pr = draft.existing.as_ref().unwrap();
    assert_eq!(draft.gallery.count, 3);
    assert!(draft.image_branch().is_some());
    assert_eq!(draft.branch, "coop/fix-login-abcdef123456");
    assert_eq!(pr.title, "Keep the original title");
    assert!(pr.state == PrState::Closed && !log.exists());
    assert_eq!(s.ok(&remote, &["for-each-ref", "--format=%(refname)"]), "refs/heads/main");
    for _ in 0..2 {
        let result = draft.reopen(pr.number, url).unwrap();
        assert_eq!(result.number, 32);
        assert!(!result.check_images);
    }
    assert_eq!(fs::read_to_string(log).unwrap(), "pr reopen 32 --repo example/product\n");
    assert_eq!(s.ok(&remote, &["show-ref"]), before);
}

#[test]
fn reopen_refreshes_the_reviewed_description_once_and_preserves_manual_markdown() {
    let s = Scratch::new("pr-refresh");
    let prior = make(&s);
    let remote = s.dir.join("remote.git");
    let url = remote.to_str().unwrap();
    s.ok(&s.dir.join("project"), &["push", url, &format!("{}:refs/heads/{}", prior.source.head, prior.branch)]);
    sync::remember(&prior, 32).unwrap();
    let mut closed = closed_pr(&prior);
    let intro = "Keep **this** [guide](./README.md).";
    let footer = "\n\n## Test plan\n\n<details>\n<summary>Manual</summary>\n\nSign in\n</details>";
    closed["body"] = json!(format!(
        "{intro}\n\n## Completed tasks\n\n<details>\n<summary>Earlier</summary>\n\nTask &#183; one\n\n<details>\n<summary>Original screenshots</summary>\n\nold\n</details>\n\n</details>\n\n**Fix navigation**{footer}"
    ));
    let mut open = closed.clone();
    open["state"] = json!("open");
    write_program(
        &prior.gh,
        &format!(
            r#"
case "$*" in
    "pr edit --help") echo "  --attach file";;
    "api --hostname github.com repos/example/product/pulls/32")
        if [ -f edited ]; then cat updated.json
        elif [ -f reopened ]; then printf '%s\n' '{open}'
        else printf '%s\n' '{closed}'; fi;;
    "pr reopen 32 --repo example/product") echo reopen >> reopened;;
    "pr edit 32 --repo example/product --body-file body.md --attach ./0001.png --attach ./0002.png --attach ./0003.png")
        echo edit >> edited; exit 1;;
    *) exit 1;;
esac"#
        ),
    );
    let draft = Draft::from_review(prior.source, prior.review, prior.gh).unwrap();
    let dir = &draft.view.dir;
    assert!(draft.image_branch().is_none());
    assert_eq!(draft.parts(), ("Keep **this** [guide](./README.md).\n\n", footer));
    let pr = draft.existing.as_ref().unwrap();
    let body = draft.body(intro, true).unwrap();
    assert!(body.starts_with(intro) && body.ends_with(footer));
    assert!(body.contains("Sign in with email") && body.contains("![Comparison](./0003.png)") && !body.contains("Earlier"));
    let mut stale = pr.clone();
    stale.body = "Different intro".into();
    assert!(draft.refresh(&stale, intro, true, url).is_err());
    assert!(!dir.join("reopened").exists());
    open["body"] = json!(body.replace("](./000", "](https://github.com/user-attachments/assets/"));
    fs::write(dir.join("updated.json"), open.to_string()).unwrap();
    for _ in 0..2 {
        assert_eq!(draft.refresh(pr, intro, true, url).unwrap().number, 32);
    }
    assert_eq!(fs::read_to_string(dir.join("body.md")).unwrap(), body);
    assert_eq!(fs::read_to_string(dir.join("reopened")).unwrap(), "reopen\n");
    assert_eq!(fs::read_to_string(dir.join("edited")).unwrap(), "edit\n");

    // Reloading after a failed edit can find an open PR. Keep the description
    // preview available, and never mistake old image URLs for a successful edit.
    fs::write(s.dir.join("open.json"), open.to_string()).unwrap();
    write_program(
        &draft.gh,
        &format!(
            r#"
case "$*" in
    "pr edit --help") echo "  --attach file";;
    "api --hostname github.com repos/example/product/pulls/32") cat '{}';;
    *) exit 1;;
esac"#,
            s.dir.join("open.json").display()
        ),
    );
    let resumed = Draft::build(draft.source, Some(draft.review), draft.gh, Some(32)).unwrap();
    let pr = resumed.existing.as_ref().unwrap();
    assert!(resumed.edit_body && pr.state == PrState::Open);
    assert!(resumed.refresh(pr, intro, true, url).is_err());
}

#[test]
fn refreshing_the_generated_block_preserves_unrelated_sections_and_replaces_legacy_commits() {
    let s = Scratch::new("pr-body");
    let mut draft = make(&s);
    let old = draft.body("Intro", true).unwrap();
    draft.existing =
        Some(ExistingPr { number: 32, title: "Login".into(), state: PrState::Closed, body: format!("{old}\n\n## QA\n\nTested") });
    let text = draft.body("New summary", false).unwrap();
    assert!(text.starts_with("New summary") && text.ends_with("## QA\n\nTested"));
    assert_eq!(text.matches("## Completed tasks").count(), 1);
    assert_eq!(draft.previous_images(), 3);
    assert!(!text.contains("!["));
    draft.existing.as_mut().unwrap().body = "Intro\n\n## Changes\n\n- Fix login".into();
    assert_eq!(draft.parts(), ("Intro\n\n", ""));
    let manual = "## Changes\n\n- I wrote this by hand";
    draft.existing.as_mut().unwrap().body = manual.into();
    assert_eq!(draft.parts(), (manual, ""));
}

#[test]
fn extra_commits_update_the_same_pr_only_after_confirmation() {
    for closed in [true, false] {
        let s = Scratch::new("pr-update");
        let prior = make(&s);
        let repo = Path::new(&prior.source.dir);
        let remote = s.dir.join("remote.git");
        let url = remote.to_str().unwrap();
        let head = format!("refs/heads/{}", prior.branch);
        s.ok(repo, &["push", url, &format!("{}:{head}", prior.source.head)]);
        sync::remember(&prior, 32).unwrap();
        let mut pr = closed_pr(&prior);
        let mut source = prior.source.clone();
        let mut review = prior.review;
        s.ok(repo, &["switch", "-q", "review/fix-login"]);
        let mut expected = Vec::new();
        for title in ["Extend login", "Test login"] {
            s.ok(repo, &["commit", "--allow-empty", "-qm", title]);
            source.head = s.ok(repo, &["rev-parse", "HEAD"]);
            expected.push(source.head.clone());
            review.commits.insert(0, Commit { id: source.head.clone(), subject: title.into() });
        }
        s.ok(repo, &["switch", "-q", "main"]);
        let log = s.dir.join("reopen");
        if !closed {
            pr["state"] = json!("open");
        }
        let mut open = pr.clone();
        open["state"] = json!("open");
        let mut pushed = open.clone();
        pushed["head"]["sha"] = json!(source.head);
        write_program(
            &prior.gh,
            &format!(
                r#"
case "$*" in
    "api --hostname github.com repos/example/product/pulls/32")
        if [ -f edited ]; then cat updated.json
        elif [ "$(git --git-dir='{url}' rev-parse '{head}')" = '{}' ]; then
            if [ -f '{log}.seen' ]; then echo '{pushed}'; else touch '{log}.seen'; echo '{open}'; fi
        elif [ -f '{log}' ]; then echo '{open}'
        else echo '{pr}'; fi;;
    "pr reopen 32 --repo example/product")
        test "$(git --git-dir='{url}' rev-parse '{head}')" = '{original}' || exit 1
        if [ ! -f permitted ]; then touch denied; exit 1; fi
        echo reopen >> '{log}';;
    "pr edit 32 --repo example/product --body-file body.md")
        if [ ! -f updated.json ]; then exit 1; fi
        echo edit >> edited;;
    *) exit 1;;
esac"#,
                source.head,
                original = prior.source.head,
                log = log.display()
            ),
        );
        let draft = Draft::from_review(source, review, prior.gh).unwrap();
        assert_eq!(draft.branch, prior.branch);
        assert_eq!(draft.outgoing, expected);
        assert_eq!(draft.existing.as_ref().unwrap().number, 32);
        assert_eq!(draft.gallery.count, if closed { 3 } else { 0 });
        assert_eq!(s.ok(&remote, &["rev-parse", &head]), prior.source.head);
        // The saved PR can still report the old tip when the ref has changed.
        s.ok(&remote, &["update-ref", &head, &draft.parent]);
        assert!(draft.reopen(32, url).is_err());
        assert!(!log.exists());
        assert_eq!(s.ok(&remote, &["rev-parse", &head]), draft.parent);
        s.ok(&remote, &["update-ref", "-d", &head]);
        if closed {
            let preview = draft.existing.as_ref().unwrap();
            // A failed reopen leaves only the previously published commit.
            let error = draft.refresh(preview, "Login updates", false, url).unwrap_err();
            assert!(error.to_string().contains("Branch restored. No new commits were pushed."));
            assert!(draft.view.dir.join("denied").exists());
            assert!(!draft.view.dir.join("edited").exists());
            assert_eq!(s.ok(&remote, &["rev-parse", &head]), prior.source.head);
            fs::write(draft.view.dir.join("permitted"), "").unwrap();
            let body = draft.body("Login updates", false).unwrap();
            assert!(body.contains("## Other changes\n\n- Test login\n- Extend login"));
            // Reopen and the fast-forward succeed, but the description does
            // not. A retry must only finish the missing edit.
            assert!(draft.refresh(preview, "Login updates", false, url).is_err());
            assert_eq!(s.ok(&remote, &["rev-parse", &head]), draft.source.head);
            pushed["body"] = json!(body);
            fs::write(draft.view.dir.join("updated.json"), pushed.to_string()).unwrap();
            for _ in 0..2 {
                assert_eq!(draft.refresh(preview, "Login updates", false, url).unwrap().number, 32);
            }
            assert_eq!(fs::read_to_string(draft.view.dir.join("edited")).unwrap(), "edit\n");
            assert_eq!(fs::read_to_string(draft.view.dir.join("body.md")).unwrap(), body);
        } else {
            assert!(draft.reopen(32, url).is_err());
            assert_eq!(s.ok(&remote, &["for-each-ref", "--format=%(refname)"]), "refs/heads/main");
            s.ok(&remote, &["update-ref", &head, &prior.source.head]);
        }
        for _ in 0..2 {
            assert_eq!(draft.reopen(32, url).unwrap().number, 32);
            assert_eq!(s.ok(&remote, &["rev-parse", &head]), draft.source.head);
        }
        assert_eq!(fs::read_to_string(log).unwrap_or_default(), if closed { "reopen\n" } else { "" });
        assert_eq!(s.ok(&remote, &["rev-parse", "main"]), draft.parent);
        assert_eq!(s.ok(&remote, &["for-each-ref", "--format=%(refname)"]).lines().count(), 2);
    }
}

#[test]
fn reopen_does_not_accept_a_different_pr_after_the_command_succeeds() {
    let s = Scratch::new("pr-reopen-drift");
    let draft = make(&s);
    let remote = s.dir.join("remote.git");
    let url = remote.to_str().unwrap();
    s.ok(&s.dir.join("project"), &["push", url, &format!("{}:refs/heads/{}", draft.source.head, draft.branch)]);
    let closed = closed_pr(&draft);
    let mut other = closed.clone();
    other["state"] = json!("open");
    other["number"] = json!(33);
    write_program(
        &draft.gh,
        &format!(
            r#"
case "$*" in
    "pr reopen 32 --repo example/product") touch reopened;;
    "api --hostname github.com repos/example/product/pulls/32")
        if [ -f reopened ]; then echo '{other}'; else echo '{closed}'; fi;;
    *) exit 1;;
esac"#
        ),
    );
    assert!(matches!(draft.reopen(32, url).unwrap_err().downcast::<PreviewIssue>().unwrap(), PreviewIssue::Changed(_)));
}

#[test]
fn reopen_refuses_a_merged_pr_unknown_status_or_changed_target() {
    let s = Scratch::new("pr-reopen-guard");
    let draft = make(&s);
    let remote = s.dir.join("remote.git");
    let url = remote.to_str().unwrap();
    let log = s.dir.join("unexpected");
    let respond = |pr: &Value| {
        write_program(
            &draft.gh,
            &format!(
                r#"
if [ "$*" = "api --hostname github.com repos/example/product/pulls/32" ]; then echo '{pr}'; exit 0; fi
echo "$*" >> '{}'
exit 1"#,
                log.display()
            ),
        );
    };
    let closed = closed_pr(&draft);
    respond(&closed);
    let head = format!("refs/heads/{}", draft.branch);
    // The PR's recorded SHA can be stale after deletion or a force push.
    for sha in [None, Some(&draft.parent)] {
        if let Some(sha) = sha {
            s.ok(&remote, &["update-ref", &head, sha]);
        }
        assert!(matches!(draft.reopen(32, url).unwrap_err().downcast::<PreviewIssue>().unwrap(), PreviewIssue::Unavailable(_)));
    }
    s.ok(&s.dir.join("project"), &["push", url, &format!("{}:{head}", draft.source.head)]);
    let mut merged = closed.clone();
    merged["merged"] = json!(true);
    merged["merged_at"] = json!("2026-12-17T00:00:00Z");
    respond(&merged);
    assert!(
        matches!(draft.reopen(32, url).unwrap_err().downcast::<PreviewIssue>().unwrap(), PreviewIssue::Existing(pr) if pr.state == PrState::Merged)
    );
    for (path, value) in [
        ("/number", json!(33)),
        ("/state", json!("unknown")),
        ("/merged", Value::Null),
        ("/merged_at", json!("2026-12-17T00:00:00Z")),
        ("/base/ref", json!("other")),
        ("/base/repo/full_name", json!("other/product")),
        ("/head/repo/full_name", json!("other/product")),
        ("/head/ref", json!("other")),
        ("/head/sha", json!(draft.parent)),
    ] {
        let mut pr = closed.clone();
        *pr.pointer_mut(path).unwrap() = value;
        respond(&pr);
        assert!(draft.reopen(32, url).is_err(), "{path}");
    }
    let mut missing = closed.clone();
    missing.as_object_mut().unwrap().remove("merged_at");
    respond(&missing);
    assert!(draft.reopen(32, url).is_err());
    respond(&closed);
    s.ok(&remote, &["update-ref", "refs/heads/main", &draft.source.head]);
    assert!(matches!(draft.reopen(32, url).unwrap_err().downcast::<PreviewIssue>().unwrap(), PreviewIssue::Branch(_)));
    assert!(!log.exists());
}

#[test]
fn retry_after_failed_creation_keeps_code_and_evidence_separate() {
    let s = Scratch::new("pr-publish");
    let draft = make(&s);
    let gh = s.dir.join("fake-gh");
    let remote = s.dir.join("remote.git");
    let url = remote.to_str().unwrap();
    let post = s.dir.join("posted.json");
    let reply = json!({"number":48,"state":"open","base":{"ref":"main","sha":draft.parent,"repo":{"full_name":"example/product"}},
        "head":{"sha":draft.source.head,"ref":draft.branch,"repo":{"full_name":"example/product"}}});
    write_program(&gh, "exit 1");
    assert!(draft.send("Sign in", "", true, url).is_err());
    assert_eq!(s.ok(&remote, &["for-each-ref", "--format=%(refname)"]), "refs/heads/main");
    write_program(&gh, "if [ \"$6\" = POST ]; then exit 1; fi\necho '[]'");
    assert!(draft.send("Sign in", "", true, url).is_err());
    assert_eq!(s.ok(&remote, &["rev-parse", &draft.branch]), draft.source.head);
    let evidence = draft.image_branch().unwrap();
    assert_eq!(s.ok(&remote, &["ls-tree", "--name-only", &evidence]), "0001.png\n0002.png\n0003.png");
    assert_eq!(s.ok(&remote, &["ls-tree", "--name-only", &draft.branch]), "login");
    assert_eq!(s.ok(&remote, &["rev-parse", "main"]), draft.parent);
    write_program(&gh, &format!("if [ \"$6\" = POST ]; then cp \"$8\" '{}'; echo '{}'; else echo '[]'; fi", post.display(), reply));
    assert_eq!(draft.send("Sign in", "Keep your session.", true, url).unwrap().number, 48);
    let sent: Value = serde_json::from_slice(&fs::read(&post).unwrap()).unwrap();
    assert_eq!(sent["body"], draft.body("Keep your session.", true).unwrap());
    assert_eq!(sent["head"], draft.branch);
    assert_eq!(sent["base"], "main");
    fs::remove_file(&post).unwrap();
    write_program(&gh, &format!("test \"$6\" != POST || exit 1\necho '[{reply}]'"));
    assert_eq!(draft.send("Sign in", "", true, url).unwrap().number, 48);
    assert!(!post.exists());
    let mut merged = reply.clone();
    merged["base"]["sha"] = json!(draft.source.head);
    write_program(&gh, &format!("echo '[{merged}]'"));
    assert!(draft.send("Sign in", "", true, url).is_err());
    write_program(&gh, &format!("echo '[{}]'", reply.to_string().replace("open", "closed")));
    assert!(draft.send("Sign in", "", true, url).is_err());
}

#[test]
fn independent_local_and_remote_commits_do_not_block_the_reviewed_fork() {
    let s = Scratch::new("pr-base-tips");
    let (source, doc) = fixture(&s);
    let repo = Path::new(&source.dir);
    let remote = s.dir.join("remote.git");
    let base = s.ok(repo, &["rev-parse", "main"]);
    s.ok(repo, &["commit", "--allow-empty", "-qm", "Local only"]);
    let review = validate_review(&source, &serde_json::to_vec(&doc).unwrap()).unwrap();
    let draft = Draft::from_review(source.clone(), review, s.dir.join("fake-gh")).unwrap();
    let gh = s.dir.join("fake-gh");
    let publish = |tip: &str| {
        let reply = json!({"number":7,"state":"open","base":{"ref":"main","sha":tip,"repo":{"full_name":"example/product"}},
            "head":{"sha":source.head,"ref":draft.branch,"repo":{"full_name":"example/product"}}});
        write_program(&gh, &format!("if [ \"$6\" = POST ]; then echo '{reply}'; else echo '[]'; fi"));
        draft.send("Fix login", "", true, remote.to_str().unwrap()).unwrap().number
    };
    assert_eq!(publish(&base), 7);
    assert_eq!(s.ok(&remote, &["rev-parse", "main"]), base);
    assert_eq!(s.ok(&remote, &["rev-list", &format!("main..{}", draft.branch)]), source.head);

    // Another developer pushes a commit we have never fetched. Read it only in the preview.
    s.ok(&remote, &["config", "uploadpack.allowFilter", "true"]);
    let other = s.ok(&remote, &["commit-tree", "main^{tree}", "-p", "main", "-m", "Remote only"]);
    s.ok(&remote, &["update-ref", "refs/heads/main", &other]);
    assert_eq!(publish(&other), 7);
    assert_eq!(s.ok(repo, &["rev-parse", "main"]), draft.parent);
    assert!(!s.ok(repo, &["cat-file", "--batch-all-objects", "--batch-check=%(objectname)"]).contains(&other));
    assert_eq!(s.ok(&remote, &["rev-parse", "main"]), other);
}

#[test]
fn unpublished_ancestors_and_already_merged_changes_stop_before_either_push() {
    let s = Scratch::new("pr-extra");
    let (mut source, mut doc) = fixture(&s);
    let repo = Path::new(&source.dir);
    s.ok(repo, &["commit", "--allow-empty", "-qm", "Private local commit"]);
    source.head = s.ok(repo, &["commit-tree", "main^{tree}", "-p", "main", "-m", "Fix login"]);
    doc["commits"][0]["id"] = json!(source.head);
    let review = validate_review(&source, &serde_json::to_vec(&doc).unwrap()).unwrap();
    let draft = Draft::from_review(source.clone(), review, s.dir.join("fake-gh")).unwrap();
    let remote = s.dir.join("remote.git");
    let gh = s.dir.join("fake-gh");
    write_program(&gh, "echo '[]'");
    let refused = || {
        let err = draft.send("Fix login", "", true, remote.to_str().unwrap()).unwrap_err();
        assert_eq!(s.ok(&remote, &["for-each-ref", "--format=%(refname)"]), "refs/heads/main");
        err.downcast::<PreviewIssue>().unwrap()
    };
    assert!(matches!(refused(), PreviewIssue::Branch(why) if why.contains("local commits")));
    s.ok(repo, &["push", "../remote.git", &format!("{}:refs/heads/main", source.head)]);
    assert!(matches!(refused(), PreviewIssue::Branch(why) if why.contains("already has all")));
}

#[test]
fn partial_merge_needs_branch_review_instead_of_repeated_reload() {
    let s = Scratch::new("pr-partial");
    let (mut source, mut doc) = fixture(&s);
    let repo = Path::new(&source.dir);
    let first = source.head.clone();
    source.head = s.ok(repo, &["commit-tree", "main^{tree}", "-p", &first, "-m", "Follow up"]);
    doc["commits"].as_array_mut().unwrap().insert(0, json!({"id":source.head,"subject":"Follow up"}));
    let review = validate_review(&source, &serde_json::to_vec(&doc).unwrap()).unwrap();
    s.ok(repo, &["push", "../remote.git", &format!("{first}:refs/heads/main")]);
    let draft = Draft::from_review(source, review, s.dir.join("fake-gh")).unwrap();
    let remote = s.dir.join("remote.git");
    let gh = s.dir.join("fake-gh");
    write_program(&gh, "echo '[]'");
    let err = draft.send("Follow up", "", true, remote.to_str().unwrap()).unwrap_err();
    assert!(matches!(err.downcast::<PreviewIssue>().unwrap(), PreviewIssue::Branch(why) if why.contains("already has some")));
    assert_eq!(s.ok(&remote, &["for-each-ref", "--format=%(refname)"]), "refs/heads/main");
}

#[test]
fn never_moves_an_existing_branch_or_uploads_unselected_pictures() {
    let s = Scratch::new("pr-collision");
    let draft = make(&s);
    let remote = s.dir.join("remote.git");
    let gh = s.dir.join("fake-gh");
    write_program(&gh, "echo '[]'");
    let branch = format!("refs/heads/{}", draft.branch);
    s.ok(&remote, &["update-ref", &branch, &draft.parent]);
    let error = draft.send("Sign in", "", true, remote.to_str().unwrap()).unwrap_err();
    assert!(error.to_string().contains("already exists"));
    assert_eq!(s.ok(&remote, &["rev-parse", &branch]), draft.parent);
    assert_eq!(s.ok(&remote, &["for-each-ref", "refs/heads/coop-images"]), "");
    s.ok(&remote, &["update-ref", "-d", &branch]);
    assert!(draft.send("Sign in", "", false, remote.to_str().unwrap()).is_err());
    assert_eq!(s.ok(&remote, &["rev-parse", &branch]), draft.source.head);
    assert_eq!(s.ok(&remote, &["for-each-ref", "refs/heads/coop-images"]), "");
}

#[test]
fn isolated_fork_uses_its_own_objects_and_rejects_unlisted_ancestors() {
    let s = Scratch::new("pr-isolated");
    let (mut source, mut doc) = fixture(&s);
    let fork = Path::new(&source.workspace);
    s.ok(fork, &["fetch", "-q", "../project", "main"]);
    s.ok(fork, &["switch", "-qc", "feature", "FETCH_HEAD"]);
    s.ok(fork, &["commit", "-qm", "First", "--allow-empty"]);
    let first = s.ok(fork, &["rev-parse", "HEAD"]);
    s.ok(fork, &["commit", "-qm", "Second", "--allow-empty"]);
    source.head = s.ok(fork, &["rev-parse", "HEAD"]);
    source.isolated = true;
    source.done = 0;
    doc["isolated"] = json!(true);
    doc["tasks"] = json!([]);
    doc["commits"] = json!([{"id":source.head,"subject":"Second"}]);
    let prepare = |doc: &Value| {
        let review = validate_review(&source, &serde_json::to_vec(doc).unwrap()).unwrap();
        Draft::from_review(source.clone(), review, s.dir.join("fake-gh"))
    };
    assert!(prepare(&doc).is_err());
    doc["commits"].as_array_mut().unwrap().push(json!({"id":first,"subject":"First"}));
    let draft = prepare(&doc).unwrap();
    assert_eq!(draft.body("", true).unwrap(), format!("{START}\n## Changes\n\n- Second\n- First\n{END}"));
    assert!(draft.image_branch().is_none());
    let remote = s.dir.join("remote.git");
    let gh = s.dir.join("fake-gh");
    write_program(&gh, "if [ \"$6\" = POST ]; then exit 1; fi\necho '[]'");
    assert!(draft.send("From an isolated fork", "", true, remote.to_str().unwrap()).is_err());
    assert_eq!(s.ok(&remote, &["rev-parse", &draft.branch]), source.head);
}

#[test]
fn lfs_cache_and_attributes_do_not_require_lfs_for_ordinary_changes() {
    let s = Scratch::new("pr-lfs-cache");
    let draft = make(&s);
    fs::create_dir_all(Path::new(&draft.source.dir).join(".git/lfs/cache")).unwrap();
    fs::write(Path::new(&draft.source.workspace).join(".gitattributes"), "*.data filter=lfs\n").unwrap();
    let gh = s.dir.join("fake-gh");
    let remote = s.dir.join("remote.git");
    let reply = json!({"number":9,"state":"open","base":{"ref":"main","sha":draft.parent,"repo":{"full_name":"example/product"}},
        "head":{"sha":draft.source.head,"ref":draft.branch,"repo":{"full_name":"example/product"}}});
    write_program(&gh, &format!("if [ \"$6\" = POST ]; then echo '{reply}'; else echo '[]'; fi"));
    assert_eq!(draft.send("Fix login", "", true, remote.to_str().unwrap()).unwrap().number, 9);
}

#[test]
fn attach_to_the_description_and_recover_a_partial_upload_without_reposting() {
    for partial in [false, true] {
        let s = Scratch::new("pr-attach");
        let gh = s.dir.join("fake-gh");
        write_program(&gh, r#"test "$*" = 'pr create --help' && echo '  --attach file'"#);
        let draft = make(&s);
        assert!(draft.image_branch().is_none());
        let remote = s.dir.join("remote.git");
        let url = remote.to_str().unwrap();
        let summary = "Sign in with an email address.";
        let body = draft.body(summary, true).unwrap();
        assert!(body.starts_with(summary));
        assert!(body.contains("\n![Comparison](./0003.png)\n"));
        assert!(body.contains("| ![Before](./0001.png) | ![After](./0002.png) |"));
        assert!(!draft.body("", false).unwrap().contains("0001.png"));
        let reply = json!({"number":42,"state":"open","base":{"ref":"main","sha":draft.parent,"repo":{"full_name":"example/product"}},
            "body": if partial {"[unrelated](https://example.com)".repeat(3)} else {body.replace("](./", "](https://github.com/user-attachments/assets/")},
            "head":{"sha":draft.source.head,"ref":draft.branch,"repo":{"full_name":"example/product"}}});
        write_program(
            &gh,
            &format!(
                r#"
if [ "$1" = api ]; then
    test "$6" != POST || exit 1
    if [ -f posted ]; then printf '%s\n' '[{reply}]'; else echo '[]'; fi
    exit 0
fi
test "$*" = 'pr create --repo example/product --head {} --base main --title Sign in --body-file body.md --attach ./0001.png --attach ./0002.png --attach ./0003.png' || exit 1
test -s 0001.png && test -s 0002.png && test -s 0003.png || exit 1
echo sent >>posted
exit {}
"#,
                draft.branch,
                u8::from(partial)
            ),
        );
        for _ in 0..2 {
            let pr = draft.send("Sign in", summary, true, url).unwrap();
            let linked = Incoming::published(&draft, pr.number);
            assert_eq!(linked.link.url(), "https://github.com/example/product/pull/42");
            assert_eq!(linked.count, 0);
            assert!(!linked.diverged);
            assert_eq!(linked.link.number(), 42);
            assert_eq!(pr.check_images, partial);
        }
        assert_eq!(fs::read_to_string(draft.view.dir.join("body.md")).unwrap(), body);
        assert_eq!(fs::read_to_string(draft.view.dir.join("posted")).unwrap(), "sent\n");
        assert_eq!(s.ok(&remote, &["for-each-ref", "refs/heads/coop-images"]), "");
        assert_eq!(s.ok(&remote, &["ls-tree", "--name-only", &draft.branch]), "login");
    }
}

#[test]
fn lfs_upload_reads_only_verified_fork_bytes() {
    let s = Scratch::new("pr-lfs-store");
    let oid = "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824";
    let root = fs::File::open(&s.dir).unwrap();
    let private = s.dir.join("private");
    let path = format!("objects/2c/f2/{oid}");
    let file = s.dir.join("lfs").join(&path);
    let copy = || publish::copy_lfs_object(&root, &private, oid, 5);
    fs::create_dir_all(file.parent().unwrap()).unwrap();
    fs::write(&file, "hello").unwrap();
    copy().unwrap();
    fs::write(&file, "wrong").unwrap();
    assert_eq!(fs::read(private.join(&path)).unwrap(), b"hello");
    assert!(copy().is_err());
    let outside = s.dir.join("outside");
    fs::rename(file.parent().unwrap(), &outside).unwrap();
    fs::write(outside.join(oid), "hello").unwrap();
    std::os::unix::fs::symlink(outside, file.parent().unwrap()).unwrap();
    assert!(copy().is_err());
}

#[test]
fn fork_only_lfs_requires_a_client_before_pushing() {
    let s = Scratch::new("pr-lfs");
    let (mut source, mut doc) = fixture(&s);
    let repo = Path::new(&source.dir);
    s.ok(repo, &["switch", "-q", "review/fix-login"]);
    let oid = "a".repeat(64);
    let pointer = format!("version https://git-lfs.github.com/spec/v1\noid sha256:{oid}\nsize 123\n");
    fs::write(repo.join("media.data"), &pointer).unwrap();
    fs::write(repo.join("example"), format!("{pointer}example, not a pointer\n")).unwrap();
    fs::write(repo.join("binary"), [0, 255, 10, 1]).unwrap();
    s.ok(repo, &["add", "media.data", "example", "binary"]);
    s.ok(repo, &["commit", "-qm", "Add media"]);
    let first = s.ok(repo, &["rev-parse", "HEAD"]);
    s.ok(repo, &["rm", "media.data"]);
    s.ok(repo, &["commit", "-qm", "Remove media"]);
    source.head = s.ok(repo, &["rev-parse", "HEAD"]);
    s.ok(repo, &["switch", "-q", "main"]);
    doc["commits"]
        .as_array_mut()
        .unwrap()
        .splice(0..0, [json!({"id":source.head,"subject":"Remove media"}), json!({"id":first,"subject":"Add media"})]);
    let review = validate_review(&source, &serde_json::to_vec(&doc).unwrap()).unwrap();
    let draft = Draft::from_review(source, review, s.dir.join("fake-gh")).unwrap();
    assert_eq!(draft.lfs_ids().unwrap(), [(oid, 123)].into_iter().collect());
    let remote = s.dir.join("remote.git");
    let gh = s.dir.join("fake-gh");
    write_program(&gh, "echo '[]'");
    let err = draft.send("Sign in", "", true, remote.to_str().unwrap()).unwrap_err();
    assert!(err.to_string().contains("Install Git LFS"));
    assert_eq!(s.ok(&remote, &["for-each-ref", "--format=%(refname)"]), "refs/heads/main");
}

#[test]
fn worktree_pr_follows_open_branch_and_only_matches_history_at_the_exact_tip() {
    let tip = "a".repeat(40);
    let repo = "Example/product";
    let branch = "release/fix";
    let lookup = |rows| Incoming::for_branch(repo, branch, &tip, rows).unwrap();
    let merged = json!({"number":33,"state":"closed","merged_at":"2026-12-17T00:00:00Z","title":"Patch",
        "head":{"ref":branch,"sha":tip,"repo":{"full_name":"example/product"}},
        "base":{"ref":"main","repo":{"full_name":repo}}});
    assert!(lookup(vec![merged.clone()]).unwrap().merged_at_tip());
    let mut closed = merged.clone();
    closed["merged_at"] = Value::Null;
    assert_eq!(lookup(vec![closed.clone()]).unwrap().state, PrState::Closed);
    assert!(!lookup(vec![closed.clone()]).unwrap().merged_at_tip());
    for (side, field) in [("head", "repo"), ("base", "repo"), ("head", "ref"), ("head", "sha")] {
        let mut other = merged.clone();
        other[side][field] = if field == "repo" { json!({"full_name":"someone/product"}) } else { json!("b".repeat(40)) };
        assert!(lookup(vec![other]).is_none());
    }
    let mut open = closed;
    open["number"] = json!(34);
    open["state"] = json!("open");
    open["head"]["sha"] = json!("c".repeat(40));
    open["base"]["ref"] = json!("release");
    let mut draft = open.clone();
    draft["draft"] = json!(true);
    assert!(lookup(vec![draft]).unwrap().draft, "GitHub's draft mark is read");
    let found = lookup(vec![merged, open]).unwrap();
    assert!(!found.draft);
    assert_eq!((found.link.number(), found.state, found.link.base()), (34, PrState::Open, "release"));
    assert_eq!(found.remote_head(), "c".repeat(40));
}

#[test]
fn worktree_pr_confirms_the_existing_upstream_without_pushing_or_duplicating() {
    use crate::model::{Branch, Project, Worktree};
    let s = Scratch::new("pr-linked");
    let repo = s.dir.join("project");
    let work = s.dir.join("linked");
    let remote = s.dir.join("remote.git");
    let url = remote.to_str().unwrap();
    s.ok(&s.dir, &["init", "-q", "project"]);
    s.ok(&s.dir, &["init", "-q", "--bare", "remote.git"]);
    s.ok(&repo, &["commit", "--allow-empty", "-qm", "base"]);
    s.ok(&repo, &["remote", "add", "origin", "https://github.com/example/product.git"]);
    s.ok(&repo, &["update-ref", "refs/remotes/origin/main", "HEAD"]);
    s.ok(&repo, &["push", url, "HEAD:refs/heads/main"]);
    s.ok(&repo, &["worktree", "add", "-qb", "local", "../linked"]);
    s.ok(&work, &["commit", "--allow-empty", "-qm", "Fix navigation"]);
    let tip = s.ok(&work, &["rev-parse", "HEAD"]);
    let branch = "topic/ui+fix&test";
    let upstream = format!("origin/{branch}");
    s.ok(&work, &["push", url, &format!("HEAD:refs/heads/{branch}")]);
    s.ok(&work, &["update-ref", &format!("refs/remotes/{upstream}"), "HEAD"]);
    s.ok(&work, &["branch", "--set-upstream-to", &upstream]);
    let mut p = Project {
        name: "linked".into(),
        path: work.to_str().unwrap().into(),
        worktree_of: "project".into(),
        github: "example/product".into(),
        branch: Some(Branch { name: "local".into(), upstream: upstream.clone(), ..Default::default() }),
        worktree: Some(Worktree { base: "main".into(), upstream: Some((upstream, tip.clone())), ..Default::default() }),
        ..Default::default()
    };
    let source = Source::worktree(&p).unwrap();
    p.branch.as_mut().unwrap().upstream = "origin/other".into();
    assert!(Source::worktree(&p).is_none());
    let gh = s.dir.join("fake-gh");
    let request = s.dir.join("requested.json");
    let pr = json!({"number":42,"title":"Navigation","state":"open",
        "head":{"ref":branch,"sha":tip,"repo":{"full_name":p.github}},
        "base":{"ref":"main","repo":{"full_name":p.github}}});
    write_program(
        &gh,
        &format!(
            r#"
case "$5" in
    GET)
        test "$6" = repos/example/product/pulls && test "$8" = 'head=example:{branch}' || exit 2
        if test -e '{0}'; then echo '[{pr}]'; else echo '[]'; fi;;
    --method)
        test "$6" = POST && test "$4" = repos/example/product/pulls || exit 3
        cat "$8" >> '{0}'
        exit 1;;
    "")
        test "$4" = repos/example/product || exit 5
        echo '{{"default_branch":"main"}}';;
    *) exit 4;;
esac"#,
            request.display()
        ),
    );
    assert!(super::base_is_default("main", "main").is_ok());
    let wrong = super::base_is_default("develop", "main").unwrap_err().to_string();
    assert!(wrong.contains("develop") && wrong.contains("main"), "{wrong}");
    assert!(super::base_is_default("", "main").is_err());
    assert!(source.worktree_pr(&gh).unwrap().is_none());
    s.ok(&work, &["config", "branch.local.merge", "refs/heads/other"]);
    assert!(source.worktree_pr(&gh).is_err());
    s.ok(&work, &["config", "branch.local.merge", &format!("refs/heads/{branch}")]);
    let draft = Draft::build(source.clone(), None, gh.clone(), None).unwrap();
    assert_eq!(draft.title, "Fix navigation");
    let refs = s.ok(&repo, &["ls-remote", url]);
    let head_ref = format!("refs/heads/{branch}");
    s.ok(&remote, &["update-ref", &head_ref, "main"]);
    assert!(draft.publish_worktree("Navigation", "", url).is_err());
    assert!(!request.exists());
    s.ok(&remote, &["update-ref", &head_ref, &tip]);
    s.ok(&work, &["commit", "--allow-empty", "-qm", "Private draft"]);
    assert!(draft.publish_worktree("Navigation", "", url).is_err());
    assert!(!request.exists());
    s.ok(&work, &["update-ref", "HEAD", &tip]);
    // A lost response must recover the exact PR through GET, never a second POST.
    assert_eq!(draft.publish_worktree("Navigation", "Summary", url).unwrap().number, 42);
    assert!(
        matches!(draft.publish_worktree("Navigation", "", url).unwrap_err().downcast::<PreviewIssue>().unwrap(), PreviewIssue::Existing(pr) if pr.number == 42)
    );
    let body: Value = serde_json::from_slice(&fs::read(request).unwrap()).unwrap();
    assert_eq!(body["title"], "Navigation");
    assert_eq!(body["head"], branch);
    assert_eq!(body["base"], "main");
    assert!(body["body"].as_str().unwrap().contains("Fix navigation"));

    // A successful POST must also identify the reviewed branch and commit.
    let respond = |response: &Value| {
        write_program(&gh, &format!(r#"if test "$5" = GET; then echo '[]'; else echo '{response}'; fi"#));
        draft.publish_worktree("Navigation", "Summary", url)
    };
    assert_eq!(respond(&pr).unwrap().number, 42);
    let mut different = pr.clone();
    different["head"]["sha"] = json!("b".repeat(40));
    assert!(respond(&different).is_err());
    assert_eq!(s.ok(&repo, &["ls-remote", url]), refs);
    s.ok(&work, &["remote", "set-url", "origin", "https://github.com/other/product.git"]);
    assert!(source.worktree_pr(&gh).is_err());
}

// A worktree branch pushed under its own name that follows the base branch: its pull request is
// found by that name, a finished one only at the commit the checkout is on, and nothing is
// published from it.
#[test]
fn worktree_pr_is_found_by_the_branchs_own_name_when_it_follows_the_base() {
    use crate::model::{Branch, Project, Worktree};
    let s = Scratch::new("pr-own-name");
    let repo = s.dir.join("project");
    let work = s.dir.join("linked");
    s.ok(&s.dir, &["init", "-q", "project"]);
    s.ok(&repo, &["commit", "--allow-empty", "-qm", "base"]);
    s.ok(&repo, &["remote", "add", "origin", "https://github.com/example/product.git"]);
    s.ok(&repo, &["update-ref", "refs/remotes/origin/main", "HEAD"]);
    s.ok(&repo, &["worktree", "add", "-qb", "topic", "../linked"]);
    s.ok(&work, &["commit", "--allow-empty", "-qm", "Fix navigation"]);
    let tip = s.ok(&work, &["rev-parse", "HEAD"]);
    s.ok(&work, &["update-ref", "refs/remotes/origin/topic", "HEAD"]);
    s.ok(&work, &["branch", "--set-upstream-to", "origin/main"]);
    let main = s.ok(&work, &["rev-parse", "origin/main"]);
    let mut p = Project {
        name: "linked".into(),
        path: work.to_str().unwrap().into(),
        worktree_of: "project".into(),
        github: "example/product".into(),
        branch: Some(Branch { name: "topic".into(), upstream: "origin/main".into(), ..Default::default() }),
        worktree: Some(Worktree { base: "main".into(), upstream: Some(("origin/main".into(), main)), own: Some(tip.clone()), ..Default::default() }),
        ..Default::default()
    };
    let source = Source::worktree(&p).unwrap();
    assert_eq!(source.head, tip);
    // No branch of that name on origin, or a branch that follows a third one: no source.
    p.worktree.as_mut().unwrap().own = None;
    assert!(Source::worktree(&p).is_none());
    p.worktree.as_mut().unwrap().own = Some(tip.clone());
    p.branch.as_mut().unwrap().upstream = "origin/other".into();
    assert!(Source::worktree(&p).is_none());

    let gh = s.dir.join("fake-gh");
    let answer = |state: &str, merged: Value, sha: &str| {
        let pr = json!({"number":7,"title":"Navigation","state":state,"merged_at":merged,
            "head":{"ref":"topic","sha":sha,"repo":{"full_name":"example/product"}},
            "base":{"ref":"main","repo":{"full_name":"example/product"}}});
        write_program(&gh, &format!(r#"test "$8" = 'head=example:topic' || exit 2; echo '[{pr}]'"#));
    };
    answer("open", Value::Null, &tip);
    assert_eq!(source.worktree_pr(&gh).unwrap().unwrap().link.number(), 7);
    // Nothing is published from a branch that follows the base.
    let refused = Draft::build(source.clone(), None, gh.clone(), None).err().unwrap().to_string();
    assert!(refused.contains("follow its own branch"), "{refused}");
    // A merged pull request is this checkout's only at the commit it is on.
    answer("closed", json!("2026-12-20T00:00:00Z"), &tip);
    assert_eq!(source.worktree_pr(&gh).unwrap().unwrap().state, PrState::Merged);
    s.ok(&work, &["commit", "--allow-empty", "-qm", "Later work"]);
    assert!(source.worktree_pr(&gh).unwrap().is_none());
    // With another fetch rule the ref may be another branch's: the lookup is refused.
    s.ok(&work, &["config", "remote.origin.fetch", "+refs/heads/release/*:refs/remotes/origin/*"]);
    answer("open", Value::Null, &tip);
    assert!(source.worktree_pr(&gh).is_err());
}

#[test]
fn origin_refs_count_as_origins_only_with_its_one_standard_rule() {
    let standard = format!("remote.origin.fetch {DEFAULT_FETCH}");
    assert!(origin_refs_are_origins(&standard));
    assert!(origin_refs_are_origins(&format!("{standard}\nremote.fork.fetch +refs/heads/*:refs/remotes/fork/*")));
    // Another remote that writes under origin's names could plant `origin/<branch>`.
    assert!(!origin_refs_are_origins(&format!("{standard}\nremote.fork.fetch +refs/heads/*:refs/remotes/origin/*")));
    assert!(!origin_refs_are_origins(&format!("{standard}\nremote.origin.fetch +refs/pull/*:refs/remotes/origin/pr/*")));
    assert!(!origin_refs_are_origins("remote.origin.fetch +refs/heads/main:refs/remotes/origin/main"));
    assert!(!origin_refs_are_origins(""));
}
