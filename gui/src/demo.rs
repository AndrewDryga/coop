//! A simulated machine: four projects with loops, forks and an editor session
//! at work. It exists so every view can be seen moving without spending a
//! token. Nothing here reads or changes the real machine, and its clock runs
//! faster than real work does.

use std::collections::VecDeque;
use std::sync::Arc;
use std::time::{Duration, SystemTime};

use crate::model::*;

struct Rng(u64);

impl Rng {
    fn next(&mut self) -> u64 {
        self.0 ^= self.0 << 13;
        self.0 ^= self.0 >> 7;
        self.0 ^= self.0 << 17;
        self.0
    }
    /// 0..1
    fn f(&mut self) -> f32 {
        (self.next() >> 40) as f32 / (1u64 << 24) as f32
    }
    fn range(&mut self, lo: f32, hi: f32) -> f32 {
        lo + (hi - lo) * self.f()
    }
    fn below(&mut self, n: usize) -> usize {
        (self.next() % n.max(1) as u64) as usize
    }
    fn chance(&mut self, p: f32) -> bool {
        self.f() < p
    }
    fn pick<'a, T>(&mut self, items: &'a [T]) -> &'a T {
        &items[self.below(items.len())]
    }
}

fn day_ago(days: usize) -> String {
    iso_day(local_day(SystemTime::now()) - days as i64)
}

fn ago(secs: u64) -> SystemTime {
    SystemTime::now() - Duration::from_secs(secs)
}

fn slug(title: &str) -> String {
    let mut s: String = title.to_lowercase().chars().map(|c| if c.is_ascii_alphanumeric() { c } else { '-' }).collect();
    while s.contains("--") {
        s = s.replace("--", "-");
    }
    s.trim_matches('-').chars().take(42).collect::<String>().trim_matches('-').to_string()
}

fn task(day: &str, title: &str, state: TaskState, done: u32, total: u32) -> Task {
    Task {
        id: format!("{day}-{}", slug(title)),
        title: title.to_string(),
        state,
        path: String::new(),
        done,
        total,
        waits: None,
        needs_answer: false,
        worker: None,
        docs: None,
        fork: None,
        phase: String::new(),
        subtasks: Vec::new(),
        more: TaskMore::default(),
    }
}

/// A plan as an agent writes one for a task: what the person gets, what is decided, the steps
/// and what stays open.
fn plan_for(title: &str) -> String {
    format!(
        "# {title}\n\n## What the person gets\n\nThe behavior the task names, on the page where they look for it, with nothing to set up first.\n\n\
         ## Decisions made\n\n- The change stays inside the owning package. Nothing outside it learns a new rule.\n\
         - The old behavior is not kept behind an option. Nobody asked for both.\n\
         - A failure says what the person can do next, in one sentence.\n\n\
         ## Steps\n\n- Write the test that fails today for the reported case.\n\
         - Make the change with the helper the package already has.\n\
         - Cover the failure path: bad input, a missing record, a person who may not read it.\n\
         - Run the owner's checks and update the page that names the old behavior.\n\n\
         ## Open question\n\nA large account can hold 200,000 records. Reading them all first is simpler and takes about 40 MB. \
         Handling them one at a time uses almost no memory, but a failure halfway leaves half a result.\n\n\
         ## Not in this task\n\n- A setting to turn it off.\n- The same change for archived records.\n"
    )
}

fn docs_for(t: &Task, project: &str) -> TaskDocs {
    let mut subtasks = String::new();
    let steps = [
        "Write the failing test for the reported case",
        "Make the change in the owning package",
        "Cover the failure path",
        "Run the owner's checks",
        "Update the docs that name the old behavior",
    ];
    for i in 0..t.total as usize {
        let mark = if (i as u32) < t.done { "x" } else { " " };
        let title = t.subtasks.get(i).map(|s| s.1.as_str()).unwrap_or(steps[i % steps.len()]);
        subtasks.push_str(&format!("- [{mark}] {title}\n"));
    }
    let body = format!(
        "# {title}\n\n## Problem\n\n{project} does not do this today. A user reported it, and the code path that should handle it returns early.\n\n## Acceptance\n\n- The reported case passes in a test that fails before the change.\n- The failure path has its own test.\n- Not done: a change that only silences the error.\n\n## Approach\n\nKeep the change inside the owning package. Reuse the existing helper before adding a new one.\n\n## Subtasks\n\n{subtasks}",
        title = t.title
    );
    if let Some(docs) = &t.docs {
        let mut docs = docs.clone();
        if let Some((body, _)) = docs.task.rsplit_once("\n## Subtasks\n") {
            docs.task = format!("{body}\n## Subtasks\n\n{subtasks}");
        }
        docs.state = match t.state {
            TaskState::InProgress => format!("Status: in progress\nSubtasks: {}/{}", t.done, t.total),
            TaskState::Done => "Status: complete\nNext action: none".into(),
            _ => String::new(),
        };
        return docs;
    }
    let state = match t.state {
        TaskState::InProgress => "Status: in progress\nDone: the failing test, the main change\nNext action: cover the failure path, then run the checks\nTraps: the retry test needs the fake clock".to_string(),
        TaskState::Done => "Status: complete\nNext action: none".to_string(),
        _ => String::new(),
    };
    TaskDocs {
        folder: String::new(),
        task: body,
        spec: plan_for(&t.title),
        state,
        decision: String::new(),
        decision_key: String::new(),
        log: Vec::new(),
        log_text: String::new(),
        shots: Vec::new(),
        files: Vec::new(),
    }
}

const DONE_POOL: &[&str] = &[
    "Return 404, not 500, for an unknown customer",
    "Stop logging the full request body",
    "Close the database rows on every return path",
    "Reject a page size above the documented limit",
    "Time out a stalled upstream after 30 seconds",
    "Name the missing field in a validation error",
    "Make the health check wait for the migrations",
    "Sort audit entries by time, then by id",
    "Remove the unused v1 pagination helper",
    "Keep a deleted user's invoices readable",
    "Fix the off-by-one in the monthly rollup",
    "Send the welcome email once per account",
    "Show the server's time zone in the export",
    "Trim whitespace from an imported SKU",
    "Fail the build on a missing translation",
    "Cache the permission lookup per request",
    "Refuse a negative quantity on a line item",
    "Wait for the queue to drain before shutdown",
];

const TODO_POOL: &[&str] = &[
    "Paginate the events endpoint by cursor",
    "Warn before deleting a project with open jobs",
    "Limit the avatar upload to 2 MB",
    "Keep the search box focused after a result loads",
    "Record who changed a webhook's secret",
    "Skip weekends in the reminder schedule",
    "Show a job's last error in the list",
    "Return the created object from the bulk import",
    "Reject a coupon that expired mid-checkout",
    "Keep the sidebar width across reloads",
    "Stop retrying a request the client cancelled",
    "Show the plan's renewal date on the invoice",
    "Refuse an API key with no scopes",
    "Collapse repeated errors in the job log",
    "Send one digest email per day, not per event",
    "Return 409 when two edits collide",
    "Mask the card number in the support view",
    "Let an admin transfer a project's ownership",
    "Validate the webhook URL before saving it",
    "Count a refunded order once in the report",
    "Keep keyboard focus inside an open dialog",
    "Rename a queue without losing its jobs",
    "Expire an invite link after seven days",
    "Sort the member list by last activity",
];

/// The newest action shown on a running row, per project, so a web project
/// is not seen editing Go files.
fn work_lines(project: &str) -> &'static [&'static str] {
    match project {
        "ledger" => &[
            "Read internal/invoice/number.go",
            "Edit internal/invoice/number.go",
            "go test ./internal/invoice -run TestDuplicate",
            "Search \"InvoiceNumber\" in internal/",
            "Edit internal/invoice/number_test.go",
            "Consult thinker: lock the row or the sequence?",
            "Read migrations/0042_invoice_numbers.sql",
            "go vet ./internal/invoice",
        ],
        "orbit-web" => &[
            "Edit src/components/FilterBar.tsx",
            "Read src/hooks/useTable.ts",
            "npm test -- FilterBar",
            "Edit src/components/FilterBar.test.tsx",
            "Search \"position: sticky\" in src/",
            "Read src/styles/table.css",
            "npx tsc --noEmit",
        ],
        "dispatch" => &[
            "Read internal/queue/lease.go",
            "Edit internal/queue/lease.go",
            "go test ./internal/queue -run TestLeaseExpiry",
            "Edit internal/worker/stop.go",
            "Search \"LeaseTTL\" in internal/",
            "go vet ./internal/queue",
        ],
        _ => &[
            "Read internal/webhook/deliver.go",
            "Edit internal/webhook/retry.go",
            "go test ./internal/webhook -run TestBackoff",
            "Edit internal/webhook/retry_test.go",
            "Search \"MaxAttempts\" in internal/",
            "Read docs/webhooks.md",
            "go vet ./internal/webhook",
            "Edit internal/webhook/deliver.go",
            "go test ./internal/webhook -run TestGiveUp",
            "Edit CHANGELOG.md",
        ],
    }
}

const GATE: &[&str] = &["make check", "make lint", "make test"];
const REVIEW: &[&str] = &["Reviewer reads the diff", "Reviewer checks the failure-path test", "Reviewer: no findings"];

/// The simulation's state for one box-to-destination path.
struct Wire {
    src: usize,
    dst: usize,
    rate: f32,
    target: f32,
    base: f32,
    burst: f32,
    hold: f32,
}

struct Sim {
    rng: Rng,
    links: Vec<Wire>,
    src_rate: Vec<f32>,
    /// Seconds until each run's step changes.
    timers: Vec<f32>,
    block_in: f32,
    need_in: f32,
    sample_in: f32,
    commits: u32,
}

const SHA: &[u8] = b"0123456789abcdef";

fn sha(rng: &mut Rng) -> String {
    (0..8).map(|_| SHA[rng.below(16)] as char).collect()
}

fn blocked_attempt(d: &Dest, at: SystemTime) -> Refused {
    Refused {
        host: d.host.clone(),
        reason: if d.reason.is_empty() { "unapproved_name".into() } else { d.reason.clone() },
        port: d.port,
        kind: d.proto.clone(),
        at: Some(at),
        ..Default::default()
    }
}

