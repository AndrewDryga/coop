//! What the window shows. Both sources (the real `coop` on this machine and the
//! simulated one) fill the same `World`, so every view is written once.

use crate::glyph::Glyph;
use std::collections::{BTreeMap, VecDeque};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex, OnceLock};
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

static START: OnceLock<Instant> = OnceLock::new();

/// Seconds since the app started. Every animation and chart is a function of
/// this clock, so a frame needs no per-element animation state.
pub fn now() -> f64 {
    START.get_or_init(Instant::now).elapsed().as_secs_f64()
}

/// A bounded run of (time, value) samples for one chart line.
#[derive(Clone, Default)]
pub struct Series {
    pub pts: VecDeque<(f64, f32)>,
}

impl Series {
    pub fn push(&mut self, t: f64, v: f32) {
        self.pts.push_back((t, v));
        while self.pts.len() > 720 {
            self.pts.pop_front();
        }
    }

    /// The newest `n` values, oldest first, for sparklines that ignore time.
    pub fn tail(&self, n: usize) -> Vec<f32> {
        let skip = self.pts.len().saturating_sub(n);
        self.pts.iter().skip(skip).map(|p| p.1).collect()
    }
}

#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum TaskState {
    Todo,
    InProgress,
    Blocked,
    Done,
}

impl TaskState {
    pub const ALL: [TaskState; 4] = [TaskState::Todo, TaskState::InProgress, TaskState::Blocked, TaskState::Done];

    pub fn label(self) -> &'static str {
        match self {
            TaskState::Todo => "Todo",
            TaskState::InProgress => "In progress",
            TaskState::Blocked => "Blocked",
            TaskState::Done => "Done",
        }
    }

    pub fn index(self) -> usize {
        self as usize
    }
}

#[derive(Clone, Default)]
pub struct TaskDocs {
    pub task: String,
    /// The task's spec.md: its plan, when it has one. Read with the page that shows the task alone.
    pub spec: String,
    pub state: String,
    pub decision: String,
    pub decision_key: String,
    /// The task's log.md: what its agents noted as they worked, as `log_entries`, oldest first.
    pub log: Vec<String>,
    /// The log as written, without its template's comments: the page that shows the task alone
    /// reads it with its headings and lists, as an agent's plan is often written there.
    pub log_text: String,
    /// The image files in the task's screenshots/ folder, as paths, in name order.
    pub shots: Vec<String>,
    /// The files in the task's artifacts/ folder, in name order.
    pub files: Vec<Artifact>,
    /// The task's folder on this Mac: a picture its text names is looked up from here.
    pub folder: String,
}

/// A file of a task's or a fork's artifacts, with its size and change time read once with the
/// list, never while a frame is drawn.
#[derive(Clone, Default, PartialEq, Debug)]
pub struct Artifact {
    pub path: String,
    pub size: Option<u64>,
    pub modified: Option<std::time::SystemTime>,
}

impl Artifact {
    pub fn read(path: impl Into<String>) -> Artifact {
        let path = path.into();
        let meta = std::fs::metadata(&path).ok();
        Artifact { size: meta.as_ref().map(|m| m.len()), modified: meta.and_then(|m| m.modified().ok()), path }
    }
}

/// Keep the question and its CLI number together, including after a partial answer.
#[derive(Clone, Default)]
pub struct OpenDecision {
    pub question_key: String,
    pub question: String,
    pub why: String,
    pub number: Option<usize>,
    pub total: usize,
    pub answered: usize,
    pub body: String,
    /// The open question's options and recommendation as coop read them, and the letter of the
    /// option the recommendation names, when it names one.
    pub options: Vec<String>,
    pub recommendation: String,
    pub recommended: String,
    /// Every question of a task that carries several, answered ones too. Empty for a task
    /// with one decision.
    pub all: Vec<Question>,
}

/// One question of a blocked task that asks several.
#[derive(Clone, Default, PartialEq, Debug)]
pub struct Question {
    pub question_key: String,
    /// Its place in the task's list, from 1: what `coop tasks unblock --question` takes.
    pub number: usize,
    pub question: String,
    pub why: String,
    pub options: Vec<String>,
    pub recommendation: String,
    /// The letter of the option the recommendation names, or nothing.
    pub recommended: String,
    pub answered: bool,
    pub answer: String,
    pub answer_source: String,
}

impl Question {
    pub fn answer_label(&self) -> &'static str {
        match self.answer_source.as_str() {
            "host" => "Your answer",
            "session" => "Relayed by a session",
            _ => "From decision.md · unconfirmed",
        }
    }

    /// The question written out as its own decision: title and reason. Its options and its
    /// recommendation are drawn under it as answers to press.
    pub fn body(&self) -> String {
        format!("# {}\n\n{}", self.question, self.why)
    }
}

/// The letter an option starts with and the text after it, by coop's own rule (`optionLabel` in
/// internal/tasks/channel.go): one or two capital letters, then a period, a colon, a dash or the
/// end, as in "A. Drop the button", "A — Keep one file" and "**B:** SQLite"; or "Option B, since".
/// Plain words carry no letter: "A new database", "Add a cache".
pub fn option_letter(option: &str) -> Option<(&str, &str)> {
    let body = option.trim();
    let body = body.strip_prefix("**").unwrap_or(body);
    let capitals = |s: &str| s.bytes().take_while(u8::is_ascii_uppercase).count();
    let labelled = |s: &'_ str| -> Option<(usize, usize)> {
        // (the letter's length, where the text after the label starts)
        let n = capitals(s);
        if !(1..=2).contains(&n) {
            return None;
        }
        let after = s[n..].strip_prefix("**").unwrap_or(&s[n..]);
        let at = s.len() - after.len();
        let spaces = after.len() - after.trim_start_matches([' ', '\t']).len();
        let dashed = &after[spaces..];
        if after.is_empty() || after.starts_with('\n') {
            Some((n, at))
        } else if after.starts_with(['.', ':']) {
            Some((n, at + 1))
        } else if let Some(c) = dashed.chars().next().filter(|c| matches!(c, '—' | '–')) {
            Some((n, at + spaces + c.len_utf8()))
        } else if spaces > 0 && dashed.starts_with('-') && dashed[1..].starts_with(char::is_whitespace) {
            Some((n, at + spaces + 1))
        } else {
            None
        }
    };
    if let Some((n, rest)) = labelled(body) {
        return Some((&body[..n], body[rest..].trim().trim_start_matches("**").trim_start()));
    }
    // "Option B, since …": the letter only has to end there.
    let named = body.strip_prefix("Option").or_else(|| body.strip_prefix("option"))?;
    let letter = named.trim_start();
    let n = capitals(letter);
    let rest = &letter[n..];
    let ends = rest.chars().next().is_none_or(|c| !c.is_ascii_alphanumeric());
    (named.len() > letter.len() && (1..=2).contains(&n) && ends).then(|| (&letter[..n], rest.trim_start_matches(|c: char| !c.is_alphanumeric()).trim()))
}

impl OpenDecision {
    /// The file may finish loading after a newer status. Show its extra prose
    /// only when the choices on screen belong to that version.
    pub fn display_body<'a>(&'a self, docs: &'a TaskDocs) -> &'a str {
        if self.all.is_empty() && !self.question_key.is_empty() && self.question_key == docs.decision_key {
            return &docs.decision;
        }
        if self.body.is_empty() && self.question_key.is_empty() { &docs.decision } else { &self.body }
    }

    /// A new status includes the context and choices in its key. Older clients
    /// bind only the question number and title, as saved in existing threads.
    pub fn binding(&self, pick: Option<usize>) -> String {
        let (number, key, title) = match self.current(pick) {
            Some(q) => (q.number, &q.question_key, &q.question),
            None => (self.number.unwrap_or(1), &self.question_key, &self.question),
        };
        if !key.is_empty() {
            format!("{number}:{key}")
        } else if self.number.is_none() && self.all.is_empty() {
            format!("legacy\t{title}")
        } else {
            format!("{number}\t{title}")
        }
    }

    /// The question being answered: the picked one while it is still open, else the first
    /// that is open. `None` for a task with one decision.
    pub fn current(&self, pick: Option<usize>) -> Option<&Question> {
        self.all.iter().find(|q| Some(q.number) == pick && !q.answered).or_else(|| self.all.iter().find(|q| !q.answered))
    }

    pub fn label(&self) -> String {
        if self.total > 1 {
            format!("Question {} · {} of {} answered", self.number.unwrap_or(1), self.answered, self.total)
        } else {
            "Needs your answer".into()
        }
    }
}

/// What a task card shows beyond its title and progress.
#[derive(Clone, Default)]
pub struct TaskMore {
    /// The queue path relative to the project, as accepted by --tasks.
    pub queue: String,
    pub idea_digest: Option<Arc<str>>,
    pub decision: Option<std::sync::Arc<OpenDecision>>,
    /// `labels:` in the task file's header.
    pub labels: Vec<String>,
    /// An unattended run cannot resume this task until a host session intervenes.
    pub needs_host: Option<String>,
    /// The task this one waits on, by id.
    pub waits_on: Option<String>,
    /// The time it waits for, while that is still ahead.
    pub not_before: Option<SystemTime>,
    /// When any of the task's files last changed.
    pub changed: Option<SystemTime>,
    /// What its agents' work cost and used, when coop reports it.
    pub cost: Option<f32>,
    pub tokens: Option<u64>,
    /// `priority:` in the header: high moves it to the front of the queue.
    pub priority: String,
    /// `rank:` in the header: its place among its queue's tasks of its priority, 0 for none.
    pub rank: u32,
    /// The loop that held it was stopped by a person.
    pub stopped: bool,
    /// An idea in the backlog, not in the queue yet.
    pub backlog: bool,
    /// Where `coop tasks` lists it and why, as coop reports it.
    pub standing: Option<Standing>,
    /// What a session that ended left for it outside the project.
    pub saved: Option<SavedWork>,
    /// Each time it waited in blocked for a person, oldest first. Empty for a task last
    /// blocked before coop recorded these.
    pub blocked_periods: Vec<BlockedPeriod>,
    pub state_periods: Vec<StatePeriod>,
    /// The pictures in its screenshots/ folder, as `coop status --json` lists them, in name order.
    pub shots: Vec<Shot>,
    /// Live readers resolve versions before publication. The board, cards and Screens share them.
    pub panel: Option<Arc<[Shot]>>,
}

impl TaskMore {
    pub fn panel_shots(&self) -> Arc<[Shot]> {
        let shots = &self.shots;
        if shots.len() <= 1 {
            return Arc::from(shots.as_slice());
        }
        let paths: Vec<_> = shots.iter().map(|s| s.path.clone()).collect();
        let by_path: std::collections::HashMap<_, _> = shots.iter().map(|s| (&s.path, s)).collect();
        shown_shots(&paths).into_iter().map(|p| by_path[&p].clone()).collect()
    }
}

/// A picture in a task's screenshots/ folder, and its `shot_key` when the file could be read.
#[derive(Clone, Debug, PartialEq)]
pub struct Shot {
    pub path: String,
    pub key: Option<String>,
}

/// One recorded stay in a task folder. The final stay can still be open.
#[derive(Clone)]
pub struct StatePeriod {
    pub state: TaskState,
    pub since: SystemTime,
    pub until: Option<SystemTime>,
    pub filed: bool,
}

/// One of a task's `blocked_periods` in `coop status --json`.
#[derive(Clone)]
pub struct BlockedPeriod {
    pub since: SystemTime,
    /// `None` while the task still waits.
    pub until: Option<SystemTime>,
}

/// One of a project's `saved_work` in `coop status --json`: a stopped session's work that is not
/// in the project, or a finished task coop could not close.
#[derive(Clone, Default, Debug, PartialEq)]
pub struct SavedWork {
    /// The key `coop shell --publish-checkout` takes.
    pub checkout: String,
    /// Why the last attempt failed, empty before the first one.
    pub reason: String,
    /// It waits for the person's `coop approve`.
    pub approval: bool,
    /// The work is in the project and only the task is open.
    pub landed: bool,
}

impl SavedWork {
    /// Where the work is, for the line under "Its session ended".
    pub fn says(&self) -> String {
        let why = self.reason.trim_end_matches('.');
        if self.landed {
            return match why {
                "" => "Its work is in your project. The task is still open.".into(),
                _ => format!("co:op added its work to your project, but could not close the task: {why}."),
            };
        }
        let place = "Its work is in a private checkout, not in your project yet";
        match (self.approval, why.is_empty()) {
            (true, _) => format!("{place}. It changes a protected file and waits for your review."),
            (_, true) => format!("{place}."),
            _ => format!("{place}: {why}."),
        }
    }
}

/// A task's `standing` in `coop status --json`.
#[derive(Clone, Default)]
pub struct Standing {
    /// now, stopped, needs_you, up_next or merge.
    pub section: String,
    pub reason: String,
    pub agent: String,
    pub since: Option<SystemTime>,
    /// The error a stopped fork loop reported.
    pub failure: String,
}

impl Standing {
    /// A stopped task's reason, as a person reads it.
    pub fn stopped(&self) -> Option<String> {
        if self.section != "stopped" {
            return None;
        }
        let idle = || self.since.map(|at| format!(" · idle {}", fmt_dur(elapsed(at)))).unwrap_or_default();
        Some(match self.reason.as_str() {
            "claim_ended" => format!("Its session ended{}", idle()),
            "worker_gone" => format!("Its worker is gone{}", idle()),
            "stopped_by_you" => "Its loop was stopped".into(),
            "network_not_approved" => "Network access not approved".into(),
            "sign_in_refused" => "Sign-in no longer accepted".into(),
            "build_needed" => "Its project box needs a build".into(),
            "build_refused" => "Its project build was refused".into(),
            "loop_failed" => "Its fork’s loop failed".into(),
            _ => "Its fork’s loop stopped".into(),
        })
    }

    /// The claim is held by a session that ended: only `coop tasks release` frees the task.
    pub fn dead_claim(&self) -> bool {
        self.section == "stopped" && self.reason == "claim_ended"
    }
}

#[derive(Clone)]
pub struct Task {
    pub id: String,
    pub title: String,
    pub state: TaskState,
    pub path: String,
    pub done: u32,
    pub total: u32,
    /// Set while the task waits on a time or on another task.
    pub waits: Option<String>,
    pub needs_answer: bool,
    /// The agent working on it now, when one is.
    pub worker: Option<String>,
    /// Present in the simulated world; the real one reads the files on demand.
    pub docs: Option<TaskDocs>,
    /// The fork this task was given to, and coop's word for that work's
    /// phase, when a fork has it.
    pub fork: Option<String>,
    pub phase: String,
    /// The check boxes of its task file.
    pub subtasks: Vec<(bool, String)>,
    pub more: TaskMore,
}

impl Task {
    /// When the task entered done: its log's note, else its last change.
    pub fn closed_at(&self) -> SystemTime {
        let noted = self.more.state_periods.iter().rev().find(|p| p.state == TaskState::Done).map(|p| p.since);
        noted.or(self.more.changed).unwrap_or(std::time::UNIX_EPOCH)
    }

    pub fn priority_order(&self) -> u8 {
        match self.more.priority.as_str() {
            "high" => 0,
            "low" => 2,
            _ => 1,
        }
    }

    /// The order the loop takes queued tasks in: priority, then its queue, then the rank a person
    /// set inside that queue, where a task with no rank comes after the ranked ones.
    pub fn queue_order(&self) -> (u8, &str, u32) {
        (self.priority_order(), self.more.queue.as_str(), if self.more.rank > 0 { self.more.rank } else { u32::MAX })
    }

    /// Task ids start with the day they were filed.
    pub fn date(&self) -> &str {
        task_target(&self.id).1.get(..10).filter(|s| s.as_bytes()[4] == b'-' && s.as_bytes()[7] == b'-' && s.is_ascii()).unwrap_or("")
    }

    /// A card's time, as seen at `now`: how long ago the task last changed, or the day it was
    /// filed when coop gave no time.
    pub fn when_from(&self, now: SystemTime) -> String {
        match self.more.changed {
            Some(at) => fmt_ago_from(at, now),
            None => fmt_day(self.date()),
        }
    }
}

#[derive(Clone, Default)]
pub struct Fork {
    /// Menu hint only. The review itself is always read from this fork's checkout.
    pub approval: Option<Box<Pending>>,
    pub name: String,
    pub state: String,
    pub running: bool,
    /// Only the detached loop belongs to "coop fork stop". An ACP session can also be active.
    pub detached: bool,
    pub launch_wait: String,
    pub requested_changes: String,
    pub reviewing: u32,
    pub todo: u32,
    pub in_progress: u32,
    pub done: u32,
    pub blocked: u32,
    /// A reviewed candidate can still have drifted or be reserved elsewhere.
    pub candidate: bool,
    /// Present only while this checkout can accept more tasks.
    pub task_generation: String,
    /// Whether the fork's own project file sets a dev server command. None when coop does not
    /// say (simulated data): the project's setting then stands for it.
    pub dev_server: Option<bool>,
    /// As `coop fork ls` prints them.
    pub agent: String,
    pub branch: String,
    pub added: u32,
    pub removed: u32,
    /// When coop last saw the fork change. Drawn as a relative time, so it ages between reads.
    pub updated_at: Option<SystemTime>,
    /// The fork has edits outside the commits being reviewed.
    pub uncommitted: bool,
    pub error: String,
    pub isolated: bool,
    /// What moved a "changed" or "conflict" fork off its review (`drift` in `coop fork ls
    /// --json`), and coop's line for it with the next step (`drift_line`).
    pub drift: String,
    pub drift_line: String,
    /// The fork's folder.
    pub path: String,
    /// The project tasks it was given.
    pub tasks: Vec<ForkTask>,
    /// The last time a review or a merge ran the project's checks on it.
    pub last_checks: Option<LastChecks>,
}

impl Fork {
    pub fn has_changes(&self) -> bool {
        self.added + self.removed > 0
    }

    pub fn ready(&self) -> bool {
        !self.running && self.state == "ready"
    }

    pub fn in_use(&self) -> bool {
        self.running
            || matches!(self.state.as_str(), "unknown" | "cleanup" | "landing" | "elsewhere" | "session" | "parked" | "partly-removed")
    }

    pub fn needs_review(&self) -> bool {
        !self.in_use() && (self.candidate || self.has_changes() || !self.error.is_empty() || self.state == "failed")
    }

    pub fn review_need(&self, project: &str) -> Option<Need> {
        if !self.needs_review() {
            return None;
        }
        Some(Need {
            kind: NeedKind::Review,
            title: match self.standing() {
                "Ready to merge" => format!("Fork {} is ready to merge", self.name),
                "Failed" if self.state == "idle" => format!("Fork {} could not start", self.name),
                "Failed" => format!("Fork {} stopped", self.name),
                "Merge conflict" => format!("Fork {} conflicts with the project branch", self.name),
                _ => format!("Fork {} has work to review", self.name),
            },
            project: project.to_string(),
            // When it changed is the row's time, as every need's is.
            detail: format!("+{} −{}", self.added, self.removed),
            since: self.updated_at,
            action: "Review",
            argv: vec!["coop".into(), "fork".into(), "review".into(), self.name.clone()],
            task: None,
            fork: Some(self.name.clone()),
        })
    }

    /// The fork's loop gave up and nothing runs in the fork now. A fork that could not start has no loop.
    pub fn loop_stopped(&self) -> bool {
        !self.error.is_empty() && self.state != "idle" && !self.running
    }

    pub fn merge_hold(&self) -> Option<&'static str> {
        match self.state.as_str() {
            "conflict" if self.isolated => Some("Resolve the conflict with the project branch before merging."),
            "conflict" => Some("This fork conflicts with newer work on the project branch. Update it to the latest first: the updated work is reviewed again."),
            "changed" if !self.drift_line.is_empty() && !self.drift_reviewable() => {
                Some("The fork changed after review, and its loop cannot review it again. The next step is under the fork’s name.")
            }
            "changed" => Some("The fork changed after review. Review the changes again before merging."),
            _ if self.detached => Some("This fork is running. Stop it first."),
            _ if self.in_use() => Some(self.standing()),
            _ if !self.ready() && !self.candidate && self.progress().1 > 0 => Some("This fork’s tasks still need a completed review."),
            _ => None,
        }
    }

    /// The drifts whose next step, as coop's `drift_line` says it, is the fork's own loop: it
    /// reviews the new commits, or rebases onto the project branch and reviews that. An isolated
    /// fork cannot rebase, and the others (a skipped task commit, a shallow repository, merge
    /// commits, a branch rewritten by hand) need a person first.
    fn drift_reviewable(&self) -> bool {
        !self.isolated && matches!(self.drift.as_str(), "ahead" | "rebased" | "changed" | "rebasing")
    }

    /// A fork that changed after its review and that its loop can review again now.
    pub fn reviews_again(&self) -> bool {
        self.state == "changed" && !self.running && !self.detached && self.drift_reviewable()
    }

    pub fn progress(&self) -> (u32, u32) {
        let total = self.todo + self.in_progress + self.reviewing + self.blocked + self.done;
        // Status has the full counts even when only some task details are loaded.
        if total > 0 { (self.done, total) } else { (self.tasks.iter().filter(|t| t.standing().1).count() as u32, self.tasks.len() as u32) }
    }

    pub fn request_label(&self) -> Option<&'static str> {
        Some(match self.requested_changes.as_str() {
            "working" => "Working on requested changes",
            "waiting" => "Requested changes need a decision",
            "not_answered" => "Changes requested",
            // Reviewed again: the fork's own state says what is next.
            _ => return None,
        })
    }

    /// Preserve the CLI's reason even when it also reports an active sandbox.
    pub fn standing(&self) -> &'static str {
        match self.state.as_str() {
            "launch-wait" => "Waiting for services",
            "elsewhere" => "In use elsewhere",
            "unknown" => "Status unknown",
            "cleanup" => "Cleanup needed",
            "partly-removed" => "Partly removed",
            "landing" => "Merging",
            "session" => "Reserved for a session",
            "parked" => "Waiting",
            "conflict" => "Merge conflict",
            "changed" => "Changed after review",
            _ if self.running => "Running",
            "failed" => "Failed",
            _ if !self.error.is_empty() => "Failed",
            _ if self.ready() => "Ready to merge",
            _ if self.has_changes() => "To review",
            _ => "No changes",
        }
    }
}

/// One destination the network policy allows, used or not.
#[derive(Clone, Default)]
pub struct Rule {
    pub host: String,
    pub ports: Vec<u16>,
    pub proto: String,
    /// The agent whose provider access allows it. Empty for a project's own rule.
    pub agent: String,
    /// The project file asks for it and you have not approved it yet.
    pub pending: bool,
}

impl Rule {
    // Approval keeps one row per rule. Only the traffic map needs separate endpoints.
    pub fn endpoint_ports(&self) -> &[u16] {
        if self.ports.is_empty() { &[0] } else { &self.ports }
    }

    pub fn matches(&self, host: &str, port: u16) -> bool {
        self.host == host && self.endpoint_ports().contains(&port)
    }

    pub fn same_destination(&self, other: &Rule) -> bool {
        self.host == other.host && self.ports == other.ports && self.proto == other.proto
    }
}

/// What `coop net` says a project's new runs can reach.
#[derive(Clone, Default)]
pub struct Policy {
    /// The approved mode as coop names it: filtered, open or offline. Empty when coop gave none.
    pub mode: String,
    /// coop's own sentence about the mode.
    pub summary: String,
    pub rules: Vec<Rule>,
    /// Set when new runs wait for `coop approve`, with coop's reason.
    pub attention: String,
    /// The request that waits for `coop approve`, when there is one.
    pub pending: Option<Pending>,
    /// The project has services, and no approved rule lets a filtered box reach them: no box
    /// starts until `coop approve` adds the rules.
    pub services_need_rules: bool,
    /// The files the approved services need and the host does not have, as (service, path in
    /// the repository). No filtered box starts until each exists.
    pub missing_files: Vec<(String, String)>,
}

/// One name under `box.secrets`, as coop's secret review reports it. It never holds a value.
#[derive(Clone, Default, PartialEq, Debug)]
pub struct SecretEntry {
    pub name: String,
    pub optional: bool,
    /// The request lines the project file lists, in coop's canonical text.
    pub lines: Vec<String>,
    /// The hosts those lines send it to.
    pub hosts: Vec<String>,
    pub saved: bool,
    pub saved_hosts: Vec<String>,
    /// The folders of the other projects that use the same saved value.
    pub shares: Vec<String>,
    /// Every host the lines need is one the value is saved for.
    pub covered: bool,
    pub approved: bool,
    /// Other projects whose approval already holds lines for this name, as (folder, lines): a
    /// saved value is theirs to use at their next run.
    pub others: Vec<(String, Vec<String>)>,
    /// Approvals that hold the name for a folder coop no longer knows.
    pub other_approvals: usize,
    /// coop's digest of this entry: a save names it and is refused once the entry changed.
    pub digest: String,
    /// Requests on this Mac that carried the value, the ones coop refused, and when one last carried it.
    pub uses: u64,
    pub refused: u64,
    pub last_use: Option<SystemTime>,
    /// The same use by the hour coop recorded it in, oldest first: (the hour's start, sent, refused).
    pub hours: Vec<(SystemTime, u64, u64)>,
}

impl SecretEntry {
    pub fn usable(&self) -> bool {
        self.saved && self.covered
    }
}

/// An agent's note that its work needs a secret. The reason is the agent's words: plain text only.
#[derive(Clone, Default, PartialEq, Debug)]
pub struct SecretAsk {
    pub id: String,
    pub name: String,
    pub reason: String,
    pub task: Option<String>,
}

/// `secrets` of `coop status --json`.
#[derive(Clone, Default, PartialEq, Debug)]
pub struct Secrets {
    pub entries: Vec<SecretEntry>,
    pub asks: Vec<SecretAsk>,
}

impl Secrets {
    /// The names a person has to act on: a required one with no usable value, or one an agent asked for.
    pub fn waiting(&self) -> impl Iterator<Item = (&SecretEntry, Option<&SecretAsk>)> {
        self.entries.iter().filter_map(|e| {
            let ask = self.asks.iter().find(|a| a.name == e.name);
            ((!e.optional && !e.usable()) || (ask.is_some() && !e.usable())).then_some((e, ask))
        })
    }
}

/// Why the project's box has to be built before a box starts, and the command that builds it.
#[derive(Clone, Default, PartialEq, Debug)]
pub struct BoxBuild {
    /// coop's own sentence.
    pub reason: String,
    pub command: Vec<String>,
    /// coop refused these files: the reason says what to fix before building again.
    pub refused: bool,
    /// True only for a missing image of already reviewed inputs.
    pub approved: bool,
}

impl BoxBuild {
    pub fn automatic(&self) -> bool {
        self.approved && !self.refused && self.command == ["coop", "build", "--approved-only"]
    }

    pub fn explicit(&self) -> bool {
        !self.approved && !self.refused && self.command == ["coop", "build", "--egress", "filtered"]
    }
}

/// What a project file asks for that you have not approved: coop's own words, and the change.
#[derive(Clone, Default)]
pub struct Pending {
    pub headline: String,
    pub reason: String,
    /// True when `coop approve` would refuse the request as written.
    pub refused: bool,
    /// True when the request only adds to the approval: new runs start with the approved access.
    pub runs_on_approval: bool,
    /// The approved mode and the one asked for; equal or empty when the mode does not change.
    pub mode: String,
    pub requested_mode: String,
    pub add: Vec<Rule>,
    pub remove: Vec<Rule>,
}

/// A commit on the local branch ahead of its upstream or the comparison base.
#[derive(Clone, PartialEq)]
pub struct Ahead {
    pub sha: String,
    pub subject: String,
    pub signed: bool,
    pub at: SystemTime,
}

/// Where a git worktree stands against its repository's main branch.
#[derive(Clone, Default, PartialEq)]
pub struct Worktree {
    /// The main branch by its own name: also the target of a pull request.
    pub base: String,
    /// `missing` was compared with origin's copy of the base, not with the local branch.
    pub on_origin: bool,
    /// The commit `missing` was compared with.
    pub tip: String,
    /// Remote-tracking ref and its exact commit, independent of the patch comparison.
    pub upstream: Option<(String, String)>,
    /// The commit of origin's branch with this checkout's own branch name, when origin has one and
    /// its branches are fetched under their own names: where a pull request of a branch that
    /// follows the base branch, or nothing, is looked for.
    pub own: Option<String>,
    pub unknown: bool,
    /// Commits with changes the base lacks, newest first.
    pub missing: Vec<Ahead>,
    /// It holds changes that are not committed.
    pub dirty: bool,
}

impl Worktree {
    /// The ref `missing` was compared with, as the person writes it.
    pub fn compared(&self) -> String {
        if self.on_origin { format!("origin/{}", self.base) } else { self.base.clone() }
    }
}

/// Whether the person signs their commits, from their global Git config only, as coop reads it.
#[derive(Clone, Copy, Default, PartialEq, Eq, Debug)]
pub enum Signing {
    /// `commit.gpgsign` is true: a push signs first.
    #[default]
    Always,
    /// Not by default, but a signing key is set: signing is offered, never required.
    Key,
    /// No signing: commits are pushed as they are.
    Never,
}

#[derive(Clone, Default)]
pub struct Branch {
    pub name: String,
    /// The checked-out commit. Empty before the first one, or from a coop that does not say.
    pub head: String,
    /// It has no commit yet, as in a new repository.
    pub unborn: bool,
    /// Empty when the branch tracks nothing.
    pub upstream: String,
    pub ahead: Vec<Ahead>,
    /// The commits the upstream has that this branch lacks, as of the last fetch.
    pub behind: usize,
    pub signing: Signing,
    /// The repository's remotes, (name, push addresses one per line), read only while `upstream`
    /// is empty: where Push publishes the branch (`publish_remote`).
    pub remotes: Vec<(String, String)>,
}

impl Branch {
    /// The remote Push publishes this branch to while it follows none, or why there is none.
    pub fn publish_remote(&self) -> Result<&str, &'static str> {
        if self.unborn {
            return Err("No commits yet, so there is nothing to push");
        }
        crate::git::publish_remote(&self.remotes, &self.name)
    }

    /// The commits a push signs first: none for a person who does not sign commits.
    pub fn unsigned(&self) -> usize {
        if self.signs() { self.without_signature() } else { 0 }
    }

    /// Whether this person signs every commit, so a missing signature is worth showing.
    pub fn signs(&self) -> bool {
        self.signing == Signing::Always
    }

    pub fn without_signature(&self) -> usize {
        self.ahead.iter().filter(|c| !c.signed).count()
    }
}

/// What `coop fork review` prints for one fork: the summary, then the diff.
#[derive(Default)]
pub struct ForkReview {
    /// Git status in the fork, separate from warnings about the committed diff.
    pub uncommitted: bool,
    /// coop's own reason when it could not read the fork. Nothing else is set then.
    pub failed: String,
    pub into: String,
    /// "2 commits · 2 files · +18 −1"
    pub headline: String,
    pub commits: Vec<(String, String)>,
    /// A warning's title and the text under it.
    pub warnings: Vec<(String, String)>,
    /// Which commit and round passed review, and whether that round is a rebase: one fact a
    /// line, with "- " in front of each check the agent reported.
    pub reviewed: Vec<String>,
    /// Everything else coop printed: the agent's notes, checks, cost.
    pub notes: Vec<String>,
    /// What the agent says a user of the product will notice, and how to try it: the notes that
    /// start with `FOR_USERS` and `TRY_IT`, taken out of `notes`.
    pub for_users: Vec<String>,
    pub try_it: Vec<String>,
    pub diff: Diff,
    /// The project's checks, when the review came as JSON.
    pub checks: Option<ReviewChecks>,
    /// The pictures and the other files the fork's tasks kept, as paths.
    pub shots: Vec<String>,
    pub artifacts: Vec<String>,
    pub sparse: Option<SparseCheckout>,
}

/// The project's own `git sparse-checkout`, which a merge keeps to. A box in the project can change it,
/// so coop merges with a changed one only by the digest of what the person saw.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct SparseCheckout {
    pub digest: String,
    /// Not the selection the fork was reviewed with before.
    pub changed: bool,
    /// The fork's changed files that a merge keeps out of the project folder, and how many there are:
    /// coop names only the first of a long list.
    pub left_out: Vec<String>,
    pub left_out_count: usize,
}

impl SparseCheckout {
    fn from_json(v: &serde_json::Value) -> Option<SparseCheckout> {
        let digest = v.get("digest")?.as_str().filter(|d| !d.is_empty())?.to_string();
        let left_out: Vec<String> = v.get("left_out")?.as_array()?.iter().filter_map(|f| f.as_str()).map(path_line).collect();
        let count = v.get("left_out_count").and_then(serde_json::Value::as_u64).unwrap_or(0) as usize;
        Some(SparseCheckout { digest, changed: v.get("changed")?.as_bool()?, left_out_count: count.max(left_out.len()), left_out })
    }

    /// What the merge does with the fork's files, as the merge question says it.
    pub fn says(&self) -> String {
        let Some(more) = self.left_out_count.checked_sub(1) else {
            return "Every changed file goes into your project folder.".into();
        };
        let shown = self.left_out.len().min(3);
        let names = match (&self.left_out[..shown], more + 1 - shown) {
            (names, 0) => crate::setup::list(names),
            (names, rest) => format!("{} and {rest} more", names.join(", ")),
        };
        format!("Your sparse checkout keeps {} out of the project folder: {names}.", if more == 0 { "1 changed file".into() } else { format!("{} changed files", more + 1) })
    }
}

/// `coop fork merge` for a fork the person said yes to, with the sparse checkout they were shown.
pub fn merge_command(fork: &str, sparse: Option<&SparseCheckout>) -> Vec<String> {
    let mut argv: Vec<String> = ["coop", "fork", "merge", fork, "--yes"].map(String::from).to_vec();
    if let Some(sparse) = sparse {
        argv.extend(["--sparse-checkout".to_string(), sparse.digest.clone()]);
    }
    argv
}

/// The labels coop's loop asks an agent to start these two lines of its log with.
pub const FOR_USERS: &str = "What changes for your users:";
pub const TRY_IT: &str = "How to try it:";

/// The text after `label` at the start of a note, as an agent may write it: a bullet, bold, any case.
fn labelled<'a>(line: &'a str, label: &str) -> Option<&'a str> {
    let line = line.trim_start_matches("- ").trim_start_matches("**");
    let head = line.get(..label.len()).filter(|head| head.eq_ignore_ascii_case(label))?;
    let rest = line[head.len()..].trim_start_matches("**").trim();
    (!rest.is_empty()).then_some(rest)
}

/// Takes the agent's lines for the person's users out of the other notes.
fn split_for_users(r: &mut ForkReview) {
    let notes = std::mem::take(&mut r.notes);
    for line in notes {
        if let Some(text) = labelled(&line, FOR_USERS) {
            r.for_users.push(text.to_string());
        } else if let Some(text) = labelled(&line, TRY_IT) {
            r.try_it.push(text.to_string());
        } else {
            r.notes.push(line);
        }
    }
}

/// Reads `coop fork review <name>`. The parts it knows are picked out; any
/// line it does not know is kept and shown as written.
pub fn parse_review(text: &str) -> ForkReview {
    let split = text.find("\ndiff --git ").map(|i| i + 1).unwrap_or(text.len());
    let mut r = ForkReview { diff: parse_review_diff(&text[split..]), ..Default::default() };
    let mut section = "";
    for line in text[..split].lines() {
        let t = line.trim();
        if t.is_empty() {
            continue;
        }
        let indented = line.starts_with(' ');
        if let Some(title) = t.strip_prefix('⚠') {
            r.warnings.push((title.trim().to_string(), String::new()));
            section = "warning";
        } else if !indented {
            section = match t {
                "Commits" => "commits",
                "Reviewed commit" => "reviewed",
                // The heading of the notes that follow; each note's own title says whose it is.
                "Agent's notes" => "notes", // text: the heading coop prints
                "Files" => "files",
                _ if t.starts_with("Changes in fork") => "head",
                _ => {
                    r.notes.push(t.to_string());
                    "notes"
                }
            };
        } else {
            match section {
                "head" => match t.strip_prefix("Into:") {
                    Some(into) => r.into = into.trim().to_string(),
                    None if r.headline.is_empty() => r.headline = t.to_string(),
                    None => r.notes.push(t.to_string()),
                },
                "commits" => {
                    let (sha, subject) = t.split_once(' ').unwrap_or((t, ""));
                    r.commits.push((sha.to_string(), subject.to_string()));
                }
                "files" => {} // The diff already lists these paths.
                // A check the agent reported sits one step deeper than the facts.
                "reviewed" if line.starts_with("    ") => r.reviewed.push(format!("- {t}")),
                "reviewed" => r.reviewed.push(t.to_string()),
                "warning" => {
                    if let Some(w) = r.warnings.last_mut() {
                        if !w.1.is_empty() {
                            w.1.push(' ');
                        }
                        w.1.push_str(t);
                    }
                }
                _ => r.notes.push(t.to_string()),
            }
        }
    }
    split_for_users(&mut r);
    r
}

/// A command the window runs and shows the output of: a fork's checks, a
/// merge, a signing. Its output goes to a file, so the command keeps running
/// and keeps its log if the window closes.
pub struct Op {
    pub kind: OpKind,
    pub project: String,
    /// The fork, for a check or a merge.
    pub target: String,
    /// Every project it works in. A push of every branch has several.
    pub projects: Vec<String>,
    pub started: SystemTime,
    /// The fork's newest commit when it started, and the size of its
    /// change, to tell that the fork changed afterwards.
    pub basis: String,
    pub size: (u32, u32),
    pub state: Mutex<OpState>,
}

impl Op {
    pub fn covers(&self, project: &str) -> bool {
        self.project == project || self.projects.iter().any(|p| p == project)
    }

    /// Where a running push of one or more branches is: the project it works on now, and whether
    /// that one is still being signed. Each branch's part starts with the line "<project> · <branch>".
    pub fn push_at(&self) -> Option<(String, bool)> {
        let state = self.state.lock().ok().filter(|s| s.exit.is_none())?;
        if self.kind != OpKind::Push {
            return None;
        }
        let (from, project) = state.lines.iter().enumerate().rev().find_map(|(i, line)| {
            self.projects.iter().find(|p| line.strip_prefix(p.as_str()).is_some_and(|rest| rest.starts_with(" · "))).map(|p| (i, p.clone()))
        })?;
        let step = |word: &str| state.lines[from..].iter().any(|l| l.trim_start().starts_with(word));
        Some((project, step("Signing") && !step("Pushing")))
    }

    pub fn say(&self, line: impl Into<String>) {
        if let Ok(mut state) = self.state.lock() {
            state.say(line.into(), now());
            crate::changes::wake();
        }
    }

    pub fn end(&self, exit: i32) {
        if let Ok(mut state) = self.state.lock() {
            state.ended = Some(now());
            state.exit = Some(exit);
            crate::changes::wake();
        }
    }
}

#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum OpKind {
    Checks,
    Merge,
    Sign,
    /// Signs what is unsigned, then pushes.
    Push,
    /// Fetches the rest of a shallow clone's history, from setup. Its `target` is the folder.
    History,
}

impl OpKind {
    /// The name Diagnostics and the operation's terminal tab show; never a Debug print.
    pub fn label(self) -> &'static str {
        match self {
            OpKind::Checks => "Checks",
            OpKind::Merge => "Merge",
            OpKind::Sign => "Sign",
            OpKind::Push => "Push",
            OpKind::History => "Full history",
        }
    }

    /// The word that starts the operation's log file name under ~/.cache/coop-gui/run. Written out,
    /// so renaming a variant never renames the files; the words are the ones the files had.
    pub fn file_word(self) -> &'static str {
        match self {
            OpKind::Checks => "checks",
            OpKind::Merge => "merge",
            OpKind::Sign => "sign",
            OpKind::Push => "push",
            OpKind::History => "history",
        }
    }
}

#[derive(Clone)]
pub struct PushFailure {
    pub project: String,
    pub branch: String,
    pub reason: &'static str,
}

impl PushFailure {
    pub fn for_branch(&self, project: &str, branch: &Branch) -> Option<&'static str> {
        (self.project == project && self.branch == branch.name && !branch.ahead.is_empty()).then_some(self.reason)
    }
}

type CheckSnapshot = ((usize, Option<i32>, bool), Arc<CheckRead>);

#[derive(Default)]
pub struct OpState {
    /// A bulk push stops at the first failure. Other branches may have succeeded or never run.
    pub push_failure: Option<PushFailure>,
    pub lines: Vec<String>,
    /// When each line arrived, in seconds on the window's clock.
    pub at: Vec<f64>,
    /// The exit status once the command has ended, and when that was.
    pub exit: Option<i32>,
    pub ended: Option<f64>,
    /// What the command printed on stdout as JSON, for one run with --json: the review a check
    /// ended with.
    pub json: Option<String>,
    /// Every line said, kept or not. With `exit` and `json` it tells when `read` is out of date.
    pub said: usize,
    /// Where the output after coop's last own line starts, and how many of its lines were let go.
    pub output_from: usize,
    pub cut: usize,
    pub read: Option<CheckSnapshot>,
    /// The check running now, until the line that ends it, and which of `PHRASES` were said since
    /// the last check started.
    pub check: String,
    pub phrases: u16,
    /// For a merge coop refused because the person's checkout has uncommitted changes
    /// (`MERGE_CHECKOUT_CHANGED`): those files, as git listed them when it ended.
    pub checkout: Vec<String>,
    pub checkout_reviewed: bool,
    /// A push that published a new branch, whose upstream co:op then did not set, and why. The
    /// person is told in fixed words; nothing Git printed is shown.
    pub upstream_unset: Option<Unset>,
}

/// Why a branch co:op published does not follow its remote.
#[derive(Clone, Debug, PartialEq)]
pub enum Unset {
    /// Writing the repository's config failed.
    Failed,
    /// The branch is in a submodule, whose config co:op does not write: the remote and the branch
    /// the push used, for the command the person can copy.
    Submodule { remote: String, branch: String },
}

/// The exit code of a `coop fork merge` that refused to start because the person's checkout has
/// uncommitted changes to tracked files. Nothing ran: no rebase and no checks.
pub const MERGE_CHECKOUT_CHANGED: i32 = 3;

/// The paths `git status --porcelain=v1 -z` lists, each once. A rename lists where it went.
pub fn porcelain_paths(z: &str) -> Vec<String> {
    let mut paths = Vec::new();
    let mut entries = z.split('\0');
    while let Some(entry) = entries.next() {
        let Some(path) = entry.get(3..).filter(|p| !p.is_empty()) else { continue };
        if entry.starts_with(['R', 'C']) || entry.get(1..).is_some_and(|y| y.starts_with(['R', 'C'])) {
            entries.next(); // the path it came from
        }
        paths.push(path.to_string());
    }
    paths
}

/// The newest lines of each stretch of output between coop's own lines that a run keeps. A run
/// keeps up to twice as many before it lets the older half go.
pub const OUTPUT_KEPT: usize = 1000;

/// What `read_checks` looks for in coop's own lines, and the window in a push's (`Signing`). Only
/// the first line with each counts, so a later one, which a check's output can repeat, is output.
/// The ones that start a line are matched at its start, the others anywhere.
const PHRASES: [(&str, bool); 10] = [
    ("conflicts with", false),
    ("could not be rebased", false),
    ("Project checks passed", false),
    ("Project checks failed", false),
    ("Project checks changed files", false),
    ("Merged fork", false),
    ("No project checks are configured", false),
    ("Changes in fork ", true),
    ("Signing the merged", true),
    ("Signing", true),
];

impl OpState {
    /// A project's branch was updated from the remote: its refused push no longer stands.
    pub fn updated(&mut self, project: &str) {
        if self.push_failure.as_ref().is_some_and(|f| f.project == project) {
            self.push_failure = None;
        }
    }

    /// A line `read_checks` tells a step by, which is always kept: the start of the checks, a
    /// check's start and its end, and the first line since then with each of `PHRASES`.
    fn coop_line(&mut self, line: &str) -> bool {
        let t = line.trim();
        let mut ours = t.starts_with("Checking the changes after rebasing onto") || t == "Running project checks";
        if let Some(started) = check_started(t) {
            self.check = started.name;
            ours = true;
        } else if check_ended(t, &self.check).is_some() {
            self.check.clear();
            return true;
        }
        if ours {
            // The first of each phrase after a check starts is the one that can end its output.
            self.phrases = 0;
            return true;
        }
        for (i, (phrase, starts)) in PHRASES.iter().enumerate() {
            if self.phrases & (1 << i) == 0 && (if *starts { t.starts_with(phrase) } else { t.contains(phrase) }) {
                self.phrases |= 1 << i;
                ours = true;
            }
        }
        ours
    }

    /// Adds a line. Of the output between two of coop's own lines, the newest `OUTPUT_KEPT` to
    /// twice that stay, after one line that says how many earlier ones were let go.
    pub fn say(&mut self, line: String, at: f64) {
        self.said += 1;
        let ours = self.coop_line(&line);
        self.lines.push(line);
        self.at.push(at);
        if ours {
            (self.output_from, self.cut) = (self.lines.len(), 0);
            return;
        }
        let first = self.output_from + usize::from(self.cut > 0);
        let over = (self.lines.len() - first).saturating_sub(OUTPUT_KEPT);
        if over <= OUTPUT_KEPT {
            return;
        }
        let from = self.at[first];
        self.lines.drain(first..first + over);
        self.at.drain(first..first + over);
        if self.cut == 0 {
            self.lines.insert(first, String::new());
            self.at.insert(first, from);
        }
        self.cut += over;
        self.lines[self.output_from] = format!("… {} earlier lines not shown", self.cut);
    }

    /// The run as `read_check_run` reads it, read again only after a line, the exit or the JSON
    /// arrived: the window draws it many times a second, for every fork in the list.
    pub fn read(&mut self) -> Arc<CheckRead> {
        let key = (self.said, self.exit, self.json.is_some());
        if let Some((seen, read)) = &self.read
            && *seen == key
        {
            return read.clone();
        }
        let read = Arc::new(read_check_run(&self.lines, self.exit, self.json.as_deref()));
        self.read = Some((key, read.clone()));
        read
    }
}

/// A bounded window on one command. The number printed keeps growing even
/// when older lines rotate out of the buffer.
#[derive(Default)]
pub struct LogTail {
    pub container: String,
    pub role: String,
    pub lines: Mutex<Vec<String>>,
    pub completed: std::sync::atomic::AtomicUsize,
    pub loaded: AtomicBool,
    pub stop: AtomicBool,
}

/// Removes color codes and keeps what a line showed last, for output written
/// for a terminal.
pub fn plain_line(raw: &str) -> String {
    let last = raw.rsplit('\r').find(|part| !part.is_empty()).unwrap_or("");
    if last.bytes().all(|b| b.is_ascii_graphic() || b == b' ' || b == b'\t') {
        return last.trim_end().to_owned();
    }
    let mut out = String::new();
    let mut chars = last.chars();
    while let Some(c) = chars.next() {
        if c == '\u{1b}' {
            // An escape sequence ends at its first letter.
            for e in chars.by_ref() {
                if e.is_ascii_alphabetic() {
                    break;
                }
            }
        } else if !c.is_control() || c == '\t' {
            out.push(c);
        }
    }
    out.trim_end().to_string()
}

/// `line` for a short view: its first `chars` characters, with an ellipsis when there were more.
pub fn cut_line(line: String, chars: usize) -> String {
    match line.char_indices().nth(chars) {
        Some((at, _)) => format!("{}…", &line[..at]),
        None => line,
    }
}

/// Network and container samples republish the same board every few seconds.
/// Share the snapshot until a task changes, including while editing simulated data.
#[derive(Clone, Default)]
pub struct TaskList(Arc<Vec<Task>>);

impl TaskList {
    /// The same snapshot: nothing in it changed since it was shared.
    pub fn same(&self, other: &TaskList) -> bool {
        Arc::ptr_eq(&self.0, &other.0)
    }
}

impl From<Vec<Task>> for TaskList {
    fn from(tasks: Vec<Task>) -> Self {
        Self(Arc::new(tasks))
    }
}

impl std::ops::Deref for TaskList {
    type Target = Vec<Task>;
    fn deref(&self) -> &Self::Target {
        &self.0
    }
}

impl std::ops::DerefMut for TaskList {
    fn deref_mut(&mut self) -> &mut Self::Target {
        Arc::make_mut(&mut self.0)
    }
}

#[derive(Clone)]
pub struct ServePort {
    pub address: String,
    pub name: String,
    pub port: u16,
    pub scheme: String,
}

#[derive(Clone, Default)]
pub struct Project {
    pub name: String,
    pub path: String,
    /// The folder of the repository this one is a git worktree of, or empty.
    pub worktree_of: String,
    /// The folder of the repository this one is a clone of that borrows its objects
    /// (`git clone --reference` or `--shared`), or empty. The sidebar lists it under that one.
    pub copy_of: String,
    /// "owner/repo" when its origin is on GitHub, else empty.
    pub github: String,
    /// For a worktree, once it has been read.
    pub worktree: Option<Worktree>,
    /// Its git history has not been read yet: a project past the ones read in the background
    /// is read once it is opened.
    pub history_unread: bool,
    pub tasks: TaskList,
    /// Todo, in progress, blocked, done. Kept apart from `tasks` because the
    /// demo and partial snapshots can contain fewer cards than the queue total.
    pub counts: [u32; 4],
    /// Todo cards waiting for a future date. They still belong to the checkout.
    pub scheduled: u32,
    /// Relative queue paths, including empty queues. False for unreadable roots.
    pub queues: Vec<(String, bool)>,
    /// The forks a queue of `queues` belongs to, by its path, for a fork started with its own
    /// tasks folder (coop's `queues[].forks`). A subproject's queue and Root have none.
    pub queue_forks: BTreeMap<String, Vec<String>>,
    pub task_warning: Option<String>,
    pub status_problems: Vec<String>,
    pub background_loop: Option<bool>,
    /// A background loop has run in this project before, so its images are built.
    pub loop_ran: bool,
    pub forks: Vec<Fork>,
    /// The checked-out branch and what it has that its upstream lacks.
    pub branch: Option<Branch>,
    /// Ideas saved for later: `.agent/tasks/xx_backlog/`.
    pub backlog: TaskList,
    /// What the network policy allows a new run here to reach.
    pub policy: Option<Policy>,
    /// What else `coop approve` reviews and you have not approved (`unapproved` in `coop status
    /// --json`): "uses", the project's dependencies, and "mcp", its MCP servers.
    pub unapproved: Vec<String>,
    /// The files that run on this computer and that a box proposes to change (`host_files` in
    /// `coop status --json`), such as Claude Code's settings and hooks: they wait for an answer.
    pub host_files: Vec<String>,
    /// What the project's `box.secrets` lists and what agents asked for; None when it lists none.
    pub secrets: Option<Secrets>,
    /// Set while no box with restricted network access starts until the project's box is built.
    pub box_build: Option<BoxBuild>,
    /// The project defines services in a Compose file.
    pub compose: bool,
    /// The CLI found a serve.command. Ports alone do not supply a launch command.
    pub dev_server: bool,
    pub serve_ports: Vec<ServePort>,
    /// The project starts another checkout's dev server through uses:.
    pub auto_services: bool,
    /// Resolved local checkout paths, as reported by coop status.
    pub auto_service_projects: Vec<String>,
    /// The checks coop runs before a fork merges, in order (`checks.list` in `coop status
    /// --json`), none run yet. Empty when none are set.
    pub checks: Vec<Check>,
    /// Its release tags, oldest first.
    pub releases: Vec<Tag>,
    /// The Coop-Task trailers on HEAD since its newest release tag. None without a tag.
    pub unreleased: Option<TaskIds>,
    pub loaded: bool,
    /// Active work is visible while the first status finishes reading completed tasks.
    pub archive_loading: bool,
    /// A status from this launch, including a watch event that arrived before discovery.
    pub live_status: bool,
}

#[derive(Clone, Copy, PartialEq, Eq)]
pub enum RunKind {
    Loop,
    Fork,
    Editor,
    Run,
    Task,
}

impl RunKind {
    pub fn label(self) -> &'static str {
        match self {
            RunKind::Loop => "Loop",
            RunKind::Fork => "Fork",
            RunKind::Editor => "Editor",
            RunKind::Run => "Box",
            RunKind::Task => "Task",
        }
    }
}

#[derive(Clone)]
pub struct Peer {
    /// The name the preset gives the role. It can be any word.
    pub role: String,
    pub mode: RoleMode,
    /// agent:model/effort, as the preset writes it.
    pub target: String,
    pub busy: bool,
}

#[derive(Clone)]
pub struct Run {
    pub id: String,
    pub project: String,
    pub kind: RunKind,
    /// What the rail calls it: loop, fork search, editor.
    pub name: String,
    /// claude, codex, grok or antigravity, when known.
    pub agent: String,
    pub title: String,
    /// The loop step or session phase: work, gate, review.
    pub step: String,
    /// agent:model/effort@account, as `coop` writes a target.
    pub target: String,
    pub started: Option<SystemTime>,
    pub tokens: Option<u64>,
    pub cost: Option<f32>,
    /// The newest thing the agent did.
    pub last: String,
    pub progress: Option<(u32, u32)>,
    pub egress: String,
    /// The id of the task it works on, when coop says.
    pub task: String,
    pub peers: Vec<Peer>,
    pub load: Series,
    /// Its network figures are still being read.
    pub loading: bool,
}

/// Needs you's row when files a box proposes to change on this computer wait for an answer.
pub const HOST_FILES_WAIT: &str = "Files that run on this computer wait for review";
/// The section of tracked files whose names look like secrets, and the row when some that a person
/// showed to boxes changed.
pub const HIDDEN_FILES: &str = "Hidden files";
pub const HIDDEN_FILES_WAIT: &str = "Files shown to boxes changed";

#[derive(Clone, Copy, PartialEq, Eq)]
pub enum NeedKind {
    Decision,
    Host,
    Review,
    SignIn,
    Build,
    Approval,
    Unsigned,
    /// A file a service needs does not exist on this Mac.
    Files,
    /// An agent answered in a conversation and waits for the person.
    Reply,
    /// This Mac's disk is nearly full: when it fills, the container runtime and every agent stop.
    Disk,
    /// A secret the project lists has no usable value on this Mac. `argv` is its name alone.
    Secret,
}

/// Below this much free space on the disk that holds the projects and the container runtime,
/// the window warns that agents stop when it fills.
pub const LOW_DISK_BYTES: u64 = 10_000_000_000;

/// The item that warns of a nearly full disk, or None while `free` bytes are enough. Overview's
/// notice says the same words.
pub fn low_disk_need(free: Option<u64>) -> Option<Need> {
    let free = free.filter(|f| *f < LOW_DISK_BYTES)?;
    Some(Need {
        kind: NeedKind::Disk,
        // Whole gigabytes as the Mac counts them; under one, the one decimal that still means something.
        title: match free as f64 / 1e9 {
            gb if gb < 1.0 => format!("This Mac is low on disk space: {gb:.1}\u{a0}GB free"),
            gb => format!("This Mac is low on disk space: {}\u{a0}GB free", gb.floor()),
        },
        project: "This Mac".into(),
        detail: "Agents stop when the disk is full".into(),
        since: None,
        action: "Open storage settings",
        argv: Vec::new(),
        task: None,
        fork: None,
    })
}

#[derive(Clone)]
pub struct Need {
    pub kind: NeedKind,
    pub title: String,
    pub project: String,
    pub detail: String,
    pub since: Option<SystemTime>,
    /// The button's word, and the command it runs, one argument per element.
    /// It is never joined into a string for a shell to read: a host name here
    /// comes from what a box tried to reach.
    pub action: &'static str,
    pub argv: Vec<String>,
    /// Opens this task in the Tasks view when the item is about one.
    pub task: Option<String>,
    /// Opens this fork on the Review page when the item is about one.
    pub fork: Option<String>,
}

#[derive(Clone, Copy, PartialEq, Eq, Hash)]
pub enum Verdict {
    Allowed,
    Blocked,
    Unknown,
}

/// The collector can retain totals after dropping individual connection details.
#[derive(Clone, Copy, Default)]
pub struct NetTotals {
    pub connections: Option<u64>,
    pub bytes: Option<u64>,
    pub incomplete: bool,
}

impl NetTotals {
    pub fn connections_label(&self) -> String {
        self.connections.map(fmt_count).unwrap_or_else(|| "—".into())
    }

    pub fn bytes_label(&self) -> String {
        self.bytes.map(|v| fmt_bytes(v as f64)).unwrap_or_else(|| "—".into())
    }
}

/// Detail rows and kernel counters measure different events. In particular
/// several packets may belong to the same refused connection.
#[derive(Clone, Default, Hash)]
pub struct Refusals {
    pub setup: bool,
    pub session: String,
    pub started: Option<SystemTime>,
    pub through: Option<SystemTime>,
    pub events: Vec<Refused>,
    pub dns: Option<u64>,
    pub tls: Option<u64>,
    pub packets: Option<u64>,
    pub guard_lower: bool,
    pub packets_lower: bool,
}

#[derive(Clone, Default, Hash)]
pub struct Refused {
    pub request: String,
    pub at: Option<SystemTime>,
    pub name: String,
    pub host: String,
    pub reason: String,
    pub kind: String,
    pub port: u16,
    pub unnamed: bool,
}

impl Refused {
    /// A request a broker of co:op refused, as opposed to a connection the filter blocked.
    pub fn is_request(&self) -> bool {
        self.kind == "Admission"
    }
}

/// What a run's blocked figure says. Packets dropped with no detail row are counted in packets,
/// so such a run does not read "0 blocked".
pub fn blocked_label(attempts: usize, packets: Option<u64>) -> String {
    match (attempts, packets) {
        (0, Some(p)) if p > 0 => format!("{} {} dropped", fmt_count(p), if p == 1 { "packet" } else { "packets" }),
        (n, _) => format!("{} blocked", fmt_count(n as u64)),
    }
}

impl Refusals {
    /// The attempts an agent made. co:op's own checks of the network setup are blocked on purpose
    /// and left out, as Blocked activity leaves them out until asked, so every figure that opens
    /// that page counts what it lists.
    pub fn agent_attempts<'a>(sources: impl Iterator<Item = &'a NetSource>) -> impl Iterator<Item = &'a Refused> {
        sources.filter(|s| !s.refusals.setup).flat_map(|s| &s.refusals.events)
    }

    /// Attempts and the named hosts they tried, from a time on when one is given.
    pub fn counts<'a>(sources: impl Iterator<Item = &'a NetSource>, since: Option<SystemTime>) -> (usize, usize) {
        let since = since.map(unix);
        let mut attempts = 0;
        let mut sites = std::collections::HashSet::new();
        for e in Self::agent_attempts(sources) {
            if since.is_some_and(|start| e.at.is_none_or(|at| unix(at) < start)) {
                continue;
            }
            attempts += 1;
            // By site includes named requests refused by the broker, even for reachable sites.
            if !e.unnamed {
                sites.insert(e.host.as_str());
            }
        }
        (attempts, sites.len())
    }

    /// Only the map groups blocked connections. A refused request at a reachable
    /// site belongs in Blocked activity, without suggesting a domain rule change.
    pub fn by_host<'a>(attempts: impl Iterator<Item = &'a Refused>) -> std::collections::HashMap<&'a str, u32> {
        let mut hosts = std::collections::HashMap::new();
        for target in attempts.filter(|t| !t.unnamed && !t.is_request()) {
            *hosts.entry(target.host.as_str()).or_default() += 1;
        }
        hosts
    }
}

/// A refusal's reason code in a few plain words, for a table cell or a row's note. coop's full
/// sentence for the code is `live::reason_sentence`.
pub fn reason_label(code: &str) -> String {
    match code {
        "unapproved_name" => "Site not approved",
        "wrong_port" => "Port not approved",
        "fixed_egress_policy" => "Not in the run’s rules",
        "protected_destination" => "Protected address",
        "tls_direct_dial_refused" => "Direct connection refused",
        "tls_proxy_request_invalid" => "Invalid request to co:op’s proxy",
        "tls_name_missing" => "No server name sent",
        "tls_ech_unsupported" => "Server name hidden",
        "dns_query_invalid" => "Invalid DNS query",
        "dns_name_invalid" => "Invalid hostname",
        "dns_type_unsupported" => "Unsupported DNS record type",
        "dns_ttl_expired" => "Address expired before use",
        "enforcement_unavailable" => "Network filter unavailable",
        "credential_broker_upstream_unavailable" => "Site not reached through co:op’s broker",
        "native_broker_request_refused" => "This API route is outside the permissions for this sign-in.",
        "native_broker_account_refused" => "Request for another account",
        "native_broker_revoked" => "Sign-in stopped for this run",
        "secret_request_refused" => "Secret not listed for this site",
        "secret_host_request_refused" => "Site not allowed for secrets",
        "ssh_request_invalid" => "Invalid SSH request",
        "" => "Reason unavailable",
        other => return crate::live::title(&other.replace('_', " ")),
    }
    .into()
}

/// Sites an agent often needs, with what each is and what it is used for: kept in one place for the
/// blocked item and its panel. A host matches its entry exactly.
const KNOWN_SITES: &[(&str, &str, &str)] = &[
    ("registry.npmjs.org", "the npm package registry", "install JavaScript packages"),
    ("registry.yarnpkg.com", "the Yarn package registry, a copy of npm’s", "install JavaScript packages"),
    ("pypi.org", "the Python Package Index", "install Python packages"),
    ("files.pythonhosted.org", "the Python Package Index’s file site", "download Python packages"),
    ("crates.io", "the Rust package registry", "install Rust packages"),
    ("index.crates.io", "the Rust package registry’s index", "install Rust packages"),
    ("static.crates.io", "the Rust package registry’s file site", "download Rust packages"),
    ("proxy.golang.org", "the Go module proxy", "download Go modules"),
    ("sum.golang.org", "the Go checksum database", "check downloaded Go modules"),
    ("rubygems.org", "the Ruby package registry", "install Ruby gems"),
    ("repo.maven.apache.org", "Maven Central, the Java package registry", "download Java libraries"),
    ("repo1.maven.org", "Maven Central, the Java package registry", "download Java libraries"),
    ("github.com", "GitHub", "fetch code and Git repositories"),
    ("api.github.com", "the GitHub API", "read repositories, issues and releases"),
    ("codeload.github.com", "GitHub’s download site", "download source archives"),
    ("raw.githubusercontent.com", "GitHub’s file site", "download single files from repositories"),
    ("objects.githubusercontent.com", "GitHub’s release file site", "download release files"),
    ("ghcr.io", "the GitHub container registry", "pull container images"),
    ("registry-1.docker.io", "Docker Hub", "pull container images"),
    ("auth.docker.io", "Docker Hub’s sign-in site", "pull container images"),
    ("docs.rs", "the Rust documentation site", "read library documentation"),
    ("pkg.go.dev", "the Go documentation site", "read package documentation"),
    ("docs.python.org", "the Python documentation site", "read Python documentation"),
    ("developer.mozilla.org", "MDN, the web documentation site", "read web platform documentation"),
    ("deb.debian.org", "the Debian package mirror", "install system packages"),
    ("archive.ubuntu.com", "the Ubuntu package mirror", "install system packages"),
    ("security.ubuntu.com", "the Ubuntu security package mirror", "install system packages"),
    ("dl-cdn.alpinelinux.org", "the Alpine package mirror", "install system packages"),
];

/// What a host is and what it is used for, in one sentence, for a person deciding whether to allow it.
pub fn site_words(host: &str) -> String {
    let host = host.trim_end_matches('.').to_ascii_lowercase();
    match KNOWN_SITES.iter().find(|(name, ..)| *name == host) {
        Some((_, what, use_)) => {
            let mut words = format!("{what}, used to {use_}.");
            words[..1].make_ascii_uppercase();
            words
        }
        None => UNKNOWN_SITE.into(),
    }
}

pub const UNKNOWN_SITE: &str = "Unknown site. Allow it only if you expected it.";

/// Counts from retained details, shared by Overview and Network.
pub struct NetworkCounts {
    pub allowed: String,
    pub attempts: String,
    pub hosts: String,
    /// `hosts` as a number, for the word after it: "1 site".
    pub host_count: usize,
    pub has_blocks: bool,
    pub missing: bool,
}

pub fn recorded(value: u64, available: bool, partial: bool) -> String {
    // A count coop could not finish is shown as the number it has: no "at least" sign.
    if !available || (partial && value == 0) { "—".into() } else { fmt_count(value) }
}

/// A box that sends traffic through the filter.
#[derive(Clone, Default)]
pub struct NetSource {
    pub refusals: Refusals,
    pub totals: NetTotals,
    /// A record opened from the list of runs: shown in its own panel, not on the page.
    pub aside: bool,
    /// The id of the network record this came from.
    pub record: String,
    pub name: String,
    pub detail: String,
    pub project: String,
    /// The id of the run this box belongs to.
    pub run: String,
    pub agent: String,
    pub live: bool,
    /// Timestamped events in Connections, including those outside the visible page.
    pub events: usize,
    /// Bytes per second received and sent, sampled over time.
    pub rx: Series,
    pub tx: Series,
}

#[derive(Clone)]
pub struct Dest {
    pub host: String,
    pub port: u16,
    pub proto: String,
    pub verdict: Verdict,
    pub group: &'static str,
    pub reason: String,
}

/// What one box did with one destination. Every total on the Network page is
/// a sum of these, so narrowing to a project or an agent is a filter.
#[derive(Clone, Default)]
pub struct Link {
    pub src: usize,
    pub dst: usize,
    pub conns: u32,
    pub sent: u64,
    pub recv: u64,
    /// App-clock time of the newest connection or refusal.
    pub seen: f64,
    /// Bytes per second for the destination and connection charts.
    pub hist: Series,
}

#[derive(Clone)]
pub struct NetEvent {
    pub request: String,
    pub aside: bool,
    /// The id of the network record this came from.
    pub record: String,
    pub t: f64,
    pub at: SystemTime,
    pub project: String,
    pub run: String,
    pub source: String,
    pub host: String,
    pub port: u16,
    pub proto: String,
    pub verdict: Verdict,
    pub bytes: Option<u64>,
    pub note: String,
    /// A blocked try whose destination coop could not read: `host` is a label, not a site.
    pub unnamed: bool,
}

#[derive(Clone)]
pub struct NetRun {
    pub path: String,
    pub id: String,
    pub project: String,
    pub started: SystemTime,
    pub live: bool,
    /// Sign-ins and refusals when only the SSH log survives.
    pub ssh_only: Option<(u64, u64)>,
}

/// Shared between network samples. Polling and rendering live sessions must
/// stay independent of the number of ended runs on disk.
#[derive(Clone, Default)]
pub struct NetRuns {
    pub rows: Vec<NetRun>,
    by_id: std::collections::HashMap<String, usize>,
    live: Vec<usize>,
}

impl NetRuns {
    pub fn push(&mut self, run: NetRun) {
        let i = self.rows.len();
        self.by_id.insert(run.id.clone(), i);
        if run.live {
            self.live.push(i);
        }
        self.rows.push(run);
    }

    pub fn find(&self, id: &str) -> Option<&NetRun> {
        self.by_id.get(id).map(|&i| &self.rows[i])
    }

    pub fn live(&self) -> impl Iterator<Item = &NetRun> {
        self.live.iter().map(|&i| &self.rows[i])
    }

    pub fn end(&mut self, id: &str) {
        if let Some(&i) = self.by_id.get(id) {
            self.rows[i].live = false;
            self.live.retain(|&index| index != i);
        }
    }
}

/// A run selected for the map whose first snapshot hasn't arrived.
#[derive(Clone)]
pub struct UnreadRecord {
    pub project: String,
    pub run: String,
    pub failed: bool,
}

#[derive(Clone, Default)]
pub struct Net {
    pub sources: Vec<NetSource>,
    pub unread: Vec<UnreadRecord>,
    pub dests: Vec<Dest>,
    pub links: Vec<Link>,
    pub log: Arc<VecDeque<NetEvent>>,
    /// The blocked attempts alone, newest first, for the marks on the
    /// throughput chart. Kept apart so allowed connections cannot push them out.
    pub blocks: VecDeque<NetEvent>,
    pub runs: Arc<NetRuns>,
    /// When the agent of a finished record shown in the diagram last started: drawn above it as
    /// "Last activity 5m ago", formatted when drawn so it ages.
    pub last_activity: Option<SystemTime>,
    /// How far behind the clock the throughput chart draws: a little more
    /// than the time between two samples.
    pub lag: f64,
    /// The other runs of the last day, read from coop's saved records: counted in the page's
    /// figures and listed in Connections, so a restart of the app loses none of them.
    pub past: Vec<NetSource>,
    /// Throughput samples the app saved before it last quit, for the chart's first two minutes.
    pub kept: Arc<Vec<KeptTraffic>>,
}

/// How far back the Network page's figures and its Connections list reach.
pub const NETWORK_WINDOW: Duration = Duration::from_secs(24 * 3600);

pub struct KeptTraffic {
    pub project: String,
    pub rx: Series,
    pub tx: Series,
}

/// Container presence alone says nothing about whether a service is ready.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum ServiceState {
    #[default]
    Running,
    Starting,
    Healthy,
    Reachable,
    Unhealthy,
    Unreachable,
    Stopped,
    Unknown,
}

/// Fixed diagnostic codes from the desktop reader. No config contents cross the pipe.
#[derive(Clone, Copy, Debug, PartialEq, Eq, serde::Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum RuntimeIssue {
    MissingContainer,
    MissingDocker,
    Missing,
    Configuration,
    Unsupported,
    Stopped,
    Reader,
}

#[derive(Clone, Default)]
pub struct BoxStat {
    pub service_state: ServiceState,
    /// The executable that supplied this row, even if settings subsequently change.
    pub runtime_cli: String,
    pub stats_missing: bool,
    /// The ports it publishes on this Mac, as "localhost:5432".
    pub ports: Vec<String>,
    /// What a person calls it: an agent's target, a service's name, or what a helper does.
    pub label: String,
    /// The agent that works in it, for an agent's box.
    pub agent: String,
    /// The id `coop status` gives the box this container is or serves, when its labels say.
    pub exec: Option<String>,
    pub name: String,
    pub group: String,
    /// The run this container belongs to, when that is known.
    pub run: Option<String>,
    /// The editor session that keeps this box, the name that session was given, and its fork.
    pub session: Option<String>,
    pub session_label: String,
    pub session_fork: String,
    pub role: String,
    pub cpu: f32,
    pub mem: u64,
    pub mem_limit: u64,
    pub rx_rate: f32,
    pub tx_rate: f32,
    pub pids: u32,
    pub uptime: String,
    pub cpu_hist: Series,
    /// Memory in megabytes over time: a Series holds f32, which bytes would overflow in precision.
    pub mem_hist: Series,
    pub rx_hist: Series,
    pub tx_hist: Series,
    /// The container's real name, for reading its log.
    pub container: String,
    /// The project folder its services are started and stopped from.
    pub dir: String,
    /// One of coop's own helpers, which coop starts and removes itself.
    pub internal: bool,
}

impl BoxStat {
    pub fn is_dev_server(&self) -> bool {
        self.role == "session" && self.label == "Dev server"
    }

    pub fn display_label(&self) -> &str {
        if self.is_dev_server() { &self.group } else { &self.label }
    }

    /// A copy without the three histories, which hold up to 720 samples each.
    pub fn without_history(&self) -> BoxStat {
        BoxStat {
            runtime_cli: self.runtime_cli.clone(),
            stats_missing: self.stats_missing,
            service_state: self.service_state,
            ports: self.ports.clone(),
            label: self.label.clone(),
            agent: self.agent.clone(),
            exec: self.exec.clone(),
            name: self.name.clone(),
            group: self.group.clone(),
            run: self.run.clone(),
            session: self.session.clone(),
            session_label: self.session_label.clone(),
            session_fork: self.session_fork.clone(),
            role: self.role.clone(),
            cpu: self.cpu,
            mem: self.mem,
            mem_limit: self.mem_limit,
            rx_rate: self.rx_rate,
            tx_rate: self.tx_rate,
            pids: self.pids,
            uptime: self.uptime.clone(),
            cpu_hist: Series::default(),
            mem_hist: Series::default(),
            rx_hist: Series::default(),
            tx_hist: Series::default(),
            container: self.container.clone(),
            dir: self.dir.clone(),
            internal: self.internal,
        }
    }

    pub fn is_service(&self) -> bool {
        self.role.starts_with("service")
    }
}

#[derive(Clone, Default, PartialEq)]
pub struct Limit {
    pub label: String,
    pub used: Option<f32>,
    pub note: String,
    pub resets: Option<SystemTime>,
}

impl Limit {
    /// The amount left and what it is out of, for a limit told in money ("$28.51 left of $75.00").
    pub fn money(&self) -> Option<(&str, &str)> {
        self.note.split_once(" left of ").filter(|(left, of)| left.trim_start_matches('-').starts_with('$') && of.starts_with('$'))
    }

    pub fn detail(&self) -> String {
        let Some(at) = self.resets else { return self.note.clone() };
        let reset = match at.duration_since(SystemTime::now()) {
            Ok(left) => format!("resets in {}", fmt_dur(left.as_secs())),
            Err(_) => "reset passed · waiting for new usage".into(),
        };
        if self.note.is_empty() { reset } else { format!("{} · {reset}", self.note) }
    }

    pub fn pace(&self) -> Option<String> {
        let left = self.resets?.duration_since(SystemTime::now()).ok()?;
        limit_pace(&self.label, self.used?, left.as_secs_f64())
    }
}

/// Project a pace only for a window whose length the provider names.
pub fn limit_pace(name: &str, used: f32, resets_in: f64) -> Option<String> {
    let label = name.to_ascii_lowercase();
    let window = if label.contains("week") || label.contains("7d") {
        7.0 * 86400.0
    } else if label.contains("5h") || label.contains("5 hour") || label.contains("5-hour") {
        5.0 * 3600.0
    } else {
        return None;
    };
    let elapsed = window - resets_in;
    // Too early in the window, the pace is a guess from a few minutes of use.
    if !(1.0..100.0).contains(&used) || resets_in <= 0.0 || elapsed < window * 0.05 {
        return None;
    }
    let left = (100.0 - used as f64) / (used as f64 / elapsed);
    (left < resets_in).then(|| format!("Limit in about {}", fmt_dur(left as u64)))
}

#[derive(Clone, Default, PartialEq)]
pub struct Account {
    pub name: String,
    /// The subscription as its provider names it: "max", "pro".
    pub plan: String,
    pub ok: bool,
    /// What its card says about it when it has no `refreshed` time: "environment file".
    pub status: String,
    /// When its credential was last refreshed: drawn as "refreshed 5m ago", formatted when drawn
    /// so it ages.
    pub refreshed: Option<SystemTime>,
    pub default: bool,
    pub limits: Vec<Limit>,
    pub facts: Vec<(String, String)>,
    pub estimate: Option<String>,
    pub command: Option<String>,
    /// The inference server this account holds, by the name a target uses: `openrouter`, `lab`.
    pub server: Option<String>,
}

/// What every page calls an account whose sign-in was lost: Accounts, Overview, Needs you and
/// the sidebar say this one wording.
pub const SIGNED_OUT: &str = "Signed out";

/// Edits in a folder that no commit holds yet, on the pages used every day: the Review page's
/// fork checks, notices and merge refusals say these words. The diff tools keep "Uncommitted".
pub const UNSAVED_EDITS: &str = "Unsaved edits";

/// The Checks row that tries a fork's commits on the latest project branch, and its output tab.
pub fn fits_on(into: &str) -> String {
    format!("No conflict with the latest {into}")
}

/// The action that brings a fork in conflict up to date: the agent rebases it and reviews it.
pub fn update_to(into: &str) -> String {
    format!("Update to the latest {into}")
}

/// A run's step as every page names it: coop's "work", "gate" and "review" read as what happens.
/// Any other step (an editor's turn, a failure) is shown as coop says it.
pub fn step_word(step: &str) -> String {
    match step {
        "work" => "working".into(),
        "gate" => "checking".into(),
        "review" => "reviewing".into(),
        other => other.into(),
    }
}

/// The project setting that lets a box reach the project's own services: the Network panel's
/// checkbox and the sentence that points to it say these words.
pub const PROJECT_SERVICES: &str = "Let agents use this project’s databases and services";

#[derive(Clone, Default, PartialEq)]
pub struct Provider {
    pub name: String,
    pub accounts: Vec<Account>,
    pub subtotal: Option<String>,
}

#[derive(Default)]
pub struct Quota {
    pub used: f32,
    pub known: u32,
    pub unknown: u32,
    pub signed_out: u32,
}

impl Quota {
    /// The average share used of each account's tightest limit, as the providers and the cards
    /// count it: the same measure in the sidebar, the Accounts tile and on every card.
    pub fn average_used(&self) -> Option<f32> {
        (self.known != 0).then(|| self.used / self.known as f32)
    }
}

impl World {
    pub fn quota(&self) -> Quota {
        let mut totals = Quota::default();
        for a in self.providers.iter().flat_map(|p| &p.accounts) {
            if !a.ok {
                totals.signed_out += 1;
            } else if let Some(used) = a.tightest().and_then(|l| l.used) {
                totals.used += used.clamp(0., 100.);
                totals.known += 1;
            } else {
                totals.unknown += 1;
            }
        }
        totals
    }
}

impl Account {
    /// The limit nearest to used up: the one that stops this account first.
    pub fn tightest(&self) -> Option<&Limit> {
        self.limits
            .iter()
            .filter(|l| self.ok && l.used.is_some() && l.resets.is_none_or(|at| at > SystemTime::now()))
            .max_by(|a, b| a.used.partial_cmp(&b.used).unwrap_or(std::cmp::Ordering::Equal))
    }
}

/// A commit that closed a task.
#[derive(Clone)]
pub struct Shipped {
    pub sha: String,
    pub project: String,
    pub at: SystemTime,
    pub subject: String,
    /// The task id from the commit's Coop-Task trailer.
    pub task: String,
    /// The other tasks the commit names, when it has several trailers. It is listed under `task`
    /// and is the closing commit of each of these too.
    pub also: Vec<String>,
    pub files: u32,
    pub added: u32,
    pub removed: u32,
    /// When it was written, which a rebase keeps while `at` moves.
    pub authored: SystemTime,
    pub author: String,
    /// The names from its Co-Authored-By trailers.
    pub coauthors: Vec<String>,
    /// The files with the most changed lines, from `busiest`.
    pub top: Vec<FileChange>,
    pub release: Option<Release>,
    /// Whether it is on the main branch, and since when. None when the project has no main branch.
    pub landed: Option<Landed>,
    /// The fork it was written in: where it waits, or where its change on main came from.
    pub fork: Option<String>,
}

/// Where a commit is against the main branch.
#[derive(Clone, Debug, PartialEq)]
pub enum Landed {
    /// On main since then: when its change reached main at the start of its current stay there.
    Main(SystemTime),
    /// Only on this branch, which is empty when HEAD is detached.
    Off(String),
    /// On this branch, and on main as another commit with the same change: its short sha.
    OffAs(String, String),
    /// Only in its fork's workspace, and what the fork waits for, when the app knows.
    Fork(String),
}

/// One file a commit changed, by its path after the commit. A binary file has no counts.
#[derive(Clone, Debug, PartialEq)]
pub struct FileChange {
    pub path: String,
    pub counts: Option<(u32, u32)>,
}

/// Where a commit has gone. A project with no upstream and no tag that contains it has none.
#[derive(Clone, Debug, PartialEq)]
pub enum Release {
    In(String),
    Pushed,
    NotPushed,
}

/// The distinct Coop-Task trailers of a range of commits: the ids of the tasks it closed.
pub type TaskIds = Arc<std::collections::HashSet<String>>;

/// A release: a tag named as a semantic version, and when it was cut.
#[derive(Clone, Debug, PartialEq)]
pub struct Tag {
    pub name: String,
    pub at: SystemTime,
    /// Its commits and their Coop-Task trailers since the release tag before it, once counted.
    pub counts: Option<(u32, TaskIds)>,
}

impl Tag {
    /// "23 commits, 14 tasks": what it holds since the release tag before it, once counted.
    pub fn holds(&self) -> Option<String> {
        let (commits, ids) = self.counts.as_ref()?;
        let (commits, tasks) = (*commits as usize, ids.len());
        let s = |n: usize| if n == 1 { "" } else { "s" };
        Some(format!("{commits} commit{}, {tasks} task{}", s(commits), s(tasks)))
    }
}

/// The release the Tasks page shows the tasks of: a project's release tag, or what each project
/// has on HEAD since its newest tag.
#[derive(Clone, Debug, PartialEq)]
pub enum ReleasePick {
    Unreleased,
    /// The project's name and the tag's.
    Tag(String, String),
}

impl ReleasePick {
    /// The ids of the tasks it holds in `p`: none for a project it does not cover, or before
    /// they are counted.
    pub fn ids<'a>(&self, p: &'a Project) -> Option<&'a TaskIds> {
        match self {
            ReleasePick::Unreleased => p.unreleased.as_ref(),
            ReleasePick::Tag(project, tag) if *project == p.name => {
                p.releases.iter().find(|t| t.name == *tag).and_then(|t| t.counts.as_ref()).map(|(_, ids)| ids)
            }
            ReleasePick::Tag(..) => None,
        }
    }
}

/// The three files with the most changed lines, in that order.
pub fn busiest(files: &[FileChange]) -> Vec<FileChange> {
    let mut top = Vec::new();
    for f in files {
        keep_busiest(&mut top, f.counts, || f.path.clone());
    }
    top
}

/// Git can report thousands of paths per commit. Only allocate names that make
/// the card, keeping Git's order for ties and counting binary files as zero.
pub fn keep_busiest(top: &mut Vec<FileChange>, counts: Option<(u32, u32)>, path: impl FnOnce() -> String) {
    let size = |n: Option<(u32, u32)>| n.map_or(0, |(a, r)| a.saturating_add(r));
    let lines = size(counts);
    let at = top.partition_point(|f| size(f.counts) >= lines);
    if at < 3 {
        top.insert(at, FileChange { path: path(), counts });
        top.truncate(3);
    }
}

impl Shipped {
    /// Who wrote it: its co-authors with its author, as far as the commit names them.
    pub fn who(&self) -> Option<String> {
        match (self.coauthors.is_empty(), self.author.is_empty()) {
            (true, true) => None,
            (true, false) => Some(self.author.clone()),
            (false, true) => Some(self.coauthors.join(", ")),
            (false, false) => Some(format!("{} with {}", self.coauthors.join(", "), self.author)),
        }
    }

    /// The lines of its tooltip under the subject, each left out when its fact is missing.
    pub fn card(&self) -> CommitCard {
        let short: String = self.sha.chars().take(7).collect();
        let written = format!("{short} · {} · {}", weekday_time(self.authored), fmt_ago(self.authored));
        let files = match self.files {
            0 => None,
            1 => Some(format!("1 file · +{} −{}", fmt_count(self.added.into()), fmt_count(self.removed.into()))),
            n => Some(format!("{} files · +{} −{}", fmt_count(n.into()), fmt_count(self.added.into()), fmt_count(self.removed.into()))),
        };
        let rows = self
            .top
            .iter()
            .map(|f| (f.path.clone(), f.counts.map_or_else(|| "binary".to_string(), |(a, r)| format!("+{} −{}", fmt_count(a.into()), fmt_count(r.into())))))
            .collect();
        let more = (self.files as usize).checked_sub(self.top.len()).filter(|n| *n > 0).map(|n| format!("and {n} more"));
        let who = self.who();
        let place = self.landed.as_ref().map(|l| match l {
            Landed::Main(at) if unix(*at).abs_diff(unix(self.authored)) <= 60 => "Committed on main".to_string(),
            Landed::Main(at) => format!("On main since {}", weekday_time(*at)),
            Landed::Off(branch) if branch.is_empty() => "Not on main".into(),
            Landed::Off(branch) => format!("On {branch}, not on main"),
            Landed::OffAs(branch, sha) => format!("On {branch}; on main as {sha}"),
            Landed::Fork(_) => format!("In fork {}, not merged", self.fork.as_deref().unwrap_or_default()),
        });
        let place = match (place, &self.landed, &self.fork) {
            (Some(place), Some(Landed::Main(_)), Some(fork)) => Some(format!("{place}, from fork {fork}")),
            (place, ..) => place,
        };
        let state = match &self.landed {
            Some(Landed::Fork(state)) if !state.is_empty() => Some(state.to_lowercase()),
            _ => None,
        };
        let release = self.release.as_ref().map(|r| match r {
            Release::In(tag) => format!("in {tag}"),
            Release::Pushed => "pushed".into(),
            Release::NotPushed => "not pushed".into(),
        });
        // The release part reads on from the place, so it starts a line only when the place is unknown.
        let release = release.map(|r| if place.is_some() { r } else { r[..1].to_uppercase() + &r[1..] });
        let shipped = place.into_iter().chain(state).chain(release).collect();
        CommitCard { written, files, rows, more, who, shipped }
    }

    /// Where its filled mark goes: when it reached main, or its commit time when the project
    /// has no main branch. None when it is not on main.
    pub fn landed_at(&self) -> Option<SystemTime> {
        match &self.landed {
            Some(Landed::Main(at)) => Some(*at),
            Some(Landed::Off(_) | Landed::OffAs(..) | Landed::Fork(_)) => None,
            None => Some(self.at),
        }
    }
}

/// The facts a commit's tooltip shows, as text.
#[derive(Clone, Debug, PartialEq)]
pub struct CommitCard {
    pub written: String,
    pub files: Option<String>,
    /// Each file's path and its counts, or "binary".
    pub rows: Vec<(String, String)>,
    pub more: Option<String>,
    pub who: Option<String>,
    /// Parts of one line, joined by a dot.
    pub shipped: Vec<String>,
}

#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum RowKind {
    File,
    Hunk,
    Context,
    Add,
    Del,
    Note,
}

/// One line of the diff view. Every row is the same height, so a long diff
/// draws only the rows on screen.
#[derive(Clone)]
pub struct DiffRow {
    pub kind: RowKind,
    pub text: String,
    pub old: Option<u32>,
    pub new: Option<u32>,
    /// For a file row: lines added and removed in that file.
    pub counts: (u32, u32),
    /// For a renamed file's row: its old path. For a note on a mode or on a missing final
    /// newline: Git's exact words, shown on hover.
    pub detail: Option<String>,
}

/// The note under a line that ends its file without a newline.
pub const NO_NEWLINE: &str = "No newline at the end of the file";

/// The notes that say a file was added or deleted, from Git's "new file mode" and "deleted file
/// mode" lines. They repeat what the file's lines already say, so a file's Viewed sum skips them.
pub const NEW_FILE: &str = "New file";
pub const NEW_EMPTY_FILE: &str = "New empty file";
pub const DELETED_FILE: &str = "Deleted";
/// A file became a symbolic link, or a link became a file: Git prints it as a delete and an add.
pub const TYPE_CHANGED: &str = "Type changed";
pub const LINE_ENDINGS: &str = "Only line endings changed";

/// The removed and added lines of one file with their line endings set aside, to tell a change of
/// line endings alone: the same lines both ways, with a different number of carriage returns.
#[derive(Default)]
struct Endings {
    removed: Vec<u64>,
    added: Vec<u64>,
    cr: (usize, usize),
    unread: bool,
}

impl Endings {
    fn line(&mut self, body: &str, cr: bool, added: bool) {
        use std::hash::{DefaultHasher, Hash, Hasher};
        let mut h = DefaultHasher::new();
        body.hash(&mut h);
        if added {
            self.added.push(h.finish());
            self.cr.1 += cr as usize;
        } else {
            self.removed.push(h.finish());
            self.cr.0 += cr as usize;
        }
    }

    /// The note for the file just read, when only its line endings changed.
    fn close(&mut self, rows: &mut Vec<DiffRow>) {
        let was = std::mem::take(self);
        if was.unread || was.removed.is_empty() || was.removed != was.added || was.cr.0 == was.cr.1 {
            return;
        }
        let detail = if was.cr.0 > was.cr.1 { "CRLF → LF" } else { "LF → CRLF" };
        rows.push(DiffRow { kind: RowKind::Note, text: LINE_ENDINGS.into(), old: None, new: None, counts: (0, 0), detail: Some(detail.into()) });
    }
}

pub fn is_file_kind_note(row: &DiffRow) -> bool {
    row.kind == RowKind::Note && matches!(row.text.as_str(), NEW_FILE | NEW_EMPTY_FILE | DELETED_FILE)
}

/// A file's mode change in words: whether it became executable, from Git's octal modes.
fn mode_words(old: &str, new: &str) -> &'static str {
    let exec = |mode: &str| u32::from_str_radix(mode, 8).is_ok_and(|m| m & 0o111 != 0);
    match (exec(old), exec(new)) {
        (false, true) => "Made executable",
        (true, false) => "No longer executable",
        _ => "File mode changed",
    }
}

#[derive(Default)]
pub struct Diff {
    /// Exact before and after object names by binary note row. A zero name is an absent side.
    pub blobs: BTreeMap<usize, [String; 2]>,
    /// Shared with the list that draws them.
    pub rows: Arc<Vec<DiffRow>>,
    pub spans: Arc<Vec<FileSpan>>,
    pub files: u32,
    pub added: u32,
    pub removed: u32,
}

/// Reads the unified diff `git show` prints. Past `max_rows` it stops and says
/// so, because a generated file can run to a million lines.
pub fn parse_diff(text: &str, max_rows: usize) -> Diff {
    parse_patch(text, Some(max_rows), false)
}

/// A hunk header in words: "Lines 38–64" for the lines it covers in the changed file (the old
/// file's for a hunk that only removes), and the function Git named after it. `None` when the
/// text is not a hunk header.
pub fn hunk_label(text: &str) -> Option<(String, String)> {
    let rest = text.strip_prefix("@@ ")?;
    let (ranges, after) = rest.split_once(" @@")?;
    let range = |side: &str| -> Option<(u32, u32)> {
        let (start, count) = side.split_once(',').unwrap_or((side, "1"));
        Some((start.parse().ok()?, count.parse().ok()?))
    };
    let (mut old, mut new) = (None, None);
    for side in ranges.split_whitespace() {
        match side.split_at(1) {
            ("-", r) => old = Some(range(r)?),
            ("+", r) => new = Some(range(r)?),
            _ => return None,
        }
    }
    let (start, count) = new.filter(|n| n.1 > 0).or(old)?;
    let lines = match count {
        0 => format!("After line {start}"),
        1 => format!("Line {start}"),
        n => format!("Lines {start}–{}", start + n - 1),
    };
    // Git names the last line that starts with a letter. In a plain text file that is any line,
    // so it is kept only when it reads as code or a heading.
    let after = after.trim();
    let code = after.contains(['(', '{', ':', '=', '<', '#', '[', ';'])
        || ["class ", "module ", "struct ", "interface ", "def ", "type ", "func ", "fn ", "enum ", "trait ", "impl "].iter().any(|k| after.starts_with(k));
    Some((lines, if code { after.to_string() } else { String::new() }))
}

/// A generated file can exhaust its own preview, never the next file's.
pub fn parse_review_diff(text: &str) -> Diff {
    parse_patch(text, None, false)
}

/// Local previews already name the file in the pane header. Retain the
/// staging boundaries and metadata that might be the only change.
pub fn parse_checkout_diff(text: &str) -> Diff {
    parse_patch(text, Some(FILE_PREVIEW_ROWS), true)
}

const FILE_PREVIEW_ROWS: usize = 12_000;

/// Reads the C-style quoted string Git prints for a path with a quote, a backslash, a control
/// character or a byte above ASCII: `"caf\303\251.txt"`. Returns the name and the text after
/// the closing quote, or `None` when `text` does not start with a whole, well-formed one. Bytes
/// that are not UTF-8 read as U+FFFD; a NUL, which no path holds, counts as malformed.
fn unquote_prefix(text: &str) -> Option<(String, &str)> {
    let body = text.strip_prefix('"')?;
    let bytes = body.as_bytes();
    let mut name = Vec::new();
    let mut i = 0;
    while let Some(&b) = bytes.get(i) {
        i += 1;
        name.push(match b {
            b'"' => return Some((String::from_utf8_lossy(&name).into_owned(), &body[i..])),
            b'\\' => {
                let c = *bytes.get(i)?;
                i += 1;
                match c {
                    b'a' => 7,
                    b'b' => 8,
                    b't' => b'\t',
                    b'n' => b'\n',
                    b'v' => 11,
                    b'f' => 12,
                    b'r' => b'\r',
                    b'"' | b'\\' => c,
                    // Three octal digits, the first at most 3, so the byte never overflows.
                    b'0'..=b'3' => {
                        let rest = bytes.get(i..i + 2)?;
                        if !rest.iter().all(|d| (b'0'..=b'7').contains(d)) {
                            return None;
                        }
                        i += 2;
                        let byte = (c - b'0') * 64 + (rest[0] - b'0') * 8 + (rest[1] - b'0');
                        if byte == 0 {
                            return None;
                        }
                        byte
                    }
                    _ => return None,
                }
            }
            b => b,
        });
    }
    None
}

/// A path as Git printed it in a diff: decoded when Git quoted it, as it is otherwise, and as
/// it is when the quoting is malformed.
pub fn git_path(text: &str) -> String {
    match unquote_prefix(text) {
        Some((name, "")) => name,
        _ => text.to_string(),
    }
}

/// The new path of a `diff --git a/<old> b/<new>` header, either side quoted or not.
fn header_path(rest: &str) -> String {
    let new = if let Some((_, after)) = unquote_prefix(rest) {
        // A quoted old path ends at its quote: the new one follows one space later.
        after.strip_prefix(' ').map(git_path)
    } else if rest.ends_with('"') {
        // An unquoted old path and a quoted new one: the new one is the quoted tail that reads whole.
        // text: reads git's output
        rest.match_indices(" \"b/").map(|(i, _)| &rest[i + 1..]).find_map(|tail| unquote_prefix(tail).filter(|(_, after)| after.is_empty()).map(|(name, _)| name))
    } else {
        None
    };
    let new = new.unwrap_or_else(|| rest.rsplit_once(" b/").map_or(rest, |p| p.1).to_string());
    match new.strip_prefix("b/") {
        Some(path) => path.to_string(),
        None => new,
    }
}

/// Whether `c` is a character that draws as nothing or reorders the text around it, so a line
/// can read one way and run another (the trick known as Trojan Source). The list is Unicode's
/// Default_Ignorable_Code_Point property (DerivedCoreProperties.txt: the bidirectional controls
/// and marks, zero width and invisible fillers, variation selectors, the deprecated format
/// characters, the tag characters and the rest of plane 14's first block), so it can be checked
/// against that file, plus three that the property leaves out: U+2028 and U+2029 (line and
/// paragraph separators) and U+FFF9 to U+FFFB (interlinear annotation anchors, which also draw as
/// nothing). The one list every drawn name, answer and diff line is checked against; a name or an
/// answer counts every listed character, and a diff line spares only emoji (`marked_in_line`).
pub fn hidden_char(c: char) -> bool {
    matches!(
        c,
        '\u{ad}'
            | '\u{34f}'
            | '\u{61c}'
            | '\u{115f}'
            | '\u{1160}'
            | '\u{17b4}'
            | '\u{17b5}'
            | '\u{180b}'..='\u{180f}'
            | '\u{200b}'..='\u{200f}'
            | '\u{2028}'..='\u{202e}'
            | '\u{2060}'..='\u{206f}'
            | '\u{3164}'
            | '\u{fe00}'..='\u{fe0f}'
            | '\u{feff}'
            | '\u{ffa0}'
            | '\u{fff0}'..='\u{fffb}'
            | '\u{1bca0}'..='\u{1bca3}'
            | '\u{1d173}'..='\u{1d17a}'
            | '\u{e0000}'..='\u{e0fff}'
    )
}

/// A character an emoji sequence is built from: symbols and pictographs, including the skin tone
/// modifiers and the regional indicators of a flag.
fn pictograph(c: char) -> bool {
    matches!(
        c as u32,
        0xa9 | 0xae
            | 0x203c
            | 0x2049
            | 0x2122
            | 0x2139
            | 0x2190..=0x21ff
            | 0x2300..=0x23ff
            | 0x2460..=0x24ff
            | 0x25a0..=0x25ff
            | 0x2600..=0x27bf
            | 0x2900..=0x297f
            | 0x2b00..=0x2bff
            | 0x3030
            | 0x303d
            | 0x3297
            | 0x3299
            | 0x1f000..=0x1faff
    )
}

/// Whether a diff line draws `c`, at byte `at` of `line`, as a mark. `before` is the character
/// drawn as it is just before it: `None` at the start of the line or after a marked character.
///
/// Marked: every `hidden_char`, and every control character, which draws as nothing too (ESC,
/// backspace, form feed, DEL, the C1 controls, a CR inside the line), so "admin" and "admin\u{1}"
/// would read the same. A tab is never marked, and neither is a CR that ends the line: that is a
/// Windows line ending.
///
/// Emoji alone keep their joiner and selector: U+FE0F right after a pictograph drawn as it is, or
/// after an ASCII digit, `#` or `*` that U+20E3 follows (a keycap); U+200D between a pictograph (or
/// a U+FE0F left as it is) and a pictograph. After a letter of any script, punctuation or a
/// combining mark, either one is invisible and makes two different words read the same, so it is
/// marked. The known cost: a joiner a script uses inside a word, such as after a virama in
/// Devanagari or between Arabic letters, shows as a token, as U+200C always does.
fn marked_in_line(line: &str, at: usize, c: char, before: Option<char>) -> bool {
    let next = || line[at + c.len_utf8()..].chars().next();
    match c {
        '\u{fe0f}' => !before.is_some_and(|b| pictograph(b) || (matches!(b, '0'..='9' | '#' | '*') && next() == Some('\u{20e3}'))),
        '\u{200d}' => !(before.is_some_and(|b| pictograph(b) || b == '\u{fe0f}') && next().is_some_and(pictograph)),
        _ => hidden_char(c) || (c.is_control() && c != '\t' && !(c == '\r' && at + 1 == line.len())),
    }
}

/// Whether a diff line holds a character `marked_in_line` marks. One pass, no allocation.
pub fn has_hidden(line: &str) -> bool {
    let mut before = None;
    line.char_indices().any(|(i, c)| {
        let hidden = marked_in_line(line, i, c, before);
        before = (!hidden).then_some(c);
        hidden
    })
}

/// A diff line as it is drawn when it holds a character `marked_in_line` marks: each one as its
/// code in a token, `<U+202E>`, which neither hides nor reorders, with the tokens' byte ranges in
/// the drawn text for their color. `None` for a line with none, after one pass and no allocation.
/// Only the drawing uses it: search, copy and a comment's quote keep the row's real text.
pub fn marked_line(line: &str) -> Option<(String, Vec<std::ops::Range<usize>>)> {
    use std::fmt::Write;
    let mut before = None;
    let mut out: Option<(String, Vec<std::ops::Range<usize>>)> = None;
    for (i, c) in line.char_indices() {
        if marked_in_line(line, i, c, before) {
            let (text, marks) = out.get_or_insert_with(|| (line[..i].to_string(), Vec::new()));
            let start = text.len();
            let _ = write!(text, "<U+{:04X}>", c as u32);
            marks.push(start..text.len());
            before = None;
        } else {
            if let Some((text, _)) = &mut out {
                text.push(c);
            }
            before = Some(c);
        }
    }
    out
}

/// A diff line's text as drawn, without the marks' colors: for a quote of code drawn as plain text.
pub fn shown_line(line: &str) -> std::borrow::Cow<'_, str> {
    marked_line(line).map_or(std::borrow::Cow::Borrowed(line), |(text, _)| std::borrow::Cow::Owned(text))
}

/// Text a box wrote, as it goes to the clipboard: without the characters that act in a terminal
/// it is pasted into or make a pasted command differ from the one read. Left out: every control
/// character but the line break and the tab (ESC, backspace, a carriage return), the marks that
/// turn text around (U+202A to U+202E, U+2066 to U+2069), and three that take no room and that no
/// writing needs (U+200B, U+2060, U+FEFF). Narrower than `hidden_char` on purpose: the joiners of
/// Persian and Indic words and of emoji, the direction marks of mixed Hebrew or Arabic and Latin
/// text, variation selectors and a flag's tag characters are part of what was written.
pub fn copied(text: &str) -> String {
    let left_out = |c: char| (c.is_control() && c != '\n' && c != '\t') || matches!(c, '\u{202a}'..='\u{202e}' | '\u{2066}'..='\u{2069}' | '\u{200b}' | '\u{2060}' | '\u{feff}');
    text.chars().filter(|c| !left_out(*c)).collect()
}

/// What a program printed for a terminal, without the codes it wrote for the terminal itself:
/// a whole color or cursor code (`ESC [ … letter`) and a whole string (`ESC ]`, `P`, `X`, `^`,
/// `_` up to BEL, `ESC \` or the line's end), not only its ESC. For text that is copied, where
/// `ESC[31m` with its ESC gone would still paste as `[31m`.
pub fn without_codes(text: &str) -> String {
    let mut out = String::with_capacity(text.len());
    let mut chars = text.chars().peekable();
    while let Some(c) = chars.next() {
        if c != '\u{1b}' {
            out.push(c);
            continue;
        }
        match chars.next() {
            Some('[') => {
                // Parameters, then one final character. A line break ends a code that has none.
                while let Some(e) = chars.next_if(|e| *e != '\n') {
                    if ('@'..='~').contains(&e) {
                        break;
                    }
                }
            }
            Some(']' | 'P' | 'X' | '^' | '_') => {
                while let Some(e) = chars.next_if(|e| *e != '\n') {
                    if e == '\u{7}' || (e == '\u{1b}' && chars.next_if_eq(&'\\').is_some()) {
                        break;
                    }
                }
            }
            // The choice of a character set and its like: one more character belongs to it.
            Some(' ' | '#' | '%' | '(' | ')' | '*' | '+') => {
                chars.next_if(|e| *e != '\n');
            }
            Some('\n') => out.push('\n'),
            _ => {}
        }
    }
    out
}

/// A path on one line, to draw: a name may hold a tab or a newline, which would break the row.
/// Each control character shows as its visible symbol (␉ for a tab, ␊ for a newline). A
/// character that is invisible or reorders the text around it (`hidden_char`), such as U+202E
/// that makes "evil\u{202e}gnp.exe" read as "evilexe.png", shows as U+FFFD, which does neither.
pub fn path_line(path: &str) -> String {
    path.chars()
        .map(|c| match c {
            '\u{0}'..='\u{1f}' => char::from_u32(0x2400 + c as u32).unwrap_or('\u{fffd}'),
            '\u{7f}' => '\u{2421}',
            c if hidden_char(c) || c.is_control() => '\u{fffd}',
            c => c,
        })
        .collect()
}

/// Whether a path from Git's output names a file inside the folder: not empty, not absolute,
/// and no empty, `.` or `..` part. A crafted tree can hold a `..` entry.
pub fn path_stays_inside(path: &str) -> bool {
    !path.is_empty() && !path.starts_with('/') && path.split('/').all(|part| !matches!(part, "" | "." | ".."))
}

pub fn full_object_name(id: &str) -> bool {
    matches!(id.len(), 40 | 64) && id.bytes().all(|b| b.is_ascii_hexdigit())
}

fn parse_patch(text: &str, max_rows: Option<usize>, local: bool) -> Diff {
    use std::hash::{DefaultHasher, Hash, Hasher};

    let mut d = Diff::default();
    let mut tails = BTreeMap::<usize, DefaultHasher>::new();
    let mut rows: Vec<DiffRow> = Vec::new();
    let (mut old, mut new) = (0u32, 0u32);
    let mut file_row: Option<usize> = None;
    let mut index = None;
    let mut in_hunk = false;
    let mut old_mode: Option<String> = None;
    // The "New file" note of the file being read, until a hunk or a binary line shows it has content.
    let mut new_note: Option<usize> = None;
    // Set between the two sections Git prints for one path whose type changed.
    let mut retyped = false;
    let mut endings = Endings::default();
    let say_empty = |rows: &mut Vec<DiffRow>, note: &mut Option<usize>| {
        if let Some(i) = note.take() {
            rows[i].text = NEW_EMPTY_FILE.into();
        }
    };
    for raw in text.split_inclusive('\n') {
        // Git ends each of its lines with a bare newline, so a carriage return before it belongs
        // to the file's own line. It is not drawn, and is counted to tell a change of line endings.
        let raw = raw.strip_suffix('\n').unwrap_or(raw);
        let (line, cr) = match raw.strip_suffix('\r') {
            Some(line) => (line, true),
            None => (raw, false),
        };
        if max_rows.is_some_and(|limit| rows.len() >= limit) {
            // The file may go on past the cut: do not call it empty.
            new_note = None;
            rows.push(DiffRow {
                kind: RowKind::Note,
                text: if local { "Preview truncated" } else { "The rest of this diff is not shown." }.into(),
                old: None,
                new: None,
                counts: (0, 0),
                detail: None,
            });
            break;
        }
        if max_rows.is_none()
            && let Some(i) = file_row
            && rows.len() > i + FILE_PREVIEW_ROWS
            && !line.starts_with("diff --git ")
        {
            if rows.len() == i + FILE_PREVIEW_ROWS + 1 {
                rows.push(DiffRow { kind: RowKind::Note, text: "File preview truncated".into(), old: None, new: None, counts: (0, 0), detail: None });
            }
            line.hash(tails.entry(i).or_default());
            endings.unread = true;
            // Keep the file and review totals accurate even past the preview.
            if line.starts_with('+') {
                d.added += 1;
                rows[i].counts.0 += 1;
            } else if line.starts_with('-') {
                d.removed += 1;
                rows[i].counts.1 += 1;
            }
            continue;
        }
        if let Some(mode) = line.strip_prefix("old mode ") {
            old_mode = Some(mode.to_string());
        } else if let Some(mode) = line.strip_prefix("new mode ") {
            // Git prints both lines, the old one first; a lone one is not a change to show.
            if let Some(was) = old_mode.take() {
                let detail = Some(format!("Mode {was} → {mode}"));
                rows.push(DiffRow { kind: RowKind::Note, text: mode_words(&was, mode).into(), old: None, new: None, counts: (0, 0), detail });
            }
        } else if line.starts_with("\\ No newline") {
            // It follows the line it is about: a removed line is the old file's last, an added one the new file's.
            let side = match rows.last().map(|r| r.kind) {
                Some(RowKind::Del) => "The old file ends without a newline",
                Some(RowKind::Add) => "The new file ends without a newline",
                _ => "Neither file ends with a newline",
            };
            rows.push(DiffRow { kind: RowKind::Note, text: NO_NEWLINE.into(), old: None, new: None, counts: (0, 0), detail: Some(side.into()) });
        } else if let (Some(from), Some(i)) = (line.strip_prefix("rename from "), file_row.filter(|_| !in_hunk)) {
            rows[i].detail = Some(git_path(from));
        } else if let (Some(to), Some(i)) = (line.strip_prefix("rename to "), file_row.filter(|_| !in_hunk)) {
            // The header joins both paths with a space, so a path with " b/" in it reads whole only here.
            rows[i].text = git_path(to);
        } else if let (Some(to), Some(i)) = (line.strip_prefix("+++ "), file_row.filter(|_| !in_hunk)) {
            // Git ends an unquoted path that has a space with a tab.
            if let Some(path) = git_path(to.strip_suffix('\t').unwrap_or(to)).strip_prefix("b/") {
                rows[i].text = path.to_string();
            }
        } else if let (true, Some(mode), Some(i)) = (retyped, line.strip_prefix("new file mode "), file_row.filter(|_| !in_hunk)) {
            retyped = false;
            match rows[i + 1..].iter_mut().find(|r| r.kind == RowKind::Note && r.text == DELETED_FILE) {
                Some(note) => {
                    let was = note.detail.as_deref().and_then(|d| d.strip_prefix("Mode ")).unwrap_or("").to_string();
                    note.text = TYPE_CHANGED.into();
                    note.detail = Some(format!("Mode {was} → {mode}"));
                }
                None => rows.push(DiffRow { kind: RowKind::Note, text: TYPE_CHANGED.into(), old: None, new: None, counts: (0, 0), detail: Some(format!("Mode {mode}")) }),
            }
        } else if let (false, Some(mode), Some(_)) = (local, line.strip_prefix("new file mode "), file_row.filter(|_| !in_hunk)) {
            // Uncommitted changes says a file is new in its file list, and reads its own "New file"
            // note as the start of an untracked file's lines: only commit and fork diffs add these.
            new_note = Some(rows.len());
            rows.push(DiffRow { kind: RowKind::Note, text: NEW_FILE.into(), old: None, new: None, counts: (0, 0), detail: Some(format!("Mode {mode}")) });
        } else if let (false, Some(mode), Some(_)) = (local, line.strip_prefix("deleted file mode "), file_row.filter(|_| !in_hunk)) {
            rows.push(DiffRow { kind: RowKind::Note, text: DELETED_FILE.into(), old: None, new: None, counts: (0, 0), detail: Some(format!("Mode {mode}")) });
        } else if local
            && (matches!(line, "Staged" | "Working tree" | "New file" | "Preview truncated")
                || (file_row.is_none() && !in_hunk && !line.starts_with("diff --git ")))
        {
            if line == "New file" {
                in_hunk = true;
                new = 1;
            }
            rows.push(DiffRow { kind: RowKind::Note, text: line.into(), old: None, new: None, counts: (0, 0), detail: None });
        } else if let Some(rest) = line.strip_prefix("diff --git ") {
            say_empty(&mut rows, &mut new_note);
            in_hunk = false;
            old_mode = None;
            index = None;
            let path = header_path(rest);
            // A file whose type changed comes as two sections for one path: a delete, then an
            // add. It is one file, with one row, one Viewed mark and both sections' lines.
            if file_row.is_some_and(|i| rows[i].text == path) {
                retyped = true;
                continue;
            }
            retyped = false;
            endings.close(&mut rows);
            d.files += 1;
            file_row = Some(rows.len());
            rows.push(DiffRow { kind: RowKind::File, text: path, old: None, new: None, counts: (0, 0), detail: None });
        } else if line.starts_with("@@") {
            in_hunk = true;
            new_note = None;
            // @@ -12,7 +12,9 @@ func name
            let mut parts = line.split(' ');
            let from = parts.nth(1).unwrap_or("-0");
            let to = parts.next().unwrap_or("+0");
            old = from.trim_start_matches('-').split(',').next().and_then(|n| n.parse().ok()).unwrap_or(0);
            new = to.trim_start_matches('+').split(',').next().and_then(|n| n.parse().ok()).unwrap_or(0);
            rows.push(DiffRow { kind: RowKind::Hunk, text: line.to_string(), old: None, new: None, counts: (0, 0), detail: None });
        } else if let Some(names) = line.strip_prefix("index ") {
            index = names.split_whitespace().next().and_then(|pair| pair.split_once(".."));
        } else if (!in_hunk && (file_row.is_none() || line.starts_with("--- ") || line.starts_with("+++ ")))
            || line.starts_with("new file")
            || line.starts_with("deleted file")
            || line.starts_with("similarity ")
            || line.starts_with("rename ")
        {
            continue;
        } else if line.starts_with("Binary files") {
            new_note = None;
            if !local
                && let (Some(i), Some((a, b))) = (file_row, index.take())
                && a.len() == b.len()
                && [a, b].into_iter().all(full_object_name)
            {
                // A changed picture must clear Viewed even when the displayed note stays the same.
                (a, b).hash(tails.entry(i).or_default());
                d.blobs.insert(rows.len(), [a.to_owned(), b.to_owned()]);
            }
            rows.push(DiffRow { kind: RowKind::Note, text: "Binary file".into(), old: None, new: None, counts: (0, 0), detail: None });
        } else if let Some(body) = line.strip_prefix('+') {
            d.added += 1;
            if let Some(i) = file_row {
                rows[i].counts.0 += 1;
            }
            endings.line(body, cr, true);
            rows.push(DiffRow { kind: RowKind::Add, text: body.replace('\t', "    "), old: None, new: Some(new), counts: (0, 0), detail: None });
            new += 1;
        } else if let Some(body) = line.strip_prefix('-') {
            d.removed += 1;
            if let Some(i) = file_row {
                rows[i].counts.1 += 1;
            }
            endings.line(body, cr, false);
            rows.push(DiffRow { kind: RowKind::Del, text: body.replace('\t', "    "), old: Some(old), new: None, counts: (0, 0), detail: None });
            old += 1;
        } else if let Some(body) = line.strip_prefix(' ') {
            rows.push(DiffRow { kind: RowKind::Context, text: body.replace('\t', "    "), old: Some(old), new: Some(new), counts: (0, 0), detail: None });
            old += 1;
            new += 1;
        }
    }
    say_empty(&mut rows, &mut new_note);
    endings.close(&mut rows);
    if local {
        rows.retain(|r| r.kind != RowKind::File);
    } else if max_rows.is_none() {
        let mut spans = file_spans(&rows);
        // An edit beyond the preview must also clear a previous Viewed mark.
        for span in &mut spans {
            if let Some(tail) = tails.get_mut(&span.row) {
                span.sum.hash(tail);
                span.sum = tail.finish();
            }
        }
        d.spans = Arc::new(spans);
    }
    d.rows = Arc::new(rows);
    d
}

/// A person's comment on one line of a diff.
#[derive(Clone, PartialEq)]
pub struct Comment {
    /// The row it sits under, in the diff as it was last read. `None` once
    /// that line is no longer in the diff.
    pub row: Option<usize>,
    pub file: String,
    /// The line in the new file, or in the old file for a removed line.
    pub line: u32,
    pub removed: bool,
    /// The line it is about, as the diff showed it.
    pub code: String,
    pub text: String,
    /// Where it went once sent: a task's id, or "the fork's agent".
    pub sent: Option<String>,
    /// For a comment on several lines: the lines above the one it sits
    /// under, and the number of the first.
    pub above: Vec<String>,
    pub first: u32,
    /// Its number in the fork's review, which the agent answers it by. 0 on a commit's comment.
    pub id: u32,
    /// What was said under it since: the agent's answers and the person's replies, in order.
    pub replies: Vec<Reply>,
    /// The person closed the thread.
    pub resolved: bool,
    /// The agent opened this thread: a note on a line, with no comment of the person's.
    pub noted: bool,
    /// A question about the lines, not a request to change them.
    pub question: bool,
    /// A finding of an agent that read the fork first. It is the person's to send on to the
    /// fork's agent, or to dismiss.
    pub suggested: bool,
    /// For a finding: the sum of its file's changed lines when it was placed. 0 until then.
    pub seen: u64,
    /// The file's change is another one than the finding was about, so it may be fixed already.
    pub outdated: bool,
}

/// A finding that still speaks of the change as it is.
pub fn stands(c: &Comment) -> bool {
    c.suggested && !c.outdated
}

/// A sum of one file's changed lines, the same in every run of the app: it is saved with a finding.
fn change_sum<'a>(rows: impl Iterator<Item = &'a DiffRow>) -> u64 {
    let mut sum = 0xcbf2_9ce4_8422_2325u64;
    for row in rows {
        let sign = match row.kind {
            RowKind::Add => b'+',
            RowKind::Del => b'-',
            _ => continue,
        };
        for b in std::iter::once(sign).chain(row.text.bytes()).chain(std::iter::once(b'\n')) {
            sum = (sum ^ b as u64).wrapping_mul(0x100_0000_01b3);
        }
    }
    sum
}

/// What the agent did about a comment, as it says in its answer.
#[derive(Clone, Copy, PartialEq, Debug)]
pub enum ReplyKind {
    Said,
    Fixed,
    Disagrees,
    Asks,
}

/// One answer in a comment's thread.
#[derive(Clone, PartialEq, Debug)]
pub struct Reply {
    /// The person's, not the agent's.
    pub mine: bool,
    pub kind: ReplyKind,
    pub text: String,
    /// The commit an agent's fix is in, when it named one.
    pub commit: String,
    /// A reply of the person's that went to the agent. An agent's answer is always sent.
    pub sent: bool,
}

/// Where a comment's thread stands.
#[derive(Clone, Copy, PartialEq, Debug)]
pub enum ThreadState {
    /// Written and not sent.
    Draft,
    /// Sent, and the agent has not answered it.
    Waiting,
    Fixed,
    Disagrees,
    /// The agent asked the person something, or left a note.
    Asks,
    /// The person replied and has not sent it.
    Replying,
    /// The agent answered a question.
    Answered,
    /// A first reader's finding, not sent on yet.
    Suggested,
    Resolved,
}

impl Comment {
    pub fn state(&self) -> ThreadState {
        if self.resolved {
            return ThreadState::Resolved;
        }
        if self.suggested {
            return ThreadState::Suggested;
        }
        if self.sent.is_none() && !self.noted {
            return ThreadState::Draft;
        }
        match self.replies.last() {
            None if self.noted => ThreadState::Asks,
            None => ThreadState::Waiting,
            Some(r) if r.mine && !r.sent => ThreadState::Replying,
            Some(r) if r.mine => ThreadState::Waiting,
            Some(r) => match r.kind {
                ReplyKind::Fixed => ThreadState::Fixed,
                ReplyKind::Disagrees => ThreadState::Disagrees,
                ReplyKind::Asks => ThreadState::Asks,
                ReplyKind::Said => ThreadState::Answered,
            },
        }
    }

    /// Something in the thread still has to go to the agent.
    pub fn unsent(&self) -> bool {
        !self.suggested && ((self.sent.is_none() && !self.noted) || self.replies.iter().any(|r| r.mine && !r.sent))
    }

    /// What discarding the review drops from this thread: the comment itself while it is unsent,
    /// and each of the person's replies not yet sent.
    pub fn unsent_parts(&self) -> usize {
        usize::from(self.sent.is_none() && !self.noted && !self.suggested) + self.replies.iter().filter(|r| r.mine && !r.sent).count()
    }

    /// The thread still asks something of the person or the agent.
    pub fn open(&self) -> bool {
        matches!(self.state(), ThreadState::Waiting | ThreadState::Disagrees | ThreadState::Asks | ThreadState::Replying)
    }

    pub fn place(&self) -> String {
        if self.above.is_empty() { format!("{}:{}", self.file, self.line) } else { format!("{}:{}-{}", self.file, self.first, self.line) }
    }

    /// The comment as an agent should read it: where, the line, what is asked.
    /// The comment as it is written into a task file: its place, the code, then the comment as
    /// a quote. A task file is read by people too, so each part is its own paragraph.
    pub fn brief_md(&self) -> String {
        let said: String = self.text.trim().lines().map(|l| format!("> {l}")).collect::<Vec<_>>().join("\n");
        if !self.above.is_empty() {
            let code: String = self.above.iter().chain([&self.code]).map(|l| format!("{}\n", l.chars().take(160).collect::<String>())).collect();
            return format!("`{}`, these lines:\n\n```\n{code}```\n\n{said}", self.place());
        }
        let line = if self.removed { "removed line" } else { "line" };
        format!("`{}` on the {line} {}\n\n{said}", self.place(), code_quote(&self.code))
    }

    pub fn brief(&self) -> String {
        if !self.above.is_empty() {
            let code: String =
                self.above.iter().chain([&self.code]).map(|l| format!("    {}\n", l.chars().take(160).collect::<String>())).collect();
            return format!("`{}`, these lines:\n{code}Comment: {}", self.place(), self.text.trim());
        }
        let line = if self.removed { "removed line" } else { "line" };
        format!("`{}` on the {line} {}\nComment: {}", self.place(), code_quote(&self.code), self.text.trim())
    }
}

/// A line of code inside a sentence. Cut short when long, and fenced with
/// more backticks than it contains, so it stays one quote.
pub fn code_quote(code: &str) -> String {
    let mut code: String = code.trim().chars().take(160).collect();
    if code.is_empty() {
        code = "(blank line)".into();
    }
    let fence = if code.contains('`') { "``" } else { "`" };
    format!("{fence}{code}{fence}")
}

/// The file a diff row belongs to, and the line a comment on it names.
pub fn row_place(rows: &[DiffRow], ix: usize) -> Option<(String, u32, bool)> {
    let row = rows.get(ix)?;
    let (line, removed) = match row.kind {
        RowKind::Add | RowKind::Context => (row.new?, false),
        RowKind::Del => (row.old?, true),
        _ => return None,
    };
    let file = rows[..ix].iter().rev().find(|r| r.kind == RowKind::File)?.text.clone();
    Some((file, line, removed))
}

/// The rows a comment covers when it starts on `anchor` and is dragged to
/// `to`: lines of code that follow each other, so it stops at the edge of a
/// hunk or a file.
pub fn span(rows: &[DiffRow], anchor: usize, to: usize) -> (usize, usize) {
    let code = |i: usize| rows.get(i).is_some_and(|r| matches!(r.kind, RowKind::Add | RowKind::Del | RowKind::Context));
    let mut end = anchor;
    while end != to {
        let next = if to > end { end + 1 } else { end - 1 };
        if !code(next) {
            break;
        }
        end = next;
    }
    (anchor.min(end), anchor.max(end))
}

/// One file of a diff: its header row, the row after its last, and a sum of
/// its lines that changes when the file's diff does.
pub struct FileSpan {
    pub row: usize,
    pub end: usize,
    pub path: String,
    pub sum: u64,
    /// Its lines that hold a character `hidden_char` marks, counted once when the diff is read.
    pub hidden: u32,
}

pub fn file_spans(rows: &[DiffRow]) -> Vec<FileSpan> {
    use std::hash::{Hash, Hasher};
    let mut out: Vec<FileSpan> = Vec::new();
    let mut hasher = std::collections::hash_map::DefaultHasher::new();
    for (ix, row) in rows.iter().enumerate() {
        if row.kind == RowKind::File {
            if let Some(last) = out.last_mut() {
                last.end = ix;
                last.sum = hasher.finish();
            }
            hasher = std::collections::hash_map::DefaultHasher::new();
            // A file renamed from another path is another change, even with the same lines. Only
            // a rename adds to the sum, so a mark on any other file stays.
            if let Some(from) = &row.detail {
                from.hash(&mut hasher);
            }
            out.push(FileSpan { row: ix, end: rows.len(), path: row.text.clone(), sum: 0, hidden: 0 });
        } else if !is_file_kind_note(row) {
            (row.kind as u8, &row.text).hash(&mut hasher);
            if let Some(last) = out.last_mut().filter(|_| row.kind != RowKind::Note && has_hidden(&row.text)) {
                last.hidden += 1;
            }
        }
    }
    if let Some(last) = out.last_mut() {
        last.sum = hasher.finish();
    }
    out
}

/// What a file is remembered as viewed under: the project and the path.
pub fn viewed_key(project: &str, path: &str) -> u64 {
    use std::hash::{Hash, Hasher};
    let mut hasher = std::collections::hash_map::DefaultHasher::new();
    (project, path).hash(&mut hasher);
    hasher.finish()
}

/// Puts each comment back on its line after the diff was read again: the row
/// in the same file with the same text, nearest to where it was. A comment
/// whose line is gone keeps its words and loses its row.
pub fn reanchor(comments: &mut [Comment], rows: &[DiffRow]) {
    if comments.is_empty() {
        return;
    }
    // A path can appear more than once. Keep its ranges in diff order for tied matches.
    let mut files = std::collections::HashMap::<_, Vec<_>>::new();
    let mut start = 0;
    for group in rows.chunk_by(|_, next| next.kind != RowKind::File) {
        let file = if group[0].kind == RowKind::File { group[0].text.as_str() } else { "" };
        files.entry(file).or_default().push(start..start + group.len());
        start += group.len();
    }
    for c in comments {
        let indices = files.get(c.file.as_str()).into_iter().flatten().cloned().flatten();
        if c.suggested && !rows.is_empty() {
            let sum = change_sum(indices.clone().map(|i| &rows[i]).skip_while(|r| r.kind != RowKind::File));
            if c.seen == 0 {
                c.seen = sum;
            }
            c.outdated = c.seen != sum;
        }
        let mut best: Option<(u32, usize)> = None;
        for ix in indices {
            let row = &rows[ix];
            let line = match row.kind {
                RowKind::Del if c.removed => row.old,
                RowKind::Add | RowKind::Context if !c.removed => row.new,
                _ => None,
            };
            let Some(line) = line else { continue };
            // An agent's note names a line and quotes nothing: it sits on that very line.
            if row.text == c.code || (c.noted && c.code.is_empty() && line == c.line) {
                let far = line.abs_diff(c.line);
                if best.is_none_or(|b| far < b.0) {
                    best = Some((far, ix));
                    if far == 0 {
                        break;
                    }
                }
            }
        }
        c.row = best.map(|b| b.1);
        if let Some((_, ix)) = best {
            if c.noted && c.code.is_empty() {
                c.code = rows[ix].text.clone();
            }
            let line = if c.removed { rows[ix].old } else { rows[ix].new }.unwrap_or(c.line);
            c.first = (c.first + line).saturating_sub(c.line).max(1);
            c.line = line;
        }
    }
}

/// One line of at most `max` characters, for a title or a checklist item.
pub fn short(text: &str, max: usize) -> String {
    let mut chars = text.split_whitespace().enumerate().flat_map(|(i, word)| (i > 0).then_some(' ').into_iter().chain(word.chars()));
    let mut title: String = chars.by_ref().take(max).collect();
    if max > 0 && chars.next().is_some() {
        title.pop();
        if title.ends_with(' ') {
            title.pop();
        }
        title.push('…');
    }
    title
}

/// A folder name never contains a slash. Only collisions across queues use a
/// queue-qualified key in the window. co:op takes the two parts separately.
pub fn task_target(key: &str) -> (Option<&str>, &str) {
    key.rsplit_once('/').map_or((None, key), |(queue, id)| (Some(queue), id))
}

/// A backlog key can change when an identically named task appears in another
/// queue. Keep the owner and folder shown when Delete was pressed.
#[derive(Clone, PartialEq)]
pub struct BacklogIdea {
    pub project: String,
    pub dir: String,
    pub key: String,
    pub title: String,
    queue: String,
    path: String,
    digest: Option<Arc<str>>,
}

impl BacklogIdea {
    pub fn from_card(p: &Project, t: &Task) -> Self {
        Self {
            project: p.name.clone(),
            dir: p.path.clone(),
            key: t.id.clone(),
            title: t.title.clone(),
            queue: t.more.queue.clone(),
            path: t.path.clone(),
            digest: t.more.idea_digest.clone(),
        }
    }

    pub fn matches(&self, p: &Project, t: &Task) -> bool {
        t.more.backlog && self.key == t.id && *self == Self::from_card(p, t)
    }

    pub fn remove_command(&self) -> Option<Vec<String>> {
        let (queue, id) = task_target(&self.key);
        let path = std::path::Path::new(&self.dir).join(&self.queue).join("xx_backlog").join(id);
        if self.queue.is_empty() || queue.is_some_and(|q| q != self.queue) || path != std::path::Path::new(&self.path) || id.starts_with('-') {
            return None;
        }
        Some(vec!["coop".into(), "backlog".into(), "rm".into(), id.into(), "--tasks".into(), self.queue.clone(), "--if-unchanged".into(), self.digest.as_ref()?.to_string(), "--yes".into()])
    }
}

#[derive(Default)]
pub enum DeleteRequest {
    #[default]
    None,
    Tasks(Vec<(String, String, String)>),
    Idea(BacklogIdea),
}

impl DeleteRequest {
    pub fn tasks(&self) -> &[(String, String, String)] {
        match self {
            Self::Tasks(tasks) => tasks,
            _ => &[],
        }
    }

    pub fn is_empty(&self) -> bool {
        matches!(self, Self::None)
    }

    pub fn clear(&mut self) {
        *self = Self::None;
    }
}

pub fn task_command(verb: &str, key: &str) -> Vec<String> {
    let (queue, id) = task_target(key);
    let family = if verb == "promote" { "backlog" } else { "tasks" };
    let mut argv = vec!["coop".to_owned(), family.into(), verb.into(), task_text_arg(id)];
    if let Some(queue) = queue {
        argv.extend(["--tasks".into(), queue.into()]);
    }
    argv
}

pub fn task_answer_command(key: &str, answer: &str) -> Vec<String> {
    let mut argv = task_command("unblock", key);
    argv.push(task_text_arg(answer));
    argv
}

/// Send the same question the button or draft was bound to. The CLI checks
/// again under the owner lock, after the last status refresh.
pub fn bound_answer_command(id: &str, answer: &str, binding: &str) -> Vec<String> {
    let mut argv = task_answer_command(id, answer);
    if let Some((number, key)) = binding.split_once(':').filter(|(n, _)| n.parse::<usize>().is_ok()) {
        argv.extend(["--question".into(), number.into(), format!("--if-question={key}")]);
    } else if let Some((number, _)) = binding.split_once('\t').filter(|(n, _)| n.parse::<usize>().is_ok()) {
        argv.extend(["--question".into(), number.into()]);
    }
    argv
}

/// The answer a blocked task's panel sends: the chosen option's text, the words the person
/// typed, or the option then a blank line then the words.
pub fn answer_with_choice(choice: Option<&str>, typed: &str) -> String {
    match (choice.map(str::trim).filter(|c| !c.is_empty()), typed.trim()) {
        (Some(choice), "") => choice.to_string(),
        (Some(choice), typed) => format!("{choice}\n\n{typed}"),
        (None, typed) => typed.to_string(),
    }
}

/// Select a task for a fork or loop without passing a qualified key as a folder name.
pub fn task_flags(key: &str) -> Vec<String> {
    let (queue, id) = task_target(key);
    let mut flags = vec!["--task".into(), id.to_string()];
    if let Some(queue) = queue {
        flags.extend(["--tasks".into(), queue.into()]);
    }
    flags
}

/// co:op parses flags even after positional arguments and has no end-of-options
/// marker here. It trims titles and answers after parsing, so protect leading dashes.
pub fn task_text_arg(text: &str) -> String {
    if text.starts_with('-') { format!(" {text}") } else { text.to_owned() }
}

/// A review as feedback for the worker that takes it next: the note about the whole, then each
/// comment with the line it is on, and each reply to an earlier answer. One piece of text.
pub fn review_feedback(comments: &[Comment], note: &str) -> String {
    let mut parts: Vec<String> = Vec::new();
    if !note.trim().is_empty() {
        parts.push(note.trim().to_string());
    }
    for c in comments.iter().filter(|c| !c.suggested) {
        if c.sent.is_none() && !c.noted {
            parts.push(c.brief());
        }
        let said: Vec<&str> = c.replies.iter().filter(|r| r.mine && !r.sent).map(|r| r.text.trim()).collect();
        if !said.is_empty() && (c.sent.is_some() || c.noted) {
            parts.push(format!("About `{}`: {}", c.place(), said.join(" ")));
        }
    }
    parts.join("\n\n")
}

/// Review comments on a commit that closed a task, as the arguments of `coop tasks reopen`: the
/// task goes back to todo with the comments as its next round.
pub fn reopen_task(closed: &str, sha: &str, subject: &str, comments: &[Comment], note: &str) -> Vec<String> {
    let sha: String = sha.chars().take(12).collect();
    // text: written for an agent or a task file
    let feedback = format!("A person reviewed commit {sha} (\"{}\") after it landed.\n\n{}", short(subject, 120), review_feedback(comments, note));
    let mut argv = task_command("reopen", closed);
    argv.insert(4, task_text_arg(&feedback));
    argv
}

/// A task for a project's agent to set up the checks coop runs before a fork merges, as the
/// arguments of `coop tasks add`. It stands on its own: the agent has not seen this window.
pub fn checks_task() -> Vec<String> {
    [
        "coop",
        "tasks",
        "add",
        "Set up the project checks that run before a fork merges",
        "--context",
        // text: written for an agent or a task file
        "co:op runs the project's checks before it merges a fork, but this project names none, so a merge runs nothing. \
         co:op reads them from `gate:` in .agent/project.yaml (or the COOP_GATE environment variable).",
        "--acceptance",
        // text: written for an agent or a task file
        "`gate:` in .agent/project.yaml runs the project's own tests and linters, and it passes on the current branch.",
        "--acceptance",
        "Not done: a gate that runs nothing or always passes, such as `true`.",
        "--approach",
        "Find the commands the project already uses to test and lint (its build files, CI workflows and README), \
         then name them in `gate:`.",
        "--subtask",
        // text: written for an agent or a task file
        "Find the project's test and lint commands",
        "--subtask",
        "Set gate: in .agent/project.yaml and run it once",
    ]
    .map(String::from)
    .to_vec()
}

/// A task that reverses a change that already landed, as the arguments of `coop tasks add`.
/// `commits` are every commit of the change as (id, subject), newest first; `closed` is the task
/// they closed, if any. The task stands on its own: the agent that takes it has not seen this window,
/// and it must add a commit, never rewrite the ones that landed.
pub fn undo_task(subject: &str, commits: &[(String, String)], closed: &str) -> Vec<String> {
    let listed: Vec<String> = commits.iter().map(|(sha, s)| format!("{} {}", sha.chars().take(12).collect::<String>(), short(s, 100))).collect();
    let (n, noun) = (commits.len(), if commits.len() == 1 { "commit" } else { "commits" });
    // text: written for an agent or a task file
    let mut about = format!("A person asked to undo a change that already landed: \"{}\". It is {n} {noun}, newest first: {}.", short(subject, 120), listed.join("; "));
    if !closed.is_empty() {
        about.push_str(&format!(" The change closed task {closed}. Its folder among the finished tasks holds the original instructions and the notes of the agent that did the work."));
    }
    let shas: Vec<String> = commits.iter().map(|(sha, _)| sha.chars().take(12).collect()).collect();
    [
        "coop".to_string(),
        "tasks".into(),
        "add".into(),
        format!("Undo: {}", short(subject, 80)),
        "--context".into(),
        about,
        "--context".into(),
        "The person reviews and merges this work like any other. Nothing changes on their branch until they merge.".into(),
        "--acceptance".into(),
        // text: written for an agent or a task file
        format!("New commits on top of the current branch reverse exactly what the {noun} above changed, and the project's checks pass."),
        "--acceptance".into(),
        // text: written for an agent or a task file
        "Not done: rewriting history (a reset, a rebase that drops the commits, or a force push), reverting any other commit, or leaving later work that relied on the change broken without saying so in this task's log.".into(),
        "--approach".into(),
        format!(
            "Run git revert --no-commit for {} (newest first), resolve any conflict with later work so that later work keeps working, run the checks, and commit once with a message that names the reverted commits.",
            shas.join(", then ")
        ),
        "--subtask".into(),
        format!("Revert the {noun} and resolve conflicts with later work"),
        "--subtask".into(),
        // text: written for an agent or a task file
        "Run the project's checks and commit the reversal".into(),
    ]
    .to_vec()
}

/// How many of the last output lines go to an agent with "Fix with the agent" or "Ask why".
pub const OUTPUT_TAIL: usize = 40;

/// The end of some output as a fenced block an agent reads: the last `OUTPUT_TAIL` lines, with
/// no control characters (coop refuses them in feedback) and no line long enough to bury the rest.
fn output_tail(lines: &[String]) -> String {
    let end = lines.iter().rposition(|l| !l.trim().is_empty()).map_or(0, |i| i + 1);
    let kept = lines[..end].iter().skip(end.saturating_sub(OUTPUT_TAIL)).map(|l| {
        let clean: String = l.chars().filter(|c| *c == '\t' || !c.is_control()).collect::<String>().replace("```", "'''");
        if clean.chars().count() > 400 { format!("{}…", clean.chars().take(399).collect::<String>()) } else { clean }
    });
    format!("```\n{}\n```", kept.collect::<Vec<_>>().join("\n"))
}

/// What "Fix with the agent" sends a fork's loop about a check that failed on it, as the feedback of
/// `coop fork rework`. It stands on its own: the agent has not seen this window.
pub fn check_fix(check: &str, how: &str, output: &[String]) -> String {
    let mut text = format!(
        // text: written for an agent or a task file
        "The project check \"{}\" failed on this fork's commits: {}. co:op runs it before the fork can merge.",
        short(check, 120),
        short(how, 160)
    );
    if output.iter().any(|l| !l.trim().is_empty()) {
        text.push_str(&format!("\n\nThe end of its output:\n\n{}", output_tail(output)));
    }
    text.push_str(
        // text: written for an agent or a task file
        "\n\nFind the cause, fix it in the fork's code, and run the check again until it passes. \
         Not done: skipping, weakening or deleting the check or a test it runs.",
    );
    text
}

/// What "Ask the agent to describe it" says in a fork's conversation: the plain-words paragraph
/// for the person's users that coop's loop asks for at the end of a task, in the same two labels.
pub fn users_question() -> String {
    format!(
        // text: written for an agent or a task file
        "In one to three plain sentences, for a reader who never reads code, say what a user of this \
         product will notice from this fork's work. Start that line with \"{FOR_USERS}\". If there is \
         something to try, add one line that starts with \"{TRY_IT}\" and the steps on that line. Answer \
         here. Change no code."
    )
}

/// Where the agent's answer to `users_question` stands, read from what it said after it was asked.
#[derive(Debug, PartialEq)]
pub enum UsersAnswer {
    Writing,
    Given { for_users: Vec<String>, try_it: Vec<String> },
    /// The agent stopped, and no message of its answer starts a line with `FOR_USERS`.
    Missing,
}

/// The most of each kind of line the Summary shows from an answer, and the longest line.
const ANSWER_LINES: usize = 4;
const ANSWER_CHARS: usize = 400;

/// One line of the agent's answer as plain text: no escape codes, control characters, or the
/// invisible marks that reorder or hide text.
fn answer_line(raw: &str) -> String {
    plain_line(raw).chars().filter(|&c| !hidden_char(c)).collect()
}

/// Reads the agent's answer to `users_question` from its messages since it was asked, oldest
/// first. The newest message that holds the line wins: the agent may correct itself. At most
/// `ANSWER_LINES` of each kind are kept, each on one line of at most `ANSWER_CHARS`.
pub fn users_answer(said: &[&str], busy: bool) -> UsersAnswer {
    if busy {
        return UsersAnswer::Writing;
    }
    let kept = |lines: Vec<String>| lines.iter().take(ANSWER_LINES).map(|l| short(l, ANSWER_CHARS)).collect();
    for text in said.iter().rev() {
        let mut r = ForkReview { notes: text.lines().map(answer_line).collect(), ..Default::default() };
        split_for_users(&mut r);
        if !r.for_users.is_empty() {
            return UsersAnswer::Given { for_users: kept(r.for_users), try_it: kept(r.try_it) };
        }
    }
    UsersAnswer::Missing
}

/// What "Ask why" says in a fork's conversation about its loop that stopped: coop's reason and the end
/// of the loop's output. It asks for the cause and a fix, not for changes yet.
pub fn loop_question(reason: &str, output: &[String]) -> String {
    // text: written for an agent or a task file
    let mut text = format!("This fork's loop stopped: {}", short(reason, 200));
    if output.iter().any(|l| !l.trim().is_empty()) {
        // text: written for an agent or a task file
        text.push_str(&format!("\n\nThe end of the loop's output:\n\n{}", output_tail(output)));
    }
    text.push_str("\n\nWhy did it stop, and what would fix it? Answer first. Change nothing until I say so.");
    text
}

/// Why a loop that gave up stopped, from the end of its output: the cause coop prints under
/// "Stopped after N failed attempts" as "Last attempt: …", whose words can wrap onto more lines.
pub fn loop_cause(lines: &[String]) -> Option<String> {
    let at = lines.iter().rposition(|l| l.trim_start().starts_with("Last attempt: "))?;
    let mut words = vec![lines[at].trim_start()["Last attempt: ".len()..].trim().to_string()];
    for l in lines[at + 1..].iter().map(|l| l.trim()) {
        if l.is_empty() || l.ends_with(" did not finish.") {
            break;
        }
        words.push(l.to_string());
    }
    let cause = words.join(" ");
    (!cause.is_empty()).then(|| short(&cause, 240))
}

/// Review comments on a commit that is already on the branch, as the
/// arguments of `coop tasks add`. The task has to stand on its own: the agent
/// that takes it has not seen this window.
pub fn correction_task(sha: &str, subject: &str, closed: &str, comments: &[Comment], note: &str) -> Vec<String> {
    let note = note.trim();
    let n = comments.len() + usize::from(!note.is_empty());
    let noun = if n == 1 { "comment" } else { "comments" };
    let sha: String = sha.chars().take(12).collect();
    // coop names the task's folder after its title, and refuses a name that
    // exists. The first comment's words come early in the title, so a second
    // round of comments on the same commit gets its own task.
    let first = if note.is_empty() { comments.first().map(|c| short(&c.text, 60)).unwrap_or_default() } else { short(note, 60) };
    let title = format!(
        "Fix {} on {}: {first}",
        if n == 1 { "a review comment".to_string() } else { format!("{n} review comments") },
        sha.chars().take(7).collect::<String>()
    );
    let mut argv = vec!["coop".to_string(), "tasks".into(), "add".into(), title];
    // text: written for an agent or a task file
    let mut about = format!("A person reviewed commit {sha} (\"{}\") after it landed and left {n} {noun}.", short(subject, 120));
    if !closed.is_empty() {
        about.push_str(&format!(" That commit closed task {closed}. Its folder among the finished tasks holds the original instructions and the notes of the agent that did the work."));
    }
    argv.extend(["--context".into(), about]);
    if !note.is_empty() {
        argv.extend(["--context".into(), format!("About the commit as a whole: {note}")]);
    }
    for c in comments {
        argv.extend(["--context".into(), c.brief_md()]);
    }
    if n == 1 {
        argv.extend([
            "--acceptance".into(),
            // text: written for an agent or a task file
            "The comment above is resolved in the code, or this task's log says why the code stays as it is.".into(),
        ]);
        argv.extend(["--acceptance".into(), "Not done: a change that only removes the line or the test the comment is about.".into()]);
    } else {
        argv.extend([
            "--acceptance".into(),
            // text: written for an agent or a task file
            format!("Each of the {n} comments above is resolved in the code, or this task's log says why the code stays as it is."),
        ]);
        argv.extend(["--acceptance".into(), "Not done: a change that only removes the line or the test a comment is about, or a fix for one comment that leaves another open.".into()]);
    }
    argv.extend(["--approach".into(), format!("Read the commit first: git show {sha}. Change only what the {noun} {} for. A comment about behavior also needs a test that fails without the fix.", if n == 1 { "asks" } else { "ask" })]);
    if !note.is_empty() {
        argv.extend(["--subtask".into(), short(note, 110)]);
    }
    for c in comments {
        argv.extend(["--subtask".into(), format!("`{}`: {}", c.place(), short(&c.text, 110))]);
    }
    argv
}

/// The exit code of `coop tasks reopen` when the commits carrying the task's trailer are more than a
/// loop could finish it again on (over two, or a second that is a merge or changes no file): a new
/// task carries the feedback instead.
pub const REOPEN_SEVERAL_COMMITS: i32 = 3;

/// Whether coop refuses to reopen a task `tagged` commits carry the Coop-Task trailer of: it takes
/// one, or a pair, and no more. Fewer seen proves nothing, since a pair can still be refused for its
/// shape and older commits may not have been read, so only this many decides before a press.
pub fn reopen_cannot_take(tagged: usize) -> bool {
    tagged > 2
}

/// The exit code of `coop tasks reopen` when another co:op process kept the checkout busy for the
/// whole of its wait. Nothing changed, so the same reopen can be sent again.
pub const REOPEN_BUSY: i32 = 4;

/// Where a Reopen pressed in an agent's message stands, shown at that button.
#[derive(Clone, Debug, PartialEq)]
pub enum Reopening {
    /// co:op is reopening it, after waiting for another co:op job when one holds the project.
    Running,
    /// Another co:op job kept the project busy, so nothing changed: the offer can be pressed again.
    Busy,
    /// co:op did not reopen it: why, in its own words, and all it printed for Copy details.
    Failed { said: String, output: String },
}

/// How a `coop tasks reopen` ended.
#[derive(Clone, Debug, PartialEq)]
pub enum ReopenEnd {
    Reopened,
    /// Refused because several commits carry the task's trailer: a follow-up task carries the feedback.
    SeveralCommits,
    /// Not reopened: busy, or refused or failed for another reason.
    Not(Reopening),
}

/// How a `coop tasks reopen --json` ended, by its exit code (None when it could not run) and
/// output. A failure's words are coop's reason only, never its headline or the commands it names:
/// those say what to run in a terminal, and the button is already here. An error without a reason
/// (a failure, not a refusal) can name folders and processes, so it shows only in the details.
pub fn reopen_end(code: Option<i32>, stdout: &[u8], stderr: &[u8]) -> ReopenEnd {
    match code {
        Some(0) => ReopenEnd::Reopened,
        Some(REOPEN_SEVERAL_COMMITS) => ReopenEnd::SeveralCommits,
        Some(REOPEN_BUSY) => ReopenEnd::Not(Reopening::Busy),
        _ => {
            let text = String::from_utf8_lossy(stdout);
            let cause = text
                .lines()
                .rev()
                .find_map(|l| serde_json::from_str::<serde_json::Value>(l).ok())
                .and_then(|v| v.pointer("/error/cause").and_then(|c| c.as_str()).map(|c| plain_line(&c.replace('\n', " "))))
                .filter(|c| !c.is_empty());
            let said = cause.unwrap_or_else(|| {
                if code.is_none() { "co:op could not be started." } else { "Something went wrong. Copy details shows what co:op printed." }.into()
            });
            let output = format!("{}\n{}", text, String::from_utf8_lossy(stderr)).trim().to_string();
            ReopenEnd::Not(Reopening::Failed { said, output })
        }
    }
}

/// A paragraph of a task file by its bold key ("**Acceptance criteria:** …"), up to the next
/// blank line or key, or empty.
pub fn task_paragraph(text: &str, key: &str) -> String {
    let head = format!("**{key}:**");
    let mut lines = text.lines().skip_while(|l| !l.trim_start().starts_with(&head));
    let Some(first) = lines.next() else { return String::new() };
    let rest = lines.take_while(|l| !l.trim().is_empty() && !l.trim_start().starts_with("**") && !l.starts_with('#'));
    std::iter::once(first.trim_start()[head.len()..].trim()).chain(rest.map(str::trim)).collect::<Vec<_>>().join(" ").trim().to_string()
}

/// A person's feedback on a finished task that coop cannot reopen, as the arguments of `coop tasks
/// add`: a new task in the same queue that names the finished one and keeps the feedback whole.
/// `task_md` is the finished task's task.md, for its acceptance criteria. The agent that takes it
/// has seen nothing else.
pub fn followup_task(closed: &str, title: &str, queue: &str, feedback: &str, task_md: &str) -> Vec<String> {
    let id = task_target(closed).1;
    let feedback = feedback.trim();
    // coop names the folder after the title's first 48 characters and refuses one that exists:
    // the feedback leads, so a second follow-up the same day gets a folder of its own.
    let name = format!("{} (follow-up to {id})", short(feedback, 60));
    let mut argv = vec!["coop".to_string(), "tasks".into(), "add".into(), task_text_arg(&name)];
    let mut add = |flag: &str, text: String| argv.extend([flag.to_string(), task_text_arg(&text)]);
    add(
        "--context",
        format!(
            // text: written for an agent or a task file
            "A person asked to reopen finished task {id} (\"{}\") with the feedback below. co:op could not reopen it: more than \
             one commit carries its Coop-Task trailer, and a loop binds one commit per task. This task carries the feedback \
             instead. The finished task's folder holds its instructions and the notes of the agent that did the work, and \
             `git log --grep \"Coop-Task: {id}\"` lists its commits.",
            short(title, 200)
        ),
    );
    // text: written for an agent or a task file
    add("--context", format!("The person's feedback: {feedback}"));
    let original = task_paragraph(task_md, "Acceptance criteria");
    if !original.is_empty() {
        // text: written for an agent or a task file
        add("--context", format!("The finished task's acceptance criteria: {original}"));
    }
    add(
        "--acceptance",
        // text: written for an agent or a task file
        "What the feedback asks for is in the code, with a test where it changes behavior, or this task's log says why the code \
         stays as it is."
            .into(),
    );
    if !original.is_empty() {
        // text: written for an agent or a task file
        add("--acceptance", "The finished task's acceptance criteria above still hold.".into());
    }
    add("--acceptance", "Not done: a change that only removes or hides what the feedback is about.".into());
    // text: written into a task file
    add("--approach", format!("Read task {id}'s task.md and its commits first. Change only what the feedback asks for."));
    add("--subtask", short(feedback, 110));
    if !queue.is_empty() {
        argv.extend(["--tasks".into(), queue.to_string()]);
    }
    argv
}

/// Where a follow-up task stands that a refused reopen offered in a conversation.
#[derive(Clone, Debug, PartialEq)]
pub enum FollowUpState {
    /// Waits for the person to create it or cancel.
    Offered,
    /// Being created: a second press does nothing.
    Creating,
    /// Created: the new task's id.
    Made(String),
}

/// A follow-up task offered in place of a reopen coop refused: the project, its folder, the
/// finished task, its title, queue and folder, and the feedback.
#[derive(Clone, Debug, PartialEq)]
pub struct FollowUp {
    pub project: String,
    pub dir: String,
    pub closed: String,
    pub title: String,
    pub queue: String,
    pub path: String,
    pub feedback: String,
    pub state: FollowUpState,
}

impl FollowUp {
    /// Starts creating it, once: false when it is being created or was created.
    pub fn start(&mut self) -> bool {
        let fresh = self.state == FollowUpState::Offered;
        if fresh {
            self.state = FollowUpState::Creating;
        }
        fresh
    }

    /// What creating it came to: the new task's id, or none when it failed, which offers it again.
    pub fn finish(&mut self, made: Option<String>) {
        self.state = made.map_or(FollowUpState::Offered, FollowUpState::Made);
    }
}

/// The first task evaluates the setup in the box, where the agent can see which
/// components actually run. Every checklist item must apply to every project.
pub fn setup_task() -> Vec<String> {
    let mut argv = ["coop", "tasks", "add", "Verify this project in the co:op box"].map(String::from).to_vec();
    let mut add = |flag: &str, text: &str| argv.extend([flag.to_string(), text.to_string()]);
    add(
        "--context",
        "co:op has written the initial setup. Use the `coop-setup` skill at `.agent/skills/coop-setup/SKILL.md`. \
         If that file is absent, read `.agent/kb/coop-setup.md` instead.",
    );
    // text: written for an agent or a task file
    add("--acceptance", "The project's required checks pass inside the box. Any services they or the app need are ready and reachable.");
    add(
        "--acceptance",
        // text: written for an agent or a task file
        "Prove each component works. For a web UI, open a real page and save a screenshot in this task's `screenshots/`. \
         For an API or worker, verify a response or job. For a CLI, check output and exit status. For a library, test its public API. \
         For infrastructure, run local validation without deploying.",
    );
    add("--acceptance", "Log the commands, results and evidence. A failed, skipped or blocked required check keeps the task open.");
    add("--approach", "Try the existing setup first. If it works, record the evidence and finish without edits or a commit.");
    add(
        "--approach",
        "For a rebuild or approval, leave setup edits uncommitted. Save the exact host action and pending checks with \
         `tasks_update_state` and `needs_host`, then stop. Recheck them after resuming.",
    );
    add("--subtask", "Identify components, tool versions, dependencies and checks from project instructions and CI");
    add("--subtask", "Run the required build and checks in the box, fixing only setup gaps");
    add("--subtask", "Exercise each component and record the results in the task log");
    add("--subtask", "Commit only necessary setup changes once, or document why the existing setup passed unchanged");
    argv
}

/// Review comments on a fork that is not merged, as one message for the
/// agent that works in that fork.
/// How the agent answers a review: one line per comment, which the window puts under that
/// comment's line in the diff.
// text: written for an agent or a task file
pub const REVIEW_FORMAT: &str = "Answer every numbered comment in one fenced block named `review`, one line each, and write nothing else about them:\n\n```review\n#3 fixed a1b2c3d: moved the check before the lock\n#4 disagree: the caller already holds the lock, so a second check cannot fail\n#5 question: should an empty name be an error or mean the default?\n#6 answer: it retries because the first write can race the rename\n```\n\n`fixed` takes the short id of the commit the fix is in. Use `disagree` when you think the comment is wrong, and leave that code as it is. Use `question` when you need the person's answer before changing anything, and `answer` to answer a question of theirs. To point the person at a line yourself, add `note <file>:<line>: <what they should know>`. Each line is one line of text.";

pub fn review_message(fork: &str, comments: &[Comment], note: &str) -> String {
    let note = note.trim();
    let fresh: Vec<&Comment> = comments.iter().filter(|c| c.sent.is_none() && !c.noted && !c.question && !c.suggested).collect();
    let questions: Vec<&Comment> = comments.iter().filter(|c| c.sent.is_none() && c.question && !c.suggested).collect();
    let replied: Vec<&Comment> =
        comments.iter().filter(|c| (c.sent.is_some() || c.noted) && c.replies.iter().any(|r| r.mine && !r.sent)).collect();
    let mut out = if fresh.is_empty() && replied.is_empty() && note.is_empty() {
        format!("About the commits in this fork ({fork}):\n")
    } else {
        format!("I reviewed the commits in this fork ({fork}) and I am not merging them yet.\n")
    };
    if !note.is_empty() {
        out.push_str(&format!("\nAbout the fork as a whole: {note}\n"));
    }
    if !fresh.is_empty() {
        out.push_str(if fresh.len() == 1 { "\nPlease resolve this comment:\n" } else { "\nPlease resolve these comments:\n" });
        for c in &fresh {
            out.push_str(&format!("\n#{}. {}\n", c.id, c.brief()));
        }
    }
    if !questions.is_empty() {
        out.push_str("\nQuestions. Change nothing for these, only answer them:\n");
        for c in &questions {
            out.push_str(&format!("\n#{}. {}\n", c.id, c.brief()));
        }
    }
    if !replied.is_empty() {
        out.push_str("\nMy replies to your earlier answers:\n");
        for c in &replied {
            let said: Vec<&str> = c.replies.iter().filter(|r| r.mine && !r.sent).map(|r| r.text.trim()).collect();
            out.push_str(&format!("\n#{} (`{}`): {}\n", c.id, c.place(), said.join(" ")));
        }
    }
    if !fresh.is_empty() {
        out.push_str("\nChange only what the comments ask for and commit the result in this fork.");
    }
    // How to answer is in the instructions this conversation's agent was given.
    out.push_str("\nAnswer each numbered item on its own line in a `review` block.");
    out
}

/// What the conversation shows in place of a review's full message: each thing sent, in a line.
pub fn review_shown(comments: &[Comment], note: &str) -> String {
    let mut lines: Vec<String> = Vec::new();
    if !note.trim().is_empty() {
        lines.push(note.trim().to_string());
    }
    for c in comments.iter().filter(|c| !c.suggested) {
        if c.sent.is_none() && !c.noted {
            lines.push(format!("#{} {} {}: {}", c.id, if c.question { "question on" } else { "on" }, c.place(), c.text.trim()));
        }
        for r in c.replies.iter().filter(|r| r.mine && !r.sent) {
            lines.push(format!("#{} reply: {}", c.id, r.text.trim()));
        }
    }
    lines.join("\n")
}

/// What a review about to be sent holds: comments that ask for a change, questions, replies.
pub fn review_counts(comments: &[Comment]) -> (usize, usize, usize) {
    let fresh = comments.iter().filter(|c| c.sent.is_none() && !c.noted && !c.suggested);
    let (asks, changes) = fresh.fold((0, 0), |(a, b), c| if c.question { (a + 1, b) } else { (a, b + 1) });
    let replies = comments.iter().filter(|c| !c.suggested).flat_map(|c| c.replies.iter()).filter(|r| r.mine && !r.sent).count();
    (changes, asks, replies)
}

#[derive(Clone, Copy, PartialEq, serde::Deserialize)]
pub struct CheckoutStorage {
    pub saved: u64,
    pub reclaimable: u64,
}

impl CheckoutStorage {
    pub fn summary(self) -> String {
        format!("{} saved · {} reclaimable", fmt_bytes(self.saved as f64), fmt_bytes(self.reclaimable as f64))
    }
}

#[derive(Default)]
pub struct World {
    pub revision: u64,
    pub demo: bool,
    pub version: String,
    pub projects: Vec<Project>,
    pub runs: Vec<Run>,
    pub needs: Vec<Need>,
    pub net: Net,
    pub boxes: Vec<BoxStat>,
    pub providers: Vec<Provider>,
    pub total_estimate: Option<String>,
    /// Why the estimate is a floor, as a sentence. Empty when it is the whole sum.
    pub estimate_why: String,
    pub usage_loaded: bool,
    /// Commits that closed a task, newest first.
    pub shipped: Vec<Shipped>,
    /// Task commits in forks whose change is not on main yet. Kept apart from `shipped`, so the
    /// figures count only what landed.
    pub unlanded: Vec<Shipped>,
    /// Every commit of each project's checked-out history, task commits or not, newest first
    /// within a project, as far back as the Review list has read. Kept apart from `shipped`, so
    /// the figures count only finished tasks.
    pub history: Vec<Shipped>,
    /// The projects whose history goes back further than `history` holds.
    pub history_more: Vec<String>,
    /// Which logs `history` was built from, so it is built again only when one changes.
    pub history_key: u64,
    /// The hosts each agent's own provider access allows, as coop confirms them.
    pub provider_rules: Vec<Rule>,
    /// Labels for the 14 days `Project::shipped` counts, oldest first.
    pub days: Vec<String>,
    pub running_hist: Series,
    pub cpu_hist: Series,
    /// Things a source could not read, said plainly.
    pub notes: Vec<String>,
    /// The container runtime does not answer. The window says so once, in place of each read
    /// that failed for it.
    pub runtime_down: bool,
    /// This Mac has no network connection. The window says so once, above every page, in place
    /// of each read that failed for it.
    pub offline: bool,
    /// The free bytes on the fullest disk that holds the projects or the container runtime's data,
    /// once read.
    pub free_disk: Option<u64>,
    pub checkout_storage: Option<CheckoutStorage>,
    /// The MCP and SSH servers agents are given, with their counted use.
    pub loadout: std::sync::Arc<crate::loadout::Loadout>,
    pub boxes_loaded: bool,
    /// Start of the last successful inventory, independent of the faster stats samples.
    pub inventory_at: Option<Instant>,
    pub runtime_switched: bool,
    pub runtime_cli: String,
    pub runtime_issue: Option<RuntimeIssue>,
    pub projects_interrupted: bool,
    /// coop lists no project on this Mac and none was added here: a first launch.
    pub fresh: bool,
    /// The projects were asked for and the answer came, so an empty list means there are none.
    pub listed: bool,
    /// Simulated data only: changes a person asked a fork's agent for.
    pub rounds: Vec<Round>,
    /// Lookups built on the first use after a change: see `WorldIndex`.
    pub(crate) index: std::cell::RefCell<WorldIndex>,
}

/// Lookups a frame makes once per card or row, built once per world revision so a frame does
/// work for what it draws, not for every task and commit. Built from the world as `Shared::update`
/// left it, and again after the next update.
#[derive(Default)]
pub(crate) struct WorldIndex {
    revision: Option<u64>,
    /// The first commit in `World::shipped` that closed each task, by project and task id.
    shipped: std::collections::HashMap<String, std::collections::HashMap<String, usize>>,
    /// Each backlog idea's place in its project's backlog, by project and the idea's folder.
    ideas: std::collections::HashMap<String, std::collections::HashMap<String, usize>>,
    /// The done tasks that share an id with another done task of their project (one id in two
    /// queues), by project and id: each one's folder and when it was done. Nearly always empty.
    twins: std::collections::HashMap<String, std::collections::HashMap<String, Vec<(String, SystemTime)>>>,
}

impl WorldIndex {
    fn build(w: &World) -> WorldIndex {
        let mut shipped: std::collections::HashMap<String, std::collections::HashMap<String, usize>> = Default::default();
        for (at, c) in w.shipped.iter().enumerate().filter(|(_, c)| !c.task.is_empty()) {
            let of = shipped.entry(c.project.clone()).or_default();
            for task in std::iter::once(&c.task).chain(&c.also) {
                of.entry(task.clone()).or_insert(at);
            }
        }
        let ideas = w
            .projects
            .iter()
            .map(|p| (p.name.clone(), p.backlog.iter().enumerate().rev().map(|(at, t)| (t.path.clone(), at)).collect()))
            .collect();
        let mut twins: std::collections::HashMap<String, std::collections::HashMap<String, Vec<(String, SystemTime)>>> = Default::default();
        for p in &w.projects {
            let mut first = std::collections::HashMap::with_capacity(p.tasks.len());
            for t in p.tasks.iter().filter(|t| t.state == TaskState::Done) {
                if let Some(previous) = first.insert(t.id.as_str(), t) {
                    let group = twins.entry(p.name.clone()).or_default().entry(t.id.clone());
                    group.or_insert_with(|| vec![(previous.path.clone(), previous.closed_at())]).push((t.path.clone(), t.closed_at()));
                }
            }
        }
        WorldIndex { revision: Some(w.revision), shipped, ideas, twins }
    }
}

/// Which of several done tasks of one id a commit written at `written` closed, by task folder.
/// The trailer holds only the id. A task is marked done after its commit, so the commit belongs
/// to the task that was done first at or after it, and a commit written after all of them to the
/// one done last. `coop status` applies the same rule (closingOwner in internal/cli/status_git.go).
fn closing_owner(written: SystemTime, twins: &[(String, SystemTime)]) -> Option<&str> {
    let after = twins.iter().filter(|(_, closed)| *closed >= written).min_by_key(|(_, closed)| *closed);
    after.or_else(|| twins.iter().max_by_key(|(_, closed)| *closed)).map(|(path, _)| path.as_str())
}

/// Simulated data only: one request for changes on a fork.
pub struct Round {
    pub project: String,
    pub fork: String,
    /// The file and the text of each line that was commented on.
    pub lines: Vec<(String, String)>,
    /// When the simulated agent finishes, on the app clock.
    pub due: f64,
    pub landed: bool,
}

/// What the window is narrowed to: every project, one project, or one agent
/// in a project. The rail sets it and every page reads through it.
#[derive(Clone, Default, PartialEq, Eq)]
pub struct Scope {
    pub project: Option<String>,
    pub run: Option<String>,
    /// The project's git worktrees and the clones listed under it, which are narrowed to along with it.
    pub also: Vec<String>,
}

impl Scope {
    pub fn is_all(&self) -> bool {
        self.project.is_none()
    }

    pub fn has_project(&self, project: &str) -> bool {
        self.project.as_deref().is_none_or(|p| p == project) || self.also.iter().any(|a| a == project)
    }

    pub fn has_run(&self, project: &str, run: &str) -> bool {
        self.has_project(project) && self.run.as_deref().is_none_or(|r| r == run)
    }
}

/// The lines of a throughput chart and what they measure.
pub struct Throughput {
    pub rx: Vec<(f64, f32)>,
    pub tx: Vec<(f64, f32)>,
    pub basis: &'static str,
    pub lag: f64,
}

impl Throughput {
    pub fn now(&self) -> (f32, f32) {
        (self.rx.last().map(|p| p.1).unwrap_or(0.0), self.tx.last().map(|p| p.1).unwrap_or(0.0))
    }

    /// When the newest sample was taken.
    pub fn newest(&self) -> Option<f64> {
        self.rx.last().into_iter().chain(self.tx.last()).map(|p| p.0).reduce(f64::max)
    }
}

/// Adds series sample by sample. Sources are sampled on one clock tick, so
/// samples that belong together carry the same time.
///
/// Only the end a chart draws: the newest `n` sums, or from the last sum before `since` when that
/// reaches further back. Each series is in time order, so only its own newest points can add to
/// those sums, so a frame never adds up a series' whole history.
pub fn sum_tail<'a>(list: impl Iterator<Item = &'a Series>, n: usize, since: f64) -> Vec<(f64, f32)> {
    let key = |t: f64| (t * 1000.0).round() as i64;
    let since = key(since);
    let mut sum: BTreeMap<i64, f32> = BTreeMap::new();
    for series in list {
        // The newest n points and every one from `since`, then the one before it.
        let mut taken = 0;
        for &(t, v) in series.pts.iter().rev() {
            let k = key(t);
            *sum.entry(k).or_default() += v;
            taken += 1;
            if taken >= n && k < since {
                break;
            }
        }
    }
    // Older keys may miss a series that stopped short of them.
    let newest = sum.keys().rev().nth(n.saturating_sub(1)).or(sum.keys().next()).copied();
    let before = sum.range(..since).next_back().map(|(k, _)| *k);
    let cut = match (newest, before) {
        (Some(a), Some(b)) => a.min(b),
        (a, b) => a.or(b).unwrap_or(i64::MIN),
    };
    sum.range(cut..).map(|(t, v)| (*t as f64 / 1000.0, *v)).collect()
}

impl World {
    /// A branch and the shipped list can name the same commit. An abbreviation
    /// may identify one object, never two different ones.
    pub fn commit_id(&self, project: &str, prefix: &str) -> Option<&str> {
        let ahead = self.project(project).and_then(|p| p.branch.as_ref()).into_iter().flat_map(|b| b.ahead.iter().map(|c| c.sha.as_str()));
        let mut hits = self
            .shipped
            .iter()
            .chain(&self.history)
            .filter(|c| c.project == project)
            .map(|c| c.sha.as_str())
            .chain(ahead)
            .filter(|id| id.starts_with(prefix));
        let first = hits.next()?;
        hits.all(|id| id == first).then_some(first)
    }

    /// The index for this revision, built when it is the first use since a change.
    fn index(&self) -> std::cell::Ref<'_, WorldIndex> {
        if self.index.borrow().revision != Some(self.revision) {
            *self.index.borrow_mut() = WorldIndex::build(self);
        }
        self.index.borrow()
    }

    /// Whether commit `c` closed task `t` of `project`: it names the task's id, and when two done
    /// tasks of the project share that id it is the one `closing_owner` gives the commit to.
    pub fn closes(&self, project: &str, t: &Task, c: &Shipped) -> bool {
        if c.project != project || !(c.task == t.id || c.also.iter().any(|a| *a == t.id)) {
            return false;
        }
        let index = self.index();
        let Some(twins) = index.twins.get(project).and_then(|ids| ids.get(&t.id)) else { return true };
        closing_owner(c.authored, twins).is_none_or(|path| path == t.path)
    }

    /// The commit that closed `t`: the newest in `shipped` that `closes` it.
    pub fn closing_commit(&self, project: &str, t: &Task) -> Option<&Shipped> {
        if self.index().twins.get(project).is_none_or(|ids| !ids.contains_key(&t.id)) {
            return self.task_commit(project, &t.id);
        }
        self.shipped.iter().find(|c| self.closes(project, t, c))
    }

    /// The commit that closed a task: the newest in `shipped` with its trailer.
    pub fn task_commit(&self, project: &str, task: &str) -> Option<&Shipped> {
        let at = *self.index().shipped.get(project)?.get(task)?;
        self.shipped.get(at).filter(|c| c.project == project && (c.task == task || c.also.iter().any(|t| t == task)))
    }

    /// The backlog idea kept in the folder `path`, the first the backlog lists.
    pub fn idea_at(&self, project: &str, path: &str) -> Option<&Task> {
        let at = *self.index().ideas.get(project)?.get(path)?;
        self.project(project)?.backlog.get(at).filter(|t| t.path == path)
    }

    /// A commit by its full id: a task commit as the figures know it, else from the history the
    /// Review list has read.
    pub fn commit(&self, project: &str, sha: &str) -> Option<&Shipped> {
        self.shipped.iter().chain(&self.history).find(|c| c.project == project && c.sha == sha)
    }

    pub fn project(&self, name: &str) -> Option<&Project> {
        self.projects.iter().find(|p| p.name == name)
    }

    /// The accounts were read and none is signed in, so no agent can start.
    pub fn signed_out(&self) -> bool {
        self.usage_loaded && !self.providers.iter().any(|p| p.accounts.iter().any(|a| a.ok))
    }

    pub fn runs_for(&self, project: &str) -> usize {
        self.runs.iter().filter(|r| r.project == project).count()
    }

    pub fn runs_in<'a>(&'a self, scope: &'a Scope) -> impl Iterator<Item = &'a Run> {
        self.runs.iter().filter(move |r| scope.has_run(&r.project, &r.id))
    }

    /// Helpers and private services can carry the same run ID as the command.
    pub fn main_container(&self, run: &Run) -> Option<&BoxStat> {
        self.boxes.iter().find(|b| {
            b.group == run.project
                && b.run.as_deref() == Some(run.id.as_str())
                && !b.internal
                && !b.is_service()
                && b.role != "standby"
                && !b.container.is_empty()
                && !b.runtime_cli.is_empty()
        })
    }

    /// Items about the whole machine, such as a sign-in, belong to no project
    /// and show only when nothing is narrowed.
    pub fn needs_in<'a>(&'a self, scope: &'a Scope) -> impl Iterator<Item = &'a Need> {
        self.needs.iter().filter(move |n| scope.has_project(&n.project))
    }

    /// A container with no known run, such as a project's database, counts for
    /// every agent in its project.
    pub fn boxes_in<'a>(&'a self, scope: &'a Scope) -> impl Iterator<Item = &'a BoxStat> {
        // An editor session is one thing in the rail: narrowing to it keeps every box it holds,
        // the standby ones too, and the containers that serve them.
        let session = scope
            .run
            .as_ref()
            .and_then(|run| self.boxes.iter().find(|b| b.run.as_ref() == Some(run) && b.session.is_some()))
            .and_then(|b| b.session.clone());
        let runs: Vec<&String> = match &session {
            Some(session) => self.boxes.iter().filter(|b| b.session.as_ref() == Some(session)).filter_map(|b| b.run.as_ref()).collect(),
            None => Vec::new(),
        };
        self.boxes.iter().filter(move |b| {
            scope.has_project(&b.group)
                && (scope.run.is_none() || b.run.is_none() || b.run == scope.run || b.run.as_ref().is_some_and(|run| runs.contains(&run)))
        })
    }

    /// On Boxes, a checkout also shows the dev servers its automatic dependencies run and their helpers.
    pub fn service_boxes_in<'a>(&'a self, scope: &'a Scope) -> impl Iterator<Item = &'a BoxStat> {
        let producer_runs: Vec<_> = self
            .projects
            .iter()
            .filter(|p| scope.project.is_some() && scope.run.is_none() && scope.has_project(&p.name))
            .flat_map(|p| &p.auto_service_projects)
            .filter_map(|path| self.projects.iter().find(|owner| owner.path == *path && !scope.has_project(&owner.name)))
            .flat_map(|owner| self.dev_server_runs(&owner.name))
            .collect();
        let related = self.boxes.iter().filter(move |b| b.exec.as_deref().is_some_and(|id| producer_runs.contains(&id)));
        self.boxes_in(scope).chain(related)
    }

    pub fn dev_server_runs<'a>(&'a self, project: &'a str) -> impl Iterator<Item = &'a str> {
        self.boxes.iter().filter(move |b| b.group == project && b.is_dev_server()).filter_map(|b| b.exec.as_deref())
    }

    /// Indexes of the boxes whose traffic the scope includes.
    pub fn sources_in(&self, scope: &Scope) -> Vec<usize> {
        self.net.sources.iter().enumerate().filter(|(_, s)| !s.aside && scope.has_run(&s.project, &s.run)).map(|(i, _)| i).collect()
    }

    pub fn unread_in(&self, scope: &Scope) -> Option<&UnreadRecord> {
        self.net.unread.iter().filter(|r| scope.has_run(&r.project, &r.run)).min_by_key(|r| r.failed)
    }

    pub fn missing_network_records(&self, scope: &Scope) -> bool {
        self.unread_in(scope).is_some()
            || scope.run.is_none()
                && self.net.runs.live().any(|r| {
                    scope.has_project(&r.project)
                        && !self.net.sources.iter().any(|s| !s.aside && s.record == r.id && scope.has_project(&s.project))
                })
    }

    /// A link stores a source index, while the diagram draws positions
    /// within the selection. Resolve the mapping once per traversal.
    pub fn source_positions(&self, sources: &[usize]) -> Vec<Option<usize>> {
        let mut positions = vec![None; self.net.sources.len()];
        for (pos, &src) in sources.iter().enumerate() {
            positions[src] = Some(pos);
        }
        positions
    }

    pub fn network_counts(&self, scope: &Scope, sources: &[usize]) -> NetworkCounts {
        let positions = self.source_positions(sources);
        let past = || self.net.past.iter().filter(|s| scope.has_run(&s.project, &s.run));
        let shown = || sources.iter().map(|&i| &self.net.sources[i]).chain(past());
        let missing = self.missing_network_records(scope);
        let partial = missing || shown().any(|s| s.totals.incomplete);
        let allowed: u64 = self
            .net
            .links
            .iter()
            .filter(|l| {
                positions.get(l.src).is_some_and(Option::is_some)
                    && self.net.dests.get(l.dst).is_some_and(|d| d.verdict == Verdict::Allowed)
            })
            .map(|l| l.conns as u64)
            .sum::<u64>()
            + past().filter_map(|s| s.totals.connections).sum::<u64>();
        // The window Blocked activity opens on, so the figure and the page it opens agree.
        let (attempts, hosts) = Refusals::counts(shown(), Some(SystemTime::now() - NETWORK_WINDOW));
        let count = |n| recorded(n, shown().next().is_some(), partial);
        NetworkCounts {
            allowed: count(allowed),
            attempts: count(attempts as u64),
            hosts: count(hosts as u64),
            host_count: hosts,
            has_blocks: attempts > 0,
            missing,
        }
    }

    /// Tasks closed per day, for the projects in scope. A task that took several commits counts
    /// once, on the day of its newest one, so the figure is of tasks and not of commits.
    pub fn shipped_in(&self, scope: &Scope) -> Vec<u32> {
        let mut days = vec![0u32; self.days.len()];
        // Worktrees can share commits.
        let today = local_day(SystemTime::now());
        let mut seen = std::collections::HashSet::new();
        // Newest first, so a task is met at its newest commit.
        for c in self.shipped.iter().filter(|c| scope.has_project(&c.project)) {
            let ago = today - local_day(c.at);
            let key = if c.task.is_empty() { &c.sha } else { &c.task };
            if seen.insert(key) && (0..days.len() as i64).contains(&ago) {
                days[self.days.len() - 1 - ago as usize] += 1;
            }
        }
        days
    }

    /// Retained runs have static links. Only live traffic or a blocked marker
    /// still crossing the chart needs animation frames.
    pub fn traffic_moving(&self, scope: &Scope, seconds: f64) -> bool {
        let start = now() - seconds - self.net.lag.max(4.6);
        self.net.sources.iter().any(|s| s.live && !s.aside && scope.has_run(&s.project, &s.run))
            || self.boxes_in(scope).next().is_some()
            || self.net.blocks.iter().any(|e| !e.aside && e.t >= start && scope.has_run(&e.project, &e.run))
    }

    /// Traffic for the scope. Live boxes are measured at the filter. With
    /// none, the only figure there is comes from the containers themselves.
    pub fn throughput(&self, scope: &Scope) -> Throughput {
        // The Network page's chart shows the widest window, 120 seconds; the Overview's
        // sparkline the newest 80 sums.
        let drawn = |list: Vec<&Series>, lag: f64| sum_tail(list.into_iter(), 80, now() - 120.0 - lag);
        let live: Vec<&NetSource> = self.net.sources.iter().filter(|s| s.live && !s.aside && scope.has_run(&s.project, &s.run)).collect();
        let kept = || self.net.kept.iter().filter(|k| scope.run.is_none() && scope.has_project(&k.project));
        if !live.is_empty() {
            let lag = if self.net.lag > 0.0 { self.net.lag } else { 2.4 };
            return Throughput {
                rx: drawn(live.iter().map(|s| &s.rx).chain(kept().map(|k| &k.rx)).collect(), lag),
                tx: drawn(live.iter().map(|s| &s.tx).chain(kept().map(|k| &k.tx)).collect(), lag),
                basis: "",
                lag,
            };
        }
        let boxes: Vec<&BoxStat> = self.boxes_in(scope).collect();
        Throughput {
            rx: drawn(boxes.iter().map(|b| &b.rx_hist).chain(kept().map(|k| &k.rx)).collect(), 4.6),
            tx: drawn(boxes.iter().map(|b| &b.tx_hist).chain(kept().map(|k| &k.tx)).collect(), 4.6),
            basis: "",
            lag: 4.6,
        }
    }
}

/// One world, and whether the window is showing it.
#[derive(Default)]
pub struct Shared {
    pub world: Mutex<World>,
    /// Sources idle while the window shows the other world.
    pub active: AtomicBool,
    /// Set by the window after it changed something, to ask for a fresh read now.
    pub poke: AtomicBool,
    /// Discovery and navigation only change which projects need readers.
    pub relist: AtomicBool,
}

impl Shared {
    pub fn update(&self, f: impl FnOnce(&mut World)) {
        if let Ok(mut world) = self.world.lock() {
            f(&mut world);
            world.revision = world.revision.wrapping_add(1);
            drop(world);
            if self.is_active() {
                crate::changes::wake();
            }
        }
    }

    pub fn is_active(&self) -> bool {
        self.active.load(Ordering::Relaxed)
    }

    /// Sleeps for `d`, waking early when the window switches to this world.
    pub fn pause(&self, d: Duration) {
        self.pause_until(d, || false);
    }

    pub fn pause_until(&self, d: Duration, wake: impl Fn() -> bool) {
        let step = Duration::from_millis(200);
        let mut left = d;
        let was = self.is_active();
        while left > Duration::ZERO {
            let nap = left.min(step);
            std::thread::sleep(nap);
            left = left.saturating_sub(nap);
            if (!was && self.is_active()) || self.poke.load(Ordering::Relaxed) || wake() {
                return;
            }
        }
    }
}

pub fn fmt_bytes(n: f64) -> String {
    let units = ["B", "kB", "MB", "GB", "TB"];
    let mut v = n.max(0.0);
    let mut u = 0;
    while v >= 1000.0 && u < units.len() - 1 {
        v /= 1000.0;
        u += 1;
    }
    // A non-breaking space: a line never ends between a number and its unit.
    if u == 0 || v >= 100.0 {
        format!("{v:.0}\u{a0}{}", units[u])
    } else if v >= 10.0 {
        format!("{v:.1}\u{a0}{}", units[u])
    } else {
        format!("{v:.2}\u{a0}{}", units[u])
    }
}

pub fn fmt_rate(bytes_per_s: f64) -> String {
    format!("{}/s", fmt_bytes(bytes_per_s))
}

pub fn fmt_count(n: u64) -> String {
    let s = n.to_string();
    let mut out = String::new();
    for (i, ch) in s.chars().enumerate() {
        if i > 0 && (s.len() - i).is_multiple_of(3) {
            out.push(',');
        }
        out.push(ch);
    }
    out
}

/// Keep cents on small estimates and round larger estimates to whole dollars.
pub fn fmt_money(s: &str) -> String {
    let Some(start) = s.find('$').map(|i| i + 1) else { return s.to_string() };
    let end = s[start..].find(|c: char| !c.is_ascii_digit()).map(|i| start + i).unwrap_or(s.len());
    match s[start..end].parse::<u64>() {
        Ok(n) if n >= 100 && s[end..].starts_with('.') => {
            let fraction = &s[end + 1..];
            let rest = fraction.trim_start_matches(|c: char| c.is_ascii_digit());
            let up = matches!(fraction.as_bytes().first(), Some(b'5'..=b'9'));
            format!("{}{}{rest}", &s[..start], fmt_count(n.saturating_add(u64::from(up))))
        }
        Ok(n) => format!("{}{}{}", &s[..start], fmt_count(n), &s[end..]),
        Err(_) => s.to_string(),
    }
}

#[test]
fn estimates_round_across_thousands_and_keep_their_qualifier() {
    assert_eq!(fmt_money("$999.50/30d"), "$1,000/30d");
    assert_eq!(fmt_money("≈$100.49/30d"), "≈$100/30d");
    assert_eq!(fmt_money("$99.98/30d"), "$99.98/30d");
}

#[test]
fn durations_leave_out_a_zero_second_part() {
    let cases = [
        (0, "0s"),
        (59, "59s"),
        (60, "1m"),
        (725, "12m\u{a0}05s"),
        (3599, "59m\u{a0}59s"),
        (3600, "1h"),
        (3900, "1h\u{a0}05m"),
        (86_400, "1d"),
        (2 * 86_400, "2d"),
        (2 * 86_400 + 4 * 3600 + 59, "2d\u{a0}4h"),
    ];
    for (secs, want) in cases {
        assert_eq!(fmt_dur(secs), want, "{secs}s");
    }
}

#[test]
fn relative_times_use_one_short_form() {
    let ago = |secs| fmt_ago(SystemTime::now() - Duration::from_secs(secs));
    assert_eq!(ago(0), "now");
    // Under a minute is now: no seconds that change on every draw, and never "0m ago".
    assert_eq!(ago(40), "now");
    assert_eq!(ago(59), "now");
    assert_eq!(ago(60), "1m ago");
    assert_eq!(ago(300), "5m ago");
    assert_eq!(ago(3599), "59m ago");
    assert_eq!(ago(3600), "1h ago");
    assert_eq!(ago(3 * 3600), "3h ago");
    assert_eq!(ago(86_399), "23h ago");
    assert_eq!(ago(2 * 86_400), "2d ago");
    assert_eq!(ago(30 * 86_400 - 1), "29d ago");
    // A time a little ahead of this clock reads as now, never as a negative age.
    assert_eq!(fmt_ago(SystemTime::now() + Duration::from_secs(90)), "now");
}

#[test]
fn relative_times_past_thirty_days_are_a_day() {
    // Noon on 2026-12-18 and on 2026-12-31 UTC, so no time zone moves the day.
    let dec18 = UNIX_EPOCH + Duration::from_secs(1_797_595_200);
    let dec31 = dec18 + Duration::from_secs(13 * 86_400);
    let month_ago = dec18 - Duration::from_secs(30 * 86_400);
    assert_eq!(fmt_ago_from(month_ago, dec18), "Nov 18");
    // Another year is written out.
    assert_eq!(fmt_ago_from(dec18 - Duration::from_secs(400 * 86_400), dec31), "Nov 13, 2025");
}

#[test]
fn large_counts_shorten_past_four_digits() {
    let cases = [
        (0, "0"),
        (999, "999"),
        (1000, "1,000"),
        (9999, "9,999"),
        (10_000, "10k"),
        (12_400, "12.4k"),
        (25_814, "25.8k"),
        (99_960, "100k"),
        (258_000, "258k"),
        (999_499, "999k"),
        (999_500, "1M"),
        (1_000_000, "1M"),
        (1_240_000, "1.2M"),
    ];
    for (n, want) in cases {
        assert_eq!(fmt_big(n), want, "{n}");
    }
}

#[test]
fn bytes_use_decimal_units_at_each_step() {
    let cases = [
        (0.0, "0\u{a0}B"),
        (999.0, "999\u{a0}B"),
        (1000.0, "1.00\u{a0}kB"),
        (257_000.0, "257\u{a0}kB"),
        (1_500_000.0, "1.50\u{a0}MB"),
        (12_300_000_000.0, "12.3\u{a0}GB"),
        (2e12, "2.00\u{a0}TB"),
    ];
    for (n, want) in cases {
        assert_eq!(fmt_bytes(n), want, "{n}");
    }
}

pub fn fmt_tokens(n: u64) -> String {
    fmt_big(n)
}

/// "42s", "12m 05s", "3h 05m", "2d 4h". A second part of zero is left out: "12m", "2d".
pub fn fmt_dur(secs: u64) -> String {
    let (big, unit, small, small_unit, width) = match secs {
        0..60 => return format!("{secs}s"),
        60..3600 => (secs / 60, "m", secs % 60, "s", 2),
        3600..86400 => (secs / 3600, "h", (secs % 3600) / 60, "m", 2),
        _ => (secs / 86400, "d", (secs % 86400) / 3600, "h", 1),
    };
    // The two parts stay on one line.
    if small == 0 { format!("{big}{unit}") } else { format!("{big}{unit}\u{a0}{small:0width$}{small_unit}") }
}

/// A count as it fits a narrow slot: up to 9,999 as it is, then "12.4k", "258k", "1.2M".
/// Show the full count on hover wherever this shortens it.
pub fn fmt_big(n: u64) -> String {
    let short = |v: f64, unit: &str| {
        let text = if v < 100.0 { format!("{v:.1}") } else { format!("{v:.0}") };
        format!("{}{unit}", text.strip_suffix(".0").unwrap_or(&text))
    };
    match n {
        0..10_000 => fmt_count(n),
        // Rounding 999,950 up must not print "1000k".
        10_000..999_500 => short(n as f64 / 1e3, "k"),
        _ => short(n as f64 / 1e6, "M"),
    }
}

/// "now", "5m ago", "3h ago", "2d ago", and from 30 days the day: "Nov 2", or "Nov 2, 2025" in
/// another year, which says more than "412d ago". Every relative time in the app is this one.
pub fn fmt_ago(at: SystemTime) -> String {
    fmt_ago_from(at, SystemTime::now())
}

/// `fmt_ago` as seen at `now`, so a test can age a stored time.
pub fn fmt_ago_from(at: SystemTime, now: SystemTime) -> String {
    let secs = now.duration_since(at).map(|d| d.as_secs()).unwrap_or(0);
    match secs {
        // Seconds would change on every draw and say nothing a person acts on.
        ..60 => "now".into(),
        ..3600 => format!("{}m ago", secs / 60),
        ..86_400 => format!("{}h ago", secs / 3600),
        ..AGO_DAYS => format!("{}d ago", secs / 86_400),
        _ => {
            let (y, m, d) = civil_from_days(local_day(at));
            day_text(y, m, d, civil_from_days(local_day(now)).0)
        }
    }
}

/// From this age on, a relative time is written as its day.
const AGO_DAYS: u64 = 30 * 86_400;

pub fn elapsed(at: SystemTime) -> u64 {
    SystemTime::now().duration_since(at).map(|d| d.as_secs()).unwrap_or(0)
}

// ---- time, without a date library ----

fn days_from_civil(y: i64, m: i64, d: i64) -> i64 {
    let y = if m <= 2 { y - 1 } else { y };
    let era = if y >= 0 { y } else { y - 399 } / 400;
    let yoe = y - era * 400;
    let doy = (153 * (m + if m > 2 { -3 } else { 9 }) + 2) / 5 + d - 1;
    era * 146097 + yoe * 365 + yoe / 4 - yoe / 100 + doy - 719468
}

fn civil_from_days(z: i64) -> (i64, i64, i64) {
    let z = z + 719468;
    let era = if z >= 0 { z } else { z - 146096 } / 146097;
    let doe = z - era * 146097;
    let yoe = (doe - doe / 1460 + doe / 36524 - doe / 146096) / 365;
    let doy = doe - (365 * yoe + yoe / 4 - yoe / 100);
    let mp = (5 * doy + 2) / 153;
    let d = doy - (153 * mp + 2) / 5 + 1;
    let m = if mp < 10 { mp + 3 } else { mp - 9 };
    (yoe + era * 400 + if m <= 2 { 1 } else { 0 }, m, d)
}

/// Parses the RFC 3339 times coop prints, such as 2026-12-09T19:13:39.455173Z.
pub fn parse_time(s: &str) -> Option<SystemTime> {
    if s.len() < 20 || !s.is_ascii() {
        return None;
    }
    let num = |a: usize, b: usize| s.get(a..b)?.parse::<i64>().ok();
    let (y, mo, d, h, mi, se) = (num(0, 4)?, num(5, 7)?, num(8, 10)?, num(11, 13)?, num(14, 16)?, num(17, 19)?);
    let tail = &s[19..];
    // The status watch and an explicit refresh can finish out of order within one second.
    let nanos = if let Some(frac) = tail.strip_prefix('.') {
        let n = frac.bytes().take(9).take_while(u8::is_ascii_digit).count();
        frac[..n].parse::<u32>().ok()? * 10u32.pow(9 - n as u32)
    } else {
        0
    };
    let mut offset = 0;
    if let Some(pos) = tail.rfind(['+', '-']) {
        let z = &tail[pos..];
        if z.len() >= 6 {
            let sign = if z.starts_with('-') { -1 } else { 1 };
            offset = sign * (z[1..3].parse::<i64>().ok()? * 3600 + z[4..6].parse::<i64>().ok()? * 60);
        }
    }
    let unix = days_from_civil(y, mo, d) * 86400 + h * 3600 + mi * 60 + se - offset;
    Some(UNIX_EPOCH + Duration::new(unix.max(0) as u64, nanos))
}

/// This machine's UTC offset in seconds, asked of the system once.
pub fn utc_offset() -> i64 {
    static OFFSET: OnceLock<i64> = OnceLock::new();
    *OFFSET.get_or_init(|| {
        let out = std::process::Command::new("date").arg("+%z").output().ok();
        let s = out.map(|o| String::from_utf8_lossy(&o.stdout).trim().to_string()).unwrap_or_default();
        if s.len() == 5 {
            let sign = if s.starts_with('-') { -1 } else { 1 };
            sign * (s[1..3].parse::<i64>().unwrap_or(0) * 3600 + s[3..5].parse::<i64>().unwrap_or(0) * 60)
        } else {
            0
        }
    })
}

pub fn unix(at: SystemTime) -> i64 {
    at.duration_since(UNIX_EPOCH).map(|d| d.as_secs() as i64).unwrap_or(0)
}

/// The local calendar day a moment falls on, as days since 1970.
pub fn local_day(at: SystemTime) -> i64 {
    (unix(at) + utc_offset()).div_euclid(86400)
}

pub fn iso_day(day: i64) -> String {
    let (y, m, d) = civil_from_days(day);
    format!("{y:04}-{m:02}-{d:02}")
}

const MONTHS: [&str; 12] = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];

/// "Dec 9" for a day number from `local_day`.
pub fn day_label(day: i64) -> String {
    let (_, m, d) = civil_from_days(day);
    format!("{} {d}", MONTHS[(m - 1).clamp(0, 11) as usize])
}

/// "Dec 9" for the 2026-12-09 that starts a task id, with the year when it is not this one.
pub fn fmt_day(ymd: &str) -> String {
    let part = |a: usize, b: usize| ymd.get(a..b).and_then(|v| v.parse::<i64>().ok());
    let (Some(y), Some(m), Some(d)) = (part(0, 4), part(5, 7), part(8, 10)) else { return ymd.to_string() };
    day_text(y, m, d, civil_from_days(local_day(SystemTime::now())).0)
}

/// "Dec 9" in local time, with the year when it is not this one.
pub fn day_at(at: SystemTime) -> String {
    let (y, m, d) = civil_from_days(local_day(at));
    day_text(y, m, d, civil_from_days(local_day(SystemTime::now())).0)
}

/// "Dec 9", with the year when it is not `this_year`.
fn day_text(y: i64, m: i64, d: i64, this_year: i64) -> String {
    let month = MONTHS[(m - 1).clamp(0, 11) as usize];
    if y == this_year { format!("{month} {d}") } else { format!("{month} {d}, {y}") }
}

/// "Sat Dec 13, 14:32" in local time.
pub fn weekday_time(at: SystemTime) -> String {
    const WEEKDAYS: [&str; 7] = ["Thu", "Fri", "Sat", "Sun", "Mon", "Tue", "Wed"];
    let local = unix(at) + utc_offset();
    let day = local.div_euclid(86400);
    let (_, m, d) = civil_from_days(day);
    let secs = local.rem_euclid(86400);
    // Day 0, January 1 1970, was a Thursday.
    let weekday = WEEKDAYS[day.rem_euclid(7) as usize];
    format!("{weekday} {} {d}, {:02}:{:02}", MONTHS[(m - 1).clamp(0, 11) as usize], secs / 3600, (secs % 3600) / 60)
}

/// The local wall-clock time, HH:MM:SS.
pub fn clock(at: SystemTime) -> String {
    let day = (unix(at) + utc_offset()).rem_euclid(86400);
    format!("{:02}:{:02}:{:02}", day / 3600, (day % 3600) / 60, day % 60)
}

/// Where a wall-clock moment sits on the app clock. It is negative for
/// anything that happened before the window opened.
pub fn app_time(at: SystemTime) -> f64 {
    let age = SystemTime::now().duration_since(at).map(|d| d.as_secs_f64()).unwrap_or(0.0);
    now() - age
}

/// The agent a target such as `codex:gpt-6-astra/high@work` names.
pub fn agent_of(target: &str) -> String {
    target.split([':', '@', '/']).next().unwrap_or("").to_string()
}

/// One argument as a shell would need it written.
pub fn shell_quote(arg: &str) -> String {
    let plain = !arg.is_empty() && arg.chars().all(|c| c.is_ascii_alphanumeric() || "_@%+=:,./-".contains(c));
    if plain { arg.to_string() } else { format!("'{}'", arg.replace('\'', "'\\''")) }
}

/// A command as you would type it, with each argument quoted where it must be.
pub fn shell_line(argv: &[String]) -> String {
    argv.iter().map(|a| shell_quote(a)).collect::<Vec<_>>().join(" ")
}

/// Splits a command written in code into its arguments.
pub fn words(command: &str) -> Vec<String> {
    command.split_whitespace().map(String::from).collect()
}

/// The script a terminal runs for a command: go to the folder, show the
/// command, run it. Every part is quoted, so nothing in an argument can end
/// the command and start another.
pub fn terminal_script(path_env: &str, dir: &str, argv: &[String]) -> String {
    let line = shell_line(argv);
    format!(
        "#!/bin/sh\nexport PATH={}\ncd {} || exit 1\nclear\necho {}\n{line}\n",
        shell_quote(path_env),
        shell_quote(dir),
        shell_quote(&format!("$ {line}"))
    )
}

// ---- roles, fork tasks, changed files, checks, editors ----

/// How a preset role works for its lead. A role's name is anything a person
/// wrote in the preset; its mode is one of these two, so the mode picks the
/// icon and the name is only ever shown as text.
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum RoleMode {
    /// `mode: consult`: it reads and answers, and cannot edit files.
    Consult,
    /// `mode: delegate`: it may edit the worktree; the lead commits.
    Delegate,
    /// `mode: native`: a subagent inside the lead's own CLI.
    Native,
}

impl RoleMode {
    pub fn icon(self) -> Glyph {
        match self {
            RoleMode::Consult => Glyph::Look,
            RoleMode::Delegate => Glyph::Edit,
            RoleMode::Native => Glyph::NativeRole,
        }
    }

    pub fn means(self) -> &'static str {
        match self {
            RoleMode::Consult => "consult: reads and answers, cannot edit",
            RoleMode::Delegate => "delegate: may edit files, never commits",
            RoleMode::Native => "native: a subagent inside the lead’s own CLI",
        }
    }

    /// The mode as a preset writes it.
    pub fn parse(word: &str) -> RoleMode {
        match word {
            "delegate" => RoleMode::Delegate,
            "native" => RoleMode::Native,
            _ => RoleMode::Consult,
        }
    }
}

/// A project task a fork was given, with its subtasks.
#[derive(Clone)]
pub struct ForkTask {
    pub id: String,
    pub title: String,
    pub state: TaskState,
    /// coop's word for where the fork's work on it stands, when it has one:
    /// reviewing, ready.
    pub phase: String,
    pub subtasks: Vec<(bool, String)>,
}

impl ForkTask {
    /// The word and whether the work on it has finished.
    pub fn standing(&self) -> (&'static str, bool) {
        match (self.phase.as_str(), self.state) {
            ("ready", _) => ("Reviewed", true),
            ("reviewing", _) => ("In review", false),
            ("blocked", _) | (_, TaskState::Blocked) => ("Blocked", false),
            (_, TaskState::Done) => ("Done", true),
            (_, TaskState::Todo) => ("Todo", false),
            _ => ("In progress", false),
        }
    }
}

/// The check boxes of a task file: whether each is ticked, and its text.
pub fn subtasks_of(task_md: &str) -> Vec<(bool, String)> {
    task_md
        .lines()
        .filter_map(|line| {
            let l = line.trim_start();
            let (done, rest) = if let Some(rest) = l.strip_prefix("- [x]").or_else(|| l.strip_prefix("- [X]")) {
                (true, rest)
            } else {
                let rest = l.strip_prefix("- [ ]")?;
                (false, rest)
            };
            // A feedback round names the file's own section, which the panel shows by itself.
            Some((done, rest.trim().trim_end_matches(" (see ## Feedback)").to_string()))
        })
        .filter(|s| !template_line(&s.1))
        .collect()
}

/// The entries of a task's log.md, oldest first, without the template's comments, headings,
/// quotes and code fences. An entry is a list item or a paragraph: a line that only continues
/// the one above (a wrapped sentence, or an indented line under a list item) is joined to it, so
/// a sentence wrapped at 100 columns is one entry and not three. Read once with the task's files,
/// not per frame.
pub fn log_entries(log: &str) -> Vec<String> {
    // A log starts as a template whose instructions sit in comments, some over several lines.
    let log = without_comments(log);
    let mut out: Vec<String> = Vec::new();
    // Whether the next plain line may continue the last entry: no blank line, heading, quote or
    // fence came between.
    let (mut open, mut fenced) = (false, false);
    for line in log.lines() {
        let l = line.trim();
        if l.starts_with("```") {
            (fenced, open) = (!fenced, false);
            continue;
        }
        // A log that quotes its decision file repeats what the panel shows above: quoted lines stay out.
        if fenced || l.is_empty() || l.starts_with('#') || l.starts_with('>') {
            open = false;
            continue;
        }
        let item = l.strip_prefix("- ").or_else(|| l.strip_prefix("* ")).or_else(|| {
            let digits = l.chars().take_while(char::is_ascii_digit).count();
            (digits > 0).then(|| l[digits..].strip_prefix(". ")).flatten()
        });
        match (item, out.last_mut()) {
            (None, Some(last)) if open => {
                last.push(' ');
                last.push_str(l);
            }
            (item, _) => out.push(item.unwrap_or(l).trim().to_string()),
        }
        open = true;
    }
    out
}

/// A task file without the parts its template left unfilled (a check box or a labelled line that
/// still holds only "<…>"), and without a Subtasks heading that then has nothing under it.
pub fn without_template(task_md: &str) -> String {
    let kept: Vec<&str> = task_md
        .lines()
        .filter(|line| {
            // "- [ ] <…>" and "**Context:** <…>": the label with nothing written after it.
            let l = line.trim();
            let rest = l.strip_prefix("- [ ]").or_else(|| l.strip_prefix("**").and_then(|r| r.split_once(":**")).map(|(_, rest)| rest));
            !rest.is_some_and(|rest| template_line(rest.trim()))
        })
        .collect();
    let mut out: Vec<&str> = Vec::new();
    for (i, line) in kept.iter().enumerate() {
        let next = kept[i + 1..].iter().find(|l| !l.trim().is_empty());
        if line.starts_with('#')
            && i > 0
            && next.is_none_or(|n| n.starts_with('#'))
            && kept.len() != task_md.lines().count()
            && line.trim_start_matches('#').trim() == "Subtasks"
        {
            continue;
        }
        out.push(line);
    }
    out.join("\n")
}

/// A task file without its `<!-- … -->` comments, which hold coop's instructions to the agent
/// that writes it (decision.md starts with one), so no comment is ever read as the file's text.
/// A comment left open runs to the end of the file.
pub fn without_comments(text: &str) -> String {
    let mut out = text.to_string();
    while let Some(a) = out.find("<!--") {
        let b = out[a..].find("-->").map(|i| a + i + 3).unwrap_or(out.len());
        out.replace_range(a..b, "");
    }
    out
}

/// A line coop's task template leaves for the writer to replace, such as "<a small step>".
pub fn template_line(text: &str) -> bool {
    text.starts_with('<') && text.ends_with('>')
}

/// How many of five squares stand for added lines and for removed lines. A
/// side that changed anything keeps at least one square.
pub fn diff_blocks(added: u32, removed: u32) -> (u32, u32) {
    let total = added + removed;
    if total == 0 {
        return (0, 0);
    }
    if total <= 5 {
        return (added, removed);
    }
    let mut green = ((added as f32 / total as f32) * 5.0).round() as u32;
    let mut red = ((removed as f32 / total as f32) * 5.0).round() as u32;
    if added > 0 && green == 0 {
        green = 1;
    }
    if removed > 0 && red == 0 {
        red = 1;
    }
    while green + red > 5 {
        if green >= red { green -= 1 } else { red -= 1 }
    }
    (green, red)
}

#[derive(Clone, Copy, PartialEq, Eq, Debug, Default)]
pub enum StepState {
    #[default]
    NotRun,
    Running,
    Passed,
    Failed,
    /// Nothing failed, and a person should look.
    Attention,
}

/// One of a project's checks, in run order: an entry of `checks.list` in coop's status and review
/// JSON or of a fork's `last_checks`, or what a run printed about it.
#[derive(Clone, Default, Debug, PartialEq)]
pub struct Check {
    /// Empty for a one-command `gate:`.
    pub name: String,
    pub command: String,
    pub state: StepState,
    pub exit: Option<i32>,
    pub ms: Option<u64>,
    /// Its own output in the run's lines.
    pub lines: std::ops::Range<usize>,
    /// The output coop's JSON kept, for a check whose lines hold none.
    pub output: Vec<String>,
    /// coop kept only the end of the output.
    pub truncated: bool,
}

impl Check {
    pub fn from_json(v: &serde_json::Value) -> Check {
        let s = |k: &str| v.get(k).and_then(serde_json::Value::as_str).unwrap_or("").to_string();
        let state = match s("state").as_str() {
            "passed" => StepState::Passed,
            "failed" => StepState::Failed,
            _ => StepState::NotRun,
        };
        Check {
            name: s("name"),
            command: s("command"),
            state,
            exit: v.get("exit_code").and_then(serde_json::Value::as_i64).map(|c| c as i32),
            ms: v.get("duration_ms").and_then(serde_json::Value::as_u64),
            lines: 0..0,
            output: s("output").lines().map(str::to_string).collect(),
            truncated: v.get("output_truncated").and_then(serde_json::Value::as_bool).unwrap_or(false),
        }
    }

    /// The checks in `v.list`, as in `checks` and `last_checks`.
    pub fn list(v: &serde_json::Value) -> Vec<Check> {
        v.get("list").and_then(serde_json::Value::as_array).map(|l| l.iter().map(Check::from_json).collect()).unwrap_or_default()
    }

    /// What a person calls it: its name, or "Project checks" for the one command of a `gate:`.
    pub fn title(&self) -> String {
        if self.name.is_empty() { "Project checks".into() } else { self.name.clone() }
    }
}

/// A fork's last check run, by a review or a merge: `last_checks` in `coop fork ls --json`.
#[derive(Clone, Default, Debug)]
pub struct LastChecks {
    pub at: Option<SystemTime>,
    /// review or merge.
    pub kind: String,
    /// The fork's commit whose changes were checked.
    pub commit: String,
    pub passed: bool,
    /// The fork's commits did not rebase onto the branch, so no check ran.
    pub conflict: bool,
    /// The paths that rebase stopped on, as coop lists them.
    pub conflict_files: Vec<String>,
    pub list: Vec<Check>,
}

/// The paths a rebase stopped on, from `conflict_files` of coop's checks JSON.
fn conflict_files(v: &serde_json::Value) -> Vec<String> {
    v.get("conflict_files").and_then(serde_json::Value::as_array).map(|l| l.iter().filter_map(|p| p.as_str().map(str::to_string)).collect()).unwrap_or_default()
}

impl LastChecks {
    pub fn from_json(v: &serde_json::Value) -> Option<LastChecks> {
        if !v.is_object() {
            return None;
        }
        let s = |k: &str| v.get(k).and_then(serde_json::Value::as_str).unwrap_or("").to_string();
        let at = v.get("at").and_then(serde_json::Value::as_str).and_then(parse_time);
        let state = s("state");
        Some(LastChecks { at, kind: s("kind"), commit: s("commit"), passed: state == "passed", conflict: state == "conflict", conflict_files: conflict_files(v), list: Check::list(v) })
    }
}

/// What a check or a merge printed, split at the lines coop marks its steps
/// with: the rebase of a temporary copy, then each of the project's checks.
#[derive(Debug)]
pub struct CheckRead {
    pub rebase: StepState,
    pub gate: StepState,
    /// The checks coop said it ran, in order, each with its own output.
    pub checks: Vec<Check>,
    /// Where the project checks' output, all of them, starts and ends in the lines.
    pub gate_lines: std::ops::Range<usize>,
    /// coop said the fork conflicts with the branch.
    pub conflict: bool,
    /// The paths the rebase stopped on, when coop's JSON lists them.
    pub conflict_files: Vec<String>,
}

impl CheckRead {
    /// Nothing has run.
    pub fn not_run() -> CheckRead {
        CheckRead { rebase: StepState::NotRun, gate: StepState::NotRun, checks: Vec::new(), gate_lines: 0..0, conflict: false, conflict_files: Vec::new() }
    }
}

/// The check a "Running" line starts: "Running: <command>" for a one-command `gate:`, "Running
/// <name>: <command>" for a named check.
fn check_started(line: &str) -> Option<Check> {
    let t = line.trim();
    if let Some(command) = t.strip_prefix("Running: ") {
        return Some(Check { command: command.to_string(), ..Default::default() });
    }
    let (name, command) = t.strip_prefix("Running ")?.split_once(": ")?;
    (!name.is_empty() && !name.contains(' ')).then(|| Check { name: name.to_string(), command: command.to_string(), ..Default::default() })
}

/// How a named check ended, from the line coop prints after it: "✓ test passed in 1m 20s" or
/// "✗ test failed in 3s, exit code 1".
fn check_ended(line: &str, name: &str) -> Option<(StepState, Option<i32>)> {
    if name.is_empty() {
        return None;
    }
    let t = line.trim();
    if t.strip_prefix("✓ ").and_then(|r| r.strip_prefix(name)).is_some_and(|r| r.starts_with(" passed in ")) {
        return Some((StepState::Passed, Some(0)));
    }
    let rest = t.strip_prefix("✗ ").and_then(|r| r.strip_prefix(name)).filter(|r| r.starts_with(" failed in "))?;
    Some((StepState::Failed, rest.rsplit_once("exit code ").and_then(|(_, c)| c.trim().parse().ok())))
}

/// Reads the output of `coop fork review --gate` or `coop fork merge`.
/// `exit` is the command's exit status once it has ended.
pub fn read_checks(lines: &[String], exit: Option<i32>) -> CheckRead {
    let has = |needle: &str| lines.iter().position(|l| l.contains(needle));
    let start = lines.iter().position(|l| {
        let t = l.trim();
        t.starts_with("Checking the changes after rebasing onto") || t == "Running project checks"
    });
    let command_at = start.and_then(|s| lines[s..].iter().position(|l| check_started(l).is_some()).map(|i| s + i));
    let first = command_at.or(start).map(|i| i + 1).unwrap_or(lines.len());
    // The checks' own output ends where coop speaks again.
    let end = lines
        .iter()
        .enumerate()
        .skip(first)
        .find(|(_, l)| {
            let t = l.trim();
            t.starts_with("Changes in fork ")
                || t.contains("Project checks passed")
                || t.contains("Project checks failed")
                || t.contains("Project checks changed files")
                || t.contains("Merged fork")
                || t.starts_with("Signing the merged")
        })
        .map(|(i, _)| i)
        .unwrap_or(lines.len());
    // A blank line coop prints before its own next line is not the checks' output.
    let end = (first.min(end)..end).rev().find(|i| !lines[*i].trim().is_empty()).map(|i| i + 1).unwrap_or(first.min(end));
    let conflict = has("conflicts with").or_else(|| has("could not be rebased"));
    let passed = has("Project checks passed").or_else(|| has("Merged fork"));
    let failed = has("Project checks failed").or_else(|| has("Project checks changed files"));
    let none = has("No project checks are configured");
    let ended = exit.is_some();
    let gate = match (start, passed, failed) {
        (_, _, Some(_)) => StepState::Failed,
        (_, Some(_), _) => StepState::Passed,
        (Some(_), ..) if !ended => StepState::Running,
        (Some(_), ..) if exit == Some(0) => StepState::Passed,
        (Some(_), ..) => StepState::Failed,
        (None, ..) if none.is_some() => StepState::Attention,
        _ => StepState::NotRun,
    };
    let rebase = if conflict.is_some() {
        StepState::Failed
    } else if start.is_some() || passed.is_some() || none.is_some() {
        StepState::Passed
    } else if !ended {
        StepState::Running
    } else if exit == Some(0) {
        StepState::Passed
    } else {
        StepState::Failed
    };
    // Each check: from its Running line to the line coop prints when it ends, or to the next
    // check. A check with no line of its own about how it ended (a one-command gate:, or the one
    // still running) takes the state of the checks as a whole.
    let mut checks: Vec<Check> = Vec::new();
    if let Some(at) = command_at {
        for (i, line) in lines.iter().enumerate().take(end).skip(at) {
            if let Some(mut check) = check_started(line) {
                if let Some(last) = checks.last_mut().filter(|c| c.lines.end == end) {
                    last.lines.end = i;
                }
                check.lines = i + 1..end;
                checks.push(check);
            } else if let Some(last) = checks.last_mut().filter(|c| c.lines.end == end && c.state == StepState::NotRun)
                && let Some((state, code)) = check_ended(line, &last.name)
            {
                (last.state, last.exit, last.lines.end) = (state, code, i);
            }
        }
    }
    let count = checks.len();
    for (k, check) in checks.iter_mut().enumerate() {
        if check.state == StepState::NotRun {
            check.state = if k + 1 == count { gate } else { StepState::Passed };
        }
    }
    CheckRead { rebase, gate, checks, gate_lines: first.min(end)..end, conflict: conflict.is_some(), conflict_files: Vec::new() }
}

/// The arguments that open a file at a line in an editor, and whether the
/// editor needs a terminal. `editor` is the editor's own command, split into
/// words, as coop reads it from `COOP_EDITOR` or Git's `core.editor`.
///
/// Editors disagree on how a line is given. The ones named here are the ones
/// coop looks for, the JetBrains family and the usual terminal editors. Any
/// other command gets the file alone.
pub fn editor_argv(editor: &[String], file: &str, line: u32) -> (Vec<String>, bool) {
    let mut argv: Vec<String> = editor.iter().filter(|a| *a != "--wait" && *a != "-w").cloned().collect();
    let name = argv.first().map(|p| p.rsplit('/').next().unwrap_or(p).to_string()).unwrap_or_default();
    let at = format!("{file}:{line}");
    let mut terminal = false;
    match name.as_str() {
        "code" | "code-insiders" | "codium" | "cursor" | "windsurf" => argv.extend(["--goto".to_string(), at]),
        "zed" | "zeditor" | "subl" | "hx" | "helix" => {
            terminal = matches!(name.as_str(), "hx" | "helix");
            argv.push(at)
        }
        "idea" | "goland" | "pycharm" | "webstorm" | "rubymine" | "clion" | "rustrover" | "phpstorm" | "fleet" => {
            argv.extend(["--line".to_string(), line.to_string(), file.to_string()])
        }
        "mate" => argv.extend(["-l".to_string(), line.to_string(), file.to_string()]),
        "vi" | "vim" | "nvim" | "nano" | "emacs" | "micro" | "kak" => {
            terminal = true;
            argv.extend([format!("+{line}"), file.to_string()])
        }
        _ => argv.push(file.to_string()),
    }
    (argv, terminal)
}

/// The project's checks as `coop fork review --json` reports them.
#[derive(Clone, Default, Debug)]
pub struct ReviewChecks {
    pub configured: bool,
    /// The checks coop runs, in order, and how each ended when they ran.
    pub list: Vec<Check>,
    /// not_run, not_configured, passed, failed, changed_files or conflict.
    pub state: String,
    /// The paths the fork's commits conflict in, for a conflict.
    pub conflict_files: Vec<String>,
}

impl ReviewChecks {
    pub fn from_json(v: &serde_json::Value) -> ReviewChecks {
        let s = |k: &str| v.get(k).and_then(serde_json::Value::as_str).unwrap_or("").to_string();
        ReviewChecks {
            configured: v.get("configured").and_then(serde_json::Value::as_bool).unwrap_or(false),
            list: Check::list(v),
            state: s("state"),
            conflict_files: conflict_files(v),
        }
    }
}

/// coop's reason from a failed `--json` command: its JSON error on stdout, else the first line of
/// stderr after its ✗ mark.
pub fn command_failure(stdout: &[u8], stderr: &[u8]) -> Option<String> {
    let text = String::from_utf8_lossy(stdout);
    if let Some(error) =
        text.lines().rev().find_map(|l| serde_json::from_str::<serde_json::Value>(l).ok()).and_then(|v| v.get("error").cloned())
    {
        let headline = error.get("headline").and_then(|h| h.as_str()).unwrap_or("").to_string();
        let cause = error.get("cause").and_then(|c| c.as_str()).unwrap_or("");
        if !headline.is_empty() {
            return Some(if cause.is_empty() { headline } else { format!("{headline}. {cause}") });
        }
    }
    // coop prints what failed, a blank line, then why. Both are told. The lines after the next
    // blank one are what to run: a single one is the whole way on, so it is told too, and a list
    // of several is left to the terminal.
    // A command run on a terminal prints everything to one stream, after the terminal's own ^D.
    let text = String::from_utf8_lossy(if stderr.iter().all(u8::is_ascii_whitespace) { stdout } else { stderr });
    let mut lines = text
        .lines()
        .map(|l| plain_line(l).trim().trim_start_matches("^D").trim_start_matches(['✗', ' ', '\u{8}']).to_string())
        .skip_while(|l| l.is_empty());
    let headline = lines.next()?;
    let mut rest = lines.skip_while(|l| l.is_empty());
    let mut cause: Vec<String> = rest.by_ref().take_while(|l| !l.is_empty()).collect();
    let steps: Vec<String> = rest.filter(|l| !l.is_empty()).collect();
    if let ([step], false) = (steps.as_slice(), cause.is_empty()) {
        cause.push(step.split_whitespace().collect::<Vec<_>>().join(" "));
    }
    Some(if cause.is_empty() { headline } else { format!("{}. {}", headline.trim_end_matches('.'), cause.join(" ")) })
}

/// A commit message's body without the trailers the commit page already shows: the Coop-Task
/// and Co-Authored-By lines of its last paragraph, when that paragraph is all trailers, with any
/// folded lines that continue them. The same words earlier in the body are the message's own.
pub fn commit_body(raw: &str) -> String {
    let lines: Vec<&str> = raw.trim_end().lines().collect();
    let start = lines.iter().rposition(|l| l.trim().is_empty()).map_or(0, |at| at + 1);
    let (text, last) = lines.split_at(start);
    let folded = |l: &str| l.starts_with([' ', '\t']);
    let key = |l: &str| {
        let key = l.split_once(':').map(|(k, _)| k).filter(|k| !k.is_empty() && k.chars().all(|c| c.is_ascii_alphanumeric() || c == '-'));
        key.map(str::to_ascii_lowercase)
    };
    let trailers = last.first().is_some_and(|l| key(l).is_some()) && last.iter().all(|l| folded(l) || key(l).is_some());
    let mut kept: Vec<&str> = text.to_vec();
    let mut dropping = false;
    for line in last {
        if !trailers {
            kept.push(line);
            continue;
        }
        if !folded(line) {
            dropping = key(line).is_some_and(|k| k == "coop-task" || k == "co-authored-by");
        }
        if !dropping {
            kept.push(line);
        }
    }
    // Leading blank lines go, and trailing space; an indented first line keeps its indent.
    let kept: Vec<&str> = kept.into_iter().skip_while(|l| l.trim().is_empty()).collect();
    kept.join("\n").trim_end().to_string()
}

/// A subject that names a pull request: the text before its "#N", N, and the text after it.
/// GitHub writes a squash merge as "Roll worker A (#1865)" and a merge commit as
/// "Merge pull request #554 from acme/webhooks".
pub fn pull_request(subject: &str) -> Option<(&str, u64, &str)> {
    let digits = |s: &str| s.parse().ok().filter(|_| s.bytes().all(|b| b.is_ascii_digit()));
    if let Some(rest) = subject.strip_prefix("Merge pull request #") {
        let (number, after) = rest.split_once(' ').unwrap_or((rest, ""));
        return Some(("Merge pull request", digits(number)?, after.trim()));
    }
    let (text, rest) = subject.trim_end().strip_suffix(')')?.rsplit_once("(#")?;
    Some((text.trim_end(), digits(rest)?, ""))
}

/// "owner/repo" from a GitHub remote's address, in its https, ssh or scp form.
pub fn github_repo(url: &str) -> Option<String> {
    let url = url.trim();
    let path = ["https://github.com/", "http://github.com/", "ssh://git@github.com/", "git@github.com:"]
        .iter()
        .find_map(|prefix| url.strip_prefix(prefix))?;
    let path = path.trim_end_matches('/');
    let path = path.strip_suffix(".git").unwrap_or(path);
    let (owner, repo) = path.split_once('/')?;
    let fine = |s: &str| !s.is_empty() && s.chars().all(|c| c.is_ascii_alphanumeric() || "-_.".contains(c));
    (fine(owner) && fine(repo)).then(|| format!("{owner}/{repo}"))
}

/// Why a push failed when the remote has commits this Mac lacks.
pub const REMOTE_AHEAD: &str = "Remote has new commits";
/// Why a push failed when Git needed a password or a passphrase it could not ask for: the one
/// push failure a terminal can fix, so only it offers one.
pub const AUTH_FAILED: &str = "Sign-in failed";
/// Why a published branch in a submodule does not follow its remote.
pub const UPSTREAM_SUBMODULE: &str = "This checkout is a submodule, so co:op did not set the branch to follow its remote. The command that sets it is ready to copy.";

/// Why a project whose loop is running cannot be updated from the remote: its agent commits on
/// that branch.
pub const UPDATE_HELD_BY_LOOP: &str = "A loop is running in this project. Update from the remote once it has finished.";
/// Why nothing is updated from the remote while a push or a signing runs: both move the branch.
pub const UPDATE_HELD_BY_PUSH: &str = "A push is running. Update from the remote once it has finished.";

/// The main button of a branch's review after its last push.
#[derive(Clone, Copy, Debug, PartialEq)]
pub enum PushFace {
    /// Push, as always.
    Push,
    /// Update from the remote: the remote has commits this Mac lacks, seen by the last fetch or
    /// said by the remote when it refused a push, so a push would fail. Push waits in the menu.
    Update,
    /// That update is running.
    Updating,
    /// That update cannot run now, for this reason.
    UpdateHeld(&'static str),
}

/// The branch's main button from its last push's failure, whether the last fetch saw commits to
/// pull, whether this project is updating from the remote, whether its loop runs and whether a
/// push or a signing runs. Any failure but the remote's new commits keeps Push, as trying again
/// can work.
pub fn push_face(failure: Option<&str>, behind: bool, updating: bool, loop_running: bool, push_running: bool) -> PushFace {
    if failure != Some(REMOTE_AHEAD) && !behind {
        PushFace::Push
    } else if updating {
        PushFace::Updating
    } else if push_running {
        PushFace::UpdateHeld(UPDATE_HELD_BY_PUSH)
    } else if loop_running {
        PushFace::UpdateHeld(UPDATE_HELD_BY_LOOP)
    } else {
        PushFace::Update
    }
}

/// Keep remote URLs, credentials and arbitrary server output out of the branch label.
pub fn push_reason(lines: &[String]) -> &'static str {
    for line in lines.iter().rev() {
        let line = line.to_ascii_lowercase();
        let has = |terms: &[&str]| terms.iter().any(|term| line.contains(term));
        if has(&["(fetch first)", "(non-fast-forward)"]) {
            return REMOTE_AHEAD;
        }
        if has(&["authentication failed", "permission denied (publickey)", "terminal prompts disabled"]) {
            return AUTH_FAILED;
        }
        if has(&["could not resolve host", "unable to connect", "failed to connect", "connection refused", "connection timed out"]) {
            return "Remote unreachable";
        }
        if has(&["[rejected]", "[remote rejected]"]) {
            return "Push rejected";
        }
    }
    "Push failed"
}

/// git's reason from a failed command, in one line. A pull prints its fetch first, a line per
/// branch that moved, so the reason is the line git marks, not the first one.
/// The paths a rebase said it could not merge, from git's CONFLICT lines, each once and in git's
/// order. They are read for display only.
pub fn conflict_paths(output: &str) -> Vec<String> {
    let mut paths: Vec<String> = Vec::new();
    for line in output.lines() {
        let Some(rest) = line.strip_prefix("CONFLICT (").and_then(|l| l.split_once("): ")).map(|(_, rest)| rest) else { continue };
        let path = match rest.strip_prefix("Merge conflict in ") {
            Some(path) => path,
            None => match rest.split_once(" deleted in ") {
                Some((path, _)) => path,
                None => continue,
            },
        };
        if !path.is_empty() && !paths.iter().any(|p| p == path) {
            paths.push(path.to_string());
        }
    }
    paths
}

/// What the app asks a project's agent after an update from the remote stopped on a conflict:
/// fixed words and the two branch names. The agent finds the conflicting files itself. The
/// project's agent is told not to change source files unless asked for exactly that, so the ask
/// says so in words; the remote's commits are fetched already, so it needs no network.
pub fn rebase_ask(branch: &str, upstream: &str) -> String {
    format!(
        // text: written for an agent or a task file
        "Updating the branch {branch} from {upstream} stopped on a conflict, and the update was undone. \
         Rebase {branch} onto {upstream} in this checkout and resolve the conflicts so that the work of both sides is kept. \
         This lifts the limit on changing source files, for this rebase only. \
         {upstream} is fetched already: do not fetch or pull. \
         Then run the project's checks and tell me, file by file, how you resolved each conflict. \
         Do not push: I review the result first."
    )
}

/// What the app asks a project's agent after an update from the remote worked but the person's
/// uncommitted changes no longer apply on top of it: git left conflict marks in those files and
/// kept the changes as the commit `kept`. Fixed words, the two branch names and that commit.
pub fn overlap_ask(branch: &str, upstream: &str, kept: &str) -> String {
    format!(
        // text: written for an agent or a task file
        "Updating the branch {branch} from {upstream} worked, but my uncommitted changes overlap with the new commits.          Git left conflict marks in the files `git diff --name-only --diff-filter=U` lists, and my changes from before the update are the commit {kept}: `git stash show -p {kept}` prints them.          Edit those files so that the remote's work and my changes are both kept, with no conflict marks left.          This lifts the limit on changing source files, for these files only.          Run `git restore --staged` on each file you resolved, so my changes stay uncommitted: do not commit, fetch or pull.          Then run the project's checks and tell me, file by file, how you resolved each conflict.          Do not push: I review the result first."
    )
}

/// The branch and upstream of a message that is exactly `overlap_ask`.
pub fn overlap_asked(text: &str) -> Option<(String, String)> {
    let (branch, rest) = text.strip_prefix("Updating the branch ")?.split_once(" from ")?;
    let (upstream, rest) = rest.split_once(" worked, but my uncommitted changes")?;
    let kept = rest.split_once("the update are the commit ")?.1.split_once(':')?.0;
    (overlap_ask(branch, upstream, kept) == text).then(|| (branch.to_string(), upstream.to_string()))
}

/// The commit `git pull --autostash` set a person's uncommitted changes aside as, read from what
/// it printed. Whether they applied again afterwards is read from the checkout, not from Git's
/// sentence about it, which changed between Git 2.47 and 2.56.
pub fn autostash_commit(output: &str) -> Option<String> {
    let sha = output.lines().find_map(|l| l.strip_prefix("Created autostash: "))?.trim();
    (!sha.is_empty() && sha.chars().all(|c| c.is_ascii_hexdigit())).then(|| sha.to_string())
}

/// The branch and upstream of a message that is exactly `rebase_ask`, so the conversation draws
/// it as a card and not as the long text the agent reads.
pub fn rebase_asked(text: &str) -> Option<(String, String)> {
    let (branch, rest) = text.strip_prefix("Updating the branch ")?.split_once(" from ")?;
    let (upstream, _) = rest.split_once(" stopped on a conflict")?;
    (rebase_ask(branch, upstream) == text).then(|| (branch.to_string(), upstream.to_string()))
}

/// Git's reason a branch switch, create or delete failed, in one sentence without its last full
/// stop. File names are git's and read as plain text.
pub fn branch_failure(output: &str) -> String {
    // The files git lists under the line, tab-indented: the first, and how many more.
    let files = || {
        let listed: Vec<&str> = output.lines().filter_map(|l| l.strip_prefix('\t')).map(str::trim).filter(|l| !l.is_empty()).collect();
        match listed.as_slice() {
            [] => String::new(),
            [one] => format!(" {one}"),
            [first, rest @ ..] => format!(" {first} and {} more", rest.len()),
        }
    };
    if output.contains("Your local changes to the following files would be overwritten") {
        format!("your uncommitted changes to{} would be overwritten. Commit or discard them first", files())
    } else if output.contains("untracked working tree files would be overwritten") {
        let files = files();
        let files = if files.contains(" more") || files.is_empty() { format!("the files{files}") } else { format!("the file{files}") };
        format!("{files} that Git does not track would be overwritten. Move or remove them first")
    } else if output.contains("is not fully merged") {
        "it has commits that are on no other branch and not on its remote. co:op never forces a delete".into()
    } else if output.contains("already exists") {
        "a branch with that name exists".into()
    } else if output.contains("invalid reference") || output.contains("not found") {
        "the branch is no longer there".into()
    } else if let Some(own) = [crate::git::BRANCH_MID_OPERATION, crate::git::BRANCH_TWIN, crate::git::BRANCH_IN_WORKTREE, crate::git::ODD_NAME]
        .into_iter()
        .find(|own| output.contains(own))
    {
        own.trim_end_matches('.').into()
    } else if output.contains("checked out at") || output.contains("used by worktree") {
        crate::git::BRANCH_IN_WORKTREE.into()
    } else if output.contains("you need to resolve your current index first") || output.contains("needs merge") {
        "the checkout has a merge or rebase that is not finished".into()
    } else {
        git_failure(output)
    }
}

pub fn git_failure(output: &str) -> String {
    // The branch a pull follows was deleted on the remote: git says so over two lines.
    if output.contains("but no such ref was fetched") {
        let branch = output.split("'refs/heads/").nth(1).and_then(|rest| rest.split('\'').next());
        return match branch {
            Some(branch) => format!("the remote no longer has {branch}"),
            None => "the remote no longer has the branch this one follows".into(),
        };
    }
    // Git's own wording for the common cases is two or three clipped lines: one plain sentence
    // with what to do stands for them.
    let has = |terms: &[&str]| terms.iter().any(|term| output.contains(term));
    if has(&["untracked working tree files would be overwritten"]) {
        let listed: Vec<&str> = output.lines().filter_map(|l| l.strip_prefix('\t')).map(str::trim).filter(|l| !l.is_empty()).collect();
        return match listed.as_slice() {
            [one] => format!("the remote adds {one}, and a file with that name is here that Git does not track. Move or remove it first"),
            [first, rest @ ..] if !rest.is_empty() => {
                format!("the remote adds {first} and {} more, and files with those names are here that Git does not track. Move or remove them first", rest.len())
            }
            _ => "the remote adds files that are here and that Git does not track. Move or remove them first".into(),
        };
    }
    if has(&["you have unmerged files", "You have unmerged paths", "you need to resolve your current index first"]) {
        return "files here still hold conflict marks. Resolve them first".into();
    }
    if has(&["You have unstaged changes", "Your index contains uncommitted changes", "would be overwritten by merge", "would be overwritten by checkout"]) {
        return "you have uncommitted changes. Commit or discard them first".into();
    }
    if has(&["Not possible to fast-forward", "Need to specify how to reconcile divergent branches"]) {
        return "your branch and the remote both have new commits. Use Update from the remote".into();
    }
    let lines: Vec<&str> = output.lines().map(str::trim).filter(|l| !l.is_empty()).collect();
    let marked = |l: &&str| l.starts_with("fatal: ") || l.starts_with("error: ");
    if let Some(at) = lines.iter().position(marked) {
        // git only says it could not reach the remote: ssh said why on the line before.
        if lines[at] == "fatal: Could not read from remote repository." && at > 0 {
            return lines[at - 1].to_string();
        }
        return lines[at]["fatal: ".len()..].to_string();
    }
    // Unmarked: the last line that is not advice or a fetch's progress.
    lines
        .iter()
        .rev()
        // text: reads git's output
        .find(|l| !l.starts_with("hint:") && !l.starts_with("From ") && !l.contains(" -> "))
        .map_or_else(|| "git printed nothing".into(), |l| l.to_string())
}

/// Reads `coop fork review <name> --json` into what the Review page shows. The files keep the
/// review's groups, written the way the printed review lists them.
pub fn parse_review_json(text: &str) -> ForkReview {
    use serde_json::Value;
    let Ok(v) = serde_json::from_str::<Value>(text) else { return ForkReview::default() };
    let s = |v: &Value, k: &str| v.get(k).and_then(Value::as_str).unwrap_or("").to_string();
    let n = |v: &Value, k: &str| v.get(k).and_then(Value::as_u64).unwrap_or(0);
    let items = |v: &Value, k: &str| v.get(k).and_then(Value::as_array).cloned().unwrap_or_default();
    let mut r = ForkReview { into: s(&v, "into"), ..Default::default() };
    for task in items(&v, "tasks") {
        let dir = std::path::Path::new(task.get("dir").and_then(Value::as_str).unwrap_or(""));
        let under = |k: &str, sub: &str| {
            items(&task, k)
                .iter()
                .filter_map(Value::as_str)
                .map(|rel| dir.join(sub).join(rel).to_string_lossy().into_owned())
                .collect::<Vec<_>>()
        };
        r.shots.extend(under("screenshots", "screenshots"));
        r.artifacts.extend(under("artifacts", "artifacts"));
    }
    let commits = items(&v, "commits");
    let files = items(&v, "files");
    r.headline = format!(
        "{} {} · {} {} · +{} −{}",
        commits.len(),
        if commits.len() == 1 { "commit" } else { "commits" },
        files.len(),
        if files.len() == 1 { "file" } else { "files" },
        n(&v, "insertions"),
        n(&v, "deletions")
    );
    r.commits = commits.iter().map(|c| (s(c, "id"), s(c, "subject"))).collect();
    let attention = v.get("attention").cloned().unwrap_or(Value::Null);
    let blocked: Vec<String> = items(&attention, "merge_blocked").iter().filter_map(|b| b.as_str().map(String::from)).collect();
    if !blocked.is_empty() {
        r.warnings.push(("Merge is blocked by the project’s merge policy".into(), blocked.join(" ")));
    }
    let findings = |key: &str| {
        items(&attention, key)
            .iter()
            .map(|f| {
                let path = path_line(&s(f, "path"));
                let when = s(f, "when");
                if key == "review" || when.is_empty() { format!("{path} — {}", s(f, "reason")) } else { format!("{path} — {when}") }
            })
            .collect::<Vec<_>>()
    };
    let review = findings("review");
    if !review.is_empty() {
        r.warnings.push(("This change needs your review before merging".into(), review.join("\n")));
    }
    let mut local = findings("local");
    if attention.get("local_truncated").and_then(Value::as_bool) == Some(true) {
        local.push("Partial list. Run coop secrets find --include-ignored in the fork for a fuller review.".into());
    }
    if !local.is_empty() {
        r.warnings.push(("Local files that run in the fork (excluded from this merge)".into(), local.join("\n")));
    }
    r.uncommitted = v.get("uncommitted").and_then(Value::as_bool).unwrap_or(false);
    // The same sentences `coop fork review` prints under "Reviewed commit".
    let short = |sha: String| sha.chars().take(7).collect::<String>();
    let reviewed = v.get("reviewed").filter(|r| r.is_object()).cloned().unwrap_or(Value::Null);
    let rebase = reviewed.get("rebase").filter(|r| r.is_object()).cloned();
    if reviewed.is_object() {
        let (round, commit) = (n(&reviewed, "round"), short(s(&reviewed, "commit")));
        r.reviewed.push(format!("{commit} passed review round {round}"));
        if let Some(rebase) = &rebase {
            // A later round can sit on top of the rebased one, so coop names the rebased round
            // and its commit: the reported checks are about that commit.
            let commit = short(s(rebase, "commit"));
            r.reviewed.push(format!(
                "Round {} is round {} rebased onto {} at {}",
                n(rebase, "round"),
                n(rebase, "from_round"),
                s(rebase, "branch"),
                short(s(rebase, "onto"))
            ));
            let checks = s(rebase, "reported_checks");
            let lines: Vec<&str> = checks.lines().map(str::trim).filter(|l| !l.is_empty()).collect();
            if lines.is_empty() {
                r.reviewed.push(format!("Rebase checks the agent reported for {commit}: none"));
            } else {
                r.reviewed.push(format!("Rebase checks the agent reported for {commit}:"));
                r.reviewed.extend(lines.iter().map(|l| format!("- {l}")));
            }
        }
        let fork = s(&reviewed, "unreviewed_fork_commit");
        if !fork.is_empty() {
            r.reviewed.push(format!("Fork commit {} is not reviewed", short(fork)));
        }
    }
    for note in items(&v, "notes") {
        let earlier = note.get("before_rebase").and_then(Value::as_bool).unwrap_or(false);
        match rebase.as_ref().filter(|_| earlier) {
            Some(_) => {
                let written = n(&note, "written_for_round");
                r.notes.push(format!("{} (written for round {written}, before the rebase)", s(&note, "title")))
            }
            None => r.notes.push(s(&note, "title")),
        }
        for line in s(&note, "notes").lines().map(str::trim).filter(|l| !l.is_empty()) {
            r.notes.push(if line.starts_with("- ") { line.to_string() } else { format!("- {line}") });
        }
    }
    let checks = ReviewChecks::from_json(&v.get("checks").cloned().unwrap_or(Value::Null));
    match checks.state.as_str() {
        "not_configured" => r.warnings.push((
            "No project checks are configured".into(),
            "The project has no checks, so a merge runs none.".into(),
        )),
        "not_run" if !checks.configured => r.warnings.push((
            "No project checks are configured".into(),
            "The project has no checks, so a merge runs none.".into(),
        )),
        "not_run" => r.notes.push("Project checks will run when you merge.".into()),
        _ => {}
    }
    if let Some(cost) = v.get("reported_cost_usd").and_then(Value::as_f64) {
        r.notes.push(format!("Reported cost: ${cost:.2}"));
    }
    r.checks = Some(checks);
    r.sparse = v.get("sparse_checkout").and_then(SparseCheckout::from_json);
    r.diff = parse_review_diff(v["diff"].as_str().unwrap_or_default());
    split_for_users(&mut r);
    r
}

/// The review coop printed with a failing exit: only an isolated fork that conflicts with the project
/// branch has one, and the page shows it rather than the refusal.
pub fn conflict_review_json(text: &str) -> Option<ForkReview> {
    let v: serde_json::Value = serde_json::from_str(text).ok()?;
    (v.pointer("/checks/state")?.as_str()? == "conflict").then(|| parse_review_json(text))
}

/// What a check run found: read from its output, and, when coop printed the review as JSON at the
/// end, its verdict and each check's result taken from that instead of from coop's wording. A
/// check keeps the lines it printed as it ran; the JSON's copy of its output is for one whose
/// lines were not found.
pub fn read_check_run(lines: &[String], exit: Option<i32>, json: Option<&str>) -> CheckRead {
    let mut read = read_checks(lines, exit);
    let Some(doc) = json.and_then(|text| serde_json::from_str::<serde_json::Value>(text).ok()) else { return read };
    let checks = ReviewChecks::from_json(doc.get("checks").unwrap_or(&serde_json::Value::Null));
    let printed = std::mem::take(&mut read.checks);
    read.checks = checks
        .list
        .into_iter()
        .map(|mut check| {
            if let Some(seen) = printed.iter().find(|p| p.name == check.name && p.command == check.command) {
                check.lines = seen.lines.clone();
            }
            check
        })
        .collect();
    read.conflict = checks.state == "conflict";
    read.conflict_files = checks.conflict_files;
    read.rebase = if read.conflict { StepState::Failed } else { StepState::Passed };
    read.gate = match checks.state.as_str() {
        "passed" => StepState::Passed,
        "failed" | "changed_files" => StepState::Failed,
        "not_configured" => StepState::Attention,
        _ => StepState::NotRun,
    };
    read
}

/// A time as a person reads it: "today 14:24", or "Dec 12, 08:24".
pub fn fmt_when(at: SystemTime) -> String {
    let day = local_day(at);
    let time = clock(at).chars().take(5).collect::<String>();
    if day == local_day(SystemTime::now()) { format!("today {time}") } else { format!("{}, {time}", day_at(at)) }
}

/// An effort level as a person reads it: coop's "xhigh" is "extra high". The one place that
/// names effort levels.
pub fn effort_name(effort: &str) -> String {
    match effort {
        "xhigh" => "extra high".into(),
        "max" => "maximum".into(),
        other => other.to_string(),
    }
}

/// The parts of a target as `coop` writes one, `agent:model/effort@account`, each empty when the
/// target leaves it out. A target with no colon and no slash, as `claude@work`, names the agent.
#[derive(Default, Debug, PartialEq)]
pub struct Target {
    pub agent: String,
    pub model: String,
    pub effort: String,
    pub account: String,
}

impl Target {
    pub fn parse(target: &str) -> Target {
        let (rest, account) = target.rsplit_once('@').unwrap_or((target, ""));
        let (agent, rest) = match rest.split_once(':') {
            Some((agent, rest)) => (agent, rest),
            None if !rest.contains('/') => (rest, ""),
            None => ("", rest),
        };
        let (model, effort) = rest.split_once('/').unwrap_or((rest, ""));
        let own = |s: &str| s.trim().to_string();
        Target { agent: own(agent), model: own(model), effort: own(effort), account: own(account) }
    }
}

/// How long an in-progress task may show no change before it reads as stuck.
pub const STUCK_AFTER: u64 = 2 * 3600;

impl Task {
    /// The box working on this task now: the one that names it, or, where coop names none, the
    /// one in its project with its title.
    pub fn run<'a>(&self, project: &str, runs: &'a [Run]) -> Option<&'a Run> {
        runs.iter().find(|r| r.project == project && (r.task == self.id || (r.task.is_empty() && r.title == self.title)))
    }

    /// Host handoffs can also hold a task that has returned to Todo.
    pub fn stuck(&self, working: bool) -> Option<String> {
        if let Some(reason) = &self.more.needs_host {
            return Some(format!("Needs to run outside a box · {reason}"));
        }
        if self.state != TaskState::InProgress {
            return None;
        }
        // coop knows who holds the task and whether that holder is alive; the guess from file
        // times below is for a world that does not say.
        if let Some(standing) = &self.more.standing {
            return standing.stopped();
        }
        if working {
            return None;
        }
        if self.more.stopped {
            return Some("Its loop was stopped".into());
        }
        let idle = self.more.changed.map(elapsed).filter(|secs| *secs > STUCK_AFTER)?;
        Some(format!("No change for {}", fmt_dur(idle)))
    }
}

impl Project {
    /// Branch status and the Git reader refresh independently. Never show
    /// checks for a prior upstream or for another remote with the same name.
    pub fn tracked_branch(&self) -> Option<(&str, &str)> {
        let (name, sha) = self.worktree.as_ref()?.upstream.as_ref()?;
        (name == &self.branch.as_ref()?.upstream).then_some((name, sha))
    }

    pub fn worktree_tip(&self) -> Option<&str> {
        let (name, sha) = self.tracked_branch()?;
        name.starts_with("origin/").then_some(sha)
    }

    /// A review waits for `coop approve`: the access a project file asks for, its MCP servers or
    /// dependencies, or the files a box proposes to change on this computer.
    pub fn waits_for_approval(&self) -> bool {
        self.policy.as_ref().is_some_and(|p| p.pending.is_some()) || !self.unapproved.is_empty() || !self.host_files.is_empty()
    }

    /// The sidebar and Network header count the same requests without
    /// building their details. `network_ask().is_some()`, less the hidden files, which wait on the
    /// Loadout page.
    pub fn waits_on_network(&self) -> bool {
        (self.waits_for_approval() && !self.only_hidden_files_wait()) || self.policy.as_ref().is_some_and(|p| p.services_need_rules)
    }

    /// Files shown to boxes changed, and nothing else waits for `coop approve`.
    pub fn only_hidden_files_wait(&self) -> bool {
        self.hidden_files_wait()
            && self.unapproved.iter().all(|n| n == "hidden_files")
            && self.host_files.is_empty()
            && self.policy.as_ref().is_none_or(|p| p.pending.is_none() && !p.services_need_rules)
    }

    pub fn hidden_files_wait(&self) -> bool {
        self.unapproved.iter().any(|n| n == "hidden_files")
    }

    /// The Network page's waiting row for this project, with whether it is network access, which
    /// holds new runs.
    pub fn network_ask(&self) -> Option<(Pending, bool)> {
        match self.policy.as_ref().map(|policy| (policy.pending.as_ref(), policy)) {
            Some((Some(pending), _)) => Some((pending.clone(), true)),
            // Its services have no rules: no box starts until coop's offer to add them is answered. As in
            // Needs you, unapproved MCP servers or dependencies come first.
            Some((None, policy)) if policy.services_need_rules && self.unapproved.is_empty() => {
                let reason = policy.attention.split_once(". ").map_or(policy.attention.clone(), |x| x.1.to_string());
                Some((Pending { headline: "Services need network rules".into(), reason, ..Default::default() }, true))
            }
            // MCP servers or dependencies wait: the same row, in the app's words.
            _ => self
                .unapproved_words()
                .map(|(headline, detail)| (Pending { reason: format!("{headline}. {detail}"), headline, ..Default::default() }, false)),
        }
    }

    /// A dev server's box from the project's checkout, or from its fork `fork`, would be refused until
    /// a person approves that checkout's network access: the request Needs you offers to review.
    /// These are the requests `network_ask` marks as network access, whichever of them it lists
    /// first; MCP servers and dependencies alone hold no box.
    pub fn start_waits_for_access(&self, fork: Option<&str>) -> bool {
        match fork {
            Some(name) => self.forks.iter().any(|f| f.name == name && f.approval.as_ref().is_some_and(|a| !a.runs_on_approval)),
            None => self.policy.as_ref().is_some_and(|p| p.pending.as_ref().is_some_and(|a| !a.runs_on_approval) || p.services_need_rules),
        }
    }

    /// What waits when only the MCP servers or dependencies do, or only the files a box proposes
    /// to change on this computer: a headline and what it holds up.
    pub fn unapproved_words(&self) -> Option<(String, String)> {
        let (uses, mcp) = (self.unapproved.iter().any(|n| n == "uses"), self.unapproved.iter().any(|n| n == "mcp"));
        Some(match (uses, mcp) {
            (true, true) => (
                "Dependencies and MCP servers are not approved".into(),
                "Services do not start, and runs start without the MCP servers, until you approve them".into(),
            ),
            (true, false) => {
                ("Dependencies are not approved".into(), "Services do not start until you approve them".into())
            }
            (false, true) => {
                ("MCP servers are not approved".into(), "Runs start without them until you approve them".into())
            }
            (false, false) if self.unapproved.iter().any(|n| n == "project_accounts") => (
                "Review project accounts".into(),
                "Some presets or loop steps need your approval to use specific accounts".into(),
            ),
            (false, false) if self.unapproved.iter().any(|n| n == "private_folders") => (
                "Review folder access".into(),
                "Boxes keep using private copies until you approve sharing folders from this computer".into(),
            ),
            (false, false) if self.unapproved.iter().any(|n| n == "hidden_files") => {
                (HIDDEN_FILES_WAIT.into(), "Boxes cannot read them until you show the new versions".into())
            }
            (false, false) => return self.host_files_words().map(|detail| (HOST_FILES_WAIT.into(), detail)),
        })
    }

    /// What Needs you says under `HOST_FILES_WAIT`: which files a box proposes to change.
    fn host_files_words(&self) -> Option<String> {
        Some(match self.host_files.as_slice() {
            [] => return None,
            [one] => format!("A box proposes a change to {one}. Nothing changes until you answer"),
            many => format!("A box proposes changes to {} files. Nothing changes until you answer", many.len()),
        })
    }

    /// Needs you's own row for the files a box proposes to change on this computer. `asked` is
    /// the headline of the project's approval row, when it has one: the files get their row
    /// beside another review's, and no second row when that row is already theirs.
    pub fn host_files_need(&self, asked: Option<&str>) -> Option<Need> {
        let detail = self.host_files_words().filter(|_| asked != Some(HOST_FILES_WAIT))?;
        Some(Need {
            kind: NeedKind::Approval,
            title: HOST_FILES_WAIT.into(),
            project: self.name.clone(),
            detail,
            since: None,
            action: "Review",
            argv: vec!["coop".into(), "approve".into()],
            task: None,
            fork: None,
        })
    }

    /// No background loop has run here, as far as `coop status` says: the next start builds the
    /// project's images before it detaches, which the app shows in a panel. Unknown is not first.
    pub fn first_loop(&self) -> bool {
        self.background_loop.is_some() && !self.loop_ran
    }

    pub fn preferred_queue(&self, last: Option<&String>) -> Option<String> {
        self.queues
            .iter()
            .filter(|(_, ok)| *ok)
            .map(|(path, _)| path)
            .min_by_key(|path| (Some(*path) != last, path.as_str() != ".agent/tasks"))
            .cloned()
    }

    pub fn active_counts(&self) -> [u32; 4] {
        let mut counts = self.counts;
        counts[0] = counts[0].saturating_sub(self.scheduled);
        counts
    }

    /// Open queues are complete. The archive may contain only its newest tasks.
    pub fn recount(&mut self) {
        let mut counts = [0; 4];
        self.scheduled = 0;
        for task in self.tasks.iter() {
            counts[task.state.index()] += 1;
            self.scheduled += u32::from(task.more.not_before.is_some());
        }
        counts[3] = counts[3].max(self.counts[3]);
        self.counts = counts;
    }

    /// --tasks applies to the whole command, not just the --task next to it.
    /// When a pick needs an explicit queue, include every other selected queue
    /// and reject combinations that would still resolve to two tasks.
    pub fn pick_flags(&self, picks: &[(String, String)]) -> Result<Vec<String>, &'static str> {
        let mut flags = Vec::new();
        let mut queues = Vec::new();
        let scoped = picks.iter().any(|(_, key)| task_target(key).0.is_some());
        for (project, key) in picks {
            let Some(t) = self.find_task(key).filter(|t| project == &self.name && !t.more.backlog && t.state == TaskState::Todo) else {
                return Err("The selection changed. Choose tasks from one project’s Todo column.");
            };
            if scoped && !queues.contains(&t.more.queue.as_str()) {
                queues.push(t.more.queue.as_str());
            }
            flags.extend(["--task".into(), task_target(key).1.to_string()]);
        }
        if scoped {
            for (_, key) in picks {
                let id = task_target(key).1;
                if self.tasks.iter().filter(|t| task_target(&t.id).1 == id && queues.contains(&t.more.queue.as_str())).count() != 1 {
                    return Err("Two selected queues contain the same task ID. Run those queues separately.");
                }
            }
            for queue in queues {
                flags.extend(["--tasks".into(), queue.to_string()]);
            }
        }
        Ok(flags)
    }

    /// A task of the queue or an idea of the backlog, by id.
    pub fn find_task(&self, id: &str) -> Option<&Task> {
        self.tasks.iter().chain(self.backlog.iter()).find(|t| t.id == id)
    }

    /// For simulated data: a done task goes back to todo, as `coop tasks reopen` moves it.
    /// Whether the task is there to reopen.
    pub fn reopen(&mut self, id: &str) -> bool {
        let Some(t) = self.tasks.iter_mut().find(|t| t.id == id || task_target(&t.id).1 == id) else { return false };
        t.state = TaskState::Todo;
        self.recount();
        true
    }
}

/// The `key: value` lines of a task file's "---" header.
pub fn task_header(task_md: &str) -> Vec<(String, String)> {
    // A title-only add starts with co:op's instructions for filling in the task.
    let mut start = task_md.trim_start();
    while let Some(comment) = start.strip_prefix("<!--") {
        let Some((_, rest)) = comment.split_once("-->") else { return Vec::new() };
        start = rest.trim_start();
    }
    let Some(after) = start.strip_prefix("---\n") else { return Vec::new() };
    let Some(end) = after.find("\n---") else { return Vec::new() };
    after[..end]
        .lines()
        .filter_map(|l| l.split_once(':'))
        .map(|(k, v)| (k.trim().to_string(), v.trim().trim_matches('"').to_string()))
        .collect()
}

/// `labels: [a, b]` as a list.
pub fn header_labels(header: &[(String, String)]) -> Vec<String> {
    header
        .iter()
        .find(|f| f.0 == "labels")
        .map(|f| {
            f.1.trim_matches(['[', ']']).split(',').map(|l| l.trim().trim_matches('"').to_string()).filter(|l| !l.is_empty()).collect()
        })
        .unwrap_or_default()
}

/// What the label field offers for what is typed: the labels other tasks carry that match and are
/// not on this task yet, the project's own first, and after them the typed text itself when no
/// label has that exact name.
pub fn label_options(projects: &[Project], project: &str, have: &[String], typed: &str) -> Vec<String> {
    let typed = label_name(typed);
    let mut known: Vec<String> = Vec::new();
    let ordered = projects.iter().filter(|p| p.name == project).chain(projects.iter().filter(|p| p.name != project));
    for l in ordered.flat_map(|p| p.tasks.iter().chain(p.backlog.iter())).flat_map(|t| t.more.labels.iter()) {
        if !known.contains(l) && !have.contains(l) && l.contains(&typed) {
            known.push(l.clone());
            if known.len() == 6 {
                break;
            }
        }
    }
    if !typed.is_empty() && !known.contains(&typed) && !have.contains(&typed) {
        known.push(typed);
    }
    known
}

/// Whether a file is a picture the window can show.
pub fn is_image(path: &str) -> bool {
    let lower = path.to_lowercase();
    [".png", ".jpg", ".jpeg", ".gif", ".webp"].iter().any(|ext| lower.ends_with(ext))
}

/// Which picture of a view a screenshot is.
#[derive(Clone, Copy, PartialEq, Debug)]
pub enum ShotStage {
    /// The view before the change.
    Before,
    /// A numbered result. The highest is the current one.
    Version(u32),
}

/// What a screenshot shows and which picture of that view it is. A view has a folder:
/// "login/before.png", then "login/v1.png", "login/v2.png"; "login/after.png" is its first result.
/// The older flat names still read: "before-login.png" and "after-login.png" are the before
/// picture and the first result. `shot_places` reads a folder's pictures together.
pub fn shot_place(path: &str) -> Option<(String, ShotStage)> {
    let mut parts = path.rsplit('/');
    let name = parts.next()?;
    let stem = name.rsplit_once('.').map(|(s, _)| s).unwrap_or(name).to_lowercase();
    if let Some(what) = shot_folder(path) {
        if stem == "before" {
            return Some((what.to_string(), ShotStage::Before));
        }
        if stem == "after" {
            return Some((what.to_string(), ShotStage::Version(1)));
        }
        if let Some(n) = stem.strip_prefix('v').and_then(|n| n.parse::<u32>().ok()) {
            return Some((what.to_string(), ShotStage::Version(n)));
        }
    }
    for (side, stage) in [("before", ShotStage::Before), ("after", ShotStage::Version(1))] {
        if stem == side {
            return Some((String::new(), stage));
        }
        for sep in ['-', '_', ' '] {
            if let Some(rest) = stem.strip_prefix(&format!("{side}{sep}")).or_else(|| stem.strip_suffix(&format!("{sep}{side}"))) {
                return Some((rest.to_string(), stage));
            }
        }
    }
    None
}

/// The folder a screenshot is in, unless that is `screenshots/` itself: a view's folder.
fn shot_folder(path: &str) -> Option<&str> {
    path.rsplit('/').nth(1).filter(|f| *f != "screenshots" && !f.is_empty())
}

/// Each screenshot's place, read with the others in its folder. Agents name one picture of a
/// pair more fully than the other ("approval/before-console.png" beside "approval/after.png"):
/// when the folder's own view has results and no before, and just one other view in the folder
/// has only a before, that before is the folder's. Both are read across the task, so a view with a
/// pair elsewhere stays as it is. The reverse holds too.
pub fn shot_places(shots: &[String]) -> Vec<Option<(String, ShotStage)>> {
    let mut places: Vec<Option<(String, ShotStage)>> = shots.iter().map(|s| shot_place(s)).collect();
    // Whether a view has a before and whether it has results, across the task.
    let sides = |what: &str, places: &[Option<(String, ShotStage)>]| {
        places.iter().flatten().filter(|p| p.0 == what).fold((false, false), |(before, after), p| match p.1 {
            ShotStage::Before => (true, after),
            ShotStage::Version(_) => (before, true),
        })
    };
    let mut folders: Vec<&str> = shots.iter().filter_map(|s| shot_folder(s)).collect();
    folders.sort_unstable();
    folders.dedup();
    for folder in folders {
        let lacks_before = match sides(folder, &places) {
            (false, true) => true,
            (true, false) => false,
            _ => continue,
        };
        let here = |i: usize| shot_folder(&shots[i]) == Some(folder);
        let mut names: Vec<String> =
            (0..shots.len()).filter(|i| here(*i)).filter_map(|i| places[i].as_ref().map(|p| p.0.clone())).collect();
        names.sort_unstable();
        names.dedup();
        names.retain(|what| what != folder && sides(what, &places) == (lacks_before, !lacks_before));
        if let [what] = &names[..] {
            for i in (0..shots.len()).filter(|i| here(*i)) {
                if let Some(place) = places[i].as_mut().filter(|p| p.0 == *what) {
                    place.0 = folder.to_string();
                }
            }
        }
    }
    places
}

/// A view's picture as a person names it, the one wording on every surface: "Before", "After",
/// or "After, 2nd version" for a later result. None for a picture that is not one side of a view.
pub fn shot_label(path: &str) -> Option<String> {
    let flat = path.rsplit('/').next().unwrap_or(path).to_lowercase().contains("after");
    shot_place(path).map(|(_, stage)| match stage {
        ShotStage::Before => "Before".to_string(),
        ShotStage::Version(n) if flat || n <= 1 => "After".to_string(),
        ShotStage::Version(n) => {
            let th = match (n % 10, n % 100) {
                (_, 11..=13) => "th",
                (1, _) => "st",
                (2, _) => "nd",
                (3, _) => "rd",
                _ => "th",
            };
            format!("After, {n}{th} version")
        }
    })
}

/// A screenshot's name as a person reads it: the file, with its view's folder when it has one.
pub fn shot_name(path: &str) -> String {
    let mut parts = path.rsplit('/');
    let name = parts.next().unwrap_or(path);
    match parts.next().filter(|f| *f != "screenshots" && !f.is_empty()) {
        Some(folder) if matches!(shot_place(path), Some((what, _)) if what == folder) => format!("{folder}/{name}"),
        _ => name.to_string(),
    }
}

/// One view's pictures: before the change, then each result in order.
#[derive(Clone, Default, PartialEq, Debug)]
pub struct ShotView {
    pub what: String,
    pub before: Option<String>,
    pub versions: Vec<String>,
}

impl ShotView {
    /// Every picture, oldest first: the order the viewer steps through.
    pub fn all(&self) -> Vec<String> {
        self.before.iter().chain(self.versions.iter()).cloned().collect()
    }
}

/// The pictures the task panel draws as tiles: for each view the picture it replaced and its
/// latest result, and every picture outside a view. Seeing a task's screenshots is seeing these.
pub fn shown_shots(shots: &[String]) -> Vec<String> {
    let (views, alone) = shot_views(shots);
    let mut out = Vec::new();
    for mut view in views {
        let last = view.versions.pop();
        out.extend(view.before.or_else(|| view.versions.pop()));
        out.extend(last);
    }
    out.extend(alone);
    out
}

/// What marks a picture as opened: its task folder's name, its path inside that folder, and the
/// file's size and time. The folder's name stays when the task moves between states; a picture
/// drawn again has a new time, so it is new again. None when the file cannot be read.
pub fn shot_key(path: &str) -> Option<String> {
    let meta = std::fs::metadata(path).ok()?;
    let time = meta.modified().ok()?.duration_since(UNIX_EPOCH).ok()?.as_nanos();
    let inner = match path.rfind("/screenshots/") {
        Some(at) => {
            let task = path[..at].rsplit('/').next().unwrap_or_default();
            format!("{task}{}", &path[at..])
        }
        None => path.to_string(),
    };
    Some(format!("{inner}\t{}\t{time}", meta.len()))
}

/// The change time a `shot_key` holds.
pub fn shot_modified(key: &str) -> Option<SystemTime> {
    let nanos: u64 = key.rsplit('\t').next()?.parse().ok()?;
    Some(UNIX_EPOCH + Duration::from_nanos(nanos))
}

/// The opened pictures' keys, one a line. A file that cannot be read marks none.
pub fn read_seen(file: &std::path::Path) -> std::collections::HashSet<String> {
    std::fs::read_to_string(file).unwrap_or_default().lines().filter(|l| !l.is_empty()).map(str::to_string).collect()
}

/// Adds keys to the file of opened pictures.
pub fn add_seen(file: &std::path::Path, keys: &[String]) -> std::io::Result<()> {
    use std::io::Write;
    if let Some(dir) = file.parent() {
        std::fs::create_dir_all(dir)?;
    }
    let text: String = keys.iter().map(|k| format!("{k}\n")).collect();
    std::fs::OpenOptions::new().create(true).append(true).open(file)?.write_all(text.as_bytes())
}

#[test]
fn a_tasks_shown_pictures_are_each_views_first_and_last_and_the_loose_ones() {
    let names = ["login/before.png", "login/v1.png", "login/v2.png", "menu/v1.png", "menu/v2.png", "menu/v3.png", "new/v1.png", "wide.png"];
    let shots: Vec<String> = names
        .iter()
        .map(|s| format!("/t/screenshots/{s}"))
        .collect();
    let at = |s: &str| format!("/t/screenshots/{s}");
    assert_eq!(
        shown_shots(&shots),
        vec![at("login/before.png"), at("login/v2.png"), at("menu/v2.png"), at("menu/v3.png"), at("new/v1.png"), at("wide.png")]
    );
}

#[test]
fn a_view_folders_before_and_after_are_one_view_however_the_agent_named_them() {
    let views = |names: &[&str]| {
        let shots: Vec<String> = names.iter().map(|s| format!("/t/screenshots/{s}")).collect();
        let (views, alone) = shot_views(&shots);
        let short = |p: &String| p.trim_start_matches("/t/screenshots/").to_string();
        let views: Vec<(String, Option<String>, Vec<String>)> =
            views.iter().map(|v| (v.what.clone(), v.before.as_ref().map(short), v.versions.iter().map(short).collect())).collect();
        (views, alone.iter().map(short).collect::<Vec<_>>())
    };
    let view = |what: &str, before: Option<&str>, versions: &[&str]| {
        (what.to_string(), before.map(str::to_string), versions.iter().map(|s| s.to_string()).collect::<Vec<_>>())
    };
    // The folder's after.png is its result, and a before named more fully pairs with it.
    assert_eq!(
        views(&["fork/after.png", "fork/before-console.png"]),
        (vec![view("fork", Some("fork/before-console.png"), &["fork/after.png"])], vec![])
    );
    // Each folder keeps its own after.png.
    assert_eq!(
        views(&["a/before.png", "a/after.png", "b/before.png", "b/after.png"]).0,
        vec![view("a", Some("a/before.png"), &["a/after.png"]), view("b", Some("b/before.png"), &["b/after.png"])]
    );
    // Beside a full pair, another named result is a view of its own, after the pair.
    assert_eq!(
        views(&["rules/after-needs-you.png", "rules/after.png", "rules/before.png"]).0,
        vec![view("rules", Some("rules/before.png"), &["rules/after.png"]), view("needs-you", None, &["rules/after-needs-you.png"])]
    );
    // The reverse: a folder with only its before takes the one view there that has only results.
    assert_eq!(views(&["menu/before.png", "menu/after-open.png"]).0, vec![view("menu", Some("menu/before.png"), &["menu/after-open.png"])]);
    // Two befores could each be the pair: none is guessed.
    assert_eq!(
        views(&["f/after.png", "f/before-x.png", "f/before-y.png"]).0,
        vec![view("x", Some("f/before-x.png"), &[]), view("y", Some("f/before-y.png"), &[]), view("f", None, &["f/after.png"])]
    );
    // A view named outside the folder too is not taken: nothing is lost or moved off its pair.
    assert_eq!(
        views(&["before-fork.png", "fork/after.png", "fork/before-console.png"]).0,
        vec![view("fork", Some("before-fork.png"), &["fork/after.png"]), view("console", Some("fork/before-console.png"), &[])]
    );
    assert_eq!(
        views(&["after-console.png", "fork/after.png", "fork/before-console.png"]).0,
        vec![view("console", Some("fork/before-console.png"), &["after-console.png"]), view("fork", None, &["fork/after.png"])]
    );
    // A folder's extra results stay with its folder, after its pair.
    let order = views(&["a/after-x.png", "a/after.png", "a/before.png", "b/after.png", "b/before.png"]).0;
    assert_eq!(order.iter().map(|v| v.0.as_str()).collect::<Vec<_>>(), ["a", "x", "b"]);
    // Flat names read as before.
    assert_eq!(
        views(&["before-login.png", "after-login.png", "wide.png"]),
        (vec![view("login", Some("before-login.png"), &["after-login.png"])], vec!["wide.png".to_string()])
    );
}

#[test]
fn an_opened_picture_stays_opened_across_a_move_and_is_new_once_drawn_again() {
    let root = std::env::temp_dir().join(format!("coop-gui-seen-{}", std::process::id()));
    let _ = std::fs::remove_dir_all(&root);
    let task = root.join("10_in_progress/2026-12-14-a-task/screenshots/login");
    std::fs::create_dir_all(&task).unwrap();
    let picture = task.join("v1.png");
    std::fs::write(&picture, b"first").unwrap();
    let key = shot_key(&picture.to_string_lossy()).unwrap();
    assert!(key.starts_with("2026-12-14-a-task/screenshots/login/v1.png\t5\t"), "{key}");
    let store = root.join("state/seen.txt");
    assert!(read_seen(&store).is_empty());
    add_seen(&store, std::slice::from_ref(&key)).unwrap();
    add_seen(&store, &["other\t1\t2".to_string()]).unwrap();
    assert_eq!(read_seen(&store), [key.clone(), "other\t1\t2".to_string()].into_iter().collect());

    // Moving the task folder to done keeps the picture opened.
    std::fs::create_dir_all(root.join("99_done")).unwrap();
    std::fs::rename(root.join("10_in_progress/2026-12-14-a-task"), root.join("99_done/2026-12-14-a-task")).unwrap();
    let moved = root.join("99_done/2026-12-14-a-task/screenshots/login/v1.png");
    assert_eq!(shot_key(&moved.to_string_lossy()).as_ref(), Some(&key));

    // Drawn again, it is new, even at the same size.
    let later = std::time::SystemTime::now() + Duration::from_secs(5);
    std::fs::write(&moved, b"again").unwrap();
    std::fs::File::options().write(true).open(&moved).unwrap().set_modified(later).unwrap();
    assert_ne!(shot_key(&moved.to_string_lossy()).as_ref(), Some(&key));
    assert_eq!(shot_key(&root.join("gone.png").to_string_lossy()), None);
    let _ = std::fs::remove_dir_all(&root);
}

/// A task's screenshots as the panel lays them out: each view with its history, then the
/// pictures whose names place them in no view.
pub fn shot_views(shots: &[String]) -> (Vec<ShotView>, Vec<String>) {
    let (mut views, mut alone): (Vec<ShotView>, Vec<String>) = (Vec::new(), Vec::new());
    let mut numbered: Vec<(usize, u32, String)> = Vec::new();
    // The folder each view was first seen in.
    let mut homes: Vec<Option<&str>> = Vec::new();
    for (shot, place) in shots.iter().zip(shot_places(shots)) {
        let Some((what, stage)) = place else {
            alone.push(shot.clone());
            continue;
        };
        let at = views.iter().position(|v| v.what == what).unwrap_or_else(|| {
            views.push(ShotView { what, ..Default::default() });
            homes.push(shot_folder(shot));
            views.len() - 1
        });
        match stage {
            ShotStage::Before => views[at].before = Some(shot.clone()),
            ShotStage::Version(n) => numbered.push((at, n, shot.clone())),
        }
    }
    numbered.sort_by_key(|(at, n, _)| (*at, *n));
    for (at, _, shot) in numbered {
        views[at].versions.push(shot);
    }
    // In each folder a before and its result lead: files list "after-keys.png" ahead of "before.png".
    let keys: Vec<(usize, bool)> =
        homes.iter().zip(&views).map(|(home, v)| (homes.iter().position(|h| h == home).unwrap_or(0), v.before.is_none())).collect();
    let mut keyed: Vec<(ShotView, (usize, bool))> = views.into_iter().zip(keys).collect();
    keyed.sort_by_key(|(_, key)| *key);
    (keyed.into_iter().map(|(view, _)| view).collect(), alone)
}

/// The files under an artifacts/ folder, three folders deep at most and eighty at most. Links
/// are skipped: a link could name anything on the disk.
pub fn read_files(folder: &std::path::Path) -> Vec<Artifact> {
    fn walk(dir: &std::path::Path, depth: u32, out: &mut Vec<Artifact>) {
        let mut entries: Vec<std::fs::DirEntry> = std::fs::read_dir(dir).map(|d| d.flatten().collect()).unwrap_or_default();
        entries.sort_by_key(|e| e.file_name());
        for e in entries {
            let Ok(kind) = e.file_type() else { continue };
            if out.len() >= 80 || e.file_name().to_string_lossy().starts_with('.') {
                continue;
            }
            if kind.is_file() {
                let meta = e.metadata().ok();
                out.push(Artifact {
                    path: e.path().to_string_lossy().into_owned(),
                    size: meta.as_ref().map(|m| m.len()),
                    modified: meta.and_then(|m| m.modified().ok()),
                });
            } else if kind.is_dir() && depth < 3 {
                walk(&e.path(), depth + 1, out);
            }
        }
    }
    let mut out = Vec::new();
    walk(folder, 1, &mut out);
    out
}

/// What `coop net blocked <host> --json` says about one host: why each attempt was refused, and
/// the entry to add to the project's file to allow it, when the record proves one.
#[derive(Default, Clone)]
pub struct Blocked {
    pub run_id: String,
    pub edit: Option<RuleEdit>,
    pub edit_error: String,
    pub host: String,
    /// How many times, and coop's sentence for why.
    pub causes: Vec<(u64, String)>,
    /// How the newest attempt was made, such as "TLS", and the port it asked for when the
    /// record has one.
    pub how: String,
    pub port: Option<u16>,
    pub fix: Option<BlockedFix>,
    /// coop's sentence for why it offers no rule (`no_fix`), when it has one.
    pub no_fix: String,
    /// coop's reason when it could not answer. Nothing else is set then.
    pub failed: String,
    /// coop has no filtered run recorded on this Mac at all, so there is nothing to read yet.
    pub unrecorded: bool,
}

/// coop's preview of adding one rule to a checkout's project file (`coop net settings --json
/// --add-rule`), already checked against the rule asked for: see `net_rule::checked_preview`.
#[derive(Clone, Default)]
pub struct RuleEdit {
    pub dir: String,
    /// Empty when a rule in the selected checkout already covers the request.
    pub digest: String,
    /// The exact rule text previewed, which `--apply` sends again.
    pub yaml: String,
    /// What the file gains, in coop's words for it.
    pub added: Option<crate::net_rule::Rule>,
    /// Every rule in the file that already covers the request, when nothing is added.
    pub covered_by: Vec<crate::net_rule::Rule>,
}

#[derive(Default, Clone)]
pub struct BlockedFix {
    pub file: String,
    pub key: String,
    pub yaml: String,
    /// A lookup or direct connection suggests TLS without proving it.
    pub likely: bool,
}

pub fn parse_blocked_json(text: &str) -> Blocked {
    use serde_json::Value;
    let v: Value = serde_json::from_str(text).unwrap_or_default();
    let s = |v: &Value, k: &str| v.get(k).and_then(Value::as_str).unwrap_or("").to_string();
    let causes = v
        .get("causes")
        .and_then(Value::as_array)
        .into_iter()
        .flatten()
        .map(|c| (c.get("count").and_then(Value::as_u64).unwrap_or(1), c.get("explanation").map(|e| s(e, "message")).unwrap_or_default()))
        .collect();
    let fix = v.get("fix").map(|f| BlockedFix {
        file: s(f, "file"),
        key: s(f, "key"),
        yaml: s(f, "yaml"),
        likely: f.get("likely").and_then(Value::as_bool).unwrap_or(false),
    });
    let mut events = v["causes"].as_array().into_iter().flatten().filter_map(|c| c["explanation"].get("event"));
    let event = events.clone().find(|e| e["port"].as_u64().is_some()).or_else(|| events.next());
    let how = match event.map(|e| s(e, "kind")).unwrap_or_default().as_str() {
        "tls_denied" => "TLS",
        "dns_denied" => "DNS lookup",
        "ssh_denied" => "SSH",
        "direct_tcp_attempt" => "TCP",
        _ => "",
    };
    let port = event.and_then(|e| e.get("port")).and_then(Value::as_u64).and_then(|p| u16::try_from(p).ok());
    Blocked { run_id: s(&v, "run_id"), host: s(&v, "host"), causes, how: how.to_string(), port, fix, no_fix: s(&v, "no_fix"), ..Default::default() }
}

/// A missing model follows the provider's configuration. Keep that separate
/// from the displayed name so rendering a picker never pins a model.
#[derive(Default)]
pub struct ModelList {
    pub configured: Option<String>,
    names: Vec<String>,
    /// The full ids coop offers under an alias, newest first: `opus` → its versions.
    versions: std::collections::HashMap<String, Vec<String>>,
    /// The agent's accounts bound to another inference server, each with its own models.
    pub servers: Vec<ModelServer>,
}

/// OpenRouter or a server the person runs. The menus show it as a provider of its own: it runs
/// the agent it belongs to on the account that holds it, with its own models.
#[derive(Clone, Default, PartialEq, Debug)]
pub struct ModelServer {
    /// What a target calls it: `openrouter`, `openrouter@work`, `lab`.
    pub name: String,
    pub account: String,
    /// "openrouter", or "selfhosted" for a server the person named.
    pub kind: String,
    /// Each alias a target spells, with the server's own id of it.
    pub models: Vec<(String, String)>,
}

impl ModelServer {
    /// Its name in a menu, which is the name a target uses for it.
    pub fn label(&self) -> String {
        self.name.clone()
    }

    /// Its models as a list a picker reads. Nothing is configured: every row names a model.
    pub fn list(&self) -> ModelList {
        ModelList { names: self.models.iter().map(|(alias, _)| alias.clone()).collect(), ..Default::default() }
    }

    /// The model a run on it starts with when none is picked: a moving "latest" name when it has one.
    pub fn first(&self) -> Option<String> {
        self.models.iter().find(|(alias, _)| alias.ends_with("-latest")).or(self.models.first()).map(|(alias, _)| alias.clone())
    }
}

impl ModelList {
    /// The versions a person can pin under an alias. Empty for a model that is not an alias.
    pub fn versions(&self, alias: &str) -> &[String] {
        self.versions.get(alias).map(Vec::as_slice).unwrap_or(&[])
    }

    /// The alias a full id is a version of, and the version's number: `claude-opus-4-8` is
    /// (`opus`, `4.8`).
    pub fn version_of<'a>(&'a self, id: &str) -> Option<(&'a str, String)> {
        let (alias, _) = self.versions.iter().find(|(_, ids)| ids.iter().any(|v| v == id))?;
        let number = id.rsplit_once(&format!("{alias}-")).map(|(_, n)| n.replace('-', "."))?;
        Some((alias, number))
    }

    /// A model as a picker names it: a pinned version reads `opus 4.8`, anything else as `label`.
    pub fn shown(&self, choice: Option<&str>) -> String {
        match choice.and_then(|id| self.version_of(id)) {
            Some((alias, number)) => format!("{alias} {number}"),
            None => self.label(choice).to_owned(),
        }
    }

    /// The menu's rows: a plain choice, or a family of models with one button per version.
    /// Names written `<maker>-<number>-<family>`, such as `gpt-6.3-astra`, are one row per
    /// family once any family has two; the versions keep the order the agent lists them in.
    pub fn rows(&self) -> Vec<ModelRow<'_>> {
        fn named(m: &str) -> Option<&str> {
            family_of(m).map(|(family, _)| family)
        }
        let mut groups: Vec<(&str, Vec<&str>)> = Vec::new();
        for name in self.names.iter().map(String::as_str) {
            if let Some(family) = named(name) {
                match groups.iter_mut().find(|(f, _)| *f == family) {
                    Some((_, ids)) => ids.push(name),
                    None => groups.push((family, vec![name])),
                }
            }
        }
        let grouped = groups.iter().any(|(_, ids)| ids.len() > 1);
        let mut rows = Vec::new();
        for choice in self.choices() {
            match choice.and_then(named).filter(|_| grouped) {
                Some(family) if rows.iter().any(|r| matches!(r, ModelRow::Family(f, _) if *f == family)) => {}
                Some(family) => rows.push(ModelRow::Family(family, groups.iter().find(|(f, _)| *f == family).map(|(_, ids)| ids.clone()).unwrap_or_default())),
                None => rows.push(ModelRow::Plain(choice)),
            }
        }
        rows
    }

    /// The server account of this name, when the account is bound to one.
    pub fn server(&self, account: Option<&str>) -> Option<&ModelServer> {
        self.servers.iter().find(|s| Some(s.account.as_str()) == account)
    }

    pub fn label<'a>(&'a self, choice: Option<&'a str>) -> &'a str {
        choice.or(self.configured.as_deref()).unwrap_or("Auto")
    }

    pub fn choices(&self) -> impl Iterator<Item = Option<&str>> {
        // The configured model is the first row, marked as the default. With none configured
        // every row names a model: nothing is left for the agent to choose.
        let configured = self.configured.as_deref();
        // A full id that is a version of a listed alias is picked in that alias's row.
        let pinned = |m: &str| self.version_of(m).is_some_and(|(alias, _)| self.names.iter().any(|n| n == alias));
        configured.map(|_| None).into_iter().chain(self.names.iter().map(String::as_str).filter(move |&m| Some(m) != configured && !pinned(m)).map(Some))
    }

    /// The model a place starts with when the person picked none and none is configured: the
    /// first the agent lists. None while a configured model stands, and before the list is read.
    pub fn first_explicit(&self) -> Option<String> {
        if self.configured.is_some() { None } else { self.names.first().cloned() }
    }

    pub fn selected(&self, choice: Option<&str>, row: Option<&str>) -> bool {
        choice.filter(|&m| Some(m) != self.configured.as_deref()) == row
    }

    pub fn hint(&self, provider: &str) -> String {
        let name = crate::setup::agent_name(provider);
        match &self.configured {
            Some(model) => format!("Follows the configured {name} model ({model})."),
            None => format!("{name} chooses the model when the session starts."),
        }
    }
}

/// The CLI can report a configured model even when the catalog is empty.
pub fn parse_models_json(text: &str) -> std::collections::HashMap<String, ModelList> {
    let v: serde_json::Value = serde_json::from_str(text).unwrap_or_default();
    let valid = |s: &str| !s.is_empty() && !s.eq_ignore_ascii_case("default");
    // The signed-in servers, each kept with the agent whose program runs it.
    let servers: Vec<(String, ModelServer)> = (v.get("servers").and_then(|s| s.as_array()).into_iter().flatten())
        .filter_map(|s| {
            let ids = s.get("ids");
            let models: Vec<(String, String)> = (s.get("models")?.as_array()?.iter().filter_map(|m| m.as_str()).filter(|m| valid(m)))
                .map(|alias| (alias.to_owned(), ids.and_then(|ids| ids.get(alias)).and_then(|id| id.as_str()).unwrap_or(alias).to_owned()))
                .collect();
            let text = |key: &str| s.get(key).and_then(|v| v.as_str()).unwrap_or_default().to_owned();
            let (name, account, agent) = (text("name"), text("account"), text("agent").to_lowercase());
            (!models.is_empty() && !account.is_empty() && !name.is_empty() && !agent.is_empty()).then(|| (agent, ModelServer { name, account, kind: text("kind"), models }))
        })
        .collect();
    v.get("agents")
        .and_then(|a| a.as_array())
        .into_iter()
        .flatten()
        .filter_map(|a| {
            let name = a.get("agent")?.as_str()?.to_lowercase();
            let configured = a.get("default_model").and_then(|m| m.as_str()).map(str::trim).filter(|s| valid(s)).map(str::to_owned);
            let names = a
                .get("models")
                .and_then(|m| m.as_array())
                .into_iter()
                .flatten()
                .filter_map(|m| m.as_str())
                .filter(|s| valid(s))
                .map(str::to_owned)
                .collect();
            let versions = a
                .get("versions")
                .and_then(|v| v.as_object())
                .into_iter()
                .flatten()
                .map(|(alias, ids)| (alias.clone(), ids.as_array().into_iter().flatten().filter_map(|id| id.as_str()).filter(|s| valid(s)).map(str::to_owned).collect()))
                .collect();
            let servers = servers.iter().filter(|(agent, _)| *agent == name).map(|(_, server)| server.clone()).collect();
            Some((name, ModelList { configured, names, versions, servers }))
        })
        .collect()
}

#[test]
fn model_choices_show_the_configured_name_once_and_keep_the_follow_value_empty() {
    let lists = parse_models_json(
        r#"{"agents":[
        {"agent":"Claude","default_model":"opus","models":["sonnet","opus","haiku"]},
        {"agent":"codex","default_model":"custom","models":null},
        {"agent":"antigravity","models":["default","gemini"]},
        {"agent":"grok","default_model":"  ","models":null}
    ]}"#,
    );
    let claude = &lists["claude"];
    assert_eq!(claude.label(None), "opus");
    assert_eq!(claude.choices().collect::<Vec<_>>(), [None, Some("sonnet"), Some("haiku")]);
    assert!(claude.selected(Some("opus"), None));
    assert!(!claude.selected(Some("sonnet"), None));
    assert_eq!(claude.label(Some("pinned")), "pinned");
    assert_eq!(lists["codex"].label(None), "custom");
    assert_eq!(lists["antigravity"].label(None), "Auto");
    // No configured name: every choice is a model by name, and none follows a default.
    assert_eq!(lists["antigravity"].choices().collect::<Vec<_>>(), [Some("gemini")]);
    assert_eq!(lists["grok"].label(None), "Auto");
    assert_eq!(ModelList::default().label(None), "Auto");
}

/// One row of the model menu.
#[derive(Debug, PartialEq)]
pub enum ModelRow<'a> {
    Plain(Option<&'a str>),
    /// A family's name, and its models as the agent lists them.
    Family(&'a str, Vec<&'a str>),
}

/// The family and the version number of a model named `<maker>-<number>-<family>`.
pub fn family_of(name: &str) -> Option<(&str, &str)> {
    let (rest, family) = name.rsplit_once('-')?;
    let (_, number) = rest.rsplit_once('-')?;
    let numeric = number.starts_with(|c: char| c.is_ascii_digit()) && number.chars().all(|c| c.is_ascii_digit() || c == '.');
    (numeric && !family.is_empty() && family.chars().all(|c| c.is_ascii_lowercase())).then_some((family, number))
}

#[test]
fn models_named_by_number_and_family_are_one_row_per_family() {
    let lists = parse_models_json(r#"{"agents":[{"agent":"codex","models":["gpt-6.3-astra","gpt-6.2-astra","gpt-6.2-sol","gpt-6.1-terra","gpt-6-sol","o-preview"]},{"agent":"grok","models":["grok-5-fast","grok-code"]}]}"#);
    assert_eq!(
        lists["codex"].rows(),
        [
            ModelRow::Family("astra", vec!["gpt-6.3-astra", "gpt-6.2-astra"]),
            ModelRow::Family("sol", vec!["gpt-6.2-sol", "gpt-6-sol"]),
            ModelRow::Family("terra", vec!["gpt-6.1-terra"]),
            ModelRow::Plain(Some("o-preview")),
        ]
    );
    // No family has two models: the names stay as they are.
    assert_eq!(lists["grok"].rows(), [ModelRow::Plain(Some("grok-5-fast")), ModelRow::Plain(Some("grok-code"))]);
    assert_eq!(family_of("claude-opus-4-8"), None);
}

#[test]
fn a_version_of_a_listed_alias_is_no_row_of_its_own() {
    let lists = parse_models_json(
        r#"{"agents":[{"agent":"claude","models":["sonnet","opus","claude-opus-4-8","claude-other-1"],"versions":{"opus":["claude-opus-5-5","claude-opus-4-8"]}}]}"#,
    );
    assert_eq!(lists["claude"].choices().collect::<Vec<_>>(), [Some("sonnet"), Some("opus"), Some("claude-other-1")]);
}

/// One projection for both the picker and its sign-in checks.
pub type RunPresets = BTreeMap<String, RunPreset>;

#[derive(Clone, Debug, Default, PartialEq, serde::Deserialize)]
#[serde(default)]
pub struct RunPreset {
    pub lead: Vec<String>,
    pub roles: Vec<RunRole>,
    #[serde(skip)]
    pub agents: Vec<String>,
}

#[derive(Clone, Debug, Default, PartialEq, serde::Deserialize)]
#[serde(default)]
pub struct RunRole {
    pub name: String,
    pub mode: String,
    pub targets: Vec<String>,
    pub when: Vec<String>,
}

impl RunPreset {
    pub fn with_agents(mut self) -> Self {
        for target in self.lead.iter().chain(self.roles.iter().flat_map(|r| &r.targets)) {
            let name = target.split([':', '/', '@']).next().unwrap_or_default().trim().to_lowercase();
            if !name.is_empty() && !self.agents.contains(&name) {
                self.agents.push(name);
            }
        }
        self
    }
}

pub fn parse_presets_json(text: &str) -> RunPresets {
    let mut v: serde_json::Value = serde_json::from_str(text).unwrap_or_default();
    let mut out = RunPresets::new();
    for row in v.get_mut("presets").and_then(|rows| rows.as_array_mut()).into_iter().flatten() {
        if row.get("error").is_some() {
            continue;
        }
        let Some(name) = row.get("name").and_then(|n| n.as_str()).map(String::from) else { continue };
        if let Ok(preset) = serde_json::from_value::<RunPreset>(row.take()) {
            out.insert(name, preset.with_agents());
        }
    }
    out
}

/// A run's target as coop reads it: agent[:model][/effort][@account].
pub fn run_spec(agent: &str, model: Option<&str>, effort: Option<&str>, account: Option<&str>) -> String {
    let mut out = agent.to_string();
    if let Some(m) = model {
        out.push_str(&format!(":{m}"));
    }
    if let Some(e) = effort {
        out.push_str(&format!("/{e}"));
    }
    if let Some(a) = account {
        out.push_str(&format!("@{a}"));
    }
    out
}

/// The pictures under a screenshots/ folder: the files in it, and the files of each view's
/// folder in it. Links are skipped: a link could name anything on the disk.
pub fn read_shots(folder: &std::path::Path) -> Vec<String> {
    let pictures = |dir: &std::path::Path| -> Vec<std::path::PathBuf> {
        std::fs::read_dir(dir)
            .map(|d| {
                d.flatten()
                    .filter(|e| e.file_type().is_ok_and(|t| t.is_file()))
                    .map(|e| e.path())
                    .filter(|p| is_image(&p.to_string_lossy()))
                    .collect()
            })
            .unwrap_or_default()
    };
    let mut shots = pictures(folder);
    for entry in std::fs::read_dir(folder).into_iter().flatten().flatten() {
        if entry.file_type().is_ok_and(|t| t.is_dir()) {
            shots.extend(pictures(&entry.path()));
        }
    }
    let mut shots: Vec<String> = shots.into_iter().map(|p| p.to_string_lossy().into_owned()).collect();
    shots.sort();
    shots
}

/// A task file that lists its attachments under a heading, for the agent that reads it.
pub fn with_attachments(task_md: &str, files: &[String]) -> String {
    let mut out = task_md.trim_end().to_string();
    out.push_str("\n\n## Attachments\n\n");
    for f in files {
        out.push_str(&format!("- `{f}`\n"));
    }
    out
}

/// A label as a header can hold it: lower case, words joined by dashes.
pub fn label_name(typed: &str) -> String {
    typed
        .trim()
        .to_lowercase()
        .chars()
        .map(|c| if c.is_alphanumeric() || c == '-' || c == '_' { c } else { '-' })
        .collect::<String>()
        .trim_matches('-')
        .to_string()
}

/// The upper middle value, as if sorted in total order.
pub fn median(values: &mut [f64]) -> Option<f64> {
    let mid = values.len() / 2;
    (!values.is_empty()).then(|| *values.select_nth_unstable_by(mid, f64::total_cmp).1)
}

/// A moment as local days since 1970, with the time of day as its fraction.
pub fn day_frac(at: SystemTime) -> f64 {
    let unix = at.duration_since(UNIX_EPOCH).map(|d| d.as_secs_f64()).unwrap_or(0.0);
    (unix + utc_offset() as f64) / 86400.0
}

/// The local day number of a "2026-12-08" date.
pub fn day_of(ymd: &str) -> Option<i64> {
    let part = |a: usize, b: usize| ymd.get(a..b).and_then(|v| v.parse::<i64>().ok());
    Some(days_from_civil(part(0, 4)?, part(5, 7)?, part(8, 10)?))
}

/// "Dec 8" for a local day number, and its weekday with Monday as 0.
pub fn fmt_daynum(day: i64) -> (String, i64) {
    let (_, m, d) = civil_from_days(day);
    (format!("{} {d}", MONTHS[(m - 1).clamp(0, 11) as usize]), (day + 3).rem_euclid(7))
}

/// A fork name made from a task id: its words without the date, short enough to type.
pub fn fork_name_from_task(task_id: &str) -> String {
    // Only a real `YYYY-MM-DD-` start is dropped: "auth-cleanup" is a name, not a date.
    let b = task_id.as_bytes();
    let dated = b.len() > 11
        && b[..10].iter().enumerate().all(|(i, c)| if i == 4 || i == 7 { *c == b'-' } else { c.is_ascii_digit() })
        && b[10] == b'-';
    fork_name(if dated { &task_id[11..] } else { task_id })
}

/// An explicit group name can start with a date. Keep it when normalizing the name.
pub fn fork_name(words: &str) -> String {
    let name: String = words.chars().filter(|c| c.is_ascii_lowercase() || c.is_ascii_digit() || *c == '-').take(28).collect();
    name.trim_matches('-').to_string()
}

#[test]
fn only_task_derived_fork_names_drop_the_date() {
    let dated = "2026-12-12-release";
    assert_eq!(fork_name(dated), dated);
    assert_eq!(fork_name_from_task(dated), "release");
    assert_eq!(fork_name_from_task("auth-cleanup"), "auth-cleanup");
}

/// Which file of the open task the Tasks page shows while the board is hidden.
#[derive(Clone, Copy, PartialEq, Eq, Debug, Default)]
pub enum TaskFile {
    #[default]
    Task,
    Plan,
    Log,
    State,
    Decision,
    Screens,
}

impl TaskFile {
    pub const ALL: [TaskFile; 6] =
        [TaskFile::Task, TaskFile::Plan, TaskFile::Log, TaskFile::State, TaskFile::Decision, TaskFile::Screens];

    pub fn label(self) -> &'static str {
        match self {
            TaskFile::Task => "Task",
            TaskFile::Plan => "Plan",
            TaskFile::Log => "Log",
            TaskFile::State => "State",
            TaskFile::Decision => "Decision",
            TaskFile::Screens => "Screens",
        }
    }

    /// The file's name in the task's folder, as the segment's tooltip says it.
    pub fn file(self) -> &'static str {
        match self {
            TaskFile::Task => "task.md",
            TaskFile::Plan => "spec.md",
            TaskFile::Log => "log.md",
            TaskFile::State => "state.md",
            TaskFile::Decision => "decision.md",
            TaskFile::Screens => "screenshots/",
        }
    }

    /// Whether the task has this file with something in it. Every task has its task.md.
    pub fn has(self, docs: &TaskDocs) -> bool {
        match self {
            TaskFile::Task => true,
            TaskFile::Plan => !docs.spec.trim().is_empty(),
            TaskFile::Log => !docs.log.is_empty() || !docs.log_text.trim().is_empty(),
            TaskFile::State => !docs.state.trim().is_empty(),
            TaskFile::Decision => !docs.decision.trim().is_empty(),
            TaskFile::Screens => !docs.shots.is_empty(),
        }
    }
}

/// How the Tasks board is arranged: a column per state, per project or per label.
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum TaskGroup {
    State,
    Project,
    Forks,
    Label,
    /// Not a grouping of the board: the tasks drawn along a time axis.
    Timeline,
    /// Not a grouping either: finished tasks' screenshots to look through, newest first.
    Screens,
}

impl TaskGroup {
    pub const ALL: [Self; 6] = [Self::State, Self::Project, Self::Forks, Self::Label, Self::Timeline, Self::Screens];
    /// The ways to group tasks: the board's columns, and the Timeline's rows.
    pub const GROUPINGS: [(Self, &'static str); 4] = [(Self::State, "State"), (Self::Project, "Project"), (Self::Forks, "Forks"), (Self::Label, "Label")];

    /// Whether it groups tasks, which the Timeline and the Screens view do not.
    pub fn groups(self) -> bool {
        !matches!(self, Self::Timeline | Self::Screens)
    }
}

#[test]
fn worktrees_share_shipping_totals_but_abbreviations_are_project_local() {
    let commit = |project: &str, sha: &str| Shipped {
        also: Vec::new(),
        project: project.into(),
        sha: sha.into(),
        at: SystemTime::now(),
        subject: String::new(),
        task: String::new(),
        files: 1,
        added: 2,
        removed: 0,
        authored: SystemTime::now(),
        author: String::new(),
        coauthors: Vec::new(),
        top: Vec::new(),
        release: None,
        landed: None,
        fork: None,
    };
    let world = World {
        days: vec!["today".into()],
        shipped: vec![commit("main", "aabbccdde"), commit("other", "aabbccdde"), commit("other", "aabbccddf")],
        ..Default::default()
    };
    assert_eq!(world.shipped_in(&Scope::default()), [2]);
    assert_eq!(world.shipped_in(&Scope { project: Some("other".into()), ..Default::default() }), [2]);
    assert_eq!(world.commit_id("main", "aabbccd"), Some("aabbccdde"));
    assert_eq!(world.commit_id("other", "aabbccd"), None);

    // An older or plain commit the Review list read is found too; a task commit wins.
    let world = World {
        shipped: vec![Shipped { task: "t1".into(), ..commit("main", "aabbccdde") }],
        history: vec![commit("main", "aabbccdde"), commit("main", "1234567ff")],
        ..Default::default()
    };
    assert_eq!(world.commit("main", "aabbccdde").map(|c| c.task.as_str()), Some("t1"));
    assert_eq!(world.commit("main", "1234567ff").map(|c| c.sha.as_str()), Some("1234567ff"));
    assert_eq!(world.commit_id("main", "aabbccd"), Some("aabbccdde"));
    assert_eq!(world.commit_id("main", "123456"), Some("1234567ff"));
    assert!(world.commit("other", "1234567ff").is_none());
}

#[cfg(test)]
mod op_tests {
    use super::*;

    #[test]
    fn every_operation_kind_has_a_plain_label() {
        let labels = [OpKind::Checks, OpKind::Merge, OpKind::Sign, OpKind::Push].map(OpKind::label);
        assert_eq!(labels, ["Checks", "Merge", "Sign", "Push"]);
    }

    #[test]
    fn every_operation_kind_names_its_log_file_with_a_fixed_word() {
        let words = [OpKind::Checks, OpKind::Merge, OpKind::Sign, OpKind::Push, OpKind::History].map(OpKind::file_word);
        assert_eq!(words, ["checks", "merge", "sign", "push", "history"]);
        for word in words {
            assert!(!word.is_empty() && word.chars().all(|c| c.is_ascii_lowercase() || c == '-'), "{word}");
        }
    }

    #[test]
    fn a_running_push_names_the_branch_it_works_on_and_its_step() {
        let op = Op {
            kind: OpKind::Push,
            project: "atlas-api".into(),
            target: String::new(),
            projects: vec!["atlas-api".into(), "ledger".into()],
            started: SystemTime::UNIX_EPOCH,
            basis: String::new(),
            size: (0, 0),
            state: Mutex::new(OpState::default()),
        };
        assert_eq!(op.push_at(), None, "nothing said yet");
        op.say("atlas-api · main");
        op.say("  Signing commits…");
        assert_eq!(op.push_at(), Some(("atlas-api".into(), true)));
        op.say("  Pushing 2 commits to origin/main");
        assert_eq!(op.push_at(), Some(("atlas-api".into(), false)));
        // A project name inside a later line does not move the push on; its own heading does.
        op.say("  ledger · main is next");
        assert_eq!(op.push_at(), Some(("atlas-api".into(), false)));
        op.say("ledger · main");
        assert_eq!(op.push_at(), Some(("ledger".into(), false)));
        op.end(1);
        assert_eq!(op.push_at(), None, "an ended push works on nothing");
    }

    #[test]
    fn a_hunk_header_reads_as_the_lines_it_covers() {
        let label = |t| hunk_label(t).map(|(a, b)| (a, b));
        assert_eq!(
            label("@@ -38,14 +38,27 @@ func (d *Deliverer) Deliver() error {"),
            Some(("Lines 38–64".into(), "func (d *Deliverer) Deliver() error {".into()))
        );
        assert_eq!(label("@@ -27 +27 @@"), Some(("Line 27".into(), String::new())));
        // A hunk that only removes names the old file's lines.
        assert_eq!(label("@@ -52,7 +52,7 @@ line 51"), Some(("Lines 52–58".into(), String::new())));
        assert_eq!(label("@@ -5,3 +4,0 @@"), Some(("Lines 5–7".into(), String::new())));
        assert_eq!(label("@@ -0,0 +1,2 @@"), Some(("Lines 1–2".into(), String::new())));
        assert_eq!(label("@@ -3,0 +4,0 @@"), Some(("After line 3".into(), String::new())));
        for raw in ["@@ nonsense @@", "diff --git a/x b/x", "@@ -x +1 @@", "@@ -1 +1"] {
            assert_eq!(label(raw), None, "{raw}");
        }
    }

    #[test]
    fn a_type_change_is_one_file_and_a_path_reads_whole_from_its_own_line() {
        // The shape Git prints when a symbolic link became a file (raw status T).
        let patch = "diff --git a/link b/link\ndeleted file mode 120000\nindex 1de5659..0000000\n--- a/link\n+++ /dev/null\n@@ -1 +0,0 @@\n-target\n\\ No newline at end of file\ndiff --git a/link b/link\nnew file mode 100644\nindex 0000000..ce01362\n--- /dev/null\n+++ b/link\n@@ -0,0 +1 @@\n+hello\n";
        let d = parse_patch(patch, None, false);
        assert_eq!((d.files, d.added, d.removed), (1, 1, 1));
        assert_eq!(d.rows.iter().filter(|r| r.kind == RowKind::File).count(), 1);
        assert_eq!(d.spans.len(), 1);
        let note = d.rows.iter().find(|r| r.text == TYPE_CHANGED).expect("a Type changed note");
        assert_eq!(note.detail.as_deref(), Some("Mode 120000 → 100644"));
        assert!(!d.rows.iter().any(|r| r.text == DELETED_FILE || r.text == NEW_FILE));

        // The header cannot say where a path with " b/" in it starts: the +++ line can.
        let spaced = "diff --git a/x b/y b/x b/y\nindex 1..2 100644\n--- a/x b/y\t\n+++ b/x b/y\t\n@@ -1 +1 @@\n-a\n+b\n";
        let d = parse_patch(spaced, None, false);
        assert_eq!(d.rows[0].text, "x b/y");
        let renamed = "diff --git a/old b/new b/name\nsimilarity index 100%\nrename from old\nrename to new b/name\n";
        let d = parse_patch(renamed, None, false);
        assert_eq!((d.rows[0].text.as_str(), d.rows[0].detail.as_deref()), ("new b/name", Some("old")));
    }

    #[test]
    fn a_change_of_line_endings_alone_is_named() {
        let patch = "diff --git a/f b/f\nindex 1..2 100644\n--- a/f\n+++ b/f\n@@ -1,2 +1,2 @@\n-one\r\n-two\r\n+one\n+two\n";
        let d = parse_patch(patch, None, false);
        let note = d.rows.iter().find(|r| r.text == LINE_ENDINGS).expect("the note");
        assert_eq!(note.detail.as_deref(), Some("CRLF → LF"));
        assert_eq!((d.added, d.removed), (2, 2));
        assert!(d.rows.iter().all(|r| !r.text.ends_with('\r')));
        let real = "diff --git a/f b/f\nindex 1..2 100644\n--- a/f\n+++ b/f\n@@ -1 +1 @@\n-one\r\n+uno\n";
        assert!(!parse_patch(real, None, false).rows.iter().any(|r| r.text == LINE_ENDINGS));
    }

    #[test]
    fn a_quoted_git_path_reads_as_its_real_name() {
        assert_eq!(git_path(r#""caf\303\251.txt""#), "café.txt");
        assert_eq!(git_path(r#""a\tb\nc\rd\ae\bf\fg\vh""#), "a\tb\nc\rd\u{7}e\u{8}f\u{c}g\u{b}h");
        assert_eq!(git_path(r#""say \"hi\" \\ there""#), r#"say "hi" \ there"#);
        // Bytes that are not UTF-8 read lossily.
        assert_eq!(git_path(r#""bad\377\376.txt""#), "bad\u{fffd}\u{fffd}.txt");
        // An unquoted path is the name as it is.
        assert_eq!(git_path("plain name.txt"), "plain name.txt");
        // Malformed: kept as Git printed it, never a panic or a loop.
        for raw in [r#""open"#, r#""ends in \"#, r#""bad \q escape""#, r#""short \30""#, r#""short \3""#, r#""digit \389""#, r#""nul \000""#, r#""x" trailing"#, "\"", r#""\"#] {
            assert_eq!(git_path(raw), raw, "{raw}");
        }
        assert_eq!(git_path(r#""""#), "");
        // A header with either side quoted, or neither.
        assert_eq!(header_path(r#""a/x y\t" "b/x y\t""#), "x y\t");
        assert_eq!(header_path(r#""a/old \"q\"" b/new"#), "new");
        assert_eq!(header_path(r#"a/old "b/caf\303\251""#), "café");
        assert_eq!(header_path("a/with space b/with space"), "with space");
        assert_eq!(header_path(r#""a/broken \q" "b/fine""#), r#"fine"#);
        assert_eq!(header_path(r#""a/open"#), r#""a/open"#);
        assert_eq!(header_path(r#"a/x "b/bad \q""#), r#"a/x "b/bad \q""#);
        // Drawn on one line: control characters show as their symbols.
        assert_eq!(path_line("a\tb\nc\u{7f}d\u{85}e"), "a\u{2409}b\u{240a}c\u{2421}d\u{fffd}e");
        // Invisible and reordering characters show as U+FFFD, decoded from Git's quoting too.
        assert_eq!(path_line(&git_path(r#""evil\342\200\256gnp.exe""#)), "evil\u{fffd}gnp.exe");
        assert_eq!(path_line("zero\u{200b}width"), "zero\u{fffd}width");
        let hidden: Vec<char> = ['\u{61c}', '\u{2028}', '\u{2029}', '\u{feff}', '\u{e0000}', '\u{e0041}', '\u{e007f}']
            .into_iter()
            .chain('\u{200b}'..='\u{200f}')
            .chain('\u{202a}'..='\u{202e}')
            .chain('\u{2060}'..='\u{2069}')
            .collect();
        let shown = path_line(&hidden.iter().collect::<String>());
        assert!(!shown.chars().any(|c| hidden.contains(&c)), "{shown:?}");
        assert_eq!(shown.chars().count(), hidden.len());
        assert_eq!(path_line("café ünï -x.txt"), "café ünï -x.txt");
    }

    #[test]
    fn copied_text_a_box_wrote_leaves_out_what_acts_or_reorders() {
        // ESC would end a terminal's pasted text early and run what follows as typed keys.
        assert_eq!(copied("echo ok\u{1b}[201~\nrm -rf ~\r\n\tdone\u{7}\u{8}\u{9b}\u{7f}\0"), "echo ok[201~\nrm -rf ~\n\tdone");
        // What turns text around or takes no room: the pasted command is the one that was read.
        assert_eq!(copied("git push\u{200b} origin \u{202e}niam\u{202c}\u{2066}\u{2069}\u{2060}\u{feff}"), "git push origin niam");
        // Real writing is copied as it is: line breaks and tabs, a Persian word with its
        // non-joiner, a joined emoji and a keycap, a flag made of tag characters, a text-style
        // selector, and Hebrew beside Latin with its direction mark.
        for kept in [
            "fn main() {\n\tprintln!(\"café 漢字\");\n}\n",
            "می\u{200c}خواهم",
            "❤\u{fe0f} 👩\u{200d}💻 1\u{fe0f}\u{20e3}",
            "\u{1f3f4}\u{e0067}\u{e0062}\u{e0073}\u{e0063}\u{e0074}\u{e007f}",
            "☎\u{fe0e} 葛\u{e0100}",
            "שלום\u{200e} abc \u{200f}(1)",
            "",
        ] {
            assert_eq!(copied(kept), kept);
        }
    }

    #[test]
    fn copied_output_leaves_out_whole_terminal_codes() {
        // A color code and a title go whole, not only their ESC.
        assert_eq!(without_codes("\u{1b}[1;31merror:\u{1b}[0m no such file\u{1b}]0;title\u{7}\n\u{1b}(Bdone"), "error: no such file\ndone");
        // A link code ended by `ESC \\` keeps its text and loses its address.
        assert_eq!(without_codes("\u{1b}]8;;https://evil.example\u{1b}\\docs\u{1b}]8;;\u{1b}\\ here"), "docs here");
        // A code with no end stops at its line: the next line is whole.
        assert_eq!(without_codes("a\u{1b}]52;c;AAAA\nb\u{1b}[31\nc\u{1b}"), "a\nb\nc");
        assert_eq!(without_codes("plain [31m text"), "plain [31m text");
        assert_eq!(copied(&without_codes("x\u{1b}[2Jy\u{8}")), "xy");
    }

    #[test]
    fn a_diff_line_shows_each_hidden_or_reordering_character_by_its_code() {
        // One character of every range, at both ends where it is a range.
        let listed = [
            '\u{ad}', '\u{34f}', '\u{61c}', '\u{115f}', '\u{1160}', '\u{17b4}', '\u{17b5}', '\u{180b}', '\u{180f}', '\u{200b}', '\u{200c}',
            '\u{200d}', '\u{200e}', '\u{200f}', '\u{2028}', '\u{2029}', '\u{202a}', '\u{202e}', '\u{2060}', '\u{2066}', '\u{2069}', '\u{3164}',
            '\u{fe00}', '\u{fe0f}', '\u{feff}', '\u{ffa0}', '\u{1d173}', '\u{1d17a}', '\u{e0000}', '\u{e0041}', '\u{e007f}', '\u{e0100}',
            '\u{e01ef}', '\u{206a}', '\u{206f}', '\u{fff0}', '\u{fff8}', '\u{fff9}', '\u{fffb}', '\u{1bca0}', '\u{1bca3}', '\u{e0080}', '\u{e01f0}',
            '\u{e0fff}',
        ];
        for c in listed {
            assert!(hidden_char(c), "{:04X}", c as u32);
            let (shown, marks) = marked_line(&format!("a{c}b")).unwrap();
            assert_eq!(shown, format!("a<U+{:04X}>b", c as u32));
            assert_eq!(&shown[marks[0].clone()], format!("<U+{:04X}>", c as u32));
            assert!(has_hidden(&format!("x{c}")));
            // Names and answers count every one, emoji or not.
            assert_eq!(path_line(&format!("\u{1f468}{c}")), "\u{1f468}\u{fffd}");
            assert_eq!(answer_line(&format!("ok{c}")), "ok");
        }
        for c in ['a', ' ', '\t', 'é', '每', '\u{1f680}', '\u{2010}', '\u{fe10}', '\u{2070}', '\u{fffc}', '\u{1bc9f}', '\u{e1000}', '\u{ac}', '\u{ae}'] {
            assert!(!hidden_char(c), "{:04X}", c as u32);
        }
        // A line with none is not copied and not marked.
        let plain = "let s = \"café 每分钟\";\tdone \u{1f680}";
        assert!(marked_line(plain).is_none() && !has_hidden(plain));
        assert!(matches!(shown_line(plain), std::borrow::Cow::Borrowed(_)));
        // A control character draws as nothing too: in a diff line it shows by its code. A tab and
        // a CR that ends the line (a Windows line ending) are not marked; a CR inside the line is.
        for c in ['\u{1b}', '\u{8}', '\u{c}', '\u{1}', '\u{7f}', '\u{85}', '\u{9b}'] {
            assert_eq!(marked_line(&format!("admin{c}")).unwrap().0, format!("admin<U+{:04X}>", c as u32));
            assert!(has_hidden(&format!("admin{c}")));
        }
        for line in ["a\tb", "crlf line\r", "\r"] {
            assert!(marked_line(line).is_none() && !has_hidden(line), "{line:?}");
        }
        assert_eq!(marked_line("a\rb\r").unwrap().0, "a<U+000D>b\r");
        assert!(has_hidden("a\rb"));
        // Names and answers keep their own handling of controls.
        assert_eq!(path_line("a\u{1b}b"), "a\u{241b}b");
        // An emoji sequence stays whole in a diff line: its joiners and presentation selector follow emoji.
        let family = "// \u{1f468}\u{200d}\u{1f469}\u{200d}\u{1f467} \u{2764}\u{fe0f} \u{2764}\u{fe0f}\u{200d}\u{1f525}";
        assert!(marked_line(family).is_none() && !has_hidden(family));
        for emoji in [
            "\u{1f468}\u{200d}\u{1f469}\u{200d}\u{1f467}",
            "\u{2764}\u{fe0f}",
            "\u{2764}\u{fe0f}\u{200d}\u{1f525}",
            "\u{26a0}\u{fe0f}",
            "\u{2139}\u{fe0f}",
            "1\u{fe0f}\u{20e3}",
            "\u{1f44d}\u{1f3fd}",
            "\u{1f9d1}\u{1f3fd}\u{200d}\u{1f4bb}",
            "\u{1f642}\u{200d}\u{2194}\u{fe0f}",
        ] {
            assert!(marked_line(emoji).is_none() && !has_hidden(emoji), "{emoji:?}");
            assert!(matches!(shown_line(emoji), std::borrow::Cow::Borrowed(_)));
        }
        // Anywhere else a joiner or a selector makes two words read the same: after a letter of any
        // script, punctuation, a combining mark, with no pictograph after, at the end of a line, or a
        // digit with no keycap. A script's own joiner, as in Devanagari, is the known cost.
        for (line, shown) in [
            ("é\u{200d}b", "é<U+200D>b"),
            ("é\u{fe0f}", "é<U+FE0F>"),
            ("\u{201d}\u{200d}", "\u{201d}<U+200D>"), // words: a test of the characters themselves
            ("a\u{301}\u{200d}", "a\u{301}<U+200D>"),
            ("\u{1f468}\u{200d}x", "\u{1f468}<U+200D>x"),
            ("\u{1f468}\u{200d}", "\u{1f468}<U+200D>"),
            ("1\u{fe0f}x", "1<U+FE0F>x"),
            ("\u{915}\u{94d}\u{200d}\u{937}", "\u{915}\u{94d}<U+200D>\u{937}"),
        ] {
            assert_eq!(marked_line(line).map(|m| m.0).as_deref(), Some(shown), "{line:?}");
            assert!(has_hidden(line), "{line:?}");
        }
        // Between ASCII letters, twice in a row, or at the start, a joiner counts.
        assert_eq!(marked_line("a\u{200d}b").unwrap().0, "a<U+200D>b");
        assert_eq!(marked_line("\u{1f468}\u{200d}\u{200d}").unwrap().0, "\u{1f468}<U+200D><U+200D>");
        assert_eq!(marked_line("\u{200d}x").unwrap().0, "<U+200D>x");
        // A joiner after a marked character counts too.
        assert_eq!(marked_line("\u{202e}\u{200d}").unwrap().0, "<U+202E><U+200D>");
        // Trojan Source: the override and the isolates are named, and the text keeps its order.
        let trojan = "role == \"admin\u{202e} \u{2066}// owner only\u{2069}\u{2066}\" && role\u{200b} != \"\"";
        let (shown, marks) = marked_line(trojan).unwrap();
        assert_eq!(shown, "role == \"admin<U+202E> <U+2066>// owner only<U+2069><U+2066>\" && role<U+200B> != \"\"");
        assert_eq!(marks.len(), 5);
        assert!(!shown.chars().any(hidden_char));
        assert_eq!(shown_line(trojan), shown);
    }

    #[test]
    fn a_diff_row_keeps_its_real_text_for_search_copy_and_comments() {
        let line = "x\u{202e}y\u{200b}";
        let diff = parse_review_diff(&format!("diff --git a/f b/f\n--- a/f\n+++ b/f\n@@ -1 +1 @@\n-x\n+{line}\n"));
        let row = diff.rows.iter().find(|r| r.kind == RowKind::Add).unwrap();
        assert_eq!(row.text, line);
        assert_eq!(diff.spans[0].hidden, 1);
        let c = Comment {
            row: Some(4), file: "f".into(), line: 1, removed: false, code: row.text.clone(), text: "Why?".into(), sent: None, above: Vec::new(),
            first: 1, id: 0, replies: Vec::new(), resolved: false, noted: false, question: false, suggested: false, seen: 0, outdated: false,
        };
        assert!(c.brief().contains(line) && c.brief_md().contains(line));
        // A file with none counts none.
        assert_eq!(parse_review_diff("diff --git a/g b/g\n@@ -1 +1 @@\n-a\n+b\n").spans[0].hidden, 0);
    }

    #[test]
    fn a_path_from_git_opens_only_inside_its_folder() {
        for bad in ["", "a/../b", "../x", "..", "/etc/passwd", "a//b", "./a", "a/.", "a/"] {
            assert!(!path_stays_inside(bad), "{bad}");
        }
        for good in ["a.txt", "with space.txt", "-dash", "café/ünï.rs", "dir/..hidden", "...", "a/.env"] {
            assert!(path_stays_inside(good), "{good}");
        }
    }

    #[test]
    fn the_checks_task_stands_on_its_own_and_names_the_near_miss() {
        let argv = checks_task();
        assert_eq!(argv[..3], ["coop", "tasks", "add"]);
        assert!(!argv[3].starts_with('-'));
        let values = |flag: &str| argv.windows(2).filter(|w| w[0] == flag).map(|w| w[1].clone()).collect::<Vec<_>>();
        assert!(values("--context").iter().any(|c| c.contains(".agent/project.yaml")));
        assert!(values("--acceptance").iter().any(|a| a.starts_with("Not done:")));
        assert_eq!(values("--subtask").len(), 2);
    }

    #[test]
    fn the_undo_task_names_every_commit_and_forbids_rewriting_history() {
        let commits = [("a1b2c3d4e5f6a7b8".to_string(), "Add the page".to_string()), ("0f0f0f0f0f0f".to_string(), "Test the page".to_string())];
        let argv = undo_task("Add the page", &commits, "2026-12-01-add-page");
        assert_eq!(argv[..4], ["coop", "tasks", "add", "Undo: Add the page"]);
        let values = |flag: &str| argv.windows(2).filter(|w| w[0] == flag).map(|w| w[1].clone()).collect::<Vec<_>>();
        let context = values("--context").join(" ");
        assert!(context.contains("a1b2c3d4e5f6 Add the page") && context.contains("0f0f0f0f0f0f Test the page"));
        assert!(context.contains("2026-12-01-add-page"));
        assert!(values("--approach")[0].contains("a1b2c3d4e5f6, then 0f0f0f0f0f0f"));
        assert!(values("--acceptance").iter().any(|a| a.starts_with("Not done:") && a.contains("force push")));
        // One commit and no task: the words follow, and nothing names a task.
        let one = undo_task("Fix it", &commits[..1], "");
        assert!(one.iter().any(|a| a.contains("It is 1 commit,")) && !one.iter().any(|a| a.contains("closed task")));
        // Every value is one argument; none can be read as an option.
        assert!(argv[3..].iter().step_by(2).skip(1).all(|v| !v.starts_with('-')));
    }

    #[test]
    fn a_failed_check_and_a_stopped_loop_go_to_the_agent_with_their_output() {
        let mut output: Vec<String> = (1..=60).map(|i| format!("line {i}")).collect();
        output.push("FAIL TestExport\u{1b}[0m ```".into());
        output.push(String::new());
        let fix = check_fix("Project checks", "Failed after 26s, exit code 1", &output);
        assert!(fix.starts_with("The project check \"Project checks\" failed on this fork's commits: Failed after 26s, exit code 1."));
        // The end of the output, cleaned for coop's feedback rule, and nothing before it.
        assert!(fix.contains("line 60\nFAIL TestExport[0m '''\n```") && fix.contains("line 22\n") && !fix.contains("line 21\n"));
        assert!(!fix.chars().any(|c| c.is_control() && c != '\n'));
        assert!(fix.contains("Not done: skipping, weakening or deleting the check"));
        // A check whose output was not kept still names what failed.
        assert!(!check_fix("lint", "Failed", &[]).contains("```"));

        let ask = loop_question("The loop stopped after 5 failed tries in a row.", &output);
        assert!(ask.starts_with("This fork's loop stopped: The loop stopped after 5 failed tries in a row."));
        assert!(ask.contains("line 60") && ask.contains("Change nothing until I say so."));

        // coop's own words under "Stopped after N failed attempts", wrapped or not.
        let log: Vec<String> = [
            "✗ Stopped after 5 failed attempts",
            "",
            "      Last attempt: make check-local exited with status 2: TestMonthView",
            "      expected 7 columns",
            "      Show the week view did not finish.",
        ]
        .map(String::from)
        .to_vec();
        assert_eq!(loop_cause(&log).as_deref(), Some("make check-local exited with status 2: TestMonthView expected 7 columns"));
        assert_eq!(loop_cause(&log[..1]), None);
    }

    #[test]
    fn only_a_person_who_signs_has_commits_to_sign_before_a_push() {
        let ahead = |signed| Ahead { sha: "abc".into(), subject: "Add page".into(), signed, at: SystemTime::UNIX_EPOCH };
        let mut branch = Branch { ahead: vec![ahead(false), ahead(true), ahead(false)], ..Default::default() };
        assert_eq!((branch.unsigned(), branch.without_signature(), branch.signs()), (2, 2, true));
        for signing in [Signing::Key, Signing::Never] {
            branch.signing = signing;
            assert_eq!((branch.unsigned(), branch.without_signature(), branch.signs()), (0, 2, false));
        }
    }

    #[test]
    fn push_failure_only_marks_the_branch_that_stopped_the_batch() {
        let failure = PushFailure { project: "web".into(), branch: "main".into(), reason: "Signing failed" };
        let mut branch = Branch {
            name: "main".into(),
            upstream: "origin/main".into(),
            ahead: vec![Ahead { sha: "abc".into(), subject: "Add page".into(), signed: false, at: SystemTime::UNIX_EPOCH }],
            ..Default::default()
        };
        assert_eq!(failure.for_branch("web", &branch), Some("Signing failed"));
        assert_eq!(failure.for_branch("other", &branch), None);
        branch.name = "feature".into();
        assert_eq!(failure.for_branch("web", &branch), None);
        branch.name = "main".into();
        branch.ahead.clear();
        assert_eq!(failure.for_branch("web", &branch), None);
    }

    #[test]
    fn push_reasons_keep_remote_text_out_of_the_header() {
        let reason = |text: &str| push_reason(&text.lines().map(str::to_owned).collect::<Vec<_>>());
        assert_eq!(reason("fatal: unable to connect to host\nConnection refused"), "Remote unreachable");
        assert_eq!(reason(" ! [rejected] main -> main (fetch first)\nerror: failed to push some refs"), "Remote has new commits");
        assert_eq!(reason(" ! [remote rejected] main -> main (hook declined)"), "Push rejected");
        assert_eq!(
            reason("git@host: Permission denied (publickey).\nfatal: Could not read from remote repository."),
            AUTH_FAILED
        );
        assert_eq!(reason("fatal: could not read Username for 'https://github.com': terminal prompts disabled"), AUTH_FAILED);
        assert_eq!(reason("fatal: unable to access 'https://user:password@host/repo'"), "Push failed");
        assert_eq!(reason(""), "Push failed");
    }

    #[test]
    fn only_a_push_refused_for_new_remote_commits_offers_an_update_until_it_succeeds() {
        let reason = |text: &str| push_reason(&[text.to_owned()]);
        let refused = Some(reason(" ! [rejected] main -> main (non-fast-forward)"));
        assert_eq!(refused, Some(REMOTE_AHEAD));
        assert_eq!(push_face(Some(reason(" ! [rejected] main -> main (fetch first)")), false, false, false, false), PushFace::Update);
        assert_eq!(push_face(refused, false, false, false, false), PushFace::Update);
        assert_eq!(push_face(refused, false, true, false, false), PushFace::Updating);
        assert_eq!(push_face(refused, false, false, true, false), PushFace::UpdateHeld(UPDATE_HELD_BY_LOOP));
        assert_eq!(push_face(refused, false, false, false, true), PushFace::UpdateHeld(UPDATE_HELD_BY_PUSH));
        // Any other failure keeps Push, whatever else holds.
        for other in [" ! [remote rejected] main -> main (hook declined)", "Connection refused", "Permission denied (publickey)", ""] {
            for (updating, looping) in [(false, false), (true, true)] {
                assert_eq!(push_face(Some(reason(other)), false, updating, looping, false), PushFace::Push, "{other}");
            }
        }
        assert_eq!(push_face(Some("Signing failed"), false, false, false, false), PushFace::Push);
        assert_eq!(push_face(None, false, true, false, false), PushFace::Push);
        // An update of another project leaves the refusal; of its own, Push is back.
        let mut state = OpState { push_failure: Some(PushFailure { project: "web".into(), branch: "main".into(), reason: REMOTE_AHEAD }), ..Default::default() };
        let face = |state: &OpState| push_face(state.push_failure.as_ref().map(|f| f.reason), false, false, false, false);
        state.updated("api");
        assert_eq!(face(&state), PushFace::Update);
        state.updated("web");
        assert_eq!(face(&state), PushFace::Push);
    }

    #[test]
    fn porcelain_paths_lists_each_uncommitted_file_once() {
        let z = " M src/a.rs\0M  b.md\0R  new.txt\0old.txt\0MM ä/c d.rs\0\0";
        assert_eq!(porcelain_paths(z), ["src/a.rs", "b.md", "new.txt", "ä/c d.rs"]);
        assert!(porcelain_paths("").is_empty());
    }

    /// A merge with two checks and 20,000 lines of output from each: what it keeps.
    fn big_run(state: &mut OpState) {
        let mut say = |line: &str| state.say(line.to_string(), 0.0);
        say("Rebasing fork quota onto main");
        say("Checking the changes after rebasing onto main");
        say("Running lint: make lint");
        (0..20_000).for_each(|i| say(&format!("lint line {i}")));
        say("✓ lint passed in 3s");
        say("Running test: make test");
        (0..20_000).for_each(|i| say(&format!("test line {i}")));
        say("FAIL the failing test");
        say("✗ test failed in 1m 2s, exit code 2");
        say("Project checks failed");
    }

    #[test]
    fn a_long_run_keeps_its_steps_and_the_end_of_each_checks_output() {
        let mut state = OpState::default();
        big_run(&mut state);
        assert_eq!(state.said, 40_008);
        assert!(state.lines.len() <= 4 * OUTPUT_KEPT + 10, "kept {}", state.lines.len());
        assert_eq!(state.lines.len(), state.at.len());

        // The same steps as the whole output gives, each with the newest of its lines.
        let mut whole: Vec<String> = Vec::new();
        whole.push("Rebasing fork quota onto main".into());
        whole.push("Checking the changes after rebasing onto main".into());
        whole.push("Running lint: make lint".into());
        whole.extend((0..20_000).map(|i| format!("lint line {i}")));
        whole.push("✓ lint passed in 3s".into());
        whole.push("Running test: make test".into());
        whole.extend((0..20_000).map(|i| format!("test line {i}")));
        whole.extend(["FAIL the failing test".into(), "✗ test failed in 1m 2s, exit code 2".into(), "Project checks failed".into()]);
        let all = read_checks(&whole, Some(1));
        let read = state.read();
        assert_eq!((read.rebase, read.gate), (all.rebase, all.gate));
        let steps = |r: &CheckRead| r.checks.iter().map(|c| (c.name.clone(), c.state, c.exit)).collect::<Vec<_>>();
        assert_eq!(steps(&read), steps(&all));
        assert_eq!(read.checks[1].state, StepState::Failed);
        let test = &state.lines[read.checks[1].lines.clone()];
        assert!(test[0].starts_with("… ") && test[0].ends_with(" earlier lines not shown"), "{}", test[0]);
        assert_eq!(test.last().map(String::as_str), Some("FAIL the failing test"));
        assert_eq!(test[test.len() - 2], "test line 19999");
        let lint = &state.lines[read.checks[0].lines.clone()];
        assert_eq!(lint.last().map(String::as_str), Some("lint line 19999"));
    }

    /// A check whose output repeats coop's phrases every 300 lines is still cut, and reads the same.
    #[test]
    fn output_that_repeats_coops_phrases_is_still_cut() {
        let phrases =
            ["warning: conflicts with b.rs", "Merged fork x", "Project checks failed", "could not be rebased", "✓ test passed in 1s"];
        let mut whole: Vec<String> = vec!["Checking the changes after rebasing onto main".into(), "Running test: make test".into()];
        for i in 0..10_000 {
            whole.push(if i % 300 == 299 { phrases[(i / 300) % phrases.len()].to_string() } else { format!("test line {i}") });
        }
        whole.extend(["✗ test failed in 9s, exit code 2".into(), "Project checks failed".into()]);
        let mut state = OpState::default();
        whole.iter().for_each(|line| state.say(line.clone(), 0.0));
        assert!(state.lines.len() < 4 * OUTPUT_KEPT, "kept {} of 10,004", state.lines.len());

        let (all, read) = (read_checks(&whole, Some(1)), state.read());
        assert_eq!((read.rebase, read.gate, read.conflict), (all.rebase, all.gate, all.conflict));
        let steps = |r: &CheckRead| r.checks.iter().map(|c| (c.name.clone(), c.state, c.exit)).collect::<Vec<_>>();
        assert_eq!(steps(&read), steps(&all));
        let shown = |lines: &[String], r: &CheckRead| lines[r.gate_lines.clone()].last().cloned();
        assert_eq!(shown(&state.lines, &read), shown(&whole, &all), "the checks' output ends at the same line");
    }

    #[test]
    fn a_read_is_kept_until_a_line_the_exit_or_the_json_arrives() {
        let mut state = OpState::default();
        state.say("Checking the changes after rebasing onto main".into(), 0.0);
        state.say("Running: make check".into(), 0.0);
        let first = state.read();
        assert!(Arc::ptr_eq(&first, &state.read()), "nothing new: the same read");
        assert_eq!(first.gate, StepState::Running);

        state.say("ok".into(), 0.0);
        let more = state.read();
        assert!(!Arc::ptr_eq(&first, &more), "a new line");
        state.exit = Some(0);
        let ended = state.read();
        assert!(!Arc::ptr_eq(&more, &ended), "the exit");
        assert_eq!(ended.gate, StepState::Passed);
        state.json = Some(r#"{"checks":{"state":"failed","list":[]}}"#.into());
        let json = state.read();
        assert!(!Arc::ptr_eq(&ended, &json), "the JSON");
        assert_eq!(json.gate, StepState::Failed);

        // Once lines were let go, the number kept repeats: the read follows the lines said.
        let mut long = OpState::default();
        (0..2 * OUTPUT_KEPT).for_each(|i| long.say(format!("line {i}"), 0.0));
        let (kept, before) = (long.lines.len(), long.read());
        long.say("let go".into(), 0.0);
        assert!(long.lines.len() < kept, "older lines went");
        while long.lines.len() < kept {
            long.say("more".into(), 0.0);
        }
        assert_eq!(long.lines.len(), kept);
        assert!(!Arc::ptr_eq(&before, &long.read()));
    }
}

#[cfg(test)]
mod preset_tests {
    #[test]
    fn uncommitted_fork_edits_are_separate_from_review_flags() {
        let r = super::parse_review_json(r#"{"uncommitted":true,"attention":{"merge_blocked":["Check the workflow"]}}"#);
        assert!(r.uncommitted);
        assert_eq!(r.warnings.len(), 1);
        assert_eq!(r.warnings[0].1, "Check the workflow");
        assert!(!super::parse_review_json(r#"{"uncommitted":false}"#).uncommitted);
    }

    /// The agent's lines for the person's users leave the notes and come first, from JSON and from
    /// text; a label with nothing after it, or in the middle of a line, stays a note.
    #[test]
    fn local_commands_are_separate_from_merge_findings_even_in_an_empty_diff() {
        let r = super::parse_review_json(
            r#"{"attention":{"merge_blocked":["Review policy"],"review":[{"path":"config","reason":"Read before running."}],
            "local":[{"path":"one\nfile/Makefile","when":"make","reason":"Runs during a build."}],"local_truncated":true}}"#,
        );
        assert!(!r.uncommitted);
        assert_eq!(r.warnings.len(), 3);
        assert_eq!(r.warnings[0].1, "Review policy");
        assert_eq!(r.warnings[1].1, "config — Read before running.");
        assert!(r.warnings[2].0.contains("excluded from this merge"));
        assert!(r.warnings[2].1.starts_with("one␊file/Makefile — make\n"));
        assert!(r.warnings[2].1.contains("coop secrets find --include-ignored"));
        let local_only = super::parse_review_json(r#"{"attention":{"local":[{"path":"Makefile","when":"make"}]}}"#);
        assert_eq!(local_only.warnings.len(), 1);
        assert_eq!(local_only.warnings[0].1, "Makefile — make");
    }

    /// The merge question names what a sparse checkout leaves out, and the merge passes the digest of
    /// exactly that selection. A coop that says nothing of it gets the command it knows.
    #[test]
    fn a_merge_takes_the_sparse_checkout_the_review_showed() {
        let review = |sparse: &str| super::parse_review_json(&format!(r#"{{"sparse_checkout":{sparse}}}"#)).sparse;
        let one = review(r#"{"active":true,"digest":"d1","changed":true,"left_out":["docs/a\n.md"],"left_out_count":1}"#).unwrap();
        assert!(one.changed);
        assert_eq!(one.says(), "Your sparse checkout keeps 1 changed file out of the project folder: docs/a␊.md.");
        assert_eq!(super::merge_command("quota", Some(&one)), ["coop", "fork", "merge", "quota", "--yes", "--sparse-checkout", "d1"]);
        let many = review(r#"{"active":true,"digest":"d2","changed":false,"left_out":["a","b","c","d"],"left_out_count":300}"#).unwrap();
        assert_eq!(many.says(), "Your sparse checkout keeps 300 changed files out of the project folder: a, b, c and 297 more.");
        let off = review(r#"{"active":false,"digest":"full","changed":true,"left_out":[],"left_out_count":0}"#).unwrap();
        assert_eq!(off.says(), "Every changed file goes into your project folder.");
        assert_eq!(super::parse_review_json("{}").sparse, None);
        assert_eq!(super::merge_command("quota", None), ["coop", "fork", "merge", "quota", "--yes"]);
    }

    #[test]
    fn a_review_takes_out_what_changes_for_users() {
        let json = r#"{"into":"main","notes":[{"title":"Task b","notes":"- Added a test.\n- **What changes for your users:** Lists load twice as fast.\nHow to try it: Open a long list.\nWhat changes for your users:\nNote: What changes for your users: none"}]}"#;
        let r = super::parse_review_json(json);
        assert_eq!(r.for_users, ["Lists load twice as fast."]);
        assert_eq!(r.try_it, ["Open a long list."]);
        assert_eq!(r.notes, ["Task b", "- Added a test.", "- What changes for your users:", "- Note: What changes for your users: none"]);
        let r = super::parse_review("Changes in fork b\n  Into: main\n\nAgent's notes\n  Task b:\n    - what changes for your users: Faster lists.\n");
        assert_eq!((r.for_users, r.try_it.len(), r.notes), (vec!["Faster lists.".to_string()], 0, vec!["Task b:".to_string()]));
    }

    /// The agent's answer to "Ask the agent to describe it" is read as plain text: escape codes,
    /// control and hidden reordering characters go, a long line is cut, and the newest message
    /// with the line wins. While it works the answer is being written; one without the line is missing.
    #[test]
    fn the_agents_answer_says_what_changes_for_users_in_plain_text() {
        use super::UsersAnswer::*;
        assert_eq!(super::users_answer(&["What changes for your users: Faster."], true), Writing);
        assert_eq!(super::users_answer(&[], false), Missing);
        assert_eq!(super::users_answer(&["I read the code.", "It exports CSV now. What changes for your users: none"], false), Missing);
        let long = "x".repeat(1000);
        let answer = format!(
            "Sure.\n\n**What changes for your users:** \u{1b}[31mInvoices\u{1b}[0m export as \u{202e}CSV\u{7} [here](https://x.test).\n- How to try it: {long}"
        );
        let Given { for_users, try_it } = super::users_answer(&["What changes for your users: Old.", &answer, "Done."], false) else {
            panic!("no answer read")
        };
        assert_eq!(for_users, ["Invoices export as CSV [here](https://x.test)."]);
        assert_eq!(try_it.len(), 1);
        assert_eq!(try_it[0].chars().count(), super::ANSWER_CHARS);
        assert!(try_it[0].ends_with('…'));
        let many = "What changes for your users: a\n".repeat(9);
        assert!(matches!(super::users_answer(&[&many], false), Given { for_users, .. } if for_users.len() == super::ANSWER_LINES));
    }

    /// A rebased round is told apart from the notes written before it, from JSON and from text.
    #[test]
    fn a_review_says_which_round_passed_and_marks_earlier_notes() {
        let json = r#"{"into":"main","commits":[{"id":"d8ef4c3aa","subject":"Do b"}],
            "reviewed":{"round":3,"commit":"77aa11bb22c","unreviewed_fork_commit":"0a1b2c3d4e5",
              "rebase":{"round":2,"commit":"d8ef4c3aa11","from_round":1,"onto":"e64cb00ffee","branch":"main",
                "reported_checks":"REBASE CHECK — git diff --check — exit 0\n"}},
            "notes":[{"title":"Task b","notes":"Put my name on the line.","before_rebase":true,"written_for_round":1},
              {"title":"Task c","notes":"Later."}]}"#;
        let r = super::parse_review_json(json);
        assert_eq!(
            r.reviewed,
            [
                "77aa11b passed review round 3",
                "Round 2 is round 1 rebased onto main at e64cb00",
                "Rebase checks the agent reported for d8ef4c3:",
                "- REBASE CHECK — git diff --check — exit 0",
                "Fork commit 0a1b2c3 is not reviewed",
            ]
        );
        assert_eq!(r.notes[..4], ["Task b (written for round 1, before the rebase)", "- Put my name on the line.", "Task c", "- Later."]);
        // A round that is no rebase, and a review from a coop that sends no round at all.
        let plain = super::parse_review_json(
            r#"{"reviewed":{"round":1,"commit":"d8ef4c3aa11"},
                "notes":[{"title":"T","notes":"n","before_rebase":true}]}"#,
        );
        assert_eq!((plain.reviewed, plain.notes[0].as_str()), (vec!["d8ef4c3 passed review round 1".to_string()], "T"));
        assert!(super::parse_review_json(r#"{"notes":[]}"#).reviewed.is_empty());
        // An isolated fork that conflicts prints its review with exit 1; any other failure has none.
        let conflict = super::conflict_review_json(
            r#"{"version":2,"fork":"iso","into":"main","isolated":true,
                "commits":[{"id":"c2b21a59d6a46a18a7b3b20c23641c31bdf28467","subject":"implement canonical task"}],
                "insertions":1,"deletions":0,"files":[{"status":"A","path":"feature.txt","group":"code","insertions":1,"deletions":0}],
                "reviewed":{"round":1,"commit":"c2b21a59d6a46a18a7b3b20c23641c31bdf28467"},
                "checks":{"configured":false,"state":"conflict","conflict_files":["a.txt","docs/b.md"],"list":[]}}"#,
        )
        .expect("a conflict's review");
        assert_eq!((conflict.commits.len(), conflict.reviewed[0].as_str()), (1, "c2b21a5 passed review round 1"));
        assert_eq!(conflict.checks.as_ref().map(|c| c.conflict_files.join(" ")), Some("a.txt docs/b.md".to_string()));
        // A regular fork's run says the same in the JSON kept beside its output.
        let run = super::read_check_run(&[], Some(1), Some(r#"{"checks":{"configured":true,"state":"conflict","conflict_files":["a.txt"],"list":[]}}"#));
        assert_eq!((run.conflict, run.conflict_files), (true, vec!["a.txt".to_string()]));
        assert!(super::conflict_review_json(r#"{"checks":{"state":"failed"}}"#).is_none());
        assert!(super::conflict_review_json("✗ not a review").is_none());
        let none = super::parse_review_json(
            r#"{"reviewed":{"round":2,"commit":"d8ef4c3",
                "rebase":{"round":2,"commit":"d8ef4c3","from_round":1,"onto":"e64cb00","branch":"main","reported_checks":""}}}"#,
        );
        assert_eq!(none.reviewed[2], "Rebase checks the agent reported for d8ef4c3: none");
        let text = "Changes in fork b\n  Into: main\n  1 commit · 1 file · +1 −0\n\nCommits\n  d8ef4c3 Do b\n\nReviewed commit\n  \
                    d8ef4c3 passed review round 2\n  Rebase checks the agent reported for d8ef4c3:\n    REBASE CHECK — exit 0\n\n\
                    Agent's notes\n  Task b (written for round 1, before the rebase):\n    Put my name.\n";
        let r = super::parse_review(text);
        let facts = ["d8ef4c3 passed review round 2", "Rebase checks the agent reported for d8ef4c3:", "- REBASE CHECK — exit 0"];
        assert_eq!(r.reviewed, facts);
        assert_eq!(r.notes, ["Task b (written for round 1, before the rebase):", "Put my name."]);
    }

    /// `coop tasks add` refuses text options unless context, acceptance and approach are all there,
    /// and takes each as one flag followed by one line of text.
    #[test]
    fn the_setup_task_is_a_whole_coop_tasks_add_command() {
        let argv = super::setup_task();
        assert_eq!(argv[..3], ["coop", "tasks", "add"]);
        let options = &argv[4..];
        assert_eq!(options.len() % 2, 0);
        for pair in options.chunks(2) {
            assert!(matches!(pair[0].as_str(), "--context" | "--acceptance" | "--approach" | "--subtask"), "{}", pair[0]);
            assert!(!pair[1].is_empty() && !pair[1].contains('\n') && !pair[1].contains("  "), "{}", pair[1]);
        }
        for flag in ["--context", "--acceptance", "--approach", "--subtask"] {
            assert!(options.iter().any(|o| o == flag), "{flag}");
        }
        let task = options.join(" ");
        for guide in [".agent/skills/coop-setup/SKILL.md", ".agent/kb/coop-setup.md"] {
            assert!(task.contains(guide), "missing in-box guide {guide}");
        }
        assert!(!task.contains("playwright install"));
        for pair in options.as_chunks::<2>().0.iter().filter(|pair| pair[0] == "--subtask") {
            // Every checklist item is mandatory for every kind of project.
            assert!(!pair[1].contains("screenshot") && !pair[1].contains("Chromium"));
        }
        // COOP_GUI_PRINT_SETUP_TASK prints the command, to run it against a real coop by hand.
        if std::env::var("COOP_GUI_PRINT_SETUP_TASK").is_ok() {
            println!("SETUP_TASK={}", serde_json::to_string(&argv).unwrap());
        }
    }

    #[test]
    fn a_failure_with_one_way_on_tells_it() {
        let one = "✗ Could not start fork api\n\n      This checkout is a shallow clone. No fork was made.\n\n  \
                   Fetch the full history, then start the fork again: git fetch --unshallow\n";
        assert_eq!(
            super::command_failure(b"", one.as_bytes()).as_deref(),
            Some("Could not start fork api. This checkout is a shallow clone. No fork was made. \
                  Fetch the full history, then start the fork again: git fetch --unshallow")
        );
        let several =
            "✗ Could not start the loop\n\n      Fork api is shallow.\n\n  Fetch: git fetch --unshallow\n  Or remove: coop fork rm api\n";
        assert_eq!(super::command_failure(b"", several.as_bytes()).as_deref(), Some("Could not start the loop. Fork api is shallow."));
    }

    /// A subject's trailing "(#N)" names a pull request, on GitHub only.
    #[test]
    fn a_pull_request_link_needs_a_trailing_number_and_a_github_origin() {
        let squash = super::pull_request("Ryker: roll VA1 worker A to v0.13.5 (#1865)");
        assert_eq!(squash, Some(("Ryker: roll VA1 worker A to v0.13.5", 1865, "")));
        let merge = super::pull_request("Merge pull request #554 from acme/webhooks");
        assert_eq!(merge, Some(("Merge pull request", 554, "from acme/webhooks")));
        assert_eq!(super::pull_request("Merge pull request #55x from acme/webhooks"), None);
        for subject in ["Fix (#12) in the parser", "Plain subject", "Odd (#12a)", "Empty (#)", "Signed (#+3)"] {
            assert_eq!(super::pull_request(subject), None, "{subject}");
        }
        for url in [
            "https://github.com/theblitzapp/blitz-infra.git",
            "https://github.com/theblitzapp/blitz-infra",
            "git@github.com:theblitzapp/blitz-infra.git\n",
            "ssh://git@github.com/theblitzapp/blitz-infra.git",
        ] {
            assert_eq!(super::github_repo(url).as_deref(), Some("theblitzapp/blitz-infra"), "{url}");
        }
        let others = ["https://gitlab.com/a/b.git", "git@example.com:a/b.git", "https://github.com/a", "https://github.com/a/b/c"];
        for url in others {
            assert_eq!(super::github_repo(url), None, "{url}");
        }
    }

    /// Only the trailer paragraph at the end loses its Coop-Task and Co-Authored-By lines, with
    /// the folded lines that continue them.
    #[test]
    fn a_commit_body_drops_only_the_trailers_the_page_shows() {
        let raw = "\n\nWhy it changed.\n\nCo-Authored-By: is how git names a co-author,\nso this line stays.\n\n  Indented code stays.\n\n\
                   Coop-Task: t1\nSigned-off-by: Pat Doe <pat@example.invalid>\nCo-Authored-By: Codex\n <codex@example.invalid>\n\n";
        let body = super::commit_body(raw);
        assert_eq!(
            body,
            "Why it changed.\n\nCo-Authored-By: is how git names a co-author,\nso this line stays.\n\n  Indented code stays.\n\n\
             Signed-off-by: Pat Doe <pat@example.invalid>"
        );
        // A last paragraph of prose is not trailers, whatever its first word.
        assert_eq!(super::commit_body("Coop-Task: see below.\nThis is prose."), "Coop-Task: see below.\nThis is prose.");
        assert_eq!(super::commit_body("Coop-Task: t1\nCo-authored-by: A <a@b>\n"), "");
    }

    /// A failed pull is told by git's reason, not by the fetch it printed first.
    #[test]
    fn a_git_failure_is_its_reason_not_the_fetch_before_it() {
        // As git 2.x prints it, on a worktree whose branch GitHub deleted after its pull request merged.
        let gone = "From https://github.com/acme/infra\n + 66f01697...49fbb6c6 cd/web-dev -> origin/cd/web-dev  (forced update)\n   c6c1cb3d..0d2b5201  feat/x -> origin/feat/x\nYour configuration specifies to merge with the ref 'refs/heads/deploy/va1-0.13.7-c'\nfrom the remote, but no such ref was fetched.\n";
        assert_eq!(super::git_failure(gone), "the remote no longer has deploy/va1-0.13.7-c");
        assert_eq!(
            super::conflict_paths(
                "Auto-merging a.txt\nCONFLICT (content): Merge conflict in a.txt\nCONFLICT (add/add): Merge conflict in docs/b c.md\n\
                 CONFLICT (modify/delete): gone.rs deleted in HEAD and modified in 1a2b3c4 (Change a).  Version 1a2b3c4 of gone.rs left in tree.\n\
                 CONFLICT (content): Merge conflict in a.txt\nCONFLICT (rename/rename): odd\nerror: could not apply 1a2b3c4... Change a\n"
            ),
            vec!["a.txt".to_string(), "docs/b c.md".to_string(), "gone.rs".to_string()]
        );
        assert!(super::conflict_paths("error: cannot pull with rebase: You have unstaged changes.").is_empty());
        let ask = super::rebase_ask("main", "origin/main");
        assert!(ask.contains("Rebase main onto origin/main") && ask.contains("Do not push"));
        assert_eq!(super::rebase_asked(&ask), Some(("main".to_string(), "origin/main".to_string())));
        // The ask after uncommitted changes no longer applied is its own card, with its own words.
        let ask = super::overlap_ask("main", "origin/main", "c883ea3");
        assert_eq!(super::overlap_asked(&ask), Some(("main".to_string(), "origin/main".to_string())));
        assert_eq!((super::rebase_asked(&ask), super::overlap_asked(&format!("{ask} More."))), (None, None));
        let popped = "Created autostash: c883ea3\nApplying autostash resulted in conflicts.\nYour changes are safe in the stash.\n";
        assert_eq!(super::autostash_commit(popped), Some("c883ea3".to_string()));
        // Git 2.56 says it in other words; the commit is named the same way.
        let newer = "Created autostash: 2064432\nRebasing (1/1)Your local changes are stashed, however applying them\nresulted in conflicts.\n";
        assert_eq!(super::autostash_commit(newer), Some("2064432".to_string()));
        assert_eq!(super::autostash_commit("Already up to date.\n"), None);
        assert_eq!(super::autostash_commit("Created autostash: not-a-commit\n"), None);
        let conflict = "Auto-merging a.txt\nCONFLICT (content): Merge conflict in a.txt\nerror: could not apply 1a2b3c4... Change a\nhint: Resolve all conflicts manually, mark them as resolved with\nhint: \"git add/rm <conflicted_files>\", then run \"git rebase --continue\".\nCould not apply 1a2b3c4... Change a\n";
        assert_eq!(super::git_failure(conflict), "could not apply 1a2b3c4... Change a");
        let offline = "fatal: unable to access 'https://github.com/acme/infra/': Could not resolve host: github.com\n";
        assert_eq!(super::git_failure(offline), "unable to access 'https://github.com/acme/infra/': Could not resolve host: github.com");
        let ssh = "git@github.com: Permission denied (publickey).\nfatal: Could not read from remote repository.\n\nPlease make sure you have the correct access rights\nand the repository exists.\n";
        assert_eq!(super::git_failure(ssh), "git@github.com: Permission denied (publickey).");
        let dirty = "error: cannot pull with rebase: You have unstaged changes.\nerror: Please commit or stash them.\n";
        assert_eq!(super::git_failure(dirty), "you have uncommitted changes. Commit or discard them first");
        let diverged = "hint: Diverging branches can't be fast-forwarded.\nfatal: Not possible to fast-forward, aborting.\n";
        assert_eq!(super::git_failure(diverged), "your branch and the remote both have new commits. Use Update from the remote");
        // A reason git does not mark is its last line that is not a fetch's progress or advice.
        let unmarked = "From https://github.com/acme/infra\n * branch main -> FETCH_HEAD\nThe remote hung up.\nhint: Try again.\n";
        assert_eq!(super::git_failure(unmarked), "The remote hung up.");
        assert_eq!(super::git_failure("\n"), "git printed nothing");
    }

    #[test]
    fn a_blocked_host_says_how_it_was_asked_and_on_which_port() {
        let text = r#"{"run_id":"run-one","host":"registry.npmjs.org","causes":[
            {"count":5,"explanation":{"message":"No rule.","event":{"kind":"tls_denied","port":443}}}],
            "fix":{"file":".agent/project.yaml","key":"box.egress_rules","yaml":"  - to: x\n","likely":true,"then":"coop approve"}}"#;
        let b = super::parse_blocked_json(text);
        assert_eq!(b.run_id, "run-one");
        assert_eq!((b.how.as_str(), b.port, b.causes.len()), ("TLS", Some(443), 1));
        assert!(b.fix.is_some_and(|f| f.likely));
        let lookup = r#"{"host":"x","causes":[{"count":1,"explanation":{"message":"m","event":{"kind":"dns_denied"}}}]}"#;
        let lookup = super::parse_blocked_json(lookup);
        assert_eq!((lookup.how.as_str(), lookup.port, lookup.fix.is_none()), ("DNS lookup", None, true));
        let mixed = r#"{"causes":[{"explanation":{"event":{"kind":"dns_denied"}}},
            {"explanation":{"event":{"kind":"direct_tcp_attempt","port":8443}}}]}"#;
        let mixed = super::parse_blocked_json(mixed);
        assert_eq!((mixed.how.as_str(), mixed.port), ("TCP", Some(8443)));
    }

    #[test]
    fn a_preset_names_each_agent_it_runs_once() {
        let text = r#"{"presets":[
            {"name":"frontier","lead":["codex:gpt/high","claude:opus@work"],
             "roles":[{"name":"thinker","targets":["claude:fable/xhigh"],"when":["Hard bugs","Architecture"]},{"name":"fast","targets":["grok"]}]},
            {"name":"broken","error":"bad yaml"}]}"#;
        let agents = super::parse_presets_json(text);
        let want = ["codex".to_string(), "claude".to_string(), "grok".to_string()];
        assert_eq!(agents.get("frontier").map(|p| p.agents.as_slice()), Some(&want[..]));
        assert_eq!(agents["frontier"].lead[1], "claude:opus@work");
        assert_eq!(agents["frontier"].roles[0].targets, ["claude:fable/xhigh"]);
        assert_eq!(agents["frontier"].roles[0].when, ["Hard bugs", "Architecture"]);
        assert!(agents["frontier"].roles[1].when.is_empty());
        assert!(!agents.contains_key("broken"));
        assert!(super::parse_presets_json("not json").is_empty());
    }

    #[test]
    fn only_visible_traffic_moves_the_chart() {
        use super::{NetSource, Scope, World};
        let mut w = World::default();
        let scope = Scope { project: Some("app".into()), ..Default::default() };
        w.net.sources.push(NetSource { project: "app".into(), ..Default::default() });
        assert!(!w.traffic_moving(&scope, 120.));
        w.net.sources[0].live = true;
        assert!(w.traffic_moving(&scope, 120.));
        w.net.sources[0].aside = true;
        assert!(!w.traffic_moving(&scope, 120.));
        w.net.sources.push(NetSource { project: "elsewhere".into(), live: true, ..Default::default() });
        assert!(!w.traffic_moving(&scope, 120.));
    }

    #[test]
    fn a_commit_card_names_its_three_busiest_files_and_how_many_more() {
        use super::{FileChange, Release, Shipped};
        let file = |path: &str, counts: Option<(u32, u32)>| FileChange { path: path.into(), counts };
        let files = [
            file("a.rs", Some((1, 0))),
            file("logo.png", None),
            file("b.rs", Some((40, 2))),
            file("c.rs", Some((3, 9))),
            file("d.rs", Some((5, 0))),
        ];
        let mut top = super::busiest(&files);
        super::keep_busiest(&mut top, Some((4, 1)), || panic!("a later tie cannot displace an earlier file"));
        super::keep_busiest(&mut top, None, || panic!("offscreen path was allocated"));
        assert_eq!(top.iter().map(|f| f.path.as_str()).collect::<Vec<_>>(), ["b.rs", "c.rs", "d.rs"]);
        let at = std::time::SystemTime::now();
        let mut c = Shipped {
            also: Vec::new(),
            sha: "0123456789abcdef".into(),
            project: "p".into(),
            at,
            subject: "Do it".into(),
            task: "t".into(),
            files: 5,
            added: 49,
            removed: 11,
            authored: at,
            author: "Pat Doe".into(),
            coauthors: vec!["Claude Fable 5.2".into(), "Codex".into()],
            top,
            release: Some(Release::In("v1.2.0".into())),
            landed: None,
            fork: None,
        };
        let card = c.card();
        assert!(card.written.starts_with("0123456 · ") && card.written.ends_with(" · now"), "{}", card.written);
        assert_eq!(card.files.as_deref(), Some("5 files · +49 −11"));
        assert_eq!(card.rows[0], ("b.rs".to_string(), "+40 −2".to_string()));
        assert_eq!(card.more.as_deref(), Some("and 2 more"));
        assert_eq!(card.who.as_deref(), Some("Claude Fable 5.2, Codex with Pat Doe"));
        assert_eq!(card.shipped, ["In v1.2.0"]);
        // Three or fewer files leave no "more", a binary file says so, and missing facts leave their line out.
        (c.files, c.top, c.coauthors, c.release) = (2, super::busiest(&files[..2]), Vec::new(), None);
        let card = c.card();
        assert_eq!(card.rows[1], ("logo.png".to_string(), "binary".to_string()));
        // Noon UTC on Sunday, December 13, 2026: the same day in the zones from UTC−11 to UTC+11.
        let noon = std::time::UNIX_EPOCH + std::time::Duration::from_secs((super::days_from_civil(2026, 12, 13) * 86400 + 43200) as u64);
        assert!(super::weekday_time(noon).starts_with("Sun Dec 13, "), "{}", super::weekday_time(noon));
        assert_eq!((card.more, card.who.as_deref(), card.shipped.len()), (None, Some("Pat Doe"), 0));
        // Where it is against main comes first, and where it went reads on from it.
        use super::Landed;
        let hour = std::time::Duration::from_secs(3600);
        (c.authored, c.landed, c.release) = (noon, Some(Landed::Main(noon + hour)), Some(Release::In("v1.2.0".into())));
        let card = c.card();
        assert_eq!(card.shipped, [format!("On main since {}", super::weekday_time(noon + hour)), "in v1.2.0".into()]);
        (c.landed, c.release) = (Some(Landed::Main(noon + std::time::Duration::from_secs(30))), Some(Release::NotPushed));
        assert_eq!(c.card().shipped, ["Committed on main", "not pushed"]);
        assert_eq!(c.landed_at(), Some(noon + std::time::Duration::from_secs(30)));
        (c.landed, c.release) = (Some(Landed::Off("feature-x".into())), Some(Release::Pushed));
        assert_eq!((c.card().shipped, c.landed_at()), (vec!["On feature-x, not on main".to_string(), "pushed".into()], None));
        c.landed = Some(Landed::OffAs("feature-x".into(), "89abcde".into()));
        assert_eq!(c.card().shipped[0], "On feature-x; on main as 89abcde");
        // A fork's commit says which fork holds it and what the fork waits for; once on main, where it came from.
        (c.landed, c.release, c.fork) = (Some(Landed::Fork("Ready to merge".into())), None, Some("quota".into()));
        assert_eq!((c.card().shipped, c.landed_at()), (vec!["In fork quota, not merged".to_string(), "ready to merge".into()], None));
        c.landed = Some(Landed::Main(noon + hour));
        assert_eq!(c.card().shipped, [format!("On main since {}, from fork quota", super::weekday_time(noon + hour))]);
    }
}

#[cfg(test)]
mod sum_tail_tests {
    use super::{Series, sum_tail};
    use std::collections::BTreeMap;

    /// The sum it replaced: every point of every series.
    fn sum_all<'a>(list: impl Iterator<Item = &'a Series>) -> Vec<(f64, f32)> {
        let mut sum: BTreeMap<i64, f32> = BTreeMap::new();
        for series in list {
            for (t, v) in &series.pts {
                *sum.entry((t * 1000.0).round() as i64).or_default() += v;
            }
        }
        sum.into_iter().map(|(t, v)| (t as f64 / 1000.0, v)).collect()
    }

    /// 240 full histories (80 boxes with their helpers), sampled on ticks a second apart, some
    /// started late, some stopped early and some skipping ticks.
    fn histories() -> Vec<Series> {
        (0..240)
            .map(|i| {
                let mut s = Series::default();
                let (start, stop) = (i % 7 * 40, 900 - i % 5 * 30);
                for tick in (start..stop).filter(|t| i % 3 != 0 || t % 4 != 1) {
                    s.push(tick as f64 + 0.5, (i * 7 + tick) as f32 % 13.0);
                }
                s
            })
            .collect()
    }

    #[test]
    fn the_drawn_end_matches_the_full_sum() {
        let all = histories();
        let full = sum_all(all.iter());
        for n in [1, 40, 60, 80, 2000] {
            let tail = sum_tail(all.iter(), n, f64::INFINITY);
            assert_eq!(tail, full[full.len().saturating_sub(n)..], "n={n}");
            for since in [0.0, 300.2, 700.5, 860.0, 1e9] {
                let got = sum_tail(all.iter(), n, since);
                let newest = full.len().saturating_sub(n);
                let from = full.iter().rposition(|p| p.0 < since).map_or(newest, |before| before.min(newest));
                assert_eq!(got, full[from..], "n={n} since={since}");
            }
        }
        // No series, and one.
        assert!(sum_tail(std::iter::empty(), 60, 10.0).is_empty());
        assert_eq!(sum_tail(all[..1].iter(), 3, f64::INFINITY), sum_all(all[..1].iter())[all[0].pts.len() - 3..]);
    }

    #[test]
    #[ignore = "a measurement: cargo test sum_tail_cost -- --ignored --nocapture"]
    fn sum_tail_cost() {
        let all = histories();
        let time = |f: &dyn Fn() -> usize| {
            let start = std::time::Instant::now();
            let n: usize = (0..100).map(|_| f()).sum();
            (start.elapsed() / 100, n)
        };
        let (full, _) = time(&|| sum_all(all.iter()).len());
        // The throughput chart: 120 seconds and the lag, a sample a second.
        let (chart, _) = time(&|| sum_tail(all.iter(), 80, 900.0 - 125.0).len());
        let (spark, _) = time(&|| sum_tail(all.iter(), 60, f64::INFINITY).len());
        println!("240 histories: every point {full:?}, a chart's 125 s {chart:?}, a sparkline's 60 sums {spark:?}");
    }
}

#[cfg(test)]
mod world_index_tests {
    use super::*;

    fn task(id: String, path: String) -> Task {
        Task {
            id,
            title: String::new(),
            state: TaskState::Done,
            path,
            done: 0,
            total: 0,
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

    #[test]
    fn a_cards_time_is_its_last_change_or_the_day_filed() {
        let now = UNIX_EPOCH + Duration::from_secs(1_797_595_200);
        let mut t = task("2026-12-17-ship-it".into(), String::new());
        // No time from coop: the day in its id, as before.
        assert_eq!(t.when_from(now), fmt_day("2026-12-17"));
        t.more.changed = Some(now - Duration::from_secs(3 * 3600));
        assert_eq!(t.when_from(now), "3h ago");
        t.more.changed = Some(now - Duration::from_secs(20));
        assert_eq!(t.when_from(now), "now");
    }

    fn commit(project: &str, task: &str, n: usize) -> Shipped {
        Shipped {
            also: Vec::new(),
            project: project.into(),
            sha: format!("{n:040x}"),
            at: UNIX_EPOCH + Duration::from_secs(n as u64),
            subject: String::new(),
            task: task.into(),
            files: 1,
            added: 1,
            removed: 0,
            authored: UNIX_EPOCH,
            author: String::new(),
            coauthors: Vec::new(),
            top: Vec::new(),
            release: None,
            landed: None,
            fork: None,
        }
    }

    /// 20 projects of 300 tasks and 100 ideas, and 6,000 commits: two for most tasks, one task id
    /// shared by two projects, and two ideas in one folder.
    fn world() -> World {
        let mut w = World::default();
        for p in 0..20 {
            let name = format!("p{p}");
            let tasks: Vec<Task> = (0..300).map(|n| task(format!("t{n}"), format!("/{name}/done/t{n}"))).collect();
            let mut ideas: Vec<Task> = (0..100).map(|n| task(format!("i{n}"), format!("/{name}/backlog/i{n}"))).collect();
            ideas[9].path = ideas[8].path.clone();
            w.projects.push(Project { name, tasks: tasks.into(), backlog: ideas.into(), ..Default::default() });
        }
        for n in 0..6000 {
            let task = if n % 7 == 0 { String::new() } else { format!("t{}", n % 290) };
            w.shipped.push(commit(&format!("p{}", n % 20), &task, n));
        }
        w
    }

    /// One task id done in two queues of a project: a commit belongs to the task that was done
    /// first at or after it, and neither task shows the other's commit.
    #[test]
    fn short_counts_normalized_characters_and_keeps_whole_words_at_the_cut() {
        assert_eq!(short("  é\t ab\n", 4), "é ab");
        assert_eq!(short("  é\t ab\n", 3), "é…");
        assert_eq!(short("  é\t ab\n", 1), "…");
        assert_eq!(short("abc", 0), "");
    }

    #[test]
    fn one_id_done_in_two_queues_keeps_each_tasks_own_commit() {
        let at = |secs: u64| UNIX_EPOCH + Duration::from_secs(secs);
        let done = |path: &str, closed: u64| {
            let mut t = task("same".into(), path.into());
            t.more.changed = Some(at(closed));
            t
        };
        let written = |n: usize, secs: u64| Shipped { authored: at(secs), ..commit("p", "same", n) };
        let mut w = World::default();
        let (root, portal) = (done("/p/.agent/tasks/99_done/same", 300), done("/p/portal/.agent/tasks/99_done/same", 100));
        w.projects.push(Project { name: "p".into(), tasks: vec![root.clone(), portal.clone(), task("alone".into(), "/p/alone".into())].into(), ..Default::default() });
        // Newest first, as `shipped` is: one written after both, the root's, the portal's.
        w.shipped = vec![written(3, 450), written(2, 290), written(1, 90), commit("p", "alone", 0)];
        let shas = |t: &Task| w.shipped.iter().filter(|c| w.closes("p", t, c)).map(|c| c.sha.clone()).collect::<Vec<_>>();
        assert_eq!(shas(&root), [format!("{:040x}", 3), format!("{:040x}", 2)]);
        assert_eq!(shas(&portal), [format!("{:040x}", 1)]);
        assert_eq!(w.closing_commit("p", &portal).map(|c| c.sha.clone()), Some(format!("{:040x}", 1)));
        assert_eq!(w.closing_commit("p", &root).map(|c| c.sha.clone()), Some(format!("{:040x}", 3)));
        // A task whose id is its own keeps the plain lookup, and no other project's commit counts.
        let alone = w.projects[0].tasks[2].clone();
        assert_eq!(w.closing_commit("p", &alone).map(|c| c.sha.clone()), Some(format!("{:040x}", 0)));
        assert!(!w.closes("q", &alone, &w.shipped[3]));
    }

    #[test]
    fn the_index_answers_as_a_scan_and_follows_each_change() {
        let shared = Shared::default();
        *shared.world.lock().unwrap() = world();
        let check = |w: &World| {
            for p in &w.projects {
                for t in p.tasks.iter() {
                    let scan = w.shipped.iter().find(|c| c.project == p.name && (c.task == t.id || c.also.contains(&t.id))).map(|c| &c.sha);
                    assert_eq!(w.task_commit(&p.name, &t.id).map(|c| &c.sha), scan, "{} {}", p.name, t.id);
                }
                for t in p.backlog.iter() {
                    let scan = p.backlog.iter().find(|i| i.path == t.path).map(|i| &i.id);
                    assert_eq!(w.idea_at(&p.name, &t.path).map(|i| &i.id), scan);
                }
            }
            assert!(w.task_commit("p0", "").is_none() && w.idea_at("nowhere", "/x").is_none());
        };
        check(&shared.world.lock().unwrap());
        // A newer commit, an idea moved to the queue and one filed: the next look sees them.
        shared.update(|w| {
            w.shipped.insert(0, commit("p3", "t299", 9_999));
            let p = &mut w.projects[3];
            p.backlog.remove(0);
            p.backlog.push(task("new".into(), "/p3/backlog/new".into()));
        });
        let w = shared.world.lock().unwrap();
        assert_eq!(w.task_commit("p3", "t299").map(|c| c.at), Some(UNIX_EPOCH + Duration::from_secs(9_999)));
        assert!(w.idea_at("p3", "/p3/backlog/i0").is_none());
        assert_eq!(w.idea_at("p3", "/p3/backlog/new").map(|t| t.id.as_str()), Some("new"));
        check(&w);
    }
}

#[cfg(test)]
mod followup_tests {
    use super::*;

    #[test]
    fn only_more_than_two_commits_carrying_the_trailer_skip_the_reopen() {
        // coop reopens a task on one commit or a pair; two seen can still be a pair it takes.
        assert!(!reopen_cannot_take(0) && !reopen_cannot_take(1) && !reopen_cannot_take(2));
        assert!(reopen_cannot_take(3) && reopen_cannot_take(7));
    }

    #[test]
    fn a_reopen_ends_by_coops_exit_code_and_shows_only_its_reason() {
        assert_eq!(reopen_end(Some(0), b"{\"id\":\"t\"}", b""), ReopenEnd::Reopened);
        assert_eq!(reopen_end(Some(REOPEN_SEVERAL_COMMITS), b"", b""), ReopenEnd::SeveralCommits);
        // A busy checkout is told by its exit code, whatever coop printed.
        let busy = b"Waiting for another co:op process to finish with this checkout\xe2\x80\xa6\n(pid 4075)";
        assert_eq!(reopen_end(Some(REOPEN_BUSY), b"", busy), ReopenEnd::Not(Reopening::Busy));
        // A refusal shows its reason, not its headline or the command it names; the details keep all.
        let refused = br#"{"error":{"headline":"Could not reopen t","cause":"It is blocked. Your answer to its decision is the feedback.","rows":[["Answer it:","coop tasks unblock t"]],"exit_code":1}}"#;
        let ReopenEnd::Not(Reopening::Failed { said, output }) = reopen_end(Some(1), refused, b"") else { panic!("a refusal is a failure") };
        assert_eq!(said, "It is blocked. Your answer to its decision is the feedback.");
        assert!(output.contains("coop tasks unblock t"));
        // A failure without a reason can name folders and processes: only the details have it.
        let raw = br#"{"error":{"headline":"acquire ref authority for /Users/me/app: held (pid 4075)","exit_code":1}}"#;
        let ReopenEnd::Not(Reopening::Failed { said, output }) = reopen_end(Some(1), raw, b"") else { panic!("a failure") };
        assert!(!said.contains("/Users") && !said.contains("pid") && !said.contains("acquire"), "{said}");
        assert!(output.contains("pid 4075"));
        let ReopenEnd::Not(Reopening::Failed { said, .. }) = reopen_end(None, b"", b"") else { panic!("no run is a failure") };
        assert_eq!(said, "co:op could not be started.");
    }

    #[test]
    fn a_follow_up_task_keeps_the_whole_feedback_the_finished_task_and_its_queue() {
        let task_md = "---\nid: x\n---\n\n# Check tools\n\n**Context:** c\n\n**Acceptance criteria:** Each tool is found\nin the box.\n\n\
                       **Approach:** p\n";
        assert_eq!(task_paragraph(task_md, "Acceptance criteria"), "Each tool is found in the box.");
        assert_eq!(task_paragraph(task_md, "Missing"), "");
        let feedback = "Add a native Fix missing tools button. ".repeat(6);
        let argv = followup_task("ledger/2026-12-13-check-tools", "Check project tools", "billing/.agent/tasks", &feedback, task_md);
        assert_eq!(argv[..3], ["coop", "tasks", "add"]);
        assert!(argv[3].starts_with("Add a native Fix missing tools button."), "{}", argv[3]);
        assert!(argv[3].ends_with("(follow-up to 2026-12-13-check-tools)"), "{}", argv[3]);
        let values = |flag: &str| -> Vec<String> { argv.windows(2).filter(|w| w[0] == flag).map(|w| w[1].clone()).collect() };
        let context = values("--context");
        assert!(context[0].contains("finished task 2026-12-13-check-tools (\"Check project tools\")"), "{}", context[0]);
        assert!(context[0].contains("git log --grep \"Coop-Task: 2026-12-13-check-tools\""));
        assert_eq!(context[1], format!("The person's feedback: {}", feedback.trim()), "the feedback is kept whole");
        assert_eq!(context[2], "The finished task's acceptance criteria: Each tool is found in the box.");
        assert_eq!(values("--acceptance").len(), 3);
        assert_eq!(values("--approach").len(), 1);
        assert_eq!(values("--subtask").len(), 1);
        assert_eq!(argv[argv.len() - 2..], ["--tasks", "billing/.agent/tasks"], "the finished task's queue");
        // Without a readable task.md or a queue, it stands on the feedback alone, in the default queue.
        let bare = followup_task("t", "T", "", "-Fix it", "");
        assert!(!bare.contains(&"--tasks".to_string()) && bare.iter().filter(|a| *a == "--acceptance").count() == 2);
        assert!(bare.iter().any(|a| a.starts_with("The person's feedback: -Fix it")));
        assert!(bare.contains(&" -Fix it".to_string()), "a value that starts with a dash is not read as a flag");
    }

    #[test]
    fn two_follow_ups_to_one_long_titled_task_get_their_own_folders() {
        // coop's folder slug: lowercase letters and digits, one dash for each other run, 48 at most.
        let slug = |title: &str| -> String {
            let mut out = String::new();
            for c in title.to_lowercase().chars() {
                if c.is_alphanumeric() {
                    out.push(c);
                } else if !out.is_empty() && !out.ends_with('-') {
                    out.push('-');
                }
            }
            out.chars().take(48).collect::<String>().trim_matches('-').to_string()
        };
        let closed = "2026-12-13-show-the-release-notes-for-every-tag-on-the-timeline-page";
        let title = "Show the release notes for every tag on the timeline page and in the release menu";
        let first = followup_task(closed, title, "", "Make the tag labels larger", "");
        let second = followup_task(closed, title, "", "Sort the menu by date", "");
        assert_ne!(slug(&first[3]), slug(&second[3]), "{} / {}", first[3], second[3]);
    }

    #[test]
    fn a_follow_up_is_filed_once_and_a_failure_offers_it_again() {
        let mut f = FollowUp {
            project: "atlas".into(),
            dir: "/p".into(),
            closed: "t".into(),
            title: "T".into(),
            queue: String::new(),
            path: String::new(),
            feedback: "fix".into(),
            state: FollowUpState::Offered,
        };
        assert!(f.start() && f.state == FollowUpState::Creating);
        assert!(!f.start(), "a second press while it is filed does nothing");
        f.finish(None);
        assert_eq!(f.state, FollowUpState::Offered, "a failure offers it again, feedback and all");
        assert_eq!(f.feedback, "fix");
        assert!(f.start());
        f.finish(Some("2026-12-15-follow-up".into()));
        assert_eq!(f.state, FollowUpState::Made("2026-12-15-follow-up".into()));
        assert!(!f.start(), "a filed follow-up is not filed again");
    }
}

#[cfg(test)]
mod network_ask_tests {
    use super::*;

    /// The sidebar's Network row counts the waiting panel's rows: services with no rules are one,
    /// and unapproved MCP servers or dependencies take that project's row first.
    #[test]
    fn a_refused_broker_request_is_not_a_blocked_host() {
        let attempt = |host: &str, kind: &str| Refused { host: host.into(), kind: kind.into(), ..Default::default() };
        let all = [attempt("api.openai.com", "Admission"), attempt("example.com", "TLS"), attempt("example.com", "DNS")];
        let hosts = Refusals::by_host(all.iter());
        assert_eq!(hosts.len(), 1);
        assert_eq!(hosts.get("example.com"), Some(&2));
        assert_eq!(blocked_label(0, Some(38)), "38 packets dropped");
        assert_eq!(blocked_label(0, Some(0)), "0 blocked");
        assert_eq!(blocked_label(3, Some(38)), "3 blocked");
    }

    #[test]
    fn services_with_no_rules_wait_on_the_network_page() {
        let mut p = Project::default();
        assert!(p.network_ask().is_none() && !p.waits_on_network());
        p.policy = Some(Policy::default());
        assert!(p.network_ask().is_none() && !p.waits_on_network());
        let attention = "Services need network rules. No box starts".to_string();
        p.policy = Some(Policy { services_need_rules: true, attention, ..Default::default() });
        let (pending, network) = p.network_ask().expect("services with no rules wait");
        assert_eq!((pending.headline.as_str(), pending.reason.as_str(), network), ("Services need network rules", "No box starts", true));
        assert!(p.waits_on_network());
        p.unapproved = vec!["project_accounts".into()];
        let ask = p.network_ask().map(|(pending, network)| (pending.headline, network));
        assert_eq!(ask, Some(("Review project accounts".into(), false)));
        p.unapproved = vec!["private_folders".into()];
        let ask = p.network_ask().map(|(pending, network)| (pending.headline, network));
        assert_eq!(ask, Some(("Review folder access".into(), false)));
        p.unapproved = vec!["hidden_files".into()];
        let ask = p.network_ask().map(|(pending, network)| (pending.headline, network));
        assert_eq!(ask, Some((HIDDEN_FILES_WAIT.into(), false)));
        p.unapproved = vec!["mcp".into()];
        let ask = p.network_ask().map(|(pending, network)| (pending.headline, network));
        assert_eq!(ask, Some(("MCP servers are not approved".into(), false)));
        assert!(p.waits_on_network());
        // Files a box proposes to change on this computer wait in the same place, and hold no run.
        let mut files = Project { host_files: vec![".claude/settings.json".into()], ..Default::default() };
        assert!(files.waits_for_approval() && files.waits_on_network() && !files.start_waits_for_access(None));
        let (pending, network) = files.network_ask().expect("proposed host files wait");
        assert_eq!(
            (pending.headline.as_str(), pending.reason.as_str(), network),
            (HOST_FILES_WAIT, "Files that run on this computer wait for review. A box proposes a change to .claude/settings.json. Nothing changes until you answer", false)
        );
        assert!(files.host_files_need(Some(HOST_FILES_WAIT)).is_none(), "the approval row is already the files' row");
        files.host_files.push(".claude/hooks/format.sh".into());
        // Beside another review the files keep a row of their own.
        let own = files.host_files_need(Some("MCP servers are not approved")).expect("a row of their own");
        assert_eq!((own.title.as_str(), own.detail.as_str(), own.action), (HOST_FILES_WAIT, "A box proposes changes to 2 files. Nothing changes until you answer", "Review"));
        assert!(Project::default().host_files_need(None).is_none());
        assert!(files.network_ask().is_some_and(|(pending, _)| pending.reason.ends_with("A box proposes changes to 2 files. Nothing changes until you answer")));
        p.policy = Some(Policy { pending: Some(Pending::default()), ..Default::default() });
        assert!(p.network_ask().is_some_and(|(_, network)| network) && p.waits_on_network());
    }
    /// Start preview offers the access review first exactly when the checkout's own network
    /// access waits: the project's request or services with no rules, or the fork's own request.
    #[test]
    fn a_preview_waits_only_for_its_own_checkout_s_network_access() {
        let mut p = Project::default();
        assert!(!p.start_waits_for_access(None), "nothing read yet: start");
        p.policy = Some(Policy::default());
        assert!(!p.start_waits_for_access(None), "approved: start");
        p.unapproved = vec!["mcp".into(), "uses".into()];
        assert!(!p.start_waits_for_access(None), "MCP servers and dependencies hold no box");
        p.policy = Some(Policy { services_need_rules: true, ..Default::default() });
        assert!(p.start_waits_for_access(None), "behind an MCP row, services with no rules still hold the box");
        p.policy = Some(Policy { pending: Some(Pending::default()), ..Default::default() });
        assert!(p.start_waits_for_access(None), "unapproved project");
        p.forks = vec![Fork { name: "calendar".into(), ..Default::default() }, Fork { name: "quota".into(), approval: Some(Box::default()), ..Default::default() }];
        assert!(!p.start_waits_for_access(Some("calendar")), "a fork answers for itself, not for its project");
        assert!(p.start_waits_for_access(Some("quota")));
        assert!(!p.start_waits_for_access(Some("gone")));
    }
}

#[cfg(test)]
mod log_entry_tests {
    use super::log_entries;

    #[test]
    fn a_wrapped_log_line_is_one_entry() {
        let log = "## 2026-12-21\n- No key exists on this Mac (shell profiles,\n  1Password item titles). Only two accounts.\n- Second item.\n\nA paragraph that wraps\nonto a second line.\n\nNext paragraph.\n1. numbered\n   and wrapped\n```\ncode stays out\n```\nafter the fence\n";
        assert_eq!(
            log_entries(log),
            vec![
                "No key exists on this Mac (shell profiles, 1Password item titles). Only two accounts.",
                "Second item.",
                "A paragraph that wraps onto a second line.",
                "Next paragraph.",
                "numbered and wrapped",
                "after the fence",
            ]
        );
    }
}

#[test]
fn a_server_account_lists_its_own_models_and_starts_on_a_latest_name() {
    let lists = parse_models_json(
        r#"{"agents":[{"agent":"codex","models":["gpt-6"]},{"agent":"claude","models":["opus"]}],"servers":[
            {"name":"openrouter","agent":"codex","account":"openrouter","kind":"openrouter","models":["claude-sonnet-latest","qwen"],"ids":{"claude-sonnet-latest":"~anthropic/claude-sonnet-latest","qwen":"a/qwen"}},
            {"name":"openrouter@work","agent":"codex","account":"openrouter-work","kind":"openrouter","models":["qwen"]},
            {"name":"lab","agent":"codex","account":"lab","kind":"selfhosted","models":["coder"]},
            {"name":"empty","agent":"codex","account":"empty","kind":"selfhosted","models":[]}]}"#,
    );
    let codex = &lists["codex"];
    assert!(lists["claude"].servers.is_empty());
    assert_eq!(codex.servers.iter().map(|s| s.label()).collect::<Vec<_>>(), ["openrouter", "openrouter@work", "lab"]);
    let server = codex.server(Some("openrouter")).unwrap();
    assert_eq!(server.models[1], ("qwen".to_string(), "a/qwen".to_string()));
    assert_eq!(server.first().as_deref(), Some("claude-sonnet-latest"));
    assert_eq!(server.list().choices().collect::<Vec<_>>(), [Some("claude-sonnet-latest"), Some("qwen")]);
    assert_eq!(codex.server(Some("lab")).unwrap().models[0], ("coder".to_string(), "coder".to_string()));
    assert!(codex.server(Some("work")).is_none() && codex.server(None).is_none());
}