fn seed(rng: &mut Rng) -> (World, Vec<Wire>) {
    let mut w = World { demo: true, version: "simulated".into(), ..Default::default() };

    let mut projects = Vec::new();
    type SeedTask = (&'static str, TaskState, u32, u32);
    let specs: [(&str, &[SeedTask]); 4] = [
        (
            "atlas-api",
            &[
                ("Retry webhook deliveries with backoff", TaskState::InProgress, 2, 5),
                ("Return 429 with Retry-After over quota", TaskState::Todo, 0, 3),
                ("Move search indexing to a background job", TaskState::InProgress, 1, 4),
                ("Reject uploads whose size differs from the body", TaskState::Todo, 0, 2),
                ("Add a request ID to every log line", TaskState::Todo, 0, 2),
                ("Store API keys hashed, not encrypted", TaskState::Blocked, 1, 4),
            ],
        ),
        (
            "ledger",
            &[
                ("Reject duplicate invoice numbers", TaskState::InProgress, 1, 3),
                ("Round tax per line, not per invoice", TaskState::Todo, 0, 3),
                ("Export a month as CSV", TaskState::Todo, 0, 4),
                ("Lock a closed period against edits", TaskState::Todo, 0, 3),
            ],
        ),
        (
            "orbit-web",
            &[
                ("Keep the filter bar visible while the table scrolls", TaskState::Todo, 0, 2),
                ("Show an empty state on the first visit", TaskState::Todo, 0, 2),
                ("Calendar setup", TaskState::Blocked, 0, 3),
            ],
        ),
        (
            "dispatch",
            &[
                ("Stop a job when its lease expires", TaskState::InProgress, 3, 4),
                ("Retry a job that lost its worker", TaskState::Todo, 0, 3),
                ("Show queue depth per priority", TaskState::Todo, 0, 2),
            ],
        ),
    ];
    for (pi, (name, tasks)) in specs.iter().enumerate() {
        let mut p = Project {
            name: name.to_string(),
            path: format!("~/Projects/{name}"),
            github: format!("acme/{name}"),
            queues: if *name == "ledger" {
                vec![(".agent/tasks".into(), true), ("billing/.agent/tasks".into(), true)]
            } else {
                vec![(".agent/tasks".into(), true)]
            },
            checks: demo_checks(name),
            // Two releases on one day, close enough on the timeline to share a label. The
            // commits older than the second say they are in it.
            // Their tasks are the finished ones added below.
            releases: if *name == "atlas-api" {
                vec![
                    Tag { name: "v2.2.1".into(), at: ago(2 * 86_400 + 4 * 3600), counts: Some((4, Default::default())) },
                    Tag { name: "v2.3.0".into(), at: ago(2 * 86_400), counts: Some((11, Default::default())) },
                ]
            } else {
                Vec::new()
            },
            loaded: true,
            ..Default::default()
        };
        // One project has a dev server, with two addresses, for Start preview.
        if *name == "atlas-api" {
            p.dev_server = true;
            let port = |name: &str, host: u16, port: u16| ServePort { address: format!("localhost:{host}"), name: name.into(), port, scheme: "http".into() };
            p.serve_ports = vec![port("web", 41730, 3000), port("docs", 41736, 6006)];
        }
        for (i, (title, state, done, total)) in tasks.iter().enumerate() {
            let mut t = task(&day_ago(i % 5), title, *state, *done, *total);
            if *state == TaskState::Blocked {
                t.needs_answer = true;
            }
            // Work that waits on other work: on a task under way, on one behind it, on a blocked one.
            for (waits, on) in [
                ("Add a request ID to every log line", "Retry webhook deliveries"),
                ("Return 429 with Retry-After over quota", "Add a request ID"),
                ("Reject uploads whose size differs from the body", "Store API keys hashed"),
                ("Show queue depth per priority", "Retry a job that lost"),
            ] {
                if *title == waits {
                    t.waits = Some(format!("for {on}"));
                }
            }
            p.tasks.push(t);
        }
        for i in 0..(9 + pi * 3) {
            let title = DONE_POOL[(i + pi * 3) % DONE_POOL.len()];
            let day = day_ago(1 + i / 3);
            let total = 2 + (i as u32 % 3);
            p.tasks.push(task(&day, title, TaskState::Done, total, total));
        }
        // The released tasks: two finished three days ago in v2.2.1, those of two days ago in
        // v2.3.0, and yesterday's on HEAD since.
        if !p.releases.is_empty() {
            let finished = |day: usize| -> Vec<String> {
                p.tasks.iter().filter(|t| t.state == TaskState::Done && t.date() == day_ago(day)).map(|t| t.id.clone()).collect()
            };
            let ids = |list: Vec<String>| -> TaskIds { Arc::new(list.into_iter().collect()) };
            let (three, two, one) = (finished(3), finished(2), finished(1));
            p.releases[0].counts = Some((4, ids(three.into_iter().take(2).collect())));
            p.releases[1].counts = Some((11, ids(two)));
            p.unreleased = Some(ids(one));
        }
        let done_total = [212, 87, 64, 141][pi];
        p.counts = [0, 0, 0, done_total];
        for t in p.tasks.iter_mut() {
            t.docs = Some(docs_for(t, name));
            t.path = format!("~/Projects/{name}/.agent/tasks/{}", t.id);
        }
        projects.push(p);
    }
    // `mins`: how many minutes ago the fork last changed.
    let fork = |project: &str, name: &str, agent: &str, state: &str, running: bool, candidate: bool, mins: u64, done: u32| {
        let diff = parse_diff(&diff_for(project, &format!("fork-{name}")), usize::MAX);
        let failed = state == "failed";
        Fork {
            name: name.into(),
            state: state.into(),
            running,
            detached: running,
            in_progress: (running || failed) as u32,
            done,
            candidate,
            task_generation: if running || candidate { String::new() } else { format!("demo-{project}-{name}") },
            agent: agent.into(),
            branch: name.into(),
            added: diff.added,
            removed: diff.removed,
            updated_at: Some(SystemTime::now() - Duration::from_secs(mins * 60)),
            path: format!("~/Projects/{project}-forks/{name}"),
            tasks: fork_tasks(name, done, running, failed),
            ..Default::default()
        }
    };
    // The last check runs coop keeps for a fork: a review that passed, a merge whose checks failed.
    let last = |project: &str, f: &Fork, kind: &str, mins: u64, failed: bool| {
        let list: Vec<Check> = demo_checks(project)
            .into_iter()
            .enumerate()
            .map(|(i, c)| {
                let last = i + 1 == demo_checks(project).len();
                let (state, exit) = if failed && last { (StepState::Failed, Some(2)) } else { (StepState::Passed, Some(0)) };
                Check { state, exit, ms: Some(14_000 + i as u64 * 61_000), ..c }
            })
            .collect();
        Some(LastChecks {
            at: Some(ago(mins * 60)),
            kind: kind.into(),
            commit: fork_sha(&f.name, f.done.saturating_sub(1) as usize, false),
            passed: !failed,
            conflict: false,
            conflict_files: Vec::new(),
            list,
        })
    };
    projects[0].forks = vec![
        fork("atlas-api", "quota", "claude@work", "ready", false, true, 25 * 60, 3),
        fork("atlas-api", "search", "codex@work", "running", true, false, 0, 3),
    ];
    projects[1].forks = vec![fork("ledger", "csv-export", "codex@work", "idle", false, false, 120, 2)];
    let mut calendar = fork("orbit-web", "calendar", "claude@personal", "failed", false, false, 24 * 60, 1);
    calendar.approval = Some(Box::new(Pending { reason: "Allow registry.yarnpkg.com".into(), ..Default::default() }));
    calendar.uncommitted = true;
    calendar.error = "iteration failed 5 times since the last success".into();
    calendar.last_checks = last("orbit-web", &calendar, "merge", 26 * 60, true);
    projects[2].forks = vec![calendar];
    let mut leases = fork("dispatch", "leases", "grok@default", "running", true, false, 0, 4);
    leases.last_checks = last("dispatch", &leases, "review", 44, false);
    projects[3].forks = vec![leases];
    let ahead = |subject: &str, signed: bool, mins: u64, rng: &mut Rng| Ahead {
        sha: sha(rng),
        subject: subject.into(),
        signed,
        at: ago(mins * 60),
    };
    let branches: [Vec<Ahead>; 4] = [
        vec![
            ahead("Reject a page size above the documented limit", true, 52, rng),
            ahead("Time out a stalled upstream after 30 seconds", true, 87, rng),
        ],
        vec![ahead("Refuse a negative quantity on a line item", true, 9, rng)],
        Vec::new(),
        vec![
            ahead("Wait for the queue to drain before shutdown", false, 22, rng),
            ahead("Cache the permission lookup per request", false, 152, rng),
            ahead("Stop logging the full request body", false, 190, rng),
        ],
    ];
    for (p, ahead) in projects.iter_mut().zip(branches) {
        p.branch = Some(Branch { name: "main".into(), upstream: "origin/main".into(), ahead, ..Default::default() });
    }
    let key_task = projects[0].tasks.iter_mut().find(|t| t.state == TaskState::Blocked).unwrap();
    key_task.docs.as_mut().unwrap().decision = "# Decision: keep the \"show key again\" button?\n\n## Why it is blocked\n\nA hashed key cannot be shown again. The settings page has a button that shows the current key, and three customers use it in their runbooks.\n\n## Options\n\n- **A.** Drop the button. A lost key is replaced with a new one.\n- **B.** Keep the button for 24 hours after creation by holding the key encrypted for that long, then store only the hash.\n- **C.** Keep encrypting and close this task.\n\n## Recommendation\n\nA. It is the smallest change, and it is what the three customers' own security reviews ask for. B keeps a second copy of every new key for a day, which is the risk this task exists to remove.".into();
    // What coop reads from that file: the options, the recommendation and the option it names.
    key_task.more.decision = Some(Arc::new(OpenDecision {
        question: "Keep the \"show key again\" button?".into(),
        why: "A hashed key cannot be shown again.".into(),
        total: 1,
        options: vec![
            "A. Drop the button. A lost key is replaced with a new one.".into(),
            "B. Keep the button for 24 hours after creation by holding the key encrypted for that long, then store only the hash.".into(),
            "C. Keep encrypting and close this task.".into(),
        ],
        recommendation: "A. It is the smallest change, and it is what the three customers' own security reviews ask for. \
                         B keeps a second copy of every new key for a day, which is the risk this task exists to remove."
            .into(),
        recommended: "A".into(),
        ..Default::default()
    }));
    let key_id = key_task.id.clone();
    let cal_task = projects[2].tasks.iter_mut().find(|t| t.state == TaskState::Blocked).unwrap();
    cal_task.docs.as_mut().unwrap().decision = "# Decision: which date library?\n\n## Why it is blocked\n\nThe calendar needs time zone math. The project has no date library today, and adding one is a dependency the owner approves.\n\n## Options\n\n- **A.** Temporal, with the polyfill until Safari ships it.\n- **B.** date-fns with date-fns-tz.\n\n## Recommendation\n\nA. The polyfill is removed later with no code change, and B's time zone add-on is a second dependency.".into();
    // It asks three things, one of them answered already.
    let ask = |number: usize, question: &str, why: &str, options: &[&str], recommendation: &str, answer: Option<&str>| Question {
        number,
        question: question.into(),
        why: why.into(),
        options: options.iter().map(|o| o.to_string()).collect(),
        recommendation: recommendation.into(),
        recommended: recommendation[..1].into(),
        answered: answer.is_some(),
        answer: answer.unwrap_or_default().into(),
        answer_source: "host".into(),
        question_key: String::new(),
    };
    let asks = vec![
        ask(
            1,
            "Which date library should the calendar use?",
            "The calendar needs time zone math, and the project has no date library today.",
            &["A. date-fns with its time zone add-on", "B. Luxon", "C. The built-in Intl and Temporal polyfill"],
            "A. It is the smallest and tree-shakes.",
            Some("A"),
        ),
        ask(
            2,
            "Which time zone does a new event start in?",
            "An event made on a phone abroad can land on the wrong day.",
            &["A. The viewer's own zone", "B. The calendar owner's zone"],
            "B. One calendar then reads the same for everyone.",
            None,
        ),
        ask(
            3,
            "Should past events be editable?",
            "Editing one rewrites the history other people already saw.",
            &["A. Yes, with a note that it changed", "B. No, only the owner may"],
            "A. A note keeps the history honest.",
            None,
        ),
    ];
    cal_task.more.decision = Some(Arc::new(OpenDecision {
        number: Some(2),
        question: asks[1].question.clone(),
        why: asks[1].why.clone(),
        total: 3,
        answered: 1,
        body: asks[1].body(),
        options: asks[1].options.clone(),
        recommendation: asks[1].recommendation.clone(),
        recommended: asks[1].recommended.clone(),
        question_key: String::new(),
        all: asks,
    }));
    let cal_id = cal_task.id.clone();
    // Assigned work remains open in the project until its fork merges.
    for p in &mut projects {
        for f in &mut p.forks {
            for assignment in &mut f.tasks {
                let t = if let Some(t) = p.tasks.iter_mut().find(|t| t.title == assignment.title) {
                    assignment.id.clone_from(&t.id);
                    t
                } else {
                    let mut t = task(&day_ago(0), &assignment.title, TaskState::InProgress, 0, 0);
                    t.id.clone_from(&assignment.id);
                    t.path = format!("{}/.agent/tasks/{}", p.path, t.id);
                    p.tasks.push(t);
                    p.tasks.last_mut().unwrap()
                };
                t.state = TaskState::InProgress;
                t.waits = None;
                t.fork = Some(f.name.clone());
                t.phase.clone_from(&assignment.phase);
                t.subtasks.clone_from(&assignment.subtasks);
                t.total = t.subtasks.len() as u32;
                t.done = t.subtasks.iter().filter(|s| s.0).count() as u32;
                t.docs = Some(docs_for(t, &p.name));
            }
        }
    }
    enrich(&mut projects);
    // The calendar task waited once before, on its first question; its current wait began at its last change.
    if let Some(t) = projects[2].tasks.iter_mut().find(|t| t.id == cal_id) {
        let asked = t.more.changed.unwrap_or_else(SystemTime::now);
        let hours = |h: u64| Duration::from_secs(h * 3600);
        t.more.blocked_periods =
            vec![BlockedPeriod { since: asked - hours(16), until: Some(asked - hours(9)) }, BlockedPeriod { since: asked, until: None }];
    }
    for p in &mut projects {
        p.recount();
    }
    w.projects = projects;

    let run =
        |id: &str, project: &str, kind, title: &str, step: &str, target: &str, mins: u64, tokens: u64, cost: f32, peers: Vec<Peer>| Run {
            id: id.into(),
            project: project.into(),
            kind,
            name: String::new(),
            agent: agent_of(target),
            title: title.into(),
            step: step.into(),
            target: target.into(),
            started: Some(ago(mins * 60 + 17)),
            tokens: Some(tokens),
            cost: Some(cost),
            last: String::new(),
            progress: None,
            egress: "filtered".into(),
            peers,
            task: String::new(),
            load: Series::default(),
            loading: false,
        };
    // The roles of coop's own frontier preset: two that only read, one that may edit.
    let peer = |role: &str, mode: RoleMode, target: &str| Peer { role: role.into(), mode, target: target.into(), busy: false };
    w.runs = vec![
        run(
            "a41c",
            "atlas-api",
            RunKind::Loop,
            "Retry webhook deliveries with backoff",
            "work",
            "claude:fable-5.2/high@work",
            38,
            1_840_000,
            6.42,
            vec![peer("critic", RoleMode::Consult, "codex:gpt-6.1-sol/xhigh"), peer("fast", RoleMode::Delegate, "codex:gpt-6-luna/xhigh")],
        ),
        run(
            "9e07",
            "ledger",
            RunKind::Loop,
            "Reject duplicate invoice numbers",
            "work",
            "codex:gpt-6-astra/high@work",
            12,
            610_000,
            2.18,
            vec![
                peer("thinker", RoleMode::Consult, "claude:fable-5.2/xhigh"),
                peer("critic", RoleMode::Consult, "codex:gpt-6.1-sol/xhigh"),
                peer("fast", RoleMode::Delegate, "codex:gpt-6-luna/xhigh"),
            ],
        ),
        run(
            "c2d8",
            "atlas-api",
            RunKind::Fork,
            "Move search indexing to a background job",
            "work",
            "codex:gpt-6-astra/xhigh@work",
            64,
            2_930_000,
            11.07,
            vec![],
        ),
        run(
            "51fb",
            "dispatch",
            RunKind::Fork,
            "Stop a job when its lease expires",
            "gate",
            "grok:grok-5/high@default",
            27,
            980_000,
            1.96,
            vec![],
        ),
        run("e7a0", "orbit-web", RunKind::Editor, "Editor session", "turn 14", "claude:opus-5.5/high@personal", 96, 420_000, 3.31, vec![]),
    ];
    for (r, name) in w.runs.iter_mut().zip(["loop", "loop", "fork search", "fork leases", "editor"]) {
        r.name = name.into();
    }
    w.runs[0].last = work_lines("atlas-api")[1].into();
    w.runs[1].last = "Read internal/invoice/number.go".into();
    w.runs[2].last = "Edit internal/search/indexer.go".into();
    w.runs[3].last = GATE[1].into();
    w.runs[4].last = "Edit src/components/FilterBar.tsx".into();
    for run in &mut w.runs {
        if let Some(t) = w
            .projects
            .iter_mut()
            .find(|p| p.name == run.project)
            .and_then(|p| p.tasks.iter_mut().find(|t| t.title == run.title && t.state == TaskState::InProgress))
        {
            t.worker = Some(format!("{} · {}", run.agent, run.name));
            run.task.clone_from(&t.id);
            run.progress = Some((t.done, t.total));
        }
    }

    w.needs = vec![
        Need {
            kind: NeedKind::Decision,
            title: "Keep the \"show key again\" button?".into(),
            project: "atlas-api".into(),
            detail: "A hashed key cannot be shown again.".into(),
            since: Some(ago(2 * 3600 + 400)),
            action: "Answer",
            argv: vec!["coop".into(), "tasks".into(), "unblock".into(), key_id.clone(), "A".into()],
            task: Some(key_id),
            fork: None,
        },
        // The task that asks three things: a row for each of the two still open.
        Need {
            kind: NeedKind::Decision,
            title: "Which time zone does a new event start in?".into(),
            project: "orbit-web".into(),
            detail: "Question 2 · 1 of 3 answered · An event made on a phone abroad can land on the wrong day.".into(),
            since: Some(ago(5 * 3600)),
            action: "Answer",
            argv: vec!["coop".into(), "tasks".into(), "unblock".into(), cal_id.clone(), "--question".into(), "2".into(), "B".into()],
            task: Some(cal_id.clone()),
            fork: None,
        },
        Need {
            kind: NeedKind::Decision,
            title: "Should past events be editable?".into(),
            project: "orbit-web".into(),
            detail: "Question 3 · 1 of 3 answered · Editing one rewrites the history other people already saw.".into(),
            since: Some(ago(5 * 3600)),
            action: "Answer",
            argv: vec!["coop".into(), "tasks".into(), "unblock".into(), cal_id.clone(), "--question".into(), "3".into(), "A".into()],
            task: Some(cal_id),
            fork: None,
        },
        Need {
            kind: NeedKind::SignIn,
            title: format!("codex@personal is {}", SIGNED_OUT.to_lowercase()),
            project: "This Mac".into(),
            detail: "The search fork uses codex@work.".into(),
            since: Some(ago(17 * 60)),
            action: "Sign in",
            argv: words("coop login codex@personal"),
            task: None,
            fork: None,
        },
    ];

    let mut reviews = w.projects.iter().flat_map(|p| p.forks.iter().filter_map(|f| f.review_need(&p.name)));
    if let Some(first) = reviews.next() {
        w.needs.insert(1, first);
    }
    w.needs.extend(reviews);

    w.net.sources = w
        .runs
        .iter()
        .map(|r| NetSource {
            record: r.id.clone(),
            refusals: Refusals { session: r.id.clone(), started: r.started, dns: Some(0), tls: Some(0), ..Default::default() },
            name: r.project.clone(),
            detail: if r.peers.is_empty() { r.name.clone() } else { format!("{} · {} roles", r.name, r.peers.len()) },
            project: r.project.clone(),
            run: r.id.clone(),
            agent: r.agent.clone(),
            live: true,
            ..Default::default()
        })
        .collect();
    let dest = |host: &str, port: u16, verdict, group: &'static str, reason: &str| Dest {
        host: host.into(),
        port,
        proto: if port == 443 { "TLS".into() } else { "TCP".into() },
        verdict,
        group,
        reason: reason.into(),
    };
    w.net.dests = vec![
        dest("api.anthropic.com", 443, Verdict::Allowed, "Model provider", "Claude's provider access"),
        dest("chatgpt.com", 443, Verdict::Allowed, "Model provider", "Codex's provider access"),
        dest("cli-chat-proxy.grok.com", 443, Verdict::Allowed, "Model provider", "Grok's provider access"),
        dest("github.com", 443, Verdict::Allowed, "Project rules", "approved rule"),
        dest("proxy.golang.org", 443, Verdict::Allowed, "Project rules", "approved rule"),
        dest("registry.npmjs.org", 443, Verdict::Allowed, "Project rules", "approved rule"),
        dest("docs.stripe.com", 443, Verdict::Allowed, "Project rules", "approved rule"),
        dest("registry.yarnpkg.com", 443, Verdict::Blocked, "Blocked", ""),
        dest("telemetry.vendor-sdk.io", 443, Verdict::Blocked, "Blocked", ""),
        dest("169.254.169.254", 80, Verdict::Blocked, "Blocked", "link-local address"),
    ];
    // What the policy allows, used or not: each agent's provider access, and
    // the rules each project approved.
    let provider =
        |agent: &str, host: &str| Rule { host: host.into(), ports: vec![443], proto: "TLS".into(), agent: agent.into(), pending: false };
    w.provider_rules = vec![
        provider("claude", "api.anthropic.com"),
        provider("claude", "mcp-proxy.anthropic.com"),
        provider("claude", "downloads.claude.ai"),
        provider("codex", "chatgpt.com"),
        provider("grok", "cli-chat-proxy.grok.com"),
        provider("grok", "code.grok.com"),
        provider("antigravity", "daily-cloudcode-pa.googleapis.com"),
        provider("antigravity", "www.googleapis.com"),
    ];
    let approved: [&[&str]; 4] = [
        &["github.com", "proxy.golang.org", "sum.golang.org", "vuln.go.dev"],
        &["github.com", "proxy.golang.org", "sum.golang.org", "docs.stripe.com"],
        &["github.com", "registry.npmjs.org"],
        &["github.com", "proxy.golang.org", "sum.golang.org"],
    ];
    for (p, hosts) in w.projects.iter_mut().zip(approved) {
        p.policy = Some(Policy {
            mode: "filtered".into(),
            summary: "New runs reach only your agent's provider and the traffic this project approved.".into(),
            rules: hosts
                .iter()
                .map(|h| Rule { host: h.to_string(), ports: vec![443], proto: "TLS".into(), agent: String::new(), pending: false })
                .collect(),
            attention: String::new(),
            pending: None,
            services_need_rules: false,
            missing_files: Vec::new(),
        });
    }
    // One project whose file asks for more than was approved.
    if let Some(policy) = w.projects.get_mut(1).and_then(|p| p.policy.as_mut()) {
        let rule =
            |host: &str, port, pending| Rule { host: host.into(), ports: vec![port], proto: "TLS".into(), agent: String::new(), pending };
        let add = vec![rule("api.stripe.com", 443, true), rule("files.stripe.com", 443, true)];
        policy.attention = "New runs need your approval. Network rules changed since your last approval.".into();
        policy.rules.extend(add.clone());
        policy.pending = Some(Pending {
            headline: "New runs need your approval".into(),
            reason: "Network rules changed since your last approval.".into(),
            refused: false,
            runs_on_approval: false,
            mode: "filtered".into(),
            requested_mode: "filtered".into(),
            add,
            remove: vec![rule("docs.stripe.com", 443, false)],
        });
    }
    approval_needs(&mut w);
    // (box, destination, steady bytes/s, burst bytes/s). Boxes are in the
    // order of `w.runs`: atlas-api loop, ledger loop, fork search, fork leases, editor.
    let wiring: &[(usize, usize, f32, f32)] = &[
        (0, 0, 46_000.0, 120_000.0),
        (0, 3, 2_500.0, 90_000.0),
        (0, 4, 900.0, 260_000.0),
        (1, 1, 52_000.0, 140_000.0),
        (1, 0, 14_000.0, 60_000.0),
        (1, 2, 7_000.0, 30_000.0),
        (1, 6, 600.0, 70_000.0),
        (2, 1, 38_000.0, 110_000.0),
        (2, 4, 900.0, 320_000.0),
        (2, 3, 1_800.0, 80_000.0),
        (3, 2, 24_000.0, 70_000.0),
        (3, 4, 700.0, 240_000.0),
        (4, 0, 21_000.0, 90_000.0),
        (4, 5, 900.0, 300_000.0),
        (4, 7, 0.0, 0.0),
        (2, 8, 0.0, 0.0),
        (3, 9, 0.0, 0.0),
    ];
    let links: Vec<Wire> =
        wiring.iter().map(|&(src, dst, base, burst)| Wire { src, dst, rate: base, target: base, base, burst, hold: 0.0 }).collect();
    w.net.links = wiring
        .iter()
        .map(|&(src, dst, base, _)| {
            let recv = if base > 0.0 { (rng.range(2.0, 60.0) * 1e6) as u64 } else { 0 };
            Link {
                src,
                dst,
                conns: if base > 0.0 { 20 + rng.below(180) as u32 } else { 2 + rng.below(9) as u32 },
                sent: recv / (6 + rng.below(20) as u64),
                recv,
                seen: f64::MIN,
                hist: Series::default(),
            }
        })
        .collect();
    for link in &mut w.net.links {
        let d = &w.net.dests[link.dst];
        if d.verdict == Verdict::Blocked {
            let refusals = &mut w.net.sources[link.src].refusals;
            for n in 0..link.conns {
                let seconds = 120 + ((n * 113 + (link.src as u32 + 1) * 41) % 560);
                refusals.events.push(blocked_attempt(d, SystemTime::now() - Duration::from_secs(seconds as u64)));
            }
            if d.proto == "TLS" {
                *refusals.tls.get_or_insert(0) += link.conns as u64;
            }
            // Older attempts over the past week, so history has days to chart. The link counts
            // them too: a link's tally and its source's attempts are the same attempts.
            let older = (link.conns / 3).max(2);
            for n in 0..older {
                let hours = 6 + (n * 37 + link.src as u32 * 11) % 160;
                refusals.events.push(blocked_attempt(d, SystemTime::now() - Duration::from_secs(hours as u64 * 3600)));
            }
            link.conns += older;
        }
    }
    // co:op's own check of the rules when a box starts: blocked on purpose, not by an agent.
    if let Some(first) = w.runs.first() {
        let probe = Dest { host: "example.org".into(), port: 443, proto: "TLS".into(), verdict: Verdict::Blocked, group: "Blocked", reason: String::new() };
        let mut refusals = Refusals { setup: true, session: "setup-check".into(), ..Default::default() };
        for n in 0..12u64 {
            refusals.events.push(blocked_attempt(&probe, SystemTime::now() - Duration::from_secs(3600 * (2 + n * 13))));
        }
        w.net.sources.push(NetSource {
            record: "setup-check".into(),
            refusals,
            name: first.project.clone(),
            detail: "Setup check".into(),
            project: first.project.clone(),
            run: "setup-check".into(),
            ..Default::default()
        });
    }
    w.net.lag = 0.45;
    // The sessions ran before the window opened: the log keeps only the newest of what they did.
    for (i, source) in w.net.sources.iter_mut().enumerate() {
        source.events = w.net.links.iter().filter(|l| l.src == i).map(|l| l.conns as usize).sum();
    }
    for r in &w.runs {
        if let Some(started) = r.started {
            Arc::make_mut(&mut w.net.runs).push(NetRun {
                path: String::new(),
                id: r.id.clone(),
                project: r.project.clone(),
                started,
                live: true,
                ssh_only: None,
            });
        }
    }

    for (name, group, role, cpu, gb) in BOXES {
        w.boxes.push(sim_box(name, group, role, *cpu, *gb, w.boxes.len(), rng.below(90) as u32));
    }
    for p in &mut w.projects {
        p.compose = BOXES.iter().any(|b| b.1 == p.name && b.2.starts_with("service"));
    }

    let limit = |label: &str, used: f32, note: &str| Limit { label: label.into(), used: Some(used), note: note.into(), resets: None };
    // Refreshed that many minutes ago.
    let acct = |name: &str, ok: bool, refreshed: u64, default: bool, limits: Vec<Limit>, est: &str| Account {
        name: name.into(),
        ok,
        status: String::new(),
        refreshed: Some(SystemTime::now() - Duration::from_secs(refreshed * 60)),
        default,
        limits,
        facts: Vec::new(),
        plan: if ok { "max".into() } else { String::new() },
        estimate: Some(est.into()),
        command: if ok { None } else { Some(format!("coop login {name}")) },
        server: None,
    };
    w.providers = vec![
        Provider {
            name: "Claude".into(),
            accounts: vec![
                acct(
                    "work",
                    true,
                    12,
                    true,
                    vec![
                        limit("Weekly", 62.0, "resets in 2d 4h"),
                        limit("Fable", 41.0, "resets in 2d 4h"),
                        limit("5-hour", 78.0, "resets in 1h 12m"),
                    ],
                    "≈$1,284/30d",
                ),
                acct(
                    "personal",
                    true,
                    180,
                    false,
                    vec![limit("Weekly", 18.0, "resets in 4d 9h"), limit("5-hour", 9.0, "resets in 3h 40m")],
                    "≈$212/30d",
                ),
            ],
            subtotal: Some("≈$1,496/30d".into()),
        },
        Provider {
            name: "Codex".into(),
            accounts: vec![
                Account {
                    facts: vec![("Banked resets".into(), "2 · first expires Dec 20, 09:00".into())],
                    ..acct(
                        "work",
                        true,
                        60,
                        true,
                        vec![limit("Weekly", 87.0, "resets in 1d 2h"), limit("5-hour", 54.0, "resets in 2h 05m")],
                        "≈$903/30d",
                    )
                },
                Account {
                    name: "personal".into(),
                    ok: false,
                    status: SIGNED_OUT.into(),
                    command: Some("coop login codex@personal".into()),
                    estimate: Some("≈$48/30d".into()),
                    ..Default::default()
                },
                Account { name: "openrouter".into(), ok: true, refreshed: Some(SystemTime::now() - Duration::from_secs(40 * 60)), server: Some("openrouter".into()), limits: vec![Limit { label: "Credit".into(), used: Some(62.), note: "$28.51 left of $75.00".into(), resets: None }, Limit { label: "Key limit, monthly".into(), used: Some(31.), note: "$6.94 left of $10.00".into(), resets: None }], ..Default::default() },
            ],
            subtotal: Some("≈$951/30d".into()),
        },
        Provider {
            name: "Grok".into(),
            accounts: vec![acct(
                "default",
                true,
                240,
                true,
                vec![limit("Weekly credits", 35.0, "resets in 2d 0h")],
                "≈$96/30d",
            )],
            subtotal: Some("≈$96/30d".into()),
        },
        Provider {
            name: "Antigravity".into(),
            accounts: vec![acct(
                "default",
                true,
                57,
                true,
                vec![limit("Gemini models · weekly", 2.0, "resets in 3d 10h")],
                "≈$7/30d",
            )],
            subtotal: Some("≈$7/30d".into()),
        },
    ];
    w.total_estimate = Some("$2,550/30d".into());
    w.estimate_why = "212 requests have no known price".into();
    w.usage_loaded = true;

    let commits: &[(u64, &str, &str)] = &[
        (140, "atlas-api", "Return 404, not 500, for an unknown customer"),
        (520, "ledger", "Refuse a negative quantity on a line item"),
        (1300, "dispatch", "Wait for the queue to drain before shutdown"),
        (3100, "atlas-api", "Reject a page size above the documented limit"),
        (5200, "atlas-api", "Time out a stalled upstream after 30 seconds"),
        (9100, "dispatch", "Cache the permission lookup per request"),
    ];
    for (secs, project, text) in commits {
        // One that waits to be pushed is that same commit, as in Git, so Review lists it under
        // Not pushed only. The draw stays, so the rest of the simulation draws what it did.
        let tag = sha(rng);
        let ahead = w.project(project).and_then(|p| p.branch.as_ref()).and_then(|b| b.ahead.iter().find(|c| c.subject == *text));
        let (tag, at) = ahead.map_or((tag, ago(*secs)), |c| (c.sha.clone(), c.at));
        w.shipped.push(shipped(project, text, &tag, at));
    }
    let today = local_day(SystemTime::now());
    w.days = (0..14).map(|i| day_label(today - 13 + i)).collect();
    for p in &w.projects {
        for (n, t) in p.tasks.iter().filter(|t| t.state == TaskState::Done).enumerate() {
            let Some(at) = t.more.changed else { continue };
            // Every third was written hours before it reached main, as a fork's commit waits for review.
            let authored = if n % 3 == 1 { at - Duration::from_secs(9 * 3600) } else { at };
            // A task closed by a commit that waits to be pushed: that commit, as Review lists it.
            let tag = sha(rng);
            let tag = p.branch.iter().flat_map(|b| &b.ahead).find(|c| c.subject == t.title).map_or(tag, |c| c.sha.clone());
            w.shipped.push(Shipped { task: t.id.clone(), authored, ..shipped(&p.name, &t.title, &tag, at) });
        }
    }
    w.shipped.sort_by_key(|c| std::cmp::Reverse(c.at));
    // The history holds the task commits and the commits people made without a task, older ones too.
    let plain: &[(u64, &str, &str, &str)] = &[
        (2_400, "ledger", "Bump the Postgres driver to 1.14.2 (#212)", "Sam Ortiz"),
        (7_800, "atlas-api", "Merge the billing webhooks pull request", "Riley Chen"),
        (40_000, "orbit-web", "Tighten the spacing on the invoice table", "Ana Silva"),
        (130_000, "dispatch", "Rename the retry setting to max_attempts", "Sam Ortiz"),
        (400_000, "atlas-api", "Update the API reference for v2.3", "Riley Chen"),
        (1_500_000, "ledger", "Split the reports module", "Ana Silva"),
        (2_600_000, "orbit-web", "Move the build to Vite 7", "Sam Ortiz"),
        (4_000_000, "atlas-api", "Release v2.2.0", "Riley Chen"),
    ];
    w.history = w.shipped.clone();
    for (secs, project, text, author) in plain {
        let c = shipped(project, text, &sha(rng), ago(*secs));
        w.history.push(Shipped { task: String::new(), author: author.to_string(), coauthors: Vec::new(), ..c });
    }
    w.history.sort_by_key(|c| std::cmp::Reverse(c.at));
    // A fork's finished tasks are committed in the fork and wait there to land, a few hours apart.
    // Their shas come from a generator of their own, so the rest of the simulation draws what it did.
    let forked = &mut Rng(0x9e37_79b9_7f4a_7c15);
    for p in &w.projects {
        for f in &p.forks {
            let finished = p.tasks.iter().filter(|t| t.fork.as_ref() == Some(&f.name) && t.total > 0 && t.done == t.total);
            for (n, t) in finished.enumerate() {
                let at = ago(3 * 3600 + n as u64 * 4 * 3600);
                let state = Landed::Fork(f.standing().into());
                let c = shipped(&p.name, &t.title, &sha(forked), at);
                w.unlanded.push(Shipped { task: t.id.clone(), landed: Some(state), fork: Some(f.name.clone()), release: None, ..c });
            }
        }
    }
    unsigned_needs(&mut w, SystemTime::now());
    // Tests see the simulation as it is, whatever the shell running them has set.
    grow(&mut w, if cfg!(test) { None } else { std::env::var("COOP_GUI_GROW").ok() }.as_deref());
    (w, links)
}

/// `COOP_GUI_GROW`, for a screenshot of what the simulation has too little of: a comma list of
/// "runs" (atlas-api gets twenty more boxes), "long-name" (a need from a project with a
/// 60-character name), "accounts" (twenty accounts), "providers" (a fifth provider), "needs"
/// (thirty more needs, of every kind), "hosts" (sixteen more hosts reached), "net-runs" (forty
/// ended network runs), "ports" (five ports on atlas-api's database), "low-ports" (five on
/// ledger's, whose ports menu opens near the bottom of a short window) "priorities" (a high and
/// a low priority todo task), "box-run" (a plain `coop run` box first on Overview) and "sparse" (a
/// changed sparse checkout in every project, `sparse_checkout`).
fn grow(w: &mut World, spec: Option<&str>) {
    let Some(spec) = spec else { return };
    for key in spec.split(',') {
        match key {
            "runs" => {
                let base = w.runs[0].clone();
                w.runs.extend((1..=20).map(|n| Run {
                    id: format!("b{n:03}"),
                    kind: RunKind::Run,
                    name: format!("box {n}"),
                    title: format!("coop run {n}"),
                    step: String::new(),
                    task: String::new(),
                    progress: None,
                    peers: Vec::new(),
                    ..base.clone()
                }));
            }
            "box-run" => {
                let base = w.runs[0].clone();
                w.runs.insert(0, Run { id: "b000".into(), kind: RunKind::Run, name: "box".into(), title: "coop run".into(), peers: Vec::new(), ..base });
            }
            "priorities" => {
                for (title, priority) in [("Add a request ID to every log line", "high"), ("Lock a closed period against edits", "low")] {
                    if let Some(t) = w.projects.iter_mut().flat_map(|p| p.tasks.iter_mut()).find(|t| t.title == title) {
                        t.more.priority = priority.into();
                    }
                }
            }
            "long-name" => {
                if let Some(n) = w.needs.iter().find(|n| n.kind == NeedKind::SignIn) {
                    let project = "orbit-web-worktree-for-the-calendar-time-zone-rework-2026-q4".into();
                    w.needs.insert(0, Need { project, ..n.clone() });
                }
            }
            "accounts" => {
                for (p, more) in w.providers.iter_mut().zip([5, 5, 4]) {
                    let base = p.accounts[0].clone();
                    p.accounts.extend((1..=more).map(|n| Account {
                        name: format!("team-{n}"),
                        default: false,
                        limits: base
                            .limits
                            .iter()
                            .map(|l| Limit { used: l.used.map(|u| (u + 17.0 * n as f32) % 100.0), ..l.clone() })
                            .collect(),
                        ..base.clone()
                    }));
                }
            }
            "providers" => {
                let base = w.providers[2].clone();
                w.providers.push(Provider { name: "Kimi".into(), ..base });
            }
            "hosts" => {
                for n in 1..=16 {
                    let host = format!("mirror-{n}.packages.example.com");
                    let (proto, reason) = ("TLS".to_string(), String::new());
                    w.net.dests.push(Dest { host, port: 443, proto, verdict: Verdict::Allowed, group: "Project rules", reason });
                    let dst = w.net.dests.len() - 1;
                    for src in [0, 1] {
                        let hist = Series::default();
                        w.net.links.push(Link { src, dst, conns: 3, sent: 4_000, recv: 90_000, seen: f64::MIN, hist });
                    }
                }
            }
            "ports" | "low-ports" => {
                let at = if key == "ports" { "atlas-api-postgres" } else { "ledger-postgres" };
                if let Some(b) = w.boxes.iter_mut().find(|b| b.container == at) {
                    b.ports = (0..5).map(|i| format!("localhost:{}", 31372 + i)).collect();
                }
            }
            "net-runs" => {
                let names: Vec<String> = w.projects.iter().map(|p| p.name.clone()).collect();
                let runs = Arc::make_mut(&mut w.net.runs);
                for n in 1..=40 {
                    runs.push(NetRun {
                        path: String::new(),
                        id: format!("{n:02}e7c41a9d"),
                        ssh_only: (n == 34).then_some((2, 1)),
                        project: names[n % names.len()].clone(),
                        started: SystemTime::now() - Duration::from_secs(n as u64 * 5400),
                        live: false,
                    });
                }
            }
            "needs" => {
                let kinds = [
                    NeedKind::Decision,
                    NeedKind::Host,
                    NeedKind::Review,
                    NeedKind::SignIn,
                    NeedKind::Approval,
                    NeedKind::Unsigned,
                    NeedKind::Files,
                    NeedKind::Reply,
                ];
                let base = w.needs[1].clone();
                w.needs.extend((1..=30).map(|n| Need {
                    kind: kinds[n % kinds.len()],
                    title: format!("Simulated need {n}"),
                    since: Some(ago(n as u64 * 600)),
                    ..base.clone()
                }));
            }
            _ => {}
        }
    }
}

impl Sim {
    /// Advances the world by `dt` seconds to app-clock time `t`. The clock is a
    /// parameter so the first frame can start with two minutes of history.
    fn step(&mut self, w: &mut World, dt: f32, t: f64, history: bool) {
        let wall = SystemTime::now() - Duration::from_secs_f64((now() - t).max(0.0));
        let rng = &mut self.rng;

        // Traffic: each link drifts around its steady rate and bursts now and then.
        let Net { sources, dests, links, log, blocks, .. } = &mut w.net;
        let event = |src: &NetSource, d: &Dest, verdict: Verdict, bytes: Option<u64>| NetEvent {
            aside: false,
            request: String::new(),
            record: src.run.clone(),
            t,
            at: wall,
            project: src.project.clone(),
            run: src.run.clone(),
            source: format!("{} · {}", src.name, src.detail.split(" · ").next().unwrap_or("")),
            host: d.host.clone(),
            port: d.port,
            proto: d.proto.clone(),
            verdict,
            bytes,
            note: if verdict == Verdict::Blocked { d.reason.clone() } else { String::new() },
            unnamed: false,
        };
        let mut src_rate = vec![0.0f32; sources.len()];
        for (wire, link) in self.links.iter_mut().zip(links.iter_mut()) {
            if !sources[wire.src].live || wire.base == 0.0 {
                continue;
            }
            wire.hold -= dt;
            if wire.hold <= 0.0 {
                if rng.chance(0.14) {
                    wire.target = wire.burst * rng.range(0.35, 1.0);
                    wire.hold = rng.range(1.0, 3.2);
                } else {
                    wire.target = wire.base * rng.range(0.25, 1.7);
                    wire.hold = rng.range(1.5, 6.0);
                }
            }
            wire.rate += (wire.target - wire.rate) * (1.0 - (-dt * 3.2).exp());
            let rate = (wire.rate * rng.range(0.94, 1.06)).max(0.0);
            link.hist.push(t, rate);
            link.recv += (rate * dt * 0.86) as u64;
            link.sent += (rate * dt * 0.14) as u64;
            src_rate[wire.src] += rate;
            let burst = rate > wire.base * 2.5 && rng.chance(0.10);
            if burst || rng.chance(0.006) {
                link.conns += 1;
                link.seen = t;
                let bytes = if burst { rate * rng.range(0.4, 2.2) } else { wire.base * rng.range(0.5, 6.0) };
                sources[wire.src].events += 1;
                push_event(Arc::make_mut(log), event(&sources[wire.src], &dests[wire.dst], Verdict::Allowed, Some(bytes as u64)));
            }
        }
        self.block_in -= dt;
        if self.block_in <= 0.0 {
            self.block_in = rng.range(3.5, 9.0);
            let refused: Vec<usize> =
                self.links.iter().enumerate().filter(|(_, l)| l.base == 0.0 && sources[l.src].live).map(|(i, _)| i).collect();
            if !refused.is_empty() {
                let i = *rng.pick(&refused);
                links[i].conns += 1;
                links[i].seen = t;
                let d = &dests[self.links[i].dst];
                sources[self.links[i].src].events += 1;
                let refused = &mut sources[self.links[i].src].refusals;
                refused.events.push(blocked_attempt(d, wall));
                if d.proto == "TLS" {
                    *refused.tls.get_or_insert(0) += 1;
                }
                let blocked = event(&sources[self.links[i].src], &dests[self.links[i].dst], Verdict::Blocked, None);
                blocks.push_front(blocked.clone());
                blocks.truncate(300);
                push_event(Arc::make_mut(log), blocked);
            }
        }
        let (mut rx, mut tx) = (0.0f32, 0.0f32);
        for (source, rate) in sources.iter_mut().zip(&src_rate) {
            source.rx.push(t, rate * 0.86);
            source.tx.push(t, rate * 0.14);
            rx += rate * 0.86;
            tx += rate * 0.14;
        }
        self.src_rate = src_rate;

        // Boxes follow their run's step: a gate is the busy part.
        let mut total_cpu = 0.0;
        // With no session sending, a box outside any session sends nothing either.
        let sending = w.net.sources.iter().any(|s| s.live);
        for b in &mut w.boxes {
            let busy = w.runs.iter().any(|r| b.name.ends_with(&r.id) && r.step == "gate");
            let (lo, hi) = match (b.role.as_str(), busy) {
                (role, true) if agent_box(role) => (180.0, 420.0),
                (role, false) if agent_box(role) => (8.0, 85.0),
                ("service", _) => (0.5, 9.0),
                _ => (1.0, 7.0),
            };
            let target = rng.range(lo, hi);
            b.cpu += (target - b.cpu) * 0.12;
            b.mem = ((b.mem as f32) * rng.range(0.997, 1.0035)).clamp(3.0e7, 5.5e9) as u64;
            let source = b.run.as_ref().and_then(|run| w.net.sources.iter().position(|s| &s.run == run));
            let src_rate = match source {
                Some(i) => self.src_rate.get(i).copied().unwrap_or(0.0),
                None if sending => rng.range(0.0, 1800.0),
                None => 0.0,
            };
            b.rx_rate = if b.role == "network filter" { rx } else { src_rate * 0.86 };
            b.tx_rate = if b.role == "network filter" { tx } else { src_rate * 0.14 };
            total_cpu += b.cpu;
        }

        self.sample_in -= dt;
        if self.sample_in <= 0.0 {
            self.sample_in = 1.0;
            for b in &mut w.boxes {
                b.cpu_hist.push(t, b.cpu);
                b.mem_hist.push(t, (b.mem as f64 / 1e6) as f32);
                b.rx_hist.push(t, b.rx_rate);
                b.tx_hist.push(t, b.tx_rate);
            }
            w.cpu_hist.push(t, total_cpu);
            w.running_hist.push(t, w.runs.len() as f32);
            for r in &mut w.runs {
                let Some(i) = w.net.sources.iter().position(|s| s.run == r.id) else { continue };
                r.load.push(t, self.src_rate.get(i).copied().unwrap_or(0.0));
            }
            for p in &mut w.providers {
                for a in &mut p.accounts {
                    for l in &mut a.limits {
                        // A balance in money keeps the amount its note says.
                        if l.money().is_some() {
                            continue;
                        }
                        if let Some(u) = &mut l.used {
                            *u = (*u + rng.range(0.0, 0.035)).min(100.0);
                        }
                    }
                }
            }
        }

        // Backfill charts without finishing people's example tasks before the first frame.
        if history {
            return;
        }

        // A fork worker can leave the list when it finishes its last assignment.
        for i in (0..w.runs.len()).rev() {
            if let Some(tok) = &mut w.runs[i].tokens {
                let add = (rng.range(200.0, 2600.0) * dt) as u64;
                *tok += add;
                if let Some(c) = &mut w.runs[i].cost {
                    *c += add as f32 * 3.4e-6;
                }
            }
            for p in &mut w.runs[i].peers {
                if rng.chance(0.03) {
                    p.busy = !p.busy;
                }
            }
            let Some(slot) = w.net.sources.iter().position(|s| s.run == w.runs[i].id) else { continue };
            self.timers[slot] -= dt;
            let step = w.runs[i].step.clone();
            if rng.chance(0.07) {
                w.runs[i].last = match step.as_str() {
                    "gate" => rng.pick(GATE).to_string(),
                    "review" => rng.pick(REVIEW).to_string(),
                    _ => rng.pick(work_lines(&w.runs[i].project)).to_string(),
                };
            }
            if self.timers[slot] > 0.0 || w.runs[i].kind == RunKind::Editor {
                if w.runs[i].kind == RunKind::Editor && self.timers[slot] <= 0.0 {
                    self.timers[slot] = rng.range(20.0, 45.0);
                    let turn: u32 = step.trim_start_matches("turn ").parse().unwrap_or(14);
                    w.runs[i].step = format!("turn {}", turn + 1);
                }
                continue;
            }
            let project = w.runs[i].project.clone();
            let task = w.runs[i].task.clone();
            match step.as_str() {
                "work" => {
                    w.runs[i].step = "gate".into();
                    w.runs[i].last = GATE[0].into();
                    self.timers[slot] = rng.range(7.0, 12.0);
                    tick_subtask(w, &project, &task, false);
                }
                "gate" => {
                    w.runs[i].step = "review".into();
                    w.runs[i].last = REVIEW[0].into();
                    self.timers[slot] = rng.range(7.0, 11.0);
                    tick_subtask(w, &project, &task, false);
                }
                _ => {
                    tick_subtask(w, &project, &task, true);
                    if w.runs[i].kind == RunKind::Fork {
                        let name = w.runs[i].name.trim_start_matches("fork ").to_owned();
                        finish_fork(w, &project, &name, wall);
                        continue;
                    }
                    let title = w.runs[i].title.clone();
                    let tag = sha(rng);
                    if w.runs[i].kind == RunKind::Loop
                        && let Some(branch) = w.projects.iter_mut().find(|p| p.name == project).and_then(|p| p.branch.as_mut())
                    {
                        branch.ahead.insert(0, Ahead { sha: tag.clone(), subject: title.clone(), signed: project != "dispatch", at: wall });
                        // The oldest ones count as pushed, so the list stays short.
                        branch.ahead.truncate(8);
                    }
                    w.shipped.insert(0, Shipped { task: task.clone(), ..shipped(&project, &title, &tag, wall) });
                    w.shipped.truncate(120);
                    w.history.insert(0, w.shipped[0].clone());
                    w.history.truncate(160);
                    self.commits += 1;
                    let worker = finish_task(w, &project, &task);
                    let (id, next, total) = next_task(w, &project, worker, rng);
                    w.runs[i].task = id;
                    w.runs[i].title = next;
                    w.runs[i].progress = (total > 0).then_some((0, total));
                    w.runs[i].step = "work".into();
                    w.runs[i].last = work_lines(&project)[0].into();
                    self.timers[slot] = rng.range(26.0, 48.0);
                }
            }
        }
        for i in 0..w.runs.len() {
            if w.runs[i].step == "work" && rng.chance(0.012) {
                let (project, task) = (w.runs[i].project.clone(), w.runs[i].task.clone());
                tick_subtask(w, &project, &task, false);
            }
        }

        // Commits made in a box are unsigned until you sign them. A while
        // after dispatch's are signed, its loop makes more.
        self.need_in -= dt;
        if let Some(branch) = w.projects.iter_mut().find(|p| p.name == "dispatch").and_then(|p| p.branch.as_mut()) {
            if branch.without_signature() > 0 {
                self.need_in = rng.range(35.0, 55.0);
            } else if self.need_in <= 0.0 {
                let tag = sha(rng);
                branch.ahead.insert(
                    0,
                    Ahead { sha: tag, subject: TODO_POOL[self.commits as usize % TODO_POOL.len()].into(), signed: false, at: wall },
                );
            }
        }
        unsigned_needs(w, wall);
        land_rounds(w, t, wall);
    }
}

/// One "sign these" item per project whose branch has unsigned commits.
fn unsigned_needs(w: &mut World, at: SystemTime) {
    for p in &w.projects {
        let unsigned = p.branch.as_ref().map(|b| b.unsigned()).unwrap_or(0);
        let have = w.needs.iter().position(|n| n.kind == NeedKind::Unsigned && n.project == p.name);
        let title = |n| {
            if n == 1 { "1 commit on main waits for your signature".into() } else { format!("{n} commits on main wait for your signature") }
        };
        match (unsigned, have) {
            (0, Some(i)) => {
                w.needs.remove(i);
            }
            (n, Some(i)) => w.needs[i].title = title(n),
            (n, None) if n > 0 => w.needs.insert(
                1.min(w.needs.len()),
                Need {
                    kind: NeedKind::Unsigned,
                    title: title(n),
                    project: p.name.clone(),
                    detail: "Made in a box, which holds no signing key".into(),
                    since: Some(at),
                    action: "Sign",
                    argv: words("coop sign"),
                    task: None,
                    fork: None,
                },
            ),
            _ => {}
        }
    }
}

fn push_event(log: &mut VecDeque<NetEvent>, e: NetEvent) {
    log.push_front(e);
    log.truncate(160);
}

fn tick_subtask(w: &mut World, project: &str, id: &str, all: bool) {
    let Some(p) = w.projects.iter_mut().find(|p| p.name == project) else { return };
    let name = p.name.clone();
    if let Some(t) = p.tasks.iter_mut().find(|t| t.id == id && t.state == TaskState::InProgress) {
        t.done = if all { t.total } else { (t.done + 1).min(t.total.saturating_sub(1)) };
        t.more.changed = Some(SystemTime::now());
        for (i, step) in t.subtasks.iter_mut().enumerate() {
            step.0 = i < t.done as usize;
        }
        if let Some(run) = w.runs.iter_mut().find(|r| r.project == project && r.task == id) {
            run.progress = (t.total > 0).then_some((t.done, t.total));
        }
        if let Some(a) = p.forks.iter_mut().flat_map(|f| &mut f.tasks).find(|a| a.id == id) {
            a.subtasks.clone_from(&t.subtasks);
        }
        t.docs = Some(docs_for(t, &name));
    }
}

fn finish_task(w: &mut World, project: &str, id: &str) -> Option<String> {
    let p = w.projects.iter_mut().find(|p| p.name == project)?;
    let name = p.name.clone();
    let i = p.tasks.iter().position(|t| t.id == id && t.state == TaskState::InProgress)?;
    let mut t = p.tasks.remove(i);
    let worker = t.worker.take();
    t.fork = None;
    t.phase.clear();
    t.state = TaskState::Done;
    t.done = t.total;
    t.more.changed = Some(SystemTime::now());
    t.docs = Some(docs_for(&t, &name));
    let at = p.tasks.iter().position(|t| t.state == TaskState::Done).unwrap_or(p.tasks.len());
    p.tasks.insert(at, t);
    p.counts[3] += 1;
    for waiting in p.tasks.iter_mut().filter(|t| t.more.waits_on.as_deref() == Some(id)) {
        waiting.more.waits_on = None;
        waiting.waits = None;
    }
    p.recount();
    worker
}

fn next_task(w: &mut World, project: &str, worker: Option<String>, rng: &mut Rng) -> (String, String, u32) {
    // A title open in another project is skipped, so the board of every
    // project never shows the same card twice.
    let elsewhere: Vec<String> = w
        .projects
        .iter()
        .filter(|p| p.name != project)
        .flat_map(|p| p.tasks.iter().filter(|t| t.state != TaskState::Done).map(|t| t.title.clone()))
        .collect();
    let Some(p) = w.projects.iter_mut().find(|p| p.name == project) else { return Default::default() };
    let name = p.name.clone();
    if p.tasks.iter().filter(|t| t.state == TaskState::Todo && t.waits.is_none()).count() < 2 {
        // File the next unused title. Once every title has been used, an old
        // finished one is filed again, so the simulation never runs dry.
        let start = rng.below(TODO_POOL.len());
        let pool =
            (0..TODO_POOL.len()).map(|i| TODO_POOL[(start + i) % TODO_POOL.len()]).filter(|title| !elsewhere.iter().any(|t| t == title));
        let fresh = pool.clone().find(|title| !p.tasks.iter().any(|t| t.title == *title));
        let title =
            fresh.or_else(|| pool.clone().find(|title| p.tasks.iter().filter(|t| t.title == *title).all(|t| t.state == TaskState::Done)));
        if let Some(title) = title {
            p.tasks.retain(|t| t.title != title);
            let mut t = task(&day_ago(0), title, TaskState::Todo, 0, 2 + rng.below(3) as u32);
            t.docs = Some(docs_for(&t, &name));
            t.path = format!("~/Projects/{name}/.agent/tasks/{}", t.id);
            let at = p.tasks.iter().position(|t| t.state == TaskState::Done).unwrap_or(p.tasks.len());
            p.tasks.insert(at, t);
        }
    }
    let next = match p.tasks.iter_mut().find(|t| t.state == TaskState::Todo && t.waits.is_none()) {
        Some(t) => {
            t.state = TaskState::InProgress;
            t.worker = worker;
            t.more.changed = Some(SystemTime::now());
            t.done = 0;
            t.docs = Some(docs_for(t, &name));
            (t.id.clone(), t.title.clone(), t.total)
        }
        None => Default::default(),
    };
    p.recount();
    next
}

/// Puts the simulated world back as it was seeded, for a self-test flow that needs every kind of
/// need, fork and task the seed has after earlier checks used them up. The seed is the same each
/// time, so the simulation's own links still fit it.
pub fn reseed(shared: &Shared) {
    let (world, _) = seed(&mut Rng(0x9E3779B97F4A7C15));
    shared.update(|w| *w = world);
}

/// Starts the simulated world the first time it is asked for, and never twice.
pub fn spawn_once(shared: Arc<Shared>) {
    static STARTED: std::sync::Once = std::sync::Once::new();
    STARTED.call_once(|| spawn(shared));
}

pub fn spawn(shared: Arc<Shared>) {
    std::thread::spawn(move || {
        let mut rng = Rng(0x9E3779B97F4A7C15);
        let (world, links) = seed(&mut rng);
        let runs = world.runs.len();
        let mut sim = Sim {
            rng,
            links,
            src_rate: Vec::new(),
            timers: vec![19.0, 33.0, 41.0, 6.0, 12.0][..runs.min(5)].to_vec(),
            block_in: 2.0,
            need_in: 18.0,
            sample_in: 0.0,
            commits: 0,
        };
        let dt = 0.2f32;
        let mut world = world;
        let start = now();
        for i in (1..=600).rev() {
            sim.step(&mut world, dt, start - i as f64 * dt as f64, true);
        }
        shared.update(|w| *w = world);
        loop {
            if !shared.is_active() {
                std::thread::sleep(Duration::from_millis(250));
                continue;
            }
            // Asked again under the lock: once the self-test holds the world still and takes the
            // lock, no step lands after it.
            shared.update(|w| {
                if shared.is_active() {
                    sim.step(w, dt, now(), false)
                }
            });
            std::thread::sleep(Duration::from_secs_f32(dt));
        }
    });
}

// ---- what a simulated commit changed ----

const GO_FILES: &[&str] = &[
    r#"diff --git a/internal/webhook/retry.go b/internal/webhook/retry.go
index 3f1a9c2..b77e041 100644
--- a/internal/webhook/retry.go
+++ b/internal/webhook/retry.go
@@ -38,14 +38,27 @@ func (d *Deliverer) Deliver(ctx context.Context, e Event) error {
 	var last error
-	for attempt := 0; attempt < 3; attempt++ {
+	for attempt := 0; attempt < d.maxAttempts; attempt++ {
 		if err := d.attempt(ctx, e); err != nil {
 			last = err
-			time.Sleep(time.Second)
+			wait := backoff(attempt, d.base, d.limit)
+			select {
+			case <-ctx.Done():
+				return fmt.Errorf("deliver %s: %w", e.ID, ctx.Err())
+			case <-d.clock.After(wait):
+			}
 			continue
 		}
 		return nil
 	}
-	return last
+	return fmt.Errorf("deliver %s: gave up after %d attempts: %w", e.ID, d.maxAttempts, last)
 }
+
+// backoff doubles the wait on every attempt and stops growing at limit, so a
+// receiver that is down for an hour is not asked again every second.
+func backoff(attempt int, base, limit time.Duration) time.Duration {
+	wait := base << attempt
+	if wait > limit || wait <= 0 {
+		return limit
+	}
+	return wait
+}
"#,
    r#"diff --git a/internal/webhook/retry_test.go b/internal/webhook/retry_test.go
index 91c0d1e..4a2f6b7 100644
--- a/internal/webhook/retry_test.go
+++ b/internal/webhook/retry_test.go
@@ -12,6 +12,31 @@ import (
 	"time"
 )
 
+func TestBackoffStopsAtTheLimit(t *testing.T) {
+	cases := []struct {
+		attempt int
+		want    time.Duration
+	}{
+		{0, time.Second},
+		{1, 2 * time.Second},
+		{4, 16 * time.Second},
+		{9, time.Minute},
+	}
+	for _, c := range cases {
+		if got := backoff(c.attempt, time.Second, time.Minute); got != c.want {
+			t.Errorf("backoff(%d) = %v, want %v", c.attempt, got, c.want)
+		}
+	}
+}
+
+func TestDeliverGivesUp(t *testing.T) {
+	d := newDeliverer(failing{}, fakeClock{})
+	err := d.Deliver(context.Background(), Event{ID: "evt_1"})
+	if err == nil || !strings.Contains(err.Error(), "gave up after 5 attempts") {
+		t.Fatalf("Deliver = %v, want a give-up error", err)
+	}
+}
+
 func TestDeliverRetriesOnce(t *testing.T) {
 	d := newDeliverer(failOnce{}, fakeClock{})
"#,
    r#"diff --git a/internal/api/errors.go b/internal/api/errors.go
index 7d20b4a..c18e9f3 100644
--- a/internal/api/errors.go
+++ b/internal/api/errors.go
@@ -21,9 +21,13 @@ func writeError(w http.ResponseWriter, r *http.Request, err error) {
 	switch {
 	case errors.Is(err, store.ErrNotFound):
 		status = http.StatusNotFound
+	case errors.Is(err, quota.ErrExceeded):
+		status = http.StatusTooManyRequests
+		w.Header().Set("Retry-After", strconv.Itoa(quota.RetryAfter(err)))
 	case errors.Is(err, errInvalid):
 		status = http.StatusBadRequest
 	}
-	log.Printf("request failed: %v", err)
+	log.Printf("request %s failed: %v", requestID(r), err)
 	http.Error(w, http.StatusText(status), status)
 }
"#,
    r#"diff --git a/docs/webhooks.md b/docs/webhooks.md
index 0c4e8aa..5b9d3f0 100644
--- a/docs/webhooks.md
+++ b/docs/webhooks.md
@@ -30,5 +30,7 @@ Each delivery carries the event's ID in `X-Event-ID`.
 
 ## Retries
 
-A failed delivery is tried again three times, one second apart.
+A failed delivery is tried again up to five times. The wait doubles after each
+attempt, from one second to at most one minute. After the last attempt the
+event is marked failed and shown in the delivery log.
 
"#,
    r#"diff --git a/CHANGELOG.md b/CHANGELOG.md
index 5e1f0b2..a94c7d8 100644
--- a/CHANGELOG.md
+++ b/CHANGELOG.md
@@ -2,6 +2,7 @@
 
 ## Unreleased
 
+- Webhook deliveries are retried with a growing wait, up to five times.
 - The export endpoint lists the server's time zone.
 
"#,
];

const WEB_FILES: &[&str] = &[
    r#"diff --git a/src/components/FilterBar.tsx b/src/components/FilterBar.tsx
index 8a31c07..e52b9d4 100644
--- a/src/components/FilterBar.tsx
+++ b/src/components/FilterBar.tsx
@@ -14,10 +14,15 @@ export function FilterBar({ filters, onChange }: Props) {
   const active = filters.filter((f) => f.value !== undefined);
 
   return (
-    <div className="filter-bar">
+    <div className="filter-bar" data-stuck={stuck || undefined} ref={bar}>
       {filters.map((f) => (
         <FilterChip key={f.id} filter={f} onChange={onChange} />
       ))}
+      {active.length > 0 && (
+        <button type="button" className="filter-clear" onClick={() => onChange(null)}>
+          Clear {active.length}
+        </button>
+      )}
     </div>
   );
 }
"#,
    r#"diff --git a/src/styles/table.css b/src/styles/table.css
index 2c7f9e1..90ab4d3 100644
--- a/src/styles/table.css
+++ b/src/styles/table.css
@@ -8,6 +8,14 @@
   gap: 8px;
   padding: 12px 16px;
+  position: sticky;
+  top: 0;
+  z-index: 2;
   background: var(--surface);
 }
+
+.filter-bar[data-stuck] {
+  border-bottom: 1px solid var(--line);
+}
"#,
    r#"diff --git a/src/components/FilterBar.test.tsx b/src/components/FilterBar.test.tsx
index 4e0d2aa..7fb1c95 100644
--- a/src/components/FilterBar.test.tsx
+++ b/src/components/FilterBar.test.tsx
@@ -22,3 +22,14 @@ test("renders one chip per filter", () => {
   render(<FilterBar filters={filters} onChange={() => {}} />);
   expect(screen.getAllByRole("button")).toHaveLength(filters.length);
 });
+
+test("clear resets every filter", async () => {
+  const onChange = vi.fn();
+  render(<FilterBar filters={withValues} onChange={onChange} />);
+  await userEvent.click(screen.getByRole("button", { name: "Clear 2" }));
+  expect(onChange).toHaveBeenCalledWith(null);
+});
+
+test("no clear button when nothing is set", () => {
+  render(<FilterBar filters={filters} onChange={() => {}} />);
+  expect(screen.queryByText(/^Clear/)).toBeNull();
+});
"#,
];

/// The diff a simulated commit is shown with. The commit's id picks which
/// files it touched, so the same commit always shows the same change.
pub fn diff_for(project: &str, sha: &str) -> String {
    // A screenshot of a real diff: `COOP_GUI_DIFF=<file>` stands in for every simulated one;
    // `COOP_GUI_DIFF=kinds` or `COOP_GUI_DIFF=long` for one of the sample diffs below.
    if let Ok(spec) = std::env::var("COOP_GUI_DIFF") {
        if let Some(text) = sample_diff(&spec).or_else(|| std::fs::read_to_string(&spec).ok()) {
            return text;
        }
    }
    let pool = if project == "orbit-web" { WEB_FILES } else { GO_FILES };
    let bits = sha.bytes().fold(7usize, |acc, b| acc.wrapping_mul(31).wrapping_add(b as usize));
    let mut out = String::new();
    for (i, file) in pool.iter().enumerate() {
        if i == bits % pool.len() || (bits >> (i + 3)) & 1 == 1 {
            out.push_str(file);
        }
    }
    out
}

/// A changed file whose added line hides a right-to-left override, isolates and a zero width
/// space (the trick known as Trojan Source), next to an emoji sequence that must draw as it is.
const HIDDEN_DIFF: &str = "diff --git a/src/access.rs b/src/access.rs\nindex 4c5d6e7..8f9a0b1 100644\n--- a/src/access.rs\n+++ b/src/access.rs\n@@ -1,3 +1,4 @@\n fn is_admin(role: &str) -> bool {\n-    role == \"admin\"\n+    role == \"admin\u{202e} \u{2066}// owner only\u{2069}\u{2066}\" && role\u{200b} != \"\"\n+    // Reviewed by the \u{1f468}\u{200d}\u{1f469}\u{200d}\u{1f467} team \u{2764}\u{fe0f}\n }\n";

/// A sample diff for a picture of the diff views: "kinds" holds a binary, a renamed, a deleted,
/// a mode-only, an empty and a new file, a line with no newline at its end, tabs and wide characters,
/// and `HIDDEN_DIFF`; "long" is one file with 3,000 changed lines.
fn sample_diff(kind: &str) -> Option<String> {
    match kind {
        "kinds" => Some(
            [
                "diff --git a/assets/logo.png b/assets/logo.png\nindex 3b18e51..a4c2f09 100644\nBinary files a/assets/logo.png and b/assets/logo.png differ\n",
                HIDDEN_DIFF,
                "diff --git a/src/limits.rs b/src/quota/limits.rs\nsimilarity index 92%\nrename from src/limits.rs\nrename to src/quota/limits.rs\nindex 1c2d3e4..5f6a7b8 100644\n--- a/src/limits.rs\n+++ b/src/quota/limits.rs\n@@ -1,3 +1,3 @@\n-pub const LIMIT: u32 = 5;\n+pub const LIMIT: u32 = 10;\n pub const WINDOW_SECS: u64 = 60;\n pub const BURST: u32 = 2;\n",
                "diff --git a/src/legacy.rs b/src/legacy.rs\ndeleted file mode 100644\nindex 9a8b7c6..0000000\n--- a/src/legacy.rs\n+++ /dev/null\n@@ -1,4 +0,0 @@\n-// The old limiter, kept for one release.\n-pub fn allow(n: u32) -> bool {\n-    n < 5\n-}\n",
                "diff --git a/scripts/release.sh b/scripts/release.sh\nold mode 100644\nnew mode 100755\n",
                "diff --git a/docs/.keep b/docs/.keep\nnew file mode 100644\nindex 0000000..e69de29\n",
                "diff --git a/docs/quota.md b/docs/quota.md\nnew file mode 100644\nindex 0000000..7c4a013\n--- /dev/null\n+++ b/docs/quota.md\n@@ -0,0 +1,2 @@\n+# Quota\n+Ten requests per minute per customer.\n",
                "diff --git a/docs/limits.md b/docs/limits.md\nindex 2b3c4d5..6e7f8a9 100644\n--- a/docs/limits.md\n+++ b/docs/limits.md\n@@ -1,3 +1,3 @@\n # Limits\n-Five requests per minute.\n+Ten requests per minute. 每分钟十个请求。 \u{1F680}\n-\tTabs:\tone\ttwo\n\\ No newline at end of file\n+\tTabs:\tone\ttwo\tthree\n\\ No newline at end of file\n",
            ]
            .concat(),
        ),
        "long" => {
            let mut text = String::from("diff --git a/data/rates.csv b/data/rates.csv\nindex 0a1b2c3..4d5e6f7 100644\n--- a/data/rates.csv\n+++ b/data/rates.csv\n@@ -1,1500 +1,1500 @@\n");
            for i in 1..=1500 {
                text.push_str(&format!("-customer-{i:04},5,60\n+customer-{i:04},10,60\n"));
            }
            Some(text)
        }
        _ => None,
    }
}

/// The message body a simulated commit is shown with: the merged pull request has one.
pub fn body_for(subject: &str) -> String {
    if !subject.ends_with("(#212)") {
        return String::new();
    }
    "1.14.2 closes a pooled connection whose query was cancelled, instead of returning it to the pool \
     half read. Under load the old driver handed those connections to the next request, which then \
     failed with \"unexpected message\".\n\n\
     * Raise the pool's health check to every 30 seconds.\n\
     * Drop the retry wrapper added for the leak in #198.\n\
     * Run the reports suite against Postgres 17 as well.\n\n\
     Release notes: the driver's 1.14 changelog lists one breaking change, the removed \
     ConnectTimeout alias, which ledger does not use."
        .into()
}

fn shipped(project: &str, subject: &str, sha: &str, at: SystemTime) -> Shipped {
    let diff = parse_diff(&diff_for(project, sha), usize::MAX);
    let changes: Vec<FileChange> =
        diff.rows.iter().filter(|r| r.kind == RowKind::File).map(|r| FileChange { path: r.text.clone(), counts: Some(r.counts) }).collect();
    let age = SystemTime::now().duration_since(at).unwrap_or_default().as_secs();
    Shipped {
        sha: sha.to_string(),
        project: project.to_string(),
        at,
        subject: subject.to_string(),
        task: format!("{}-{}", iso_day(local_day(at)), slug(subject)),
        also: Vec::new(),
        files: diff.files,
        added: diff.added,
        removed: diff.removed,
        authored: at,
        author: "Riley Chen".into(),
        // Most commits are an agent's, a few the person's alone.
        coauthors: if sha.ends_with(['0', '1', '2', '3']) { Vec::new() } else { vec!["Claude Fable 5.2".into()] },
        top: busiest(&changes),
        release: Some(match age {
            a if a > 2 * 86_400 => Release::In("v2.3.0".into()),
            a if a > 6 * 3600 => Release::Pushed,
            _ => Release::NotPushed,
        }),
        landed: Some(Landed::Main(at)),
        fork: None,
    }
}

/// What answering a decision does in the simulated world: the task goes back
/// to todo and the item leaves the list.
pub fn answer(w: &mut World, project: &str, id: &str, number: Option<usize>, text: &str) -> usize {
    if let Some(p) = w.projects.iter_mut().find(|p| p.name == project) {
        if let Some(t) = p.tasks.iter_mut().find(|t| t.id == id) {
            // A task that asks several things: this answer closes one question, and the task
            // stays blocked while another is open.
            if let Some(d) = t.more.decision.as_ref().filter(|d| !d.all.is_empty()) {
                let mut d = (**d).clone();
                let at = d.current(number).map(|q| q.number);
                if let Some(q) = d.all.iter_mut().find(|q| Some(q.number) == at) {
                    q.answered = true;
                    q.answer = text.to_string();
                    q.answer_source = "host".into();
                }
                d.answered = d.all.iter().filter(|q| q.answered).count();
                let left = d.all.len() - d.answered;
                if let Some(next) = d.all.iter().find(|q| !q.answered).cloned() {
                    (d.number, d.question, d.why, d.body) = (Some(next.number), next.question.clone(), next.why.clone(), next.body());
                    d.options.clone_from(&next.options);
                    d.recommendation.clone_from(&next.recommendation);
                    d.recommended.clone_from(&next.recommended);
                    let open: Vec<String> = d.all.iter().filter(|q| !q.answered).map(|q| q.question.clone()).collect();
                    t.more.decision = Some(Arc::new(d));
                    w.needs.retain(|n| !(n.project == project && n.task.as_deref() == Some(id) && n.kind == NeedKind::Decision && !open.contains(&n.title)));
                    return left;
                }
            }
            t.more.decision = None;
            t.state = TaskState::Todo;
            t.needs_answer = false;
            // co:op notes the move out of blocked, which ends the open period.
            if let Some(open) = t.more.blocked_periods.last_mut().filter(|b| b.until.is_none()) {
                open.until = Some(SystemTime::now());
            }
            if let Some(docs) = &mut t.docs {
                docs.decision = String::new();
                docs.state = format!("Status: todo\nAnswer: {text}\nNext action: continue with the answer above");
            }
        }
        p.recount();
    }
    w.needs.retain(|n| !(n.project == project && n.task.as_deref() == Some(id)));
    0
}

// ---- landing work ----

/// The subjects of a simulated fork's commits: one for each task it finished.
fn fork_commits(f: &Fork) -> Vec<String> {
    let mut subjects: Vec<String> = f.tasks.iter().filter(|t| t.state == TaskState::Done).map(|t| t.title.clone()).collect();
    if subjects.is_empty() {
        subjects.extend(f.tasks.first().map(|t| t.title.clone()));
    }
    subjects
}

/// `n` more finished tasks in the first project, closed over the last six days, for a picture of
/// a project with more finished work than the timeline lists at once.
pub fn add_finished(w: &mut World, n: usize) {
    let Some(p) = w.projects.first_mut() else { return };
    for i in 0..n {
        let mut t = task(&day_ago(1 + i * 6 / n.max(1)), &format!("{} ({})", DONE_POOL[i % DONE_POOL.len()], i + 1), TaskState::Done, 2, 2);
        t.more.changed = Some(ago(3600 + (i * 6 * 86_400 / n.max(1)) as u64));
        p.tasks.push(t);
    }
    p.recount();
}

/// Gives the newest task commit `n` more commits of its task, minutes apart, the first with a
/// subject long enough to wrap in its tooltip: marks too close on the timeline to point at one.
pub fn stack_commits(w: &mut World, n: usize) {
    let Some(newest) = w.shipped.iter().filter(|c| !c.task.is_empty()).max_by_key(|c| c.at).cloned() else { return };
    for k in 1..=n {
        let at = newest.at - Duration::from_secs(90 * k as u64);
        let subject = match k {
            1 => "Keep the review list's scroll position when a fork's commits arrive while the reader is far down the list".into(),
            _ => format!("Follow-up {k} to {}", newest.subject),
        };
        let sha = format!("{:x}{}", 0xc0ffee + k, &newest.sha[newest.sha.len().min(7)..]);
        w.shipped.push(Shipped { sha, at, authored: at, subject, landed: Some(Landed::Main(at)), ..newest.clone() });
    }
    w.revision += 1;
}

/// What `coop tasks add` does in the simulated world: one more task in the
/// project's todo, with the text the real command would write. Returns its id.
pub fn add_task(w: &mut World, project: &str, argv: &[String]) -> String {
    let title = argv.get(3).map(|s| s.trim().to_string()).unwrap_or_default();
    let mut t = task(&day_ago(0), &title, TaskState::Todo, 0, 0);
    let (mut context, mut acceptance, mut approach, mut subtasks) = (Vec::new(), Vec::new(), Vec::new(), String::new());
    let mut args = argv.iter().skip(4);
    while let (Some(flag), Some(value)) = (args.next(), args.next()) {
        match flag.as_str() {
            "--tasks" => t.more.queue = value.clone(),
            "--context" => context.push(value.clone()),
            "--acceptance" => acceptance.push(value.clone()),
            "--approach" => approach.push(value.clone()),
            "--subtask" => {
                subtasks.push_str(&format!("- [ ] {value}\n"));
                t.total += 1;
            }
            _ => {}
        }
    }
    t.subtasks = subtasks.lines().filter_map(|s| s.strip_prefix("- [ ] ").map(|s| (false, s.to_string()))).collect();
    t.docs = Some(TaskDocs {
        folder: String::new(),
        task: format!(
            "# {title}\n\n**Context:** {}\n\n**Acceptance criteria:** {}\n\n**Approach:** {}\n\n## Subtasks\n\n{subtasks}",
            context.join("\n\n"),
            acceptance.join("\n\n"),
            approach.join("\n\n")
        ),
        spec: String::new(),
        state: String::new(),
        decision: String::new(),
        decision_key: String::new(),
        log: Vec::new(),
        log_text: String::new(),
        shots: Vec::new(),
        files: Vec::new(),
    });
    let Some(p) = w.projects.iter_mut().find(|p| p.name == project) else { return String::new() };
    t.id = t.id.trim_end_matches('-').to_owned();
    let base = t.id.clone();
    let mut n = 1;
    while p.find_task(&t.id).is_some() {
        n += 1;
        t.id = format!("{base}-{n}");
    }
    t.path = format!("~/Projects/{project}/{}/{}", t.more.queue, t.id);
    let id = t.id.clone();
    p.tasks.insert(0, t);
    p.recount();
    id
}

/// How long the simulated agent takes to answer review comments.
const ROUND_SECS: f64 = 14.0;

/// What asking a fork for changes does in the simulated world: its agent runs
/// again and, a little later, commits a change to each added line that was
/// commented on. On this Mac the comments reach the agent through a terminal.
pub fn request_changes(w: &mut World, project: &str, fork: &str, lines: Vec<(String, String)>) {
    if let Some(f) = w.projects.iter_mut().find(|p| p.name == project).and_then(|p| p.forks.iter_mut().find(|f| f.name == fork)) {
        if f.running {
            return;
        }
        f.error.clear();
        f.running = true;
        f.detached = true;
        f.candidate = false;
        f.state = "background loop running".into();
        f.requested_changes = "working".into();
        f.updated_at = Some(SystemTime::now());
    } else {
        return;
    }
    w.needs.retain(|n| !(n.project == project && n.fork.as_deref() == Some(fork)));
    w.rounds.push(Round { project: project.to_string(), fork: fork.to_string(), lines, due: now() + ROUND_SECS, landed: false });
}

/// The fork's diff with every answered request applied: an added line that
/// was commented on carries a note, so it reads as changed.
fn fork_diff(w: &World, project: &str, name: &str) -> String {
    let text = diff_for(project, &format!("fork-{name}"));
    let asked: Vec<&(String, String)> =
        w.rounds.iter().filter(|r| r.landed && r.project == project && r.fork == name).flat_map(|r| &r.lines).collect();
    if asked.is_empty() {
        return text;
    }
    let mut out = String::with_capacity(text.len() + 64);
    let mut file = "";
    for line in text.lines() {
        if let Some(rest) = line.strip_prefix("diff --git ") {
            file = rest.rsplit_once(" b/").map(|p| p.1).unwrap_or(rest);
        }
        out.push_str(line);
        let added = line.strip_prefix('+').filter(|_| !line.starts_with("+++"));
        if added.is_some_and(|code| asked.iter().any(|(f, c)| f == file && *c == code.replace('\t', "    "))) {
            out.push_str(" // changed after review");
        }
        out.push('\n');
    }
    out
}

fn land_rounds(w: &mut World, t: f64, wall: SystemTime) {
    let due: Vec<(String, String)> =
        w.rounds.iter().filter(|r| !r.landed && t >= r.due).map(|r| (r.project.clone(), r.fork.clone())).collect();
    for (project, fork) in due {
        for r in w.rounds.iter_mut().filter(|r| r.project == project && r.fork == fork) {
            r.landed = true;
        }
        let diff = parse_diff(&fork_diff(w, &project, &fork), usize::MAX);
        let Some(f) = w.projects.iter_mut().find(|p| p.name == project).and_then(|p| p.forks.iter_mut().find(|f| f.name == fork)) else {
            continue;
        };
        f.added = diff.added;
        f.removed = diff.removed;
        f.requested_changes = "answered".into();
        finish_fork(w, &project, &fork, wall);
    }
}

fn fork_sha(name: &str, index: usize, reply: bool) -> String {
    let (seed, factor) = if reply { (index as u32 * 104729 + 91, 137) } else { (index as u32 * 7919 + 17, 131) };
    let id = name.bytes().fold(seed, |acc, b| acc.wrapping_mul(factor).wrapping_add(b as u32));
    format!("{id:08x}")
}

/// The simulated fork agent's answer to "Ask the agent to describe it", in the two labelled lines.
pub const USERS_ANSWER: &str = "I read the fork's two commits.\n\n\
    **What changes for your users:** Invoices can be saved as a CSV file that opens in a spreadsheet, and a customer name with a comma stays in one column.\n\
    **How to try it:** Open an invoice list, press Export, pick CSV, and open the file in a spreadsheet.";

/// What a fork's review says of the project's sparse checkout: nothing, but for `COOP_GUI_GROW=sparse`.
pub fn sparse_checkout() -> Option<SparseCheckout> {
    let asked = !cfg!(test) && std::env::var("COOP_GUI_GROW").is_ok_and(|spec| spec.split(',').any(|key| key == "sparse"));
    asked.then(|| SparseCheckout {
        digest: "5a1f0c".into(),
        changed: true,
        left_out: ["docs/limits.md", "docs/quota.md"].map(String::from).to_vec(),
        left_out_count: 2,
    })
}

pub fn review_text(w: &World, project: &str, name: &str) -> String {
    let Some(f) = w.project(project).and_then(|p| p.forks.iter().find(|f| f.name == name)) else { return String::new() };
    let diff_text = fork_diff(w, project, name);
    let diff = parse_diff(&diff_text, usize::MAX);
    let subjects = fork_commits(f);
    let commits = subjects.len();
    let answered = w.rounds.iter().filter(|r| r.landed && r.project == project && r.fork == name).count();
    let total = commits + answered;
    let mut out = format!(
        "Changes in fork {name}\n  Into: main\n  {total} {} · {} files · +{} −{}\n\nCommits\n",
        if total == 1 { "commit" } else { "commits" },
        diff.files,
        diff.added,
        diff.removed
    );
    // Review and check freshness both use the first commit as HEAD.
    for i in (0..answered).rev() {
        out.push_str(&format!("  {} Address review comments\n", fork_sha(name, i, true)));
    }
    for (i, subject) in subjects.iter().enumerate().rev() {
        out.push_str(&format!("  {} {subject}\n", fork_sha(name, i, false)));
    }
    // The quota fork conflicted at its first merge: its loop rebased it and the review passed again.
    let rebased = name == "quota";
    if rebased {
        let head = fork_sha(name, subjects.len().saturating_sub(1), false);
        out.push_str(&format!(
            "\nReviewed commit\n  {head} passed review round 2\n  Round 2 is round 1 rebased onto main at 4c1d9e2\n  \
             Rebase checks the agent reported for {head}:\n    REBASE CHECK — go test ./internal/quota/... — exit 0\n"
        ));
    }
    // The agent's own account of its newest finished task.
    if let Some(t) = f.tasks.iter().rev().find(|t| t.state == TaskState::Done).or(f.tasks.first()) {
        out.push_str(&format!("\n{}{}\n", t.title, if rebased { " (written for round 1, before the rebase)" } else { "" }));
        for (_, step) in t.subtasks.iter().filter(|s| s.0) {
            out.push_str(&format!("  - {step}.\n"));
        }
        // What a user of the product notices: the quota fork's agent wrote it, the others did not.
        if name == "quota" {
            out.push_str(
                "  - What changes for your users: A client that sends too many requests now gets a clear answer to wait, with how many seconds, instead of an error.\n  \
                 - How to try it: Send more than 100 requests in one minute: the next one answers 429 with a Retry-After time.\n",
            );
        }
        out.push_str("  - Ran the package's own checks: ok.\n");
    }
    out.push_str("\nFiles\n");
    for row in diff.rows.iter().filter(|r| r.kind == RowKind::File) {
        out.push_str(&format!("    M  {}  +{} -{}\n", row.text, row.counts.0, row.counts.1));
    }
    out.push_str("\nProject checks will run when you merge.\n");
    out.push_str("  Reported cost: $4.12 · 2.1M in / 38k out\n");
    out.push_str(&diff_text);
    out
}

/// The lines a simulated command prints, each with the pause before it. A
/// push takes the projects it covers; the others take a fork.
pub fn op_script(w: &World, kind: OpKind, project: &str, target: &str, projects: &[String]) -> Vec<(u64, String)> {
    let gate = w.project(project).map(|p| p.checks.clone()).filter(|c| !c.is_empty()).unwrap_or_else(|| demo_checks(""));
    let mut lines = Vec::new();
    match kind {
        OpKind::Checks => lines.extend(check_lines(project, target, &gate, true, false)),
        // Setup's history fetch simulates itself (`ui::fetch_history`).
        OpKind::History => {}
        OpKind::Merge => {
            lines.push((300, format!("Merge fork {target} into main")));
            lines.push((600, "Rebasing onto main".to_string()));
            lines.extend(check_lines(project, target, &gate, true, true));
            lines.push((500, "Signing the merged commits with your key".to_string()));
            lines.push((500, format!("✓ Merged fork {target} into main")));
            lines.push((400, "  its tasks are complete in the project queue".to_string()));
            lines.push((400, format!("✓ Deleted fork {target}")));
        }
        OpKind::Sign => {
            lines.push((300, "Signing commits after origin/main".to_string()));
            lines.push((900, "  ✓ signed with your host key".to_string()));
            lines.push((300, "Their IDs changed.".to_string()));
        }
        OpKind::Push => {
            for name in projects {
                let Some(b) = w.project(name).and_then(|p| p.branch.as_ref()) else { continue };
                let (count, unsigned) = (b.ahead.len(), b.unsigned());
                let commits = |n: usize| format!("{n} {}", if n == 1 { "commit" } else { "commits" });
                lines.push((300, format!("{name} · {}", b.name)));
                if unsigned > 0 {
                    lines.push((400, "  Signing commits…".to_string()));
                    lines.push((800, "  ✓ signed with your host key".to_string()));
                }
                match b.publish_remote() {
                    Ok(remote) if b.upstream.is_empty() => lines.push((400, format!("  Publishing {} to {remote}", b.name))),
                    _ => lines.push((400, format!("  Pushing {} to {}", commits(count), b.upstream))),
                }
                lines.push((900, format!("  To github.com:acme/{name}.git")));
                let (old, new) =
                    (b.ahead.last().map(|c| c.sha.clone()).unwrap_or_default(), b.ahead.first().map(|c| c.sha.clone()).unwrap_or_default());
                lines.push((300, format!("     {}..{}  {} -> {}", &old[..old.len().min(7)], &new[..new.len().min(7)], b.name, b.name)));
                lines.push((
                    200,
                    format!(
                        "  ✓ {} on {}",
                        if count == 1 { "1 commit is".to_string() } else { format!("{count} commits are") },
                        b.upstream
                    ),
                ));
            }
        }
    }
    lines
}

/// The demo's "new-branch:<project>": that project's branch follows no remote branch yet, with
/// `how` its remotes: "" one origin, "none", "several" (none named origin) or "local" (a folder).
/// "unborn" is one origin and a branch with no commit yet.
pub fn new_branch(w: &mut World, project: &str, how: &str) {
    let Some(b) = w.projects.iter_mut().find(|p| p.name == project).and_then(|p| p.branch.as_mut()) else { return };
    let remote = |name: &str, url: String| (name.to_string(), url);
    b.upstream.clear();
    if how == "unborn" {
        b.unborn = true;
        b.ahead.clear();
    }
    b.remotes = match how {
        "none" => Vec::new(),
        "several" => vec![remote("upstream", format!("https://github.com/acme/{project}.git")), remote("mine", format!("git@github.com:pat/{project}.git"))],
        "local" => vec![remote("origin", format!("/Users/pat/{project}.git"))],
        _ => vec![remote("origin", format!("git@github.com:acme/{project}.git"))],
    };
}

pub fn uncommit(w: &mut World, project: &str, sha: &str) {
    if let Some(b) = w.projects.iter_mut().find(|p| p.name == project).and_then(|p| p.branch.as_mut())
        && b.ahead.first().is_some_and(|c| c.sha == sha)
    {
        b.ahead.remove(0);
        unsigned_needs(w, SystemTime::now());
    }
}

/// The person's signing setting, for every branch: whether a push signs first.
pub fn signing(w: &mut World, signing: Signing) {
    for b in w.projects.iter_mut().filter_map(|p| p.branch.as_mut()) {
        b.signing = signing;
    }
    unsigned_needs(w, SystemTime::now());
}

/// What a simulated command changes once it has finished.
pub fn op_apply(w: &mut World, kind: OpKind, project: &str, target: &str, projects: &[String]) {
    match kind {
        OpKind::Checks | OpKind::History => {}
        OpKind::Push => {
            // Everything ahead is on the upstream now, signed; a new branch follows its remote.
            for p in w.projects.iter_mut().filter(|p| projects.contains(&p.name)) {
                if let Some(branch) = p.branch.as_mut() {
                    branch.ahead.clear();
                    if branch.upstream.is_empty()
                        && let Ok(remote) = branch.publish_remote().map(str::to_string)
                    {
                        branch.upstream = format!("{remote}/{}", branch.name);
                        branch.remotes.clear();
                    }
                }
            }
            unsigned_needs(w, SystemTime::now());
        }
        OpKind::Sign => {
            if let Some(branch) = w.projects.iter_mut().find(|p| p.name == project).and_then(|p| p.branch.as_mut()) {
                for c in &mut branch.ahead {
                    c.signed = true;
                }
            }
            unsigned_needs(w, SystemTime::now());
        }
        OpKind::Merge => {
            let text = review_text(w, project, target);
            let review = parse_review(&text);
            let Some(p) = w.projects.iter_mut().find(|p| p.name == project) else { return };
            let Some(i) = p.forks.iter().position(|f| f.name == target) else { return };
            let fork = p.forks.remove(i);
            w.rounds.retain(|r| !(r.project == project && r.fork == target));
            let now = SystemTime::now();
            // What waited in the fork lands now, written when it was.
            let waited: Vec<Shipped> = w.unlanded.extract_if(.., |c| c.project == project && c.fork.as_deref() == Some(target)).collect();
            for (sha, subject) in review.commits.iter().rev() {
                if let Some(branch) = p.branch.as_mut() {
                    branch.ahead.insert(0, Ahead { sha: sha.clone(), subject: subject.clone(), signed: true, at: now });
                }
                // A reply commit goes on the branch, but only a task closure counts as shipped.
                if let Some(a) = fork.tasks.iter().find(|a| a.title == *subject) {
                    let authored = waited.iter().find(|c| c.task == a.id).map_or(now, |c| c.authored);
                    let c = shipped(project, subject, sha, now);
                    w.shipped.insert(0, Shipped { task: a.id.clone(), authored, fork: Some(target.to_string()), ..c });
                    w.history.insert(0, w.shipped[0].clone());
                }
            }
            for assignment in fork.tasks {
                finish_task(w, project, &assignment.id);
            }
            w.needs.retain(|n| !(n.project == project && n.fork.as_deref() == Some(target)));
        }
    }
}

// ---- containers ----

/// (name, project, role, CPU percent, memory in GB)
const BOXES: &[(&str, &str, &str, f32, f32)] = &[
    ("atlas-api-loop-a41c", "atlas-api", "loop", 38.0, 1.9),
    ("atlas-api-search-c2d8", "atlas-api", "fork search", 64.0, 2.6),
    ("atlas-api-postgres", "atlas-api", "service: postgres", 3.0, 0.31),
    ("ledger-loop-9e07", "ledger", "loop", 51.0, 2.2),
    ("ledger-postgres", "ledger", "service: postgres", 2.0, 0.28),
    ("dispatch-leases-51fb", "dispatch", "fork leases", 212.0, 3.4),
    ("dispatch-redis", "dispatch", "service: redis", 1.0, 0.04),
    ("orbit-web-editor-e7a0", "orbit-web", "in use", 17.0, 1.2),
    ("coop-filter", "This Mac", "network filter", 4.0, 0.09),
    ("coop-files-atlas-api", "This Mac", "files: owner", 0.2, 0.005),
    ("coop-files-ledger", "This Mac", "files: owner", 0.2, 0.005),
    ("coop-files-dispatch", "This Mac", "files: owner", 0.1, 0.006),
    ("coop-agent-tools", "This Mac", "agent tools", 0.4, 0.18),
];

/// A box an agent works in, with the role the live app gives it: "loop", "fork <name>", or "in use"
/// for an editor session's.
fn agent_box(role: &str) -> bool {
    matches!(role, "loop" | "in use") || role.starts_with("fork ")
}

fn sim_box(name: &str, group: &str, role: &str, cpu: f32, gb: f32, ix: usize, pids: u32) -> BoxStat {
    BoxStat {
        runtime_cli: String::new(),
        stats_missing: false,
        session: None,
        session_label: String::new(),
        session_fork: String::new(),
        label: role.strip_prefix("service: ").unwrap_or(name).to_string(),
        agent: String::new(),
        exec: agent_box(role).then(|| name.to_string()),
        name: name.to_string(),
        group: group.to_string(),
        run: if agent_box(role) { name.rsplit('-').next().map(String::from) } else { None },
        role: role.to_string(),
        cpu,
        mem: (gb * 1e9) as u64,
        mem_limit: 8_000_000_000,
        pids: 12 + pids,
        uptime: ["38 minutes", "1 hour", "3 days", "12 minutes", "3 days", "27 minutes", "5 days", "2 hours", "5 days"][ix % 9].into(),
        container: name.to_string(),
        dir: format!("~/Projects/{group}"),
        internal: group == "This Mac",
        ports: match role {
            "service: db" | "service: postgres" => vec!["localhost:31372".into()],
            "service: web" => vec!["localhost:4310".into()],
            _ => Vec::new(),
        },
        ..Default::default()
    }
}

/// `coop down` and `coop up` in the simulated world: a project's service
/// containers go away and come back.
pub fn services(w: &mut World, project: &str, up: bool) {
    w.boxes.retain(|b| !(b.group == project && b.is_service()));
    if up {
        for (name, group, role, cpu, gb) in BOXES.iter().filter(|b| b.1 == project && b.2.starts_with("service")) {
            let at = w.boxes.iter().rposition(|b| b.group == project).map(|i| i + 1).unwrap_or(0);
            let mut fresh = sim_box(name, group, role, *cpu, *gb, 3, 20);
            fresh.uptime = "just now".into();
            w.boxes.insert(at, fresh);
        }
    }
}

/// Starts or stops a simulated preview: the box `coop up --serve` runs for the project's checkout,
/// or for one of its forks from the fork's folder, with the addresses it publishes. A fork's
/// addresses are its own, as its host ports come from its folder.
pub fn serve(w: &mut World, project: &str, fork: Option<&str>, up: bool) {
    let role = fork.map_or_else(|| "session".to_string(), |f| format!("fork {f}"));
    w.boxes.retain(|b| !(b.group == project && b.label == "Dev server" && b.role == role));
    let Some(p) = w.project(project).filter(|_| up) else { return };
    let shift = fork.map_or(0, |f| 100 + f.len() as u16);
    let ports = p
        .serve_ports
        .iter()
        .filter_map(|s| s.address.strip_prefix("localhost:")?.parse::<u16>().ok())
        .map(|host| format!("localhost:{}", host + shift))
        .collect();
    let name = format!("{project}-serve-{}", fork.unwrap_or("main"));
    let at = w.boxes.iter().rposition(|b| b.group == project).map(|i| i + 1).unwrap_or(0);
    let mut server = sim_box(&name, project, &role, 6.0, 0.4, 3, 8);
    server.label = "Dev server".into();
    server.exec = Some(name.clone());
    server.uptime = "just now".into();
    server.ports = ports;
    w.boxes.insert(at, server);
}

/// What `coop up --json` prints for a project's simulated services: a Docker volume shared with
/// another project, and the development TLS key its api reads.
pub fn services_review_json(project: &str) -> serde_json::Value {
    let volume = format!("{project}-shared-pgdata");
    serde_json::json!({
        "version": 1,
        "project": format!("/Users/riley/code/{project}"),
        "compose": ".agent/compose.yml",
        "compose_sha256": "5f1c0e2a9b7d4c3e8f6a1b2c3d4e5f60718293a4b5c6d7e8f90123456789abcd",
        "daemon": {"id": "QJ7F:2WXK:OBVQ:5Q6L:EH3N:D2VM", "endpoint": "unix:///Users/riley/.orbstack/run/docker.sock"},
        "volumes": [{"name": volume, "writable": true, "used_by": ["postgres → /var/lib/postgresql/data"],
            "mountpoint": format!("/var/lib/docker/volumes/{volume}/_data"), "created": "2026-11-02T09:14:00Z"}],
        "volume_kind": "external",
        "ask_volumes": true,
        "images": [
            {"service": "api", "image": format!("{project}:dev"), "id": "sha256:7c2e91d04b5a6f38e0c1d2b3a4f5e6d7c8b9a0f1e2d3c4b5a6978877665544aa"},
            {"service": "postgres", "image": "postgres:18", "id": "sha256:3b8f0a2c4d6e8f1a3c5e7b9d1f3a5c7e9b1d3f5a7c9e1b3d5f7a9c1e3b5d7f9a"}
        ],
        "secret_files": [{"path": "dev/certs/localhost.key", "requested": true}],
        "digest": "9e4b3c1d7a5f2e8b6c0d4a1f3e5b7c9d2a4f6e8b0c1d3e5f7a9b2c4d6e8f0a1b"
    })
}

/// What `coop up --serve --json` prints for a project's simulated dev server: the services' review
/// without the volumes approved before, a `uses:` dependency started before its approval changed,
/// and the dev server in the network mode the project's simulated policy approved.
pub fn serve_review_json(w: &World, project: &str) -> serde_json::Value {
    // Every simulated policy is filtered; a waiting request names the mode approved before it.
    let egress = match w.project(project).and_then(|p| p.policy.as_ref()) {
        Some(policy) => policy.pending.as_ref().map(|p| p.mode.as_str()).filter(|m| !m.is_empty()).unwrap_or("filtered"),
        None => "open",
    };
    let mut doc = services_review_json(project);
    doc["ask_volumes"] = false.into();
    doc["restart_uses"] = serde_json::json!(["auth"]);
    doc["serve"] = serde_json::json!({"command": "npm run dev -- --host 0.0.0.0", "watch": false, "egress": egress, "services": true});
    doc["digest"] = "4d0f6a2b8c1e3f5a7b9c0d2e4f6a8b1c3d5e7f9a0b2c4d6e8f1a3b5c7d9e0f2a".into();
    doc
}

/// The same dev server's review when two approved `uses:` dependencies are not running: the start
/// starts them first, which `start_uses` names.
pub fn serve_uses_review_json(w: &World, project: &str) -> serde_json::Value {
    let mut doc = serve_review_json(w, project);
    doc.as_object_mut().map(|d| d.remove("restart_uses"));
    doc["start_uses"] = serde_json::json!([
        {"name": "auth", "path": "/Users/riley/code/auth", "ports": [22683, 28087]},
        {"name": "billing", "path": "/Users/riley/code/payments/services/billing-service-checkout", "ports": [31544]}
    ]);
    doc
}

/// The start review names the network mode the project's simulated policy approved: ledger waits
/// on filtered rules, so its review is filtered too, never open.
#[test]
fn a_dev_server_review_names_the_project_s_simulated_network_mode() {
    let (mut w, _) = seed(&mut Rng(0x9E3779B97F4A7C15));
    let egress = |w: &World, project: &str| serve_review_json(w, project)["serve"]["egress"].as_str().unwrap_or_default().to_string();
    for p in &w.projects {
        assert_eq!(egress(&w, &p.name), "filtered", "{}", p.name);
    }
    // A project with no policy, or one coop does not know, has an open network.
    w.projects[1].policy = None;
    assert_eq!(egress(&w, &w.projects[1].name.clone()), "open");
    assert_eq!(egress(&w, "nowhere"), "open");
}

/// The end of a simulated container's log.
pub fn log_lines(container: &str, role: &str) -> Vec<String> {
    let t = |i: usize| format!("{} 14:{:02}:{:02}", day_ago(0), 30 + i / 6, (i * 10) % 60);
    let line = |i: usize| -> String {
        if role.contains("postgres") {
            match i % 4 {
                0 => format!("{} UTC [1] LOG:  checkpoint starting: time", t(i)),
                1 => format!("{} UTC [1] LOG:  checkpoint complete: wrote {} buffers (0.{}%)", t(i), 40 + i * 3, 2 + i % 7),
                2 => format!("{} UTC [{}] LOG:  connection authorized: user=app database=app", t(i), 80 + i),
                _ => format!("{} UTC [{}] LOG:  duration: {}.{:03} ms  statement: SELECT 1", t(i), 80 + i, i % 9, i * 37 % 1000),
            }
        } else if role.contains("redis") {
            match i % 3 {
                0 => format!("1:M {} * {} changes in 60 seconds. Saving...", t(i), 100 + i * 11),
                1 => format!("1:M {} * Background saving started by pid {}", t(i), 30 + i),
                _ => format!("1:M {} * Background saving terminated with success", t(i)),
            }
        } else if agent_box(role) {
            match i % 5 {
                0 => format!("{} tool: read internal/webhook/deliver.go", t(i)),
                1 => format!("{} tool: edit internal/webhook/retry.go (+{} -{})", t(i), 4 + i % 9, i % 3),
                2 => format!("{} tool: run go test ./internal/webhook -run TestBackoff", t(i)),
                3 => format!("{} ok   atlas-api/internal/webhook  0.{}s", t(i), 412 + i * 7 % 500),
                _ => format!("{} turn {} finished", t(i), 10 + i / 5),
            }
        } else {
            format!("{} {container}: healthy", t(i))
        }
    };
    (0..48).map(line).collect()
}

/// `coop fork stop` in the simulated world: the fork's agent goes away and
/// its work stays.
pub fn stop_run(w: &mut World, project: &str, name: &str) {
    let Some(index) = w.runs.iter().position(|r| r.project == project && r.name == name) else { return };
    let run = w.runs.remove(index);
    if let Some(p) = w.projects.iter_mut().find(|p| p.name == project) {
        for t in p.tasks.iter_mut().filter(|t| {
            t.state == TaskState::InProgress
                && t.worker.as_deref().and_then(|s| s.split_once(" · ")).is_some_and(|(_, session)| session == name)
        }) {
            t.worker = None;
        }
    }
    w.boxes.retain(|b| b.run.as_deref() != Some(&run.id));
    Arc::make_mut(&mut w.net.runs).end(&run.id);
    for source in w.net.sources.iter_mut().filter(|s| s.run == run.id) {
        source.live = false;
    }
}

// The demo gives each running fork one last assignment. Finishing it leaves
// the work in that fork until Merge, just as a stopped run leaves its work.
pub(super) fn finish_fork(w: &mut World, project: &str, name: &str, wall: SystemTime) {
    stop_run(w, project, &format!("fork {name}"));
    let answered = w.rounds.iter().filter(|r| r.landed && r.project == project && r.fork == name).count();
    let Some(p) = w.projects.iter_mut().find(|p| p.name == project) else { return };
    let Some(f) = p.forks.iter_mut().find(|f| f.name == name) else { return };
    for a in f.tasks.iter_mut().filter(|a| a.state == TaskState::InProgress) {
        a.state = TaskState::Done;
        a.phase = "ready".into();
        for step in &mut a.subtasks {
            step.0 = true;
        }
        if let Some(t) = p.tasks.iter_mut().find(|t| t.id == a.id) {
            t.phase.clone_from(&a.phase);
            t.done = t.total;
            t.subtasks.clone_from(&a.subtasks);
            t.docs = Some(docs_for(t, project));
        }
    }
    f.done += f.in_progress;
    f.in_progress = 0;
    f.running = false;
    f.detached = false;
    f.candidate = true;
    f.uncommitted = false;
    f.state = "ready".into();
    f.updated_at = Some(SystemTime::now());
    // coop lists a fork as ready only at the commit its review checked, so the kept check run moves
    // to the new head and passes: an older one would read "Checks out of date" beside "Ready to merge".
    let head = match answered {
        0 => fork_sha(name, fork_commits(f).len().saturating_sub(1), false),
        n => fork_sha(name, n - 1, true),
    };
    if let Some(last) = &mut f.last_checks {
        last.commit = head;
        last.kind = "review".into();
        last.at = Some(wall);
        last.passed = true;
        last.conflict = false;
        last.conflict_files.clear();
        for c in &mut last.list {
            c.state = StepState::Passed;
            c.exit = Some(0);
        }
    }
    if let Some(mut need) = f.review_need(project) {
        need.since = Some(wall);
        if f.requested_changes == "answered" {
            need.title = format!("Fork {name} answered your comments");
            need.detail = format!("+{} −{} · review it again", f.added, f.removed);
        }
        w.needs.insert(0, need);
    }
}

pub fn stop_fork(w: &mut World, project: &str, name: &str) {
    stop_run(w, project, &format!("fork {name}"));
    w.rounds.retain(|r| r.project != project || r.fork != name || r.landed);
    if let Some(f) =
        w.projects.iter_mut().find(|p| p.name == project).and_then(|p| p.forks.iter_mut().find(|f| f.name == name && f.running))
    {
        f.running = false;
        f.detached = false;
        f.state = "idle".into();
        if f.requested_changes == "working" {
            f.requested_changes = "not_answered".into();
        }
        f.updated_at = Some(SystemTime::now());
        if let Some(need) = f.review_need(project) {
            w.needs.push(need);
        }
    }
}

/// `coop fork rm --force` in the simulated world: the fork and its work go,
/// and every assignment goes back to the project, including reviewed ones.
pub fn discard_fork(w: &mut World, project: &str, name: &str) {
    stop_fork(w, project, name);
    let Some(p) = w.projects.iter_mut().find(|p| p.name == project) else { return };
    let Some(i) = p.forks.iter().position(|f| f.name == name) else { return };
    let fork = p.forks.remove(i);
    w.unlanded.retain(|c| !(c.project == project && c.fork.as_deref() == Some(name)));
    let Some(p) = w.projects.iter_mut().find(|p| p.name == project) else { return };
    for assignment in fork.tasks {
        if let Some(t) = p.tasks.iter_mut().find(|t| t.id == assignment.id) {
            t.fork = None;
            t.phase.clear();
            t.worker = None;
            if assignment.state != TaskState::Blocked {
                t.state = TaskState::Todo;
                t.done = 0;
                for step in &mut t.subtasks {
                    step.0 = false;
                }
            }
            t.docs = Some(docs_for(t, project));
        }
    }
    p.recount();
    w.needs.retain(|n| !(n.project == project && n.fork.as_deref() == Some(name)));
    w.rounds.retain(|r| !(r.project == project && r.fork == name));
}

// ---- a fork's tasks, its loop log and its checks ----

type ForkPlan = (&'static str, &'static [(&'static str, &'static [&'static str])]);

/// A simulated fork's tasks, oldest first, each with its subtasks; none for a fork with no plan.
pub fn fork_plan(fork: &str) -> &'static [(&'static str, &'static [&'static str])] {
    FORK_TASKS.iter().find(|(name, _)| *name == fork).map_or(&[], |(_, tasks)| tasks)
}

/// The tasks each simulated fork was given, oldest first, each with its
/// subtasks. The first `done` are finished; a running fork works on the next.
const FORK_TASKS: &[ForkPlan] = &[
    (
        "quota",
        &[
            (
                "Return 429 with Retry-After over quota",
                &[
                    "Add quota.ErrExceeded and map it to 429",
                    "Take Retry-After from the bucket's refill time",
                    "Cover the over-quota path in the API test",
                ],
            ),
            ("Cover the quota error path", &["Test a burst that empties the bucket", "Test the header when the wait is under a second"]),
            ("Document the retry behavior", &["Describe 429 and Retry-After in docs/api.md", "Add a CHANGELOG line"]),
        ],
    ),
    (
        "search",
        &[
            ("Index tags as exact terms", &["Stop splitting a tag at its dash", "Reindex the tag field"]),
            ("Return an empty page past the last result", &["Return 200 with no rows", "Cover the page after the last"]),
            (
                "Escape reserved characters in the query",
                &["Escape the reserved set before parsing", "Cover a query that is only punctuation"],
            ),
            (
                "Move search indexing to a background job",
                &[
                    "Add the indexing queue and its worker",
                    "Enqueue on write and not inline",
                    "Retry a failed index job with backoff",
                    "Drain the queue on shutdown",
                    "Report queue depth on /metrics",
                ],
            ),
        ],
    ),
    (
        "csv-export",
        &[
            ("Export invoices as CSV", &["Stream rows and do not build the file in memory", "Name the columns in the first row"]),
            ("Quote fields that contain a comma", &["Quote and double the quotes inside", "Cover a customer name with a comma"]),
        ],
    ),
    (
        "calendar",
        &[
            ("Show the week view", &["Lay out seven columns", "Mark today"]),
            (
                "Keep the selected day across views",
                &["Hold the day in the URL", "Restore it when the view changes", "Cover a day in another month"],
            ),
        ],
    ),
    (
        "leases",
        &[
            ("Record when a lease was taken", &["Add taken_at to the lease row", "Backfill the open leases"]),
            ("Renew a lease while its job reports progress", &["Renew on each heartbeat", "Cover a job that stops reporting"]),
            ("Refuse a second worker on a held lease", &["Take the lease with a conditional update", "Cover two workers racing"]),
            ("Free a lease when its worker exits", &["Release on clean exit", "Release on a crash, from the supervisor"]),
            (
                "Stop a job when its lease expires",
                &[
                    "Cancel the job's context at expiry",
                    "Mark the job as abandoned",
                    "Cover a job that ignores the cancel",
                    "Document the timeout in docs/jobs.md",
                ],
            ),
        ],
    ),
];

fn fork_tasks(name: &str, done: u32, running: bool, failed: bool) -> Vec<ForkTask> {
    let pool = fork_plan(name);
    let mut tasks = Vec::new();
    for (i, (title, steps)) in pool.iter().enumerate() {
        let i = i as u32;
        let finished = i < done;
        if !finished && !(running || failed) || i > done {
            break;
        }
        // The task in hand has all but its last step or two ticked.
        let ticked = if finished { steps.len() } else { steps.len().saturating_sub(if failed { 2 } else { 1 }) };
        tasks.push(ForkTask {
            id: format!("{}-{}", day_ago((i % 4) as usize), slug(title)),
            title: title.to_string(),
            state: if finished { TaskState::Done } else { TaskState::InProgress },
            phase: if finished { "ready".into() } else { String::new() },
            subtasks: steps.iter().enumerate().map(|(k, s)| (k < ticked, s.to_string())).collect(),
        });
    }
    tasks
}

/// What the project's checks print in the simulated world, in the words coop
/// uses around them, so the window reads it the way it reads the real thing.
fn check_lines(project: &str, fork: &str, checks: &[Check], passed: bool, merge: bool) -> Vec<(u64, String)> {
    let module = project;
    let mut lines =
        vec![(300, if merge { "Running project checks".to_string() } else { "Checking the changes after rebasing onto main".to_string() })];
    for (i, check) in checks.iter().enumerate() {
        let last = i + 1 == checks.len();
        lines.push((
            500,
            if check.name.is_empty() {
                format!("  Running: {}", check.command)
            } else {
                format!("  Running {}: {}", check.name, check.command)
            },
        ));
        if project == "orbit-web" {
            lines.extend([
                (600, "> orbit-web@2.14.0 check".to_string()),
                (500, "> tsc --noEmit && vitest run".to_string()),
                (900, " ✓ src/components/FilterBar.test.tsx (6 tests) 48ms".to_string()),
                (500, " ✓ src/routes/calendar.test.tsx (11 tests) 132ms".to_string()),
                (400, " Test Files  2 passed (2)".to_string()),
            ]);
        } else if !last {
            lines.extend([(700, format!("{} ./...", check.command.trim_start_matches("make "))), (500, "0 issues.".to_string())]);
        } else {
            lines.extend([(900, "go test -race ./...".to_string()), (800, format!("ok  \t{module}/internal/api\t1.204s"))]);
            if passed {
                lines.extend([
                    (500, format!("ok  \t{module}/internal/quota\t0.611s")),
                    (600, format!("ok  \t{module}/internal/webhook\t2.038s")),
                ]);
            } else {
                lines.extend([
                    (500, "--- FAIL: TestExportQuotesComma (0.01s)".to_string()),
                    (100, "    export_test.go:48: row 2: got `Acme, Inc.,120.00`, want `\"Acme, Inc.\",120.00`".to_string()),
                    (100, "FAIL".to_string()),
                    (300, format!("FAIL\t{module}/internal/export\t0.311s")),
                    (300, format!("ok  \t{module}/internal/invoice\t0.842s")),
                    (200, "make: *** [check] Error 1".to_string()),
                ]);
            }
        }
        if !check.name.is_empty() {
            lines.push((
                200,
                if passed || !last {
                    format!("  ✓ {} passed in {}s", check.name, 3 + i * 11)
                } else {
                    format!("  ✗ {} failed in 41s, exit code 2", check.name)
                },
            ));
        }
    }
    if !merge {
        lines.push((300, format!("Changes in fork {fork}")));
        lines.push((100, "  Into: main".to_string()));
        if passed {
            lines.push((200, "  ✓ Project checks passed".to_string()));
        } else {
            lines.push((200, format!("✗ Project checks failed for fork {fork}")));
            lines.push((100, "      They ran on a temporary copy rebased onto main.".to_string()));
        }
    }
    lines
}

/// The checks of a simulated project, as `coop status --json` lists them: named ones in two
/// projects, one `gate:` command in the others.
pub fn demo_checks(project: &str) -> Vec<Check> {
    let check = |name: &str, command: &str| Check { name: name.into(), command: command.into(), ..Default::default() };
    match project {
        "atlas-api" => vec![check("lint", "make lint"), check("test", "make test")],
        "dispatch" => vec![check("vet", "make vet"), check("test", "make test"), check("build", "make build")],
        "orbit-web" => vec![check("", "npm run check")],
        _ => vec![check("", "make check")],
    }
}

/// The check runs the simulated world starts with: one that passed and one
/// that failed, each as (project, fork, passed, minutes ago, seconds it took).
pub const SEEDED_CHECKS: &[(&str, &str, bool, u64, f64)] =
    &[("atlas-api", "quota", true, 38, 72.0), ("ledger", "csv-export", false, 104, 41.0)];

/// coop fork ls's line for a fork that changed after its review, as `drift_line` gives it.
pub fn drift_line(drift: &str, fork: &str) -> String {
    match drift {
        "ahead" => format!("Changed: new commits since its review; review them: coop fork {fork} --loop"),
        "skipped" => format!(
            "Changed: main's history already has one of its task commits, which a rebase skips; coop fork merge {fork} says how to go on"
        ),
        "shallow" => format!("Changed: its repository is shallow; coop fork merge {fork} says how to go on"),
        _ => format!("Changed: its branch no longer builds on the reviewed commit; coop fork merge {fork} says how to go on"),
    }
}

/// A merge coop refused before it began, as it prints it, because the checkout has uncommitted
/// changes, ended with `exit`.
pub fn refused_merge(w: &World, project: &str, fork: &str, exit: i32) -> Op {
    let basis = parse_review(&review_text(w, project, fork)).commits.first().map(|c| c.0.clone()).unwrap_or_default();
    let size = w.project(project).and_then(|p| p.forks.iter().find(|f| f.name == fork)).map(|f| (f.added, f.removed)).unwrap_or((0, 0));
    let said = [
        "✗ Your working tree has uncommitted changes",
        "",
        "    Merging needs a clean working tree.",
        "",
        "  Commit or stash them, then merge again.",
    ];
    let lines: Vec<String> = said.map(String::from).to_vec();
    let files = ["src/quota.rs", "README.md", ".agent/project.yaml"];
    let end = now() - 120.0;
    let state = OpState {
        at: vec![end; lines.len()],
        said: lines.len(),
        lines,
        exit: Some(exit),
        ended: Some(end),
        checkout: if exit == MERGE_CHECKOUT_CHANGED { files.map(String::from).to_vec() } else { Vec::new() },
        ..Default::default()
    };
    Op {
        kind: OpKind::Merge,
        project: project.into(),
        target: fork.into(),
        projects: vec![project.into()],
        started: SystemTime::now() - Duration::from_secs(121),
        basis,
        size,
        state: std::sync::Mutex::new(state),
    }
}

/// What a seeded check run printed.
pub fn seeded_check_lines(project: &str, fork: &str, passed: bool) -> Vec<String> {
    check_lines(project, fork, &demo_checks(project), passed, false).into_iter().map(|(_, line)| line).collect()
}

/// What `coop fork logs <name>` would print for a simulated fork: its loop's
/// own account of each task. A running fork's log grows while you watch.
pub fn fork_log(w: &World, project: &str, name: &str) -> Vec<String> {
    let Some(f) = w.project(project).and_then(|p| p.forks.iter().find(|f| f.name == name)) else { return Vec::new() };
    let agent = f.agent.split('@').next().unwrap_or("agent");
    let mut out = vec![format!("coop loop · fork {name} · {} · filtered network", f.agent), String::new()];
    for (i, t) in f.tasks.iter().enumerate() {
        let done = t.state == TaskState::Done;
        out.push(format!("Task {} · {}", i + 1, t.title));
        out.push(format!("  {}", t.id));
        for (k, (ticked, step)) in t.subtasks.iter().enumerate() {
            if !*ticked {
                break;
            }
            out.push(format!("✦ {step}."));
            if k == 0 {
                out.push(format!("· {agent} read {} files and ran the package tests", 3 + (i * 2 + k) % 5));
            }
        }
        if done {
            out.push("  Gate: make check-local passed".to_string());
            out.push("  Review: no findings".to_string());
            out.push(format!("✓ Committed: {}", t.title));
            out.push(format!("· {}.{}M input / {}.{}k output", 1 + i % 3, 2 + i * 3 % 8, 9 + i * 4 % 20, i % 10));
        }
        out.push(String::new());
    }
    if !f.error.is_empty() {
        // As coop's loop prints a stop after failed attempts: the cause under the headline.
        let open = f.tasks.iter().find(|t| t.state != TaskState::Done).map_or("The task", |t| t.title.as_str());
        out.push("✗ Stopped after 5 failed attempts".to_string());
        out.push(String::new());
        out.push(format!("      Last attempt: {agent} exited with status 2: make check-local failed in TestMonthView"));
        out.push(format!("      {open} did not finish."));
        out.push(String::new());
        out.push(format!("  Continue: coop fork {name} -d"));
    } else if f.running {
        // One more line every few seconds, so the tab reads as live.
        let lines = work_lines(project);
        let shown = ((now() / 4.0) as usize) % (lines.len() + 1);
        let offset = (now() / (4.0 * (lines.len() + 1) as f64)) as usize;
        for k in 0..shown {
            out.push(format!("· {}", lines[(offset + k) % lines.len()]));
        }
    } else {
        let done = f.tasks.iter().filter(|t| t.state == TaskState::Done).count();
        out.push(format!("Stopped after review · {done}/{} tasks done", f.tasks.len()));
        out.push(format!("  Review it: coop fork review {name}"));
    }
    out
}

// ---- what a task card shows beyond its title ----

const LABELS: &[&str] = &["api", "bug", "billing", "ux", "infra", "docs", "perf"];

/// Simulated ideas for the backlog lane, per project.
const IDEAS: &[(&str, &[&str])] = &[
    (
        "atlas-api",
        &["Let customers rotate API keys on a schedule", "Move rate limits to a sliding window", "Offer webhooks for quota events"],
    ),
    ("ledger", &["Support invoices in more than one currency", "Archive closed periods to cold storage"]),
    ("orbit-web", &["Offline drafts for the editor"]),
    ("dispatch", &["Priority lanes per tenant", "Replay a dead-lettered job from the dashboard"]),
];

/// Gives every simulated task its labels, cost, last change, log and waits, and each project its
/// backlog, so the Tasks page has the same things to show as a real project.
fn enrich(projects: &mut [Project]) {
    for p in projects.iter_mut() {
        let ids: Vec<(String, String)> = p.tasks.iter().map(|t| (t.title.clone(), t.id.clone())).collect();
        for (i, t) in p.tasks.iter_mut().enumerate() {
            let h = t.title.bytes().fold(7usize, |acc, b| acc.wrapping_mul(31).wrapping_add(b as usize));
            t.more.labels = (0..(h % 3)).map(|k| LABELS[(h / 7 + k * 3) % LABELS.len()].to_string()).collect();
            t.more.labels.dedup();
            let spent = 0.4 + (h % 560) as f32 / 100.0;
            match t.state {
                TaskState::Done => {
                    t.more.cost = Some(spent);
                    t.more.tokens = Some((spent * 310_000.0) as u64);
                    t.more.changed = Some(ago(3600 * (2 + i as u64 * 5)));
                }
                TaskState::InProgress => {
                    t.more.cost = Some(spent * 0.5);
                    t.more.tokens = Some((spent * 150_000.0) as u64);
                    t.more.changed = Some(ago(40 + (h % 200) as u64));
                }
                // Minutes, hours and days, so a card shows each way a time is written, and never
                // before the day the task was filed.
                TaskState::Todo => {
                    let filed = day_of(t.date()).map_or(u64::MAX, |day| (local_day(SystemTime::now()) - day).max(0) as u64 * 86_400);
                    t.more.changed = Some(ago(match h % 3 {
                        0 => 60 * (2 + (h % 50) as u64),
                        1 => 3600 * (1 + (h % 20) as u64),
                        _ => 86_400 * (2 + (h % 20) as u64),
                    }
                    .min(filed)))
                }
                _ => t.more.changed = Some(ago(3600 * (1 + (h % 30) as u64))),
            }
            // The start of a title names the task waited for; the card names it in full, as a live card does.
            if let Some(what) = t.waits.clone().and_then(|w| w.strip_prefix("for ").map(String::from))
                && let Some((title, id)) = ids.iter().find(|(title, _)| title.starts_with(&what))
            {
                (t.more.waits_on, t.waits) = (Some(id.clone()), Some(format!("for {title}")));
            }
            if let Some(docs) = &mut t.docs {
                let log: String = match t.state {
                    TaskState::Todo => String::new(),
                    TaskState::Blocked => "- Read the code path and the three callers.\n- Found a choice only the owner can make; wrote decision.md.\n".into(),
                    TaskState::InProgress => "- Wrote the failing test for the reported case.\n- Made the change in the owning package.\n".into(),
                    TaskState::Done => "- Wrote the failing test for the reported case.\n- Made the change in the owning package.\n- Covered the failure path.\n- Ran the owner's checks: ok.\n- Review: no findings.\n".into(),
                };
                docs.log = log_entries(&log);
            }
        }
        if let Some((_, ideas)) = IDEAS.iter().find(|(name, _)| *name == p.name) {
            for (i, title) in ideas.iter().enumerate() {
                // The second idea of a project was saved past a month ago, so its card shows a day.
                let days = if i == 1 { 45 } else { 11 + i * 6 };
                let mut idea = task(&day_ago(days), title, TaskState::Todo, 0, 0);
                idea.more.backlog = true;
                idea.more.changed = Some(ago(days as u64 * 86_400 - 3 * 3600));
                idea.more.labels = vec![LABELS[(i * 2 + p.name.len()) % LABELS.len()].to_string()];
                idea.docs = Some(TaskDocs {
                    task: format!(
                        "# {title}\n\n## Problem\n\nAn idea that needs a spec before anyone can start. Customers asked for it twice this quarter.\n\n## Open questions\n\n- What is the smallest version worth shipping?\n- Who decides the defaults?\n"
                    ),
                    ..Default::default()
                });
                p.backlog.push(idea);
            }
        }
    }
    // One task nobody works on any more, to show what stuck looks like.
    if let Some(p) = projects.iter_mut().find(|p| p.name == "orbit-web") {
        let mut stuck = task(&day_ago(1), "Debounce the search box", TaskState::InProgress, 2, 4);
        stuck.more.changed = Some(ago(5 * 3600 + 900));
        stuck.more.labels = vec!["ux".into()];
        stuck.more.cost = Some(1.84);
        let log = log_entries("- Wrote the failing test.\n- Added the debounce hook.\n");
        stuck.docs = Some(TaskDocs { log, ..docs_for(&stuck, "orbit-web") });
        p.tasks.insert(0, stuck);
        p.recount();
    }
    // Queued work that waits on other work: on the task under way, on one queued behind it, and
    // on one that waits for a person.
    if let Some(p) = projects.iter_mut().find(|p| p.name == "atlas-api") {
        let first = |p: &Project, state| p.tasks.iter().find(|t| t.state == state).map(|t| t.id.clone());
        let (running, blocked) = (first(p, TaskState::InProgress), first(p, TaskState::Blocked));
        let mut sign = task(&day_ago(0), "Sign webhook payloads with a rotating key", TaskState::Todo, 0, 3);
        sign.more.waits_on = running;
        let mut document = task(&day_ago(0), "Document the webhook signature", TaskState::Todo, 0, 2);
        document.more.waits_on = Some(sign.id.clone());
        let mut rotate = task(&day_ago(1), "Rotate API keys without downtime", TaskState::Todo, 0, 4);
        rotate.more.waits_on = blocked;
        let titles: Vec<(String, String)> = p.tasks.iter().chain([&sign]).map(|t| (t.id.clone(), t.title.clone())).collect();
        for mut t in [sign, document, rotate] {
            let on = t.more.waits_on.as_ref().and_then(|on| titles.iter().find(|(id, _)| id == on));
            t.waits = on.map(|(_, title)| format!("for {title}"));
            t.docs = Some(docs_for(&t, "atlas-api"));
            p.tasks.push(t);
        }
        p.recount();
    }
}

/// What an investigation does in the simulated world: the agent writes the idea's task.md.
pub fn describe(w: &mut World, project: &str, id: &str) {
    let idea = w.projects.iter_mut().find(|p| p.name == project).and_then(|p| p.backlog.iter_mut().find(|t| t.id == id));
    let Some(t) = idea else { return };
    let steps = ["Write the failing test for the reported case", "Make the change in the owning package", "Run the owner's checks"];
    t.subtasks = steps.iter().map(|s| (false, s.to_string())).collect();
    (t.done, t.total) = (0, steps.len() as u32);
    let list: String = steps.iter().map(|s| format!("- [ ] {s}\n")).collect();
    let mut docs = t.docs.take().unwrap_or(TaskDocs {
        folder: String::new(),
        task: String::new(),
        spec: String::new(),
        state: String::new(),
        decision: String::new(),
        decision_key: String::new(),
        log: Vec::new(),
        log_text: String::new(),
        shots: Vec::new(),
        files: Vec::new(),
    });
    docs.task = format!(
        "# {}\n\n**Context:** {project} does not do this today. The code path that should handle it returns early, in the owning package's request handler.\n\n**Acceptance criteria:** The reported case passes in a test that fails before the change, and the failure path has its own test. Not done: a change that only silences the error.\n\n**Approach:** Keep the change inside the owning package. Reuse the existing helper before adding a new one.\n\n## Subtasks\n\n{list}",
        t.title
    );
    t.docs = Some(docs);
    t.more.changed = Some(SystemTime::now());
}

/// What promoting an idea does in the simulated world: it moves into todo.
pub fn promote(w: &mut World, project: &str, id: &str) {
    let Some(p) = w.projects.iter_mut().find(|p| p.name == project) else { return };
    let Some(i) = p.backlog.iter().position(|t| t.id == id) else { return };
    let mut t = p.backlog.remove(i);
    t.more.backlog = false;
    t.more.changed = Some(SystemTime::now());
    t.docs = Some(docs_for(&t, project));
    p.tasks.insert(0, t);
    p.recount();
}

/// What "run this task" does in the simulated world: an agent claims it.
pub fn run_task(w: &mut World, project: &str, id: &str, target: &str) {
    let Some(p) = w.projects.iter_mut().find(|p| p.name == project) else { return };
    let Some(t) = p.tasks.iter_mut().find(|t| t.id == id) else { return };
    t.state = TaskState::InProgress;
    t.worker = Some(format!("{} · fork", agent_of(target)));
    t.docs = Some(docs_for(t, project));
    t.more.changed = Some(SystemTime::now());
    p.recount();
}

/// What `coop approve --json` would print for a project's waiting request, or for its offer to
/// add the rules its services lack.
pub fn approval_json(w: &World, project: &str) -> Option<serde_json::Value> {
    let mut doc = access_approval_json(w, project);
    // The files a box proposes are a review of their own beside whatever else waits.
    if !w.project(project)?.host_files.is_empty() {
        let doc = doc.get_or_insert_with(|| serde_json::json!({"version": 2, "project": project, "pending": false}));
        doc["host_files"] = host_files_json();
    }
    // So are the tracked files their names hide. Only orbit-web has some.
    let changed = w.project(project)?.unapproved.iter().any(|n| n == "hidden_files");
    if changed || project == "orbit-web" {
        let doc = doc.get_or_insert_with(|| serde_json::json!({"version": 2, "project": project, "pending": false}));
        doc["hidden_files"] = hidden_files_json(changed);
    }
    doc
}

/// What `coop approve --json` lists under `hidden_files`: a public certificate shown to boxes, or
/// `changed` since, a certificate they do not see, one deep in the project, a private key and an
/// environment file.
pub fn hidden_files_json(changed: bool) -> serde_json::Value {
    serde_json::json!([
        {"path": "certs/partner-ca.pem", "path_display": "certs/partner-ca.pem", "size": 1492, "approved": !changed, "changed": changed,
         "digest": "6b1f3c0c2c8f0b6f6a2b1f6f4c0d6a7d5b8f1d3b9e6a4c2f7e1d0b9a8c7f6e5d"},
        {"path": "certs/public.pem", "path_display": "certs/public.pem", "size": 1310,
         "digest": "0f4e8a1c9d2b7e6f5a3c8b1d4e7f0a2c6d9b3e5f8a1c4d7e0b2f5a8c1d4e7f0a"},
        {"path": "infrastructure/environments/production-eu-central-1/load-balancers/certificates/intermediate-authority-2026.pem",
         "path_display": "infrastructure/environments/production-eu-central-1/load-balancers/certificates/intermediate-authority-2026.pem", "size": 2310,
         "digest": "a1c9d2b7e6f50f4e8a3c8b1d4e7f0a2c6d9b3e5f8a1c4d7e0b2f5a8c1d4e7f0a"},
        {"path": "test/fixtures/server.key", "path_display": "test/fixtures/server.key", "size": 1704, "private_key": true, "secret": true,
         "digest": "c4d7e0b2f5a8c1d4e7f0a0f4e8a1c9d2b7e6f5a3c8b1d4e7f0a2c6d9b3e5f8a1"},
        {"path": "web/.env.test", "path_display": "web/.env.test", "size": 212, "secret": true,
         "digest": "9e6a4c2f7e1d0b9a8c7f6e5d6b1f3c0c2c8f0b6f6a2b1f6f4c0d6a7d5b8f1d3b"},
    ])
}

/// What `coop lfs --json` prints: only orbit-web has files that boxes get as pointers, one of them no
/// longer in the current commit.
pub fn lfs_json(project: &str) -> serde_json::Value {
    let files = serde_json::json!([
        {"sha256": "2f7e1d0b9a8c7f6e5d6b1f3c0c2c8f0b6f6a2b1f6f4c0d6a7d5b8f1d3b9e6a4c", "paths": ["assets/launch/hero.psd", "assets/launch/hero-dark.psd"],
         "paths_display": ["assets/launch/hero.psd", "assets/launch/hero-dark.psd"], "digest": "5a8c1d4e7f0a0f4e8a1c9d2b7e6f5a3c8b1d4e7f0a2c6d9b3e5f8a1c4d7e0b2f"},
        {"sha256": "8b1d4e7f0a2c6d9b3e5f8a1c4d7e0b2f5a8c1d4e7f0a0f4e8a1c9d2b7e6f5a3c", "paths": [], "paths_display": [],
         "digest": "d9b3e5f8a1c4d7e0b2f5a8c1d4e7f0a0f4e8a1c9d2b7e6f5a3c8b1d4e7f0a2c6"},
    ]);
    serde_json::json!({"version": 1, "withheld": if project == "orbit-web" { files } else { serde_json::json!([]) }})
}

/// The same project while coop's record of the approvals is damaged. The files are the ones the list
/// has after a reset: none is approved.
pub fn hidden_files_damaged_json() -> serde_json::Value {
    let mut files = hidden_files_json(false);
    for file in files.as_array_mut().into_iter().flatten() {
        file["approved"] = false.into();
    }
    serde_json::json!({"version": 2, "pending": false, "hidden_files": files, "hidden_files_error_reason": "damaged_record",
        "hidden_files_error": "the record of approved hidden files is damaged: /Users/dev/.local/state/coop/services/tracked-file-approvals/413aff2039c8d16bc16fb11ba97a8319.json. coop approve --reset-hidden-files starts a new one"})
}

/// A file a person showed to boxes changed: it waits in Needs you and in the approval panel.
pub fn hidden_file_changed(w: &mut World, project: &str) {
    let Some(p) = w.projects.iter_mut().find(|p| p.name == project) else { return };
    p.unapproved = vec!["hidden_files".into()];
    approval_needs(w);
}

/// The person answered every changed one.
pub fn hidden_files_answered(w: &mut World, project: &str) {
    let Some(p) = w.projects.iter_mut().find(|p| p.name == project) else { return };
    p.unapproved.retain(|n| n != "hidden_files");
    approval_needs(w);
}

/// What `coop approve --json` lists under `host_files`: a changed settings file, a new hook, and
/// a change coop refuses because it cannot show it whole.
pub fn host_files_json() -> serde_json::Value {
    use serde_json::json;
    let origin = "claude box 9bd0430a27d4f3e9, task add-a-format-hook, started 2026-12-22 10:04";
    json!({"digest": "4012aa576aa1ef14708bf02743294c1af73bf2aabeada64267820c6b4751718b", "changes": [
        {"path": ".claude/hooks/format.sh", "path_display": ".claude/hooks/format.sh", "operation": "create",
         "trigger": "Claude Code runs it when a hook in this project's settings names it.",
         "box": "9bd0430a27d4f3e9", "origin": origin, "box_running": true,
         "candidate_sha256": "a17fcf0a2f50e2d495e4f90ce263410edc183add6c62699a2facbccf60410f74", "mode": "0755",
         "diff": [{"kind": "add", "text": "#!/bin/sh"}, {"kind": "add", "text": "exec npx --no-install prettier --write \"$CLAUDE_PROJECT_DIR/src\""}]},
        {"path": ".claude/hooks/icons.bin", "path_display": ".claude/hooks/icons.bin", "operation": "create",
         "trigger": "Claude Code runs it when a hook in this project's settings names it.",
         "box": "9bd0430a27d4f3e9", "origin": origin, "box_running": true,
         "candidate_sha256": "45eb54f6f9cb3bd0beb2ef0e0b5c5691c8ead2a8ed67717f9b95342b29797f1f", "mode": "0755",
         "refused": "the file is not text, so its change cannot be shown",
         "candidate_folder": "~/.local/state/coop/host-files/5f0c/boxes/9bd0430a27d4f3e9/files"},
        {"path": ".claude/settings.json", "path_display": ".claude/settings.json", "operation": "modify",
         "trigger": "Claude Code runs its hooks when a session starts or uses a tool in this project.",
         "box": "9bd0430a27d4f3e9", "origin": origin, "box_running": true,
         "base_sha256": "78397c0e5c767371c9c3eae5bf69007fe051d515df6267302285cb24460ca477",
         "candidate_sha256": "a97505fea589f2f2d3019a57004e6c9cc92e683de378250d1f733eb564fcc1c4", "base_mode": "0644", "mode": "0644",
         "names": ["tools/lint.sh"],
         "diff": [
            {"kind": "context", "text": "{"},
            {"kind": "context", "text": "  \"hooks\": {"},
            {"kind": "remove", "text": "    \"PostToolUse\": []"},
            {"kind": "add", "text": "    \"PostToolUse\": [{\"matcher\": \"Edit|Write\", \"hooks\": ["},
            {"kind": "add", "text": "      {\"type\": \"command\", \"command\": \".claude/hooks/format.sh\"},"},
            {"kind": "add", "text": "      {\"type\": \"command\", \"command\": \"bash tools/lint.sh\"}"},
            {"kind": "add", "text": "    ]}]"},
            {"kind": "context", "text": "  },"},
            {"kind": "gap"},
            {"kind": "context", "text": "  \"permissions\": {\"allow\": [\"Bash(make check:*)\"]}"},
            {"kind": "context", "text": "}"},
         ]},
    ]})
}

/// A box proposes changes to the files Claude Code runs on this computer: they wait in Needs you
/// and on the Network page, and open in the approval panel.
pub fn host_files(w: &mut World, project: &str) {
    let Some(p) = w.projects.iter_mut().find(|p| p.name == project) else { return };
    p.host_files = vec![".claude/hooks/format.sh".into(), ".claude/hooks/icons.bin".into(), ".claude/settings.json".into()];
    approval_needs(w);
}

/// The person answered the proposed files: none waits any more.
pub fn host_files_answered(w: &mut World, project: &str) {
    let Some(p) = w.projects.iter_mut().find(|p| p.name == project) else { return };
    p.host_files.clear();
    approval_needs(w);
}

/// The access part of the review: the network request, the dependencies and the MCP servers.
fn access_approval_json(w: &World, project: &str) -> Option<serde_json::Value> {
    let mut doc = network_approval_json(w, project);
    let unapproved = &w.project(project)?.unapproved;
    if unapproved.iter().all(|n| n == "hidden_files") || doc.as_ref().is_some_and(|d| d.get("service_rules").is_some()) {
        return doc;
    }
    let doc = doc.get_or_insert_with(|| serde_json::json!({"version": 2, "project": project, "pending": true, "digest": "b83e5a0c71d4"}));
    if unapproved.iter().any(|n| n == "uses") {
        doc["uses"] = serde_json::json!([{
            "name": "api", "repo": "github.com/acme/atlas-api", "location": "~/src/atlas-api", "location_display": "~/src/atlas-api",
            "start": "auto", "in_loops": "shared", "ports": [{"host_port": 41873, "port": 8080}],
        }]);
    }
    if unapproved.iter().any(|n| n == "mcp") {
        doc["mcp"] = serde_json::json!({"servers": [
            {"name": "playwright", "command": "npx", "args": ["--no-install", "@playwright/mcp", "--headless"],
             "env": {"PLAYWRIGHT_BROWSERS_PATH": "/ms-playwright"}, "command_line": "npx --no-install @playwright/mcp --headless",
             "env_display": ["PLAYWRIGHT_BROWSERS_PATH=/ms-playwright"]},
            {"name": "postgres", "command": "postgres-mcp", "args": ["--read-only"], "command_line": "postgres-mcp --read-only", "skipped": "shared"},
        ]});
    }
    Some(doc.clone())
}

/// What `coop approve --json` would print in one of a project's forks, whose own project.yaml added
/// the host its box was refused.
pub fn fork_approval_json(w: &World, project: &str, fork: &str) -> Option<serde_json::Value> {
    use serde_json::json;
    let p = w.project(project)?;
    let f = p.forks.iter().find(|f| f.name == fork)?;
    let rule = |r: &Rule| json!({"to": {"domain": r.host}, "protocol": r.proto, "ports": r.ports});
    let approved: Vec<serde_json::Value> = p.policy.iter().flat_map(|pol| pol.rules.iter().filter(|r| !r.pending)).map(rule).collect();
    let mut approve = approved.clone();
    approve.push(json!({"to": {"domain": "registry.yarnpkg.com"}, "protocol": "tls", "ports": [443]}));
    Some(json!({
        "version": 2,
        "project": f.path,
        "pending": true,
        "why": "Network rules changed since your last approval.",
        "approved": {"mode": "filtered", "rules": approved},
        "approve": {"mode": "filtered", "rules": approve},
        "digest": "c2f9a41e07b3",
    }))
}

/// What `coop approve --json` would print when the project's box.ssh lists a new deploy host: coop
/// reads its server's host keys only after the yes.
pub fn ssh_approval_json(w: &World, project: &str) -> serde_json::Value {
    use serde_json::json;
    let mut doc = network_approval_json(w, project)
        .filter(|d| d.get("approve").is_some())
        .unwrap_or_else(|| json!({"version": 2, "project": project, "pending": true, "approve": {"mode": "filtered", "rules": []}}));
    doc["why"] = "SSH servers changed since your last approval.".into();
    doc["ssh_after_yes"] = json!([{"host": "deploy.ledger.example", "port": 22, "user": "deploy", "changed": true,
        "use_key": "SHA256:u1YqY0h8m3GxWb2c7RkPq9sLd4ZtVf6HnJe1oAiUwXy",
        "use_key_display": "ED25519 SHA256:u1YqY0h8m3GxWb2c7RkPq9sLd4ZtVf6HnJe1oAiUwXy  ~/.ssh/id_ed25519", "read_host_keys": true}]);
    doc["digest"] = "a07c3e9d5b21".into();
    doc
}

/// The host keys the deploy host's server offers after the yes, new to known_hosts.
pub fn ssh_host_keys_json(project: &str) -> serde_json::Value {
    serde_json::json!({"version": 2, "project": project, "review": "a07c3e9d5b21", "digest": "e4b1907fc2d8", "hosts": [
        {"host": "deploy.ledger.example", "port": 22, "keys": [
            {"type": "ED25519", "fingerprint": "SHA256:3vKcQ2fN8tWm1bLx9yR4pZ7hD0sJ6gE5aUoTiCkVnMq", "known": "new"},
            {"type": "ECDSA", "fingerprint": "SHA256:Xq7Lm2Pd9Rf4Ts8Wb1Nc6Vh3Kj5Gy0ZaQe2UoIiYtEr", "known": "new"}]}]})
}

fn network_approval_json(w: &World, project: &str) -> Option<serde_json::Value> {
    use serde_json::json;
    let policy = w.project(project).and_then(|p| p.policy.as_ref())?;
    if policy.pending.is_none() && policy.services_need_rules {
        return Some(json!({
            "version": 2,
            "project": project,
            "pending": true,
            "services_need_rules": "This project's box cannot start because filtered boxes reach project services only through approved network rules",
            "service_rules": {
                "add": [{"service": "episode-db", "ports": [5432]}, {"service": "search", "ports": [9200, 9300]}],
                "services": {"episode-db": "1f0c", "search": "77a2"},
                "paste": [{"service": "worker", "rule": "    - to: {service: \"worker\"}\n      protocol: tcp\n      ports: [<port>]"}],
                "turn_off": "To start without project services, set box.network: false.",
            },
            "digest": "9c41e07b2d55",
        }));
    }
    let pending = policy.pending.as_ref()?;
    // A range the file asks for is written as coop writes one.
    let rule = |r: &Rule| match r.host.contains('/') {
        true => json!({"to": {"cidr": r.host}, "protocol": r.proto.to_lowercase(), "ports": r.ports}),
        false => json!({"to": {"domain": r.host}, "protocol": r.proto.to_lowercase(), "ports": r.ports}),
    };
    let gone = |r: &Rule| pending.remove.iter().any(|x| x.same_destination(r));
    let kept: Vec<&Rule> = policy.rules.iter().filter(|r| !r.pending).collect();
    let approved: Vec<serde_json::Value> = kept.iter().map(|r| rule(r)).collect();
    let mut approve: Vec<serde_json::Value> = kept.iter().filter(|r| !gone(r)).map(|r| rule(r)).collect();
    approve.extend(pending.add.iter().map(rule));
    // The secret and the SSH host are ledger's own: another project's review lists none.
    let (ssh, secrets) = if project == "ledger" {
        (
            json!([{"host": "bastion.ledger.example", "port": 22, "user": "deploy", "use_key": "SHA256:u1Yq",
                "host_keys": ["ssh-ed25519 AAAA"]}]),
            json!({"STRIPE_API_KEY": ["GET https://api.stripe.com/v1/balance", "POST https://api.stripe.com/v1/charges"]}),
        )
    } else {
        (json!([]), json!({}))
    };
    let mut doc = json!({
        "version": 2,
        "project": project,
        "pending": true,
        "why": pending.reason,
        "approved": {"mode": "filtered", "rules": approved, "ssh": ssh},
        "approve": {"mode": "filtered", "rules": approve, "secrets": secrets, "ssh": ssh},
        "digest": "5f1d0c3a9e7b",
    });
    if project == "ledger" {
        doc["secret_scope"] = json!([
            "A trailing slash is optional. GET includes HEAD.",
            "Query values may vary. The _method query parameter requires ANY on that host and path.",
            "Filtered runs also allow these requests without the secret."
        ]);
    }
    Some(doc)
}

/// What `coop net settings --json --add-rule` would print for a request in the simulation: the rule
/// added, except for two hosts whose file already covers it. 100.1.1.1 on 5432 is covered by a
/// planted wide range as well as by its own rule, as the security review proved it can be;
/// repo.hex.pm on 443 is covered by exactly its own rule.
pub fn settings_preview(host: &str, request: &crate::net_rule::Rule) -> serde_json::Value {
    use serde_json::json;
    let port = request.ports.first().copied().unwrap_or(0);
    let to = match &request.to {
        crate::net_rule::To::Range(address, bits) => json!({"cidr": format!("{address}/{bits}")}),
        crate::net_rule::To::Service(label) => json!({"service": label}),
        _ => json!({"domain": host}),
    };
    let added = json!({"to": to, "protocol": request.protocol, "ports": [port]});
    let head = json!({"mode": "filtered", "services": true, "from_mode": "filtered", "from_services": true, "project": "/demo"});
    let mut doc = head;
    match (host, port) {
        ("100.1.1.1", 5432) => {
            doc["covered_by"] = json!([added, {"to": {"cidr": "96.0.0.0/3"}, "protocol": "tcp", "ports": [22, 445, 5432]}]);
        }
        ("repo.hex.pm", 443) => doc["covered_by"] = json!([added]),
        _ => {
            doc["digest"] = "f61b07c2d9a4".into();
            doc["added"] = added;
        }
    }
    doc
}

/// The project's file asks for a wide address range besides its other new rules, as a hostile
/// repository could plant it.
pub fn planted_range(w: &mut World, project: &str) {
    let Some(pending) = w.projects.iter_mut().find(|p| p.name == project).and_then(|p| p.policy.as_mut()).and_then(|p| p.pending.as_mut())
    else {
        return;
    };
    let rule = |host: &str, ports: Vec<u16>| Rule { host: host.into(), ports, proto: "TCP".into(), agent: String::new(), pending: true };
    pending.add.push(rule("128.0.0.0/1", vec![22, 80, 445, 5432, 8080]));
    pending.add.push(rule("93.184.216.34/32", vec![5432]));
}

/// The request is approved: what it asked for is now the project's access, and Needs you lists
/// the project's request no more, as coop's next read after a real answer does.
/// Allow on a blocked site's panel in the simulation: the rule joins the project's waiting request,
/// as the project file would hold it after `coop net settings --add-rule`. With `add` false it is
/// taken out again, as a Decline of that review does, and a request left empty is gone.
pub fn pending_rule(w: &mut World, project: &str, request: &crate::net_rule::Rule, add: bool) {
    use crate::net_rule::To;
    let host = match &request.to {
        To::Name(name) => name.clone(),
        To::Range(address, bits) => format!("{address}/{bits}"),
        To::Service(label) => format!("service {label}"),
        To::Other(text) => text.clone(),
    };
    let ports: Vec<u16> = request.ports.iter().filter_map(|p| u16::try_from(*p).ok()).collect();
    let Some(policy) = w.projects.iter_mut().find(|p| p.name == project).and_then(|p| p.policy.as_mut()) else { return };
    let same = |r: &Rule| r.pending && r.host == host && r.ports == ports;
    if add {
        let rule = Rule { host: host.clone(), ports: ports.clone(), proto: request.protocol.to_uppercase(), agent: String::new(), pending: true };
        policy.rules.push(rule.clone());
        policy.attention = "New runs need your approval. Network rules changed since your last approval.".into();
        policy
            .pending
            .get_or_insert_with(|| Pending {
                headline: "New runs need your approval".into(),
                reason: "Network rules changed since your last approval.".into(),
                mode: "filtered".into(),
                requested_mode: "filtered".into(),
                ..Default::default()
            })
            .add
            .push(rule);
    } else {
        policy.rules.retain(|r| !same(r));
        if let Some(pending) = policy.pending.as_mut() {
            pending.add.retain(|r| !same(r));
            if pending.add.is_empty() && pending.remove.is_empty() && pending.mode == pending.requested_mode && !pending.refused {
                policy.pending = None;
                policy.attention.clear();
            }
        }
    }
    approval_needs(w);
}

/// Hours of use for a demo secret, as (hours ago, sent, refused).
fn demo_hours(hours: &[(u64, u64, u64)]) -> Vec<(std::time::SystemTime, u64, u64)> {
    let now = std::time::SystemTime::now().duration_since(std::time::UNIX_EPOCH).map(|d| d.as_secs()).unwrap_or(0) / 3600;
    hours.iter().map(|(ago, uses, refused)| (std::time::UNIX_EPOCH + std::time::Duration::from_secs((now - ago) * 3600), *uses, *refused)).collect()
}

/// The MCP and SSH servers of the demo, with a day of use. `project` lists the ones it asks for.
pub fn loadout(w: &mut World, project: &str) {
    use crate::loadout::*;
    let hour = |n: u64| std::time::SystemTime::now() - std::time::Duration::from_secs(n * 3600);
    let used = |hours: &[(u64, u64, u64)]| Use {
        hours: demo_hours(hours),
        last: hours.iter().filter(|h| h.1 > 0).map(|h| h.0).min().map(hour),
        last_refused: hours.iter().filter(|h| h.2 > 0).map(|h| h.0).min().map(hour),
    };
    let folders: Vec<String> = w.projects.iter().filter(|p| p.worktree_of.is_empty()).map(|p| p.path.clone()).collect();
    let Some(mine) = w.project(project).map(|p| p.path.clone()) else { return };
    let other = folders.iter().find(|f| **f != mine).cloned().unwrap_or_default();
    let web = |name: &str, url: &str, token: Token, all: bool, projects: Vec<String>| McpServer { name: name.into(), url: url.into(), token, counted: true, testable: true, all, projects, ..Default::default() };
    let program = |name: &str, program: &str, projects: Vec<String>| McpServer { name: name.into(), program: program.into(), projects, ..Default::default() };
    let imported = |name: &str, when: &str, all: bool, projects: Vec<String>| Skill {
        name: name.into(),
        when: when.into(),
        from: "github.com/acme/agent-skills".into(),
        commit: "4f2a91c03b7de5a8c1f60924be7d3a5f18c2e640".into(),
        link: "https://github.com/acme/agent-skills".into(),
        all,
        projects,
        own: false,
    };
    let staging = SshHost {
        host: "staging.acme.dev".into(),
        port: 22,
        user: "deploy".into(),
        key: "SHA256:demoKeyDemoKeyDemoKeyDemoKeyDemoKeyDemoKey0".into(),
        approved: true,
        ..Default::default()
    };
    let mac = SshHost { host: "mac.acme.dev".into(), port: 2222, user: "ci".into(), ..Default::default() };
    let projects = folders.iter().map(|folder| ProjectLoadout {
        folder: folder.clone(),
        name: folder.clone(),
        digest: "demo".into(),
        ssh: if *folder == mine { vec![staging.clone()] } else if *folder == other { vec![staging.clone(), mac.clone()] } else { Vec::new() },
        // The files of `hidden_files_json`, in the project whose panel lists them.
        hidden: folder.ends_with("orbit-web").then_some((1, 5)),
        ..Default::default()
    });
    w.loadout = std::sync::Arc::new(Loadout {
        loaded: true,
        servers: vec![
            web("sentry", "https://mcp.sentry.dev/mcp", Token::Saved, false, vec![mine.clone(), other.clone()]),
            web("grafana", "https://mcp.grafana.acme.dev/mcp", Token::Saved, true, Vec::new()),
            web("linear", "https://mcp.linear.app/mcp", Token::Missing, false, vec![mine.clone()]),
            program("postgres", "npx -y @acme/postgres-mcp", vec![other.clone()]),
            program("playwright", "npx -y @playwright/mcp", vec![mine.clone()]),
        ],
        mcp: vec![("grafana".into(), used(&[(20, 2, 0), (11, 3, 0)])), ("sentry".into(), used(&[(21, 5, 0), (19, 8, 0), (10, 12, 0), (5, 9, 0), (2, 3, 0)]))],
        ssh: vec![(mine.clone(), "staging.acme.dev:22".into(), used(&[(18, 1, 0), (9, 3, 0), (5, 0, 1), (1, 1, 0)])), (other.clone(), "mac.acme.dev:2222".into(), used(&[(10, 1, 0)]))],
        refused: vec![SshRefusal { project: mine.clone(), what: "root@staging.acme.dev".into(), reason: "Only deploy is approved.".into(), count: 1, last: Some(hour(5)) }],
        projects: projects.collect(),
        skills: vec![
            imported("release", "Cut, tag or publish a release", false, vec![mine.clone(), other.clone()]),
            imported("code-review", "Review a change before it lands", true, Vec::new()),
            Skill { name: "db-migration".into(), when: "Write a migration that can be rolled back".into(), projects: vec![other.clone()], ..Default::default() },
            Skill { name: "api-style".into(), when: "House rules for this API".into(), projects: vec![mine.clone()], own: true, ..Default::default() },
        ],
        ..Default::default()
    });
}

/// A made-up skill's text, for the demo.
pub fn skill_text(name: &str) -> crate::loadout::SkillText {
    use crate::loadout::*;
    let when = match name {
        "release" => "Cut, tag or publish a release",
        "code-review" => "Review a change before it lands",
        "incident-notes" => "Write up an outage",
        "changelog" => "Write the entry for a change people will notice",
        "db-migration" => "Write a migration that can be rolled back",
        _ => "House rules for this API",
    };
    let body = "1. Check that main is clean and CI is green.\n2. Pick the version from the changelog.\n3. Tag the commit and run the release checks.\n4. Ask before you push the tag.\n\nNever move a tag that is already public.\n";
    let file = |path: &str, script: bool, text: &str| SkillFile { path: path.into(), script, text: Some(text.into()), hidden: false };
    SkillText {
        path: name.into(),
        name: name.into(),
        when: when.into(),
        body: body.into(),
        text: format!("---\ndescription: {when}\n---\n{body}"),
        files: if matches!(name, "release" | "changelog") { vec![file("checklist.md", false, "- CI is green\n- The changelog is dated\n"), file("notes.sh", true, "#!/bin/sh\ngit log --oneline\n")] } else { Vec::new() },
        digest: "demo".into(),
        ..Default::default()
    }
}

pub fn found_skills() -> Vec<crate::loadout::SkillText> {
    vec![skill_text("changelog"), skill_text("code-review"), skill_text("incident-notes")]
}

pub fn approve(w: &mut World, project: &str) {
    grant(w, project);
    approval_needs(w);
}

fn grant(w: &mut World, project: &str) {
    let Some(p) = w.projects.iter_mut().find(|p| p.name == project) else { return };
    let offer = p.policy.as_ref().is_some_and(|policy| policy.pending.is_none() && policy.services_need_rules);
    if !offer {
        p.unapproved.clear();
    }
    let Some(policy) = p.policy.as_mut() else { return };
    if let Some(pending) = policy.pending.take() {
        policy.rules.retain(|r| !pending.remove.iter().any(|x| x.same_destination(r)));
        policy.rules.iter_mut().for_each(|r| r.pending = false);
        policy.attention.clear();
    } else if policy.services_need_rules {
        policy.services_need_rules = false;
        policy.attention.clear();
        let rule =
            |host: &str, port| Rule { host: host.into(), ports: vec![port], proto: "TCP".into(), agent: String::new(), pending: false };
        policy.rules.extend([rule("service episode-db", 5432), rule("service search", 9200)]);
    }
}

/// The project lists three secrets: one ready, one an agent asks for, one saved for other sites.
/// The names, sites and the reason are made up, and no value exists anywhere.
pub fn secrets(w: &mut World, project: &str) {
    let Some(p) = w.projects.iter_mut().find(|p| p.name == project) else { return };
    let entry = |name: &str, line: &str, host: &str| SecretEntry {
        name: name.into(),
        lines: vec![line.into()],
        hosts: vec![host.into()],
        digest: format!("demo-{name}"),
        ..Default::default()
    };
    let secrets = Secrets {
        entries: vec![
            SecretEntry { saved: true, covered: true, approved: true, uses: 184, refused: 3, hours: demo_hours(&[(21, 14, 0), (20, 31, 1), (15, 9, 0), (9, 42, 2), (8, 27, 0), (3, 18, 0), (2, 6, 0)]), last_use: Some(std::time::SystemTime::now() - std::time::Duration::from_secs(2 * 3600)), saved_hosts: vec!["api.github.com".into()], ..entry("GH_TOKEN", "GET https://api.github.com/repos/acme/**", "api.github.com") },
            SecretEntry {
                others: vec![("~/Projects/ledger".into(), vec!["ANY https://api.stripe.com/**".into()])],
                ..entry("STRIPE_TEST_KEY", "POST https://api.stripe.com/v1/**", "api.stripe.com")
            },
            SecretEntry { saved: true, uses: 12, hours: demo_hours(&[(19, 4, 0), (9, 5, 0), (2, 3, 0)]), last_use: Some(std::time::SystemTime::now() - std::time::Duration::from_secs(6 * 86400)), saved_hosts: vec!["sentry.io".into()], ..entry("SENTRY_TOKEN", "POST https://*.ingest.sentry.io/api/**", "*.ingest.sentry.io") },
        ],
        asks: vec![SecretAsk { id: "demo".into(), name: "STRIPE_TEST_KEY".into(), reason: "Run the checkout tests against Stripe's test mode".into(), task: None }],
    };
    let needs = crate::live::secret_needs(project, &secrets);
    p.secrets = Some(secrets);
    w.needs.splice(0..0, needs);
    // Two more projects list GH_TOKEN: one shares this project's value, one has a value of its own.
    let mine = w.projects.iter().find(|p| p.name == project).map(|p| p.path.clone()).unwrap_or_default();
    let ready = |shares: Vec<String>| SecretEntry { saved: true, covered: true, approved: true, uses: 184, refused: 3, hours: demo_hours(&[(21, 14, 0), (20, 31, 1), (15, 9, 0), (9, 42, 2), (8, 27, 0), (3, 18, 0), (2, 6, 0)]), last_use: Some(std::time::SystemTime::now() - std::time::Duration::from_secs(2 * 3600)), saved_hosts: vec!["api.github.com".into()], shares, ..entry("GH_TOKEN", "GET https://api.github.com/repos/acme/**", "api.github.com") };
    let mut sharer = None;
    for (i, other) in w.projects.iter_mut().filter(|p| p.name != project && p.worktree_of.is_empty()).take(2).enumerate() {
        other.secrets = Some(Secrets { entries: vec![ready(if i == 0 { vec![mine.clone()] } else { Vec::new() })], asks: Vec::new() });
        if i == 0 {
            sharer = Some(other.path.clone());
        }
    }
    if let (Some(sharer), Some(p)) = (sharer, w.projects.iter_mut().find(|p| p.name == project))
        && let Some(entry) = p.secrets.as_mut().and_then(|s| s.entries.iter_mut().find(|e| e.name == "GH_TOKEN"))
    {
        entry.shares = vec![sharer];
    }
}

/// The project's MCP servers and dependencies change, so they wait for approval again.
pub fn unapproved(w: &mut World, project: &str) {
    let Some(p) = w.projects.iter_mut().find(|p| p.name == project) else { return };
    p.unapproved = vec!["uses".into(), "mcp".into()];
    approval_needs(w);
}

/// Exercise the Network menu with several requests without crowding the default Overview.
pub fn multiple_approvals(w: &mut World) {
    for (project, reason, requested) in [
        ("orbit-web", "Unrestricted network access is not approved yet.", "open"),
        ("dispatch", "API secret use changed since your last approval.", "filtered"),
    ] {
        if let Some(policy) = w.projects.iter_mut().find(|p| p.name == project).and_then(|p| p.policy.as_mut()) {
            policy.attention = format!("New runs need your approval. {reason}");
            policy.pending = Some(Pending {
                headline: "New runs need your approval".into(),
                reason: reason.into(),
                mode: "filtered".into(),
                requested_mode: requested.into(),
                ..Default::default()
            });
        }
    }
    approval_needs(w);
}

/// Needs you's approval rows, one for each project whose request waits (`network_ask`), with the
/// title, detail and action live.rs gives them.
fn approval_needs(w: &mut World) {
    let names: Vec<&str> = w.projects.iter().map(|p| p.name.as_str()).collect();
    let mut needs: Vec<Need> = w.needs.drain(..).filter(|n| !(n.kind == NeedKind::Approval && names.contains(&n.project.as_str()))).collect();
    for p in &w.projects {
        let asked = p.network_ask();
        needs.extend(p.host_files_need(asked.as_ref().map(|(ask, _)| ask.headline.as_str())));
        let Some((ask, network)) = asked else { continue };
        let attention = p.policy.as_ref().filter(|_| network).map(|pol| pol.attention.as_str()).unwrap_or_default();
        let (title, detail) = if !attention.is_empty() {
            attention.split_once(". ").unwrap_or((attention, &ask.reason))
        } else {
            (&*ask.headline, ask.reason.strip_prefix(&format!("{}. ", ask.headline)).unwrap_or(&ask.reason))
        };
        let offer = network && p.policy.as_ref().is_some_and(|pol| pol.pending.is_none() && pol.services_need_rules);
        needs.push(Need {
            kind: NeedKind::Approval,
            title: title.to_string(),
            project: p.name.clone(),
            detail: detail.to_string(),
            since: None,
            action: if offer { "Add rules" } else { "Review" },
            argv: words("coop approve"),
            task: None,
            fork: None,
        });
    }
    w.needs = needs;
}

/// A project's run is refused a destination coop could not read: no name and no address, as
/// live.rs labels it.
pub fn unread_destination(w: &mut World, project: &str) {
    let Some(src) = w.net.sources.iter().position(|s| s.project == project && !s.aside && !s.refusals.setup) else { return };
    let host = "Unknown destination";
    w.net.sources[src].refusals.events.push(Refused {
        host: host.into(),
        unnamed: true,
        kind: "TCP".into(),
        reason: "direct_tcp_attempt".into(),
        at: Some(SystemTime::now()),
        ..Default::default()
    });
    w.net.dests.push(Dest { host: host.into(), port: 0, proto: "TCP".into(), verdict: Verdict::Blocked, group: "Blocked", reason: String::new() });
    w.net.links.push(Link { src, dst: w.net.dests.len() - 1, conns: 1, seen: f64::MIN, ..Default::default() });
    // The connection list shows the try too, as live.rs lists it: its label, never a site.
    let s = &w.net.sources[src];
    let e = NetEvent {
        request: String::new(),
        aside: false,
        record: s.run.clone(),
        t: now(),
        at: SystemTime::now(),
        project: s.project.clone(),
        run: s.run.clone(),
        source: format!("{} · {}", s.name, s.detail.split(" · ").next().unwrap_or("")),
        host: host.into(),
        port: 0,
        proto: "TCP".into(),
        verdict: Verdict::Blocked,
        bytes: None,
        note: "direct tcp attempt".into(),
        unnamed: true,
    };
    push_event(Arc::make_mut(&mut w.net.log), e);
}

/// Nothing runs, so nothing is sent: each session is set aside and quiet (they stay, because the
/// simulation's wiring indexes them), the boxes of the runs are gone, and no box keeps the traffic
/// it drew before.
pub fn no_sessions(w: &mut World) {
    for s in &mut w.net.sources {
        (s.aside, s.live) = (true, false);
    }
    w.boxes.retain(|b| b.run.is_none());
    for b in &mut w.boxes {
        (b.rx_hist, b.tx_hist, b.rx_rate, b.tx_rate) = (Series::default(), Series::default(), 0.0, 0.0);
    }
}

/// The project's services lose their rules, so new runs wait for coop's offer to add them.
pub fn services_need_rules(w: &mut World, project: &str) {
    let Some(policy) = w.projects.iter_mut().find(|p| p.name == project).and_then(|p| p.policy.as_mut()) else { return };
    policy.pending = None;
    policy.rules.retain(|r| !r.pending);
    policy.services_need_rules = true;
    policy.attention = "Services need network rules. No box starts until each service it uses has a rule you approved".into();
    approval_needs(w);
}

/// A todo or blocked task set aside: it leaves the queue for the backlog.
pub fn park(w: &mut World, project: &str, id: &str) {
    let Some(p) = w.projects.iter_mut().find(|p| p.name == project) else { return };
    let Some(i) = p.tasks.iter().position(|t| t.id == id && matches!(t.state, TaskState::Todo | TaskState::Blocked)) else { return };
    let mut t = p.tasks.remove(i);
    t.more.backlog = true;
    t.more.changed = Some(SystemTime::now());
    t.state = TaskState::Todo;
    t.needs_answer = false;
    t.docs = Some(docs_for(&t, project));
    p.backlog.insert(0, t);
    p.recount();
    w.needs.retain(|n| !(n.project == project && n.task.as_deref() == Some(id)));
}

#[test]
fn filing_and_moving_same_title_keeps_each_tasks_content() {
    let mut world = World { projects: vec![Project { name: "qa".into(), ..Default::default() }], ..Default::default() };
    let args = words("coop tasks add Example --context Unique --subtask First");
    let first = add_task(&mut world, "qa", &args);
    park(&mut world, "qa", &first);
    let second = add_task(&mut world, "qa", &args);
    assert_ne!(first, second);
    promote(&mut world, "qa", &first);
    run_task(&mut world, "qa", &first, "codex");
    tick_subtask(&mut world, "qa", &first, true);
    let project = &world.projects[0];
    let text = &project.find_task(&first).unwrap().docs.as_ref().unwrap().task;
    assert!(text.contains("Unique") && text.contains("[x] First"));
    assert_eq!(project.counts, [1, 1, 0, 0]);
}

#[test]
fn sample_overview_has_room_for_a_fork_review() {
    use crate::views::needs;
    let (w, _) = seed(&mut Rng(17));
    let scope = Scope::default();
    let ordered = needs::in_order(&w, &scope);
    let review = ordered.iter().position(|n| n.kind == NeedKind::Review && n.fork.as_deref() == Some("quota")).unwrap();
    assert!(needs::row_count(&ordered[..=review]) <= 5);
    assert_eq!(ordered.iter().filter(|n| n.kind == NeedKind::Approval).count(), 1);
    assert!(ordered[..review].iter().any(|n| n.kind == NeedKind::SignIn));
    assert!(ordered[..review].iter().any(|n| n.kind == NeedKind::Decision));
}

#[test]
fn approval_needs_follow_each_projects_waiting_request() {
    let approvals = |w: &World| {
        let mut v: Vec<String> = w.needs.iter().filter(|n| n.kind == NeedKind::Approval).map(|n| n.project.clone()).collect();
        v.sort();
        v
    };
    let waiting = |w: &World| {
        let mut v: Vec<String> = w.projects.iter().filter(|p| p.network_ask().is_some()).map(|p| p.name.clone()).collect();
        v.sort();
        v
    };
    let (mut w, _) = seed(&mut Rng(17));
    multiple_approvals(&mut w);
    assert_eq!(approvals(&w), ["dispatch", "ledger", "orbit-web"]);
    assert_eq!(approvals(&w), waiting(&w));
    let ledger = w.needs.iter().find(|n| n.kind == NeedKind::Approval && n.project == "ledger").unwrap();
    assert_eq!((ledger.title.as_str(), ledger.detail.as_str()), ("New runs need your approval", "Network rules changed since your last approval."));
    // Files a box proposes to change get a row of their own beside the project's other review,
    // and the only row where nothing else waits. Their answer takes that row away alone.
    let file_rows = |w: &World, project: &str| w.needs.iter().filter(|n| n.kind == NeedKind::Approval && n.project == project).map(|n| n.title.clone()).collect::<Vec<_>>();
    host_files(&mut w, "ledger");
    assert_eq!(file_rows(&w, "ledger"), [crate::model::HOST_FILES_WAIT, "New runs need your approval"]);
    assert!(approval_json(&w, "ledger").is_some_and(|d| d["pending"] == true && d["host_files"]["changes"].as_array().map(Vec::len) == Some(3)));
    host_files_answered(&mut w, "ledger");
    assert_eq!(file_rows(&w, "ledger"), ["New runs need your approval"]);
    assert!(approval_json(&w, "ledger").is_some_and(|d| d.get("host_files").is_none()));
    let quiet = w.projects.iter().find(|p| p.network_ask().is_none()).unwrap().name.clone();
    host_files(&mut w, &quiet);
    assert_eq!(file_rows(&w, &quiet), [crate::model::HOST_FILES_WAIT]);
    assert!(approval_json(&w, &quiet).is_some_and(|d| d["pending"] == false && d.get("digest").is_none() && d["host_files"]["digest"].is_string()));
    host_files_answered(&mut w, &quiet);
    assert_eq!(approvals(&w), waiting(&w));
    // A project with nothing waiting gets its row once its MCP servers and dependencies wait.
    let calm = w.projects.iter().find(|p| p.network_ask().is_none()).unwrap().name.clone();
    unapproved(&mut w, &calm);
    assert!(approvals(&w).contains(&calm));
    assert_eq!(approvals(&w), waiting(&w));
    // An Approve takes the row away with the request it answered.
    approve(&mut w, "ledger");
    assert!(!approvals(&w).contains(&"ledger".to_string()));
    assert_eq!(approvals(&w), waiting(&w));
}

#[test]
fn simulated_fork_work_reaches_the_project_only_at_merge() {
    let (mut w, _) = seed(&mut Rng(17));
    let (project, name) = ("dispatch", "leases");
    let shipped = w.shipped.len();
    let open = w.project(project).unwrap().counts;
    let ahead = |w: &World| w.project(project).unwrap().branch.as_ref().unwrap().ahead.len();
    let before = ahead(&w);
    let wall = SystemTime::now();
    finish_fork(&mut w, project, name, wall);
    assert_eq!(w.shipped.len(), shipped);
    assert_eq!(w.project(project).unwrap().counts, open);
    let review = |w: &World| parse_review(&review_text(w, project, name));
    let r = review(&w);
    let notice = w.needs.iter().find(|n| n.fork.as_deref() == Some(name)).unwrap();
    assert!(notice.detail.starts_with(&format!("+{} −{}", r.diff.added, r.diff.removed)));

    let mut head = r.commits[0].0.clone();
    for stop in [false, true, false] {
        request_changes(&mut w, project, name, vec![]);
        if stop {
            stop_fork(&mut w, project, name);
        }
        land_rounds(&mut w, f64::INFINITY, wall);
        let next = review(&w).commits[0].0.clone();
        assert_eq!(next == head, stop);
        assert_eq!(w.needs.iter().filter(|n| n.fork.as_deref() == Some(name)).count(), 1);
        head = next;
    }
    let commits = review(&w).commits.len();
    assert_eq!(commits, r.commits.len() + 2);
    op_apply(&mut w, OpKind::Merge, project, name, &[]);
    assert_eq!(w.shipped.len(), shipped + r.commits.len());
    assert_eq!(ahead(&w), before + commits);
    let counts = w.project(project).unwrap().counts;
    assert_eq!(counts[3] - open[3], open[1] - counts[1]);
    assert_eq!(counts[3] - open[3], r.commits.len() as u32);
}

/// What `coop tasks edit --before/--after` does to a queue: the task takes the other's priority,
/// and every todo task of that priority gets a rank that keeps their order with it moved.
pub fn place_next_to(p: &mut Project, id: &str, target: &str, after: bool) {
    let Some((priority, queue)) = p.find_task(target).map(|t| (t.more.priority.clone(), t.more.queue.clone())) else { return };
    if p.find_task(id).is_none_or(|t| t.more.queue != queue) {
        return; // coop moves a task only within its own queue
    }
    let mut group: Vec<(String, u32)> = p
        .tasks
        .iter()
        .filter(|t| t.state == TaskState::Todo && t.id != id && t.more.priority == priority && t.more.queue == queue)
        .map(|t| (t.id.clone(), t.queue_order().2))
        .collect();
    group.sort_by(|a, b| a.1.cmp(&b.1).then_with(|| a.0.cmp(&b.0)));
    let Some(at) = group.iter().position(|(t, _)| t == target) else { return };
    let mut order: Vec<String> = group.into_iter().map(|(t, _)| t).collect();
    order.insert(at + usize::from(after), id.to_string());
    for t in p.tasks.iter_mut() {
        if let Some(rank) = order.iter().position(|o| *o == t.id) {
            t.more.rank = rank as u32 + 1;
            t.more.priority = priority.clone();
        }
    }
}

#[test]
fn blocked_counts_agree_on_the_strip_the_map_blocked_activity_and_the_panel() {
    use crate::views::{activity, network};
    let (w, _) = seed(&mut Rng(0x9E3779B97F4A7C15));
    let scopes = std::iter::once(Scope::default())
        .chain(w.projects.iter().map(|p| Scope { project: Some(p.name.clone()), ..Default::default() }));
    for scope in scopes {
        let sources = w.sources_in(&scope);
        let counts = w.network_counts(&scope, &sources);
        let shown: Vec<&NetSource> = sources.iter().map(|&i| &w.net.sources[i]).collect();
        let (listed, by_host) = activity::listed(&shown);
        let map = network::blocked_rows(&w, &scope);
        // The strip's figures are what the page they open lists, and the map has a row per host.
        assert_eq!(counts.attempts, fmt_count(listed as u64), "{:?}", scope.project);
        assert_eq!(counts.hosts, fmt_count(by_host.len() as u64), "{:?}", scope.project);
        assert_eq!(map.len(), by_host.len(), "{:?}", scope.project);
        for (host, n) in &by_host {
            assert_eq!(map.iter().find(|(h, _)| h == host).map(|r| r.1 as usize), Some(*n), "{host}");
        }
    }
    // co:op's own network checks are in the record but in none of the figures.
    let setup = w.net.sources.iter().find(|s| s.refusals.setup).expect("the demo has a setup check");
    let all = w.sources_in(&Scope::default());
    let without = all.iter().filter(|&&i| !w.net.sources[i].refusals.setup).count();
    assert!(!setup.refusals.events.is_empty() && without < all.len());
    let (total, _) = Refusals::counts(all.iter().map(|&i| &w.net.sources[i]), None);
    let every: usize = all.iter().map(|&i| w.net.sources[i].refusals.events.len()).sum();
    assert_eq!(total, every - setup.refusals.events.len());
}

#[test]
fn simulated_commits_waiting_to_be_pushed_are_not_also_shipped() {
    // The demo's own start, and others, as the done tasks' titles come from the generator.
    for start in [0x9E3779B97F4A7C15, 17, 1, 2024] {
        let (w, _) = seed(&mut Rng(start));
        for p in &w.projects {
            let scope = Scope { project: Some(p.name.clone()), ..Default::default() };
            let (listed, _) = crate::views::review::shipped_list(&w, &scope);
            for c in p.branch.iter().flat_map(|b| &b.ahead) {
                assert!(!listed.iter().any(|s| s.subject == c.subject), "{}: {:?} is waiting and shipped", p.name, c.subject);
            }
            // Every done task keeps the commit that closed it, pushed or not.
            for t in p.tasks.iter().filter(|t| t.state == TaskState::Done && t.more.changed.is_some()) {
                assert!(w.shipped.iter().any(|s| s.task == t.id), "{}: {:?} has no commit", p.name, t.title);
            }
        }
    }
}

#[test]
fn only_ledgers_simulated_review_lists_its_secret_and_ssh_host() {
    let (mut w, _) = seed(&mut Rng(0x9E3779B97F4A7C15));
    multiple_approvals(&mut w);
    let parts = |project: &str| -> Vec<String> {
        let session = crate::approve::Session::simulated(project, approval_json(&w, project));
        session.review().parts.into_iter().filter(|p| !p.rows.is_empty()).map(|p| p.title).collect()
    };
    let ledger = parts("ledger");
    assert!(ledger.iter().any(|t| t == "Secrets") && ledger.iter().any(|t| t == "SSH"), "{ledger:?}");
    // orbit-web's request waits too, for network access alone.
    let other = parts("orbit-web");
    assert!(other.iter().any(|t| t == "Network rules" || t == crate::approve::MODE_TITLE), "{other:?}");
    assert!(!other.iter().any(|t| t == "Secrets" || t == "SSH"), "{other:?}");
}

/// The presets of the demo's Loadout page: the person's own, and one a project keeps in its repository.
pub fn run_presets() -> RunPresets {
    let targets = |role: &crate::presets::Role| role.targets.iter().map(|t| {
        run_spec(&t.agent, (!t.model.is_empty()).then_some(&t.model), (!t.effort.is_empty()).then_some(&t.effort), None)
    }).collect();
    presets().into_iter().filter(|p| p.folder.is_empty() && p.error.is_empty()).map(|p| {
        let lead = targets(&p.lead);
        let roles = p.roles.into_iter().map(|r| RunRole { targets: targets(&r), name: r.name, mode: r.mode, when: r.when }).collect();
        (p.name, RunPreset { lead, roles, ..Default::default() }.with_agents())
    }).collect()
}

pub fn presets() -> Vec<crate::presets::Preset> {
    use crate::presets::*;
    let rung = |agent: &str, model: &str, effort: &str| Rung { agent: agent.into(), model: model.into(), effort: effort.into(), ..Default::default() };
    let role = |name: &str, mode: &str, targets: Vec<Rung>, when: &[&str], prompt: &str| Role {
        name: name.into(),
        mode: mode.into(),
        targets,
        when: when.iter().map(|w| w.to_string()).collect(),
        prompt: prompt.into(),
        ..Default::default()
    };
    let preset = |name: &str, folder: &str, lead: Role, roles: Vec<Role>| Preset {
        name: name.into(),
        folder: folder.into(),
        path: format!("/demo/presets/{name}/preset.yaml"),
        digest: name.into(),
        lead,
        roles,
        ..Default::default()
    };
    vec![
        preset(
            "frontier",
            "",
            role("", "", vec![rung("claude", "opus", "high")], &[], "Plan the work, make the final calls and review every change before you commit it."),
            vec![
                role("thinker", ADVISES, vec![rung("codex", "", "xhigh"), rung("claude", "opus", "max")], &["Hard or intermittent bugs", "Architecture and security", "A check before a commit"], "Think it through and answer with one conclusion.\n\n- Say how sure you are.\n- Name the file and line.\n- Do not edit files."),
                role("critic", ADVISES, vec![rung("grok", "", "high")], &["Plans and tradeoffs", "Choices that are hard to undo"], "Argue the other side. Say what would change your mind."),
                role("fast", EDITS, vec![rung("claude", "sonnet", "low")], &["Boilerplate", "Bulk edits", "Test scaffolding"], "Do exactly what is asked. Never commit."),
            ],
        ),
        preset(
            "two-reviewers",
            "",
            role("", "", vec![rung("codex", "", "high")], &[], ""),
            vec![
                role("security", ADVISES, vec![rung("claude", "opus", "high")], &["Anything that reads input or secrets"], "Look for ways to misuse the change."),
                role("tests", ADVISES, vec![rung("claude", "sonnet", "")], &["Before a commit"], "Name the failure each missing test would catch."),
            ],
        ),
        preset("solo", "", role("", "", vec![rung("claude", "opus", "max")], &[], ""), vec![]),
    ]
}
