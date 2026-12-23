//! The Secrets page: one row per secret on this Mac, and the forms that add and change one.
//!
//! The value a person types here goes to one place only: the standard input of `coop
//! __desktop-secrets save`. It is never in a `TextInput`, a draft, the undo history, the clipboard,
//! a search index, diagnostics, a command's arguments or a picture. Everything else the form shows
//! is coop's own review of the project (`secrets` in `coop status --json`); an agent's reason is the
//! one piece of agent text, drawn as a plain labelled line under coop's facts.

use std::io::Write;
use std::path::Path;
use std::process::{Command, Stdio};

use gpui::{Context, Div, FocusHandle, FontWeight, KeyDownEvent, div, prelude::*, px};

use crate::live;
use crate::model::*;
use crate::theme;
use crate::ui::*;

/// Counts the form's openings.
static OPENED: std::sync::atomic::AtomicU64 = std::sync::atomic::AtomicU64::new(0);

/// The most coop's store takes for one value.
const VALUE_LIMIT: usize = 32 << 10;
/// How many bullets the field draws at most; the count beside it says the rest.
const BULLETS: usize = 40;

/// The typed value. It has no `Clone`, `Debug` or `Display`, its buffer never grows (so no copy is
/// left behind by a reallocation), and it is overwritten when dropped.
pub struct SecretValue(Vec<u8>);

impl SecretValue {
    fn new() -> Self {
        SecretValue(Vec::with_capacity(VALUE_LIMIT + 4))
    }

    /// Adds text, or nothing at all when it would pass the limit.
    fn push(&mut self, text: &str) -> bool {
        if self.0.len() + text.len() > VALUE_LIMIT {
            return false;
        }
        self.0.extend_from_slice(text.as_bytes());
        true
    }

    /// Removes the last character, and overwrites the bytes it held.
    fn pop(&mut self) {
        while let Some(last) = self.0.last_mut() {
            let byte = *last;
            wipe(std::slice::from_mut(last));
            self.0.pop();
            if byte & 0xC0 != 0x80 {
                break;
            }
        }
    }

    fn clear(&mut self) {
        wipe(&mut self.0);
        self.0.clear();
    }

    fn is_empty(&self) -> bool {
        self.0.is_empty()
    }

    /// Characters typed, for the count beside the field.
    fn chars(&self) -> usize {
        self.0.iter().filter(|b| **b & 0xC0 != 0x80).count()
    }
}

impl Default for SecretValue {
    fn default() -> Self {
        SecretValue::new()
    }
}

impl Drop for SecretValue {
    fn drop(&mut self) {
        wipe(&mut self.0);
    }
}

/// Overwrites bytes in a way the compiler may not drop as a dead store.
fn wipe(bytes: &mut [u8]) {
    for byte in bytes.iter_mut() {
        // SAFETY: `byte` is a valid, exclusive reference to one initialized byte.
        unsafe { std::ptr::write_volatile(byte, 0) };
    }
}

/// The open form of one secret: the projects it shows, what the person picked, and the typed value.
pub struct SecretForm {
    /// The project the form was opened from. A save runs in its folder.
    pub project: String,
    pub dir: String,
    pub name: String,
    /// coop's digest of that project's entry as the form shows it. A save names it, so coop refuses
    /// a save made against a request that changed since.
    pub digest: String,
    /// Every other project that lists the name, as (project, folder, digest). A save names each.
    pub also: Vec<(String, String, String)>,
    /// A value is saved on this Mac, and the hosts it was saved for when the form opened.
    pub saved: bool,
    was: Vec<String>,
    /// The hosts the person ticked. The ones the value is saved for start ticked.
    pub picked: Vec<String>,
    /// The projects the person unticked: a save takes them off this value.
    pub dropped: Vec<String>,
    /// The projects on another value, or on none, that the person ticked: a save puts them on this one.
    pub adds: Vec<String>,
    /// The projects that do not list the name yet and the person added, as (project, folder): a
    /// save lists it in each file with this form's requests, then puts them on this value.
    pub joins: Vec<(String, String)>,
    /// The sites of requests the person typed in this app for this entry: theirs without a tick.
    own: Vec<String>,
    value: SecretValue,
    /// How many characters the value had when a save took it, so the field keeps its bullets.
    sent: usize,
    /// The state the panel's head showed before a save began: it stays while the save runs.
    chip: std::cell::Cell<Option<(&'static str, gpui::Hsla)>>,
    pub focus: FocusHandle,
    pub busy: bool,
    /// coop's own sentence for a refused save.
    pub error: Option<String>,
    /// Which opening of the form this is, so a save's late answer never lands on a later one.
    opened: u64,
    /// The form follows the one that listed this secret: the access request opens after it.
    pub then_approve: bool,
    /// The caret goes to the value field at the next frame.
    focus_wanted: bool,
    /// The form is a card in a conversation, at this offer: the side panel stays shut, and the
    /// conversation's agent is told once the value is saved.
    pub inline: Option<(usize, usize, usize)>,
    /// The requests the projects list, as rows the person edits in the side panel. Empty in a card.
    pub groups: Vec<RequestGroup>,
    /// The group and row whose method menu is open.
    pub picking: (usize, usize),
}

/// The requests one or more projects list for a secret with the same lines, as rows to edit.
pub struct RequestGroup {
    /// The projects with these lines, as (project, folder).
    pub projects: Vec<(String, String)>,
    /// The lines their files hold.
    lines: Vec<String>,
    pub rows: Vec<(&'static str, gpui::Entity<crate::input::TextInput>)>,
    /// Read only: a line the rows cannot hold. It is edited in the project file.
    pub fixed: bool,
    /// The projects among them that are on another value or on none: each counts once it is ticked.
    others: Vec<String>,
}

/// The site a request URL names, as coop keys it.
fn url_host(url: &str) -> Option<String> {
    let rest = url.trim().strip_prefix("https://")?;
    let host = rest.split('/').next().unwrap_or("").to_lowercase();
    (!host.is_empty()).then_some(host)
}

/// The site of a request line, `METHOD https://site/path`.
fn line_host(line: &str) -> Option<String> {
    line.split_once(' ').and_then(|(_, url)| url_host(url))
}

/// The request lines a group's rows hold now, empty rows left out.
fn group_lines(group: &RequestGroup, cx: &gpui::App) -> Vec<String> {
    group.rows.iter().map(|(method, url)| (method, url.read(cx).text().trim().to_string())).filter(|(_, url)| !url.is_empty()).map(|(method, url)| format!("{method} {url}")).collect()
}

/// A moment a secret's value went out on a request: when coop last counted a use of it, and how
/// many uses it counted since the app last read. Runs report their counts every 30 seconds, so
/// uses within one report are one mark, at the time of the last.
pub struct UseMark {
    pub t: f64,
    pub at: std::time::SystemTime,
    pub name: String,
    pub uses: u64,
}

/// The most marks the app keeps: the chart shows a few minutes.
const USE_MARKS: usize = 400;

/// The fewest bytes coop's store takes for a value.
const VALUE_MIN: usize = 8;
const VALUE_SHORT: &str = "Use at least 8 characters, so co:op can tell the value from ordinary text.";

impl SecretForm {
    /// Every project the form shows, as (project, folder, digest): the one it opened from first.
    fn shown(&self) -> impl Iterator<Item = (&str, &str, &str)> {
        std::iter::once((self.project.as_str(), self.dir.as_str(), self.digest.as_str())).chain(self.also.iter().map(|(p, d, g)| (p.as_str(), d.as_str(), g.as_str())))
    }

    fn hosts_changed(&self, cx: &gpui::App) -> bool {
        let sorted = |hosts: &[String]| {
            let mut hosts = hosts.to_vec();
            hosts.sort();
            hosts
        };
        sorted(&self.final_hosts(cx)) != sorted(&self.was)
    }

    /// Whether a group's requests will be served by this value after a save.
    fn active(&self, group: &RequestGroup) -> bool {
        group.projects.iter().any(|(project, _)| self.serves(group, project))
    }

    fn serves(&self, group: &RequestGroup, project: &str) -> bool {
        if group.others.iter().any(|p| p == project) { self.adds.iter().any(|p| p == project) } else { !self.dropped.iter().any(|p| p == project) }
    }

    /// The lines a group will hold after a save: its rows, or its file's lines when it is read only.
    fn lines_of(&self, group: &RequestGroup, cx: &gpui::App) -> Vec<String> {
        if group.fixed { group.lines.clone() } else { group_lines(group, cx) }
    }

    /// The sites a project file asks for that the value is not saved for: each needs a tick.
    fn new_sites(&self) -> Vec<String> {
        let mut sites: Vec<String> = Vec::new();
        for host in self.groups.iter().filter(|g| self.active(g)).flat_map(|g| g.lines.iter()).filter_map(|l| line_host(l)) {
            if !self.was.contains(&host) && !self.own.contains(&host) && !sites.contains(&host) {
                sites.push(host);
            }
        }
        sites
    }

    /// The sites the value is saved for by this form. A site of a request the person typed here
    /// is theirs. A site a project file asks for counts once the value was saved for it or the
    /// person ticked it. In a conversation's card the ticks alone decide.
    fn final_hosts(&self, cx: &gpui::App) -> Vec<String> {
        if self.groups.is_empty() {
            return self.picked.clone();
        }
        let asked: Vec<String> = self.groups.iter().flat_map(|g| g.lines.iter()).filter_map(|l| line_host(l)).collect();
        let mut hosts: Vec<String> = Vec::new();
        for group in self.groups.iter().filter(|g| self.active(g)) {
            for host in self.lines_of(group, cx).iter().filter_map(|l| line_host(l)) {
                if (!asked.contains(&host) || self.picked.contains(&host)) && !hosts.contains(&host) {
                    hosts.push(host);
                }
            }
        }
        // A site the value is saved for that no project file lists stays: nothing here shows
        // it, so a save of something else must not take it away.
        for host in self.was.iter().filter(|host| !asked.contains(host)) {
            if !hosts.contains(host) {
                hosts.push(host.clone());
            }
        }
        hosts
    }

    /// The form read again after a request changed: it stays where it was, in the panel or in
    /// the conversation's card, and still leads to the approval.
    fn reread_from(&self, mut fresh: SecretForm) -> SecretForm {
        fresh.then_approve = self.then_approve;
        fresh.inline = self.inline;
        fresh
    }

    fn requests_changed(&self, cx: &gpui::App) -> bool {
        self.groups.iter().any(|g| !g.fixed && self.active(g) && group_lines(g, cx) != g.lines)
    }

    /// What is wrong with the value as typed, when something is.
    fn value_fault(&self) -> Option<&'static str> {
        short(&self.value)
    }

    /// Why a press on Save would do nothing now.
    /// Every project is unticked and none was added: a save removes the secret.
    fn none_left(&self) -> bool {
        self.adds.is_empty() && self.joins.is_empty() && self.shown().all(|(project, _, _)| self.dropped.iter().any(|p| p == project))
    }

    fn why_not(&self, cx: &gpui::App) -> Option<&'static str> {
        let typed = !self.value.is_empty();
        // With every project unticked a save removes the secret, which needs nothing else filled in.
        if self.none_left() {
            return None;
        }
        // The save runs in a project that stays on this value: with none, coop would act on the
        // value of a project the person only just ticked.
        if self.shown().all(|(project, _, _)| self.dropped.iter().any(|p| p == project)) {
            return Some("Keep one of this value’s projects ticked");
        }
        let moved = !self.dropped.is_empty() || !self.adds.is_empty() || !self.joins.is_empty();
        let edited = self.requests_changed(cx);
        let rows = || self.groups.iter().filter(|g| !g.fixed && self.active(g));
        match () {
            _ if self.value_fault().is_some() => Some("The value is too short"),
            _ if rows().any(|g| g.rows.iter().any(|(_, url)| url_fault(&url.read(cx).text()).is_some())) => Some("A request URL cannot be used as typed"),
            _ if rows().any(|g| group_lines(g, cx).is_empty()) => Some("Add at least one request"),
            _ if self.final_hosts(cx).is_empty() => Some("Allow at least one site"),
            // A project ticked onto a value that does not exist yet would be left off it.
            _ if !typed && !self.saved && ((!edited && self.dropped.is_empty()) || !self.adds.is_empty()) => Some("Type or paste the value"),
            _ if !typed && !self.hosts_changed(cx) && !moved && !edited => Some("Nothing has changed"),
            _ => None,
        }
    }
}

/// The open form that lists a new secret in a project.
#[derive(Default)]
pub struct SecretAdd {
    /// The project whose file gets the entry. Empty until the person chose one.
    pub project: String,
    pub busy: bool,
    /// Add was pressed: an empty name or list now says so.
    pub tried: bool,
    pub error: Option<String>,
    /// One request on each row: its method and the field its URL is typed in.
    pub rows: Vec<(&'static str, gpui::Entity<crate::input::TextInput>)>,
    /// The row whose method menu is open.
    pub picking: usize,
    /// The value, when the person has it at hand: saved in the same step as the entry.
    value: SecretValue,
    /// How many characters the value had when the save took it, so the field keeps its bullets.
    sent: usize,
    /// The value field's focus, made when the form opens.
    pub focus: Option<FocusHandle>,
}

/// The field one request's URL is typed in.
fn request_field(cx: &mut Context<Shell>) -> gpui::Entity<crate::input::TextInput> {
    let field = cx.new(|cx| crate::input::TextInput::new("https://api.github.com/repos/acme/app/**", cx));
    // The panel follows what is typed: the last row with text gets an empty one after it.
    cx.observe(&field, |_, _, cx| cx.notify()).detach();
    field
}

/// Keeps one empty row at the end of a form's request rows and marks a URL that cannot be used:
/// typing in the last row adds the next one, and emptied rows above it go away. The row being
/// typed in is never removed. True when a row came or went.
fn follow_rows(rows: &mut Vec<(&'static str, gpui::Entity<crate::input::TextInput>)>, window: &gpui::Window, cx: &mut Context<Shell>) -> bool {
    for (_, url) in rows.iter() {
        let bad = url_fault(&url.read(cx).text()).is_some();
        if url.read(cx).invalid != bad {
            url.update(cx, |i, cx| {
                i.invalid = bad;
                cx.notify();
            });
        }
    }
    let filled: Vec<bool> = rows.iter().map(|(_, url)| !url.read(cx).text().trim().is_empty()).collect();
    let focused: Vec<bool> = rows.iter().map(|(_, url)| gpui::Focusable::focus_handle(url.read(cx), cx).is_focused(window)).collect();
    let last = filled.len().saturating_sub(1);
    let grow = filled.last().copied().unwrap_or(true) && filled.len() < 64;
    let before = rows.len();
    let mut at = 0;
    rows.retain(|_| {
        let keep = at == last || filled[at] || focused[at];
        at += 1;
        keep
    });
    if grow {
        rows.push(("GET", request_field(cx)));
    }
    rows.len() != before
}

/// The methods a request line can name, as coop's parser reads them.
pub const METHODS: [&str; 8] = ["GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS", "ANY"];
const METHOD_MENU: &str = "secret-method";
/// The menu of projects a secret can be added to, in its edit panel.
const JOIN_MENU: &str = "secret-join";
const PROJECT_MENU: &str = "secret-project";

/// Runs `coop __desktop-secrets list` in the project's folder: Ok when the project file now lists
/// the secret, or coop's own sentence for why it does not. No value is involved.
fn list_in_project(program: &Path, dir: &str, name: &str, requests: &[String]) -> Result<(), String> {
    const FAILED: &str = "co:op could not add the secret. Nothing was written.";
    let out = Command::new(program)
        .args(["__desktop-secrets", "list", name])
        .args(requests)
        .current_dir(dir)
        .env("PATH", live::child_path())
        .env("NO_COLOR", "1")
        .stdin(Stdio::null())
        .stderr(Stdio::null())
        .output()
        .map_err(|_| FAILED.to_string())?;
    listed(&out.stdout, "listed").map_err(|why| why.unwrap_or_else(|| FAILED.to_string()))
}

/// Runs `coop __desktop-secrets relist` in the project's folder: Ok when the project file lists the
/// secret with exactly these requests, or coop's own sentence for why it does not.
fn relist_in_project(program: &Path, dir: &str, name: &str, requests: &[String]) -> Result<(), String> {
    const FAILED: &str = "co:op could not change the requests. Nothing was written.";
    let out = Command::new(program)
        .args(["__desktop-secrets", "relist", name])
        .args(requests)
        .current_dir(dir)
        .env("PATH", live::child_path())
        .env("NO_COLOR", "1")
        .stdin(Stdio::null())
        .stderr(Stdio::null())
        .output()
        .map_err(|_| FAILED.to_string())?;
    listed(&out.stdout, "listed").map_err(|why| why.unwrap_or_else(|| FAILED.to_string()))
}

/// Runs `coop __desktop-secrets unlist` in the project's folder: Ok when the project file no longer
/// lists the secret, or coop's own sentence for why it still does.
pub(crate) fn unlist_in_project(program: &Path, dir: &str, name: &str) -> Result<(), String> {
    const FAILED: &str = "co:op could not take the secret off the project. Nothing was written.";
    let out = Command::new(program)
        .args(["__desktop-secrets", "unlist", name])
        .current_dir(dir)
        .env("PATH", live::child_path())
        .env("NO_COLOR", "1")
        .stdin(Stdio::null())
        .stderr(Stdio::null())
        .output()
        .map_err(|_| FAILED.to_string())?;
    listed(&out.stdout, "unlisted").map_err(|why| why.unwrap_or_else(|| FAILED.to_string()))
}

/// coop's answer to a change of the list, done being the field it sets: done, its own sentence for
/// a refusal, or nothing readable.
/// Deletes the value of `name` the project uses, for every project on it: `coop __desktop-secrets
/// drop`, bound to the review that named those projects. The project files keep their entries.
fn drop_value(program: &Path, dir: &str, name: &str, digest: &str) -> Result<(), String> {
    coop(program, dir, &["__desktop-secrets", "drop", name, digest]).then_some(()).ok_or_else(|| format!("co:op did not delete {name}: its projects changed. Look at the row again."))
}

fn listed(answer: &[u8], done: &str) -> Result<(), Option<String>> {
    let answer: serde_json::Value = serde_json::from_slice(answer).map_err(|_| None)?;
    match (answer[done].as_bool(), answer["error"].as_str()) {
        (Some(true), _) => Ok(()),
        // coop's sentence can quote the project file, which an agent can write: bounded, plain text.
        (_, Some(why)) if !why.is_empty() => Err(Some(why.chars().take(300).collect())),
        _ => Err(None),
    }
}

/// How a save ended, from coop's JSON answer alone.
pub enum Saved {
    Done { replaced: bool },
    /// The request changed since the form opened: nothing was saved.
    Changed,
    Refused(String),
}

/// Runs `coop __desktop-secrets save` in the project's folder with the value on its standard input,
/// or `hosts` with no value, which keeps the saved one and changes only its sites. `also` names
/// every other project the form showed, as (folder, digest). The child gets a session of its own,
/// so it has no terminal: coop refuses the save to anyone who could have typed it in a shell. The
/// value is in no argument and no environment variable.
fn save(program: &Path, dir: &str, name: &str, digest: &str, hosts: &[String], also: &[(String, String)], leave: &[(String, String)], value: Option<&SecretValue>) -> Saved {
    use std::os::unix::process::CommandExt;
    const FAILED: &str = "co:op could not save the change. Nothing was saved.";
    let mut command = Command::new(program);
    command.args(["__desktop-secrets", if value.is_some() { "save" } else { "hosts" }, name, digest]).args(hosts);
    for (dir, digest) in also {
        command.args(["--also", dir, digest]);
    }
    // A project the person unticked leaves the value in the same change.
    for (dir, digest) in leave {
        command.args(["--leave", dir, digest]);
    }
    command
        .current_dir(dir)
        .env("PATH", live::child_path())
        .env("NO_COLOR", "1")
        .stdin(if value.is_some() { Stdio::piped() } else { Stdio::null() })
        .stdout(Stdio::piped())
        .stderr(Stdio::null());
    // SAFETY: only setsid runs between fork and exec, and it is async-signal-safe.
    unsafe {
        command.pre_exec(|| {
            libc::setsid();
            Ok(())
        });
    }
    let Ok(mut child) = command.spawn() else { return Saved::Refused(FAILED.into()) };
    // No trailing newline: coop refuses a value with a line break.
    let wrote = match value {
        Some(value) => child.stdin.take().is_some_and(|mut pipe| pipe.write_all(&value.0).is_ok()),
        None => true,
    };
    let Ok(out) = child.wait_with_output() else { return Saved::Refused(FAILED.into()) };
    let answer: serde_json::Value = serde_json::from_slice(&out.stdout).unwrap_or_default();
    let flag = |key: &str| answer.get(key).and_then(serde_json::Value::as_bool).unwrap_or(false);
    match () {
        _ if wrote && out.status.success() && flag("saved") => Saved::Done { replaced: flag("replaced") },
        _ if flag("changed") => Saved::Changed,
        _ => Saved::Refused(answer.get("error").and_then(serde_json::Value::as_str).filter(|e| !e.is_empty()).unwrap_or(FAILED).to_string()),
    }
}

/// coop's review of one name in a project's file as it is now: its digest and its request lines.
/// Read straight from coop, so a save can go on after it changed a file without waiting for the
/// window's own next read.
fn reviewed(program: &Path, dir: &str, name: &str) -> Option<(String, Vec<String>)> {
    let out = Command::new(program).args(["__desktop-secrets", "review"]).current_dir(dir).env("PATH", live::child_path()).env("NO_COLOR", "1").stdin(Stdio::null()).stderr(Stdio::null()).output().ok()?;
    let review: serde_json::Value = serde_json::from_slice(&out.stdout).ok()?;
    let entry = review.get("secrets")?.as_array()?.iter().find(|e| e["name"].as_str() == Some(name))?;
    let lines = entry["lines"].as_array().map(|lines| lines.iter().filter_map(|l| l.as_str().map(String::from)).collect()).unwrap_or_default();
    Some((entry["digest"].as_str()?.to_string(), lines))
}

/// Everything one press of Save or Add changes, for coop to do in order.
struct Job {
    name: String,
    /// The projects the form showed, as (folder, the digest it showed).
    seen: Vec<(String, String)>,
    /// Projects that get the entry, as (folder, request lines).
    joins: Vec<(String, Vec<String>)>,
    /// Projects whose entry gets new requests, as (folder, request lines).
    edits: Vec<(String, Vec<String>)>,
    /// The folders of the projects on the value after the save. The save runs in the first.
    targets: Vec<String>,
    /// The folders of the projects that leave the value and no longer list the name.
    leave: Vec<String>,
    hosts: Vec<String>,
    /// Whether the store changes: a new value, other sites or other projects.
    store: bool,
}

/// Runs a job. The window gets no project's new state until every part is done, so it shows the
/// change in one step. The project files are written first, then the value is saved against the
/// files as they are, then the projects that left are taken off. A value coop did not save comes back.
fn run(job: &Job, value: Option<SecretValue>) -> (Saved, Option<SecretValue>) {
    let _hold = live::hold();
    let program = live::find("coop");
    let wrote = !job.joins.is_empty() || !job.edits.is_empty();
    let read_all = |saved: Saved, value: Option<SecretValue>| {
        let dirs = job.seen.iter().map(|(dir, _)| dir).chain(job.joins.iter().map(|(dir, _)| dir)).chain(job.targets.iter());
        let mut done: Vec<&String> = Vec::new();
        for dir in dirs {
            if !done.contains(&dir) {
                live::refresh_now(dir);
                done.push(dir);
            }
        }
        let back = if matches!(saved, Saved::Done { .. }) { None } else { value };
        (saved, back)
    };
    let mut digests: Vec<(String, String)> = job.seen.clone();
    // Before a file is written: every project is still as the form showed it.
    if wrote && job.seen.iter().any(|(dir, digest)| reviewed(&program, dir, &job.name).is_none_or(|(now, _)| now != *digest)) {
        return read_all(Saved::Changed, value);
    }
    let mut written: Vec<(&String, &Vec<String>)> = Vec::new();
    for (dir, lines) in &job.joins {
        if let Err(why) = list_in_project(&program, dir, &job.name, lines) {
            return read_all(Saved::Refused(why), value);
        }
        written.push((dir, lines));
    }
    for (dir, lines) in &job.edits {
        if let Err(why) = relist_in_project(&program, dir, &job.name, lines) {
            return read_all(Saved::Refused(why), value);
        }
        written.push((dir, lines));
    }
    // The value is saved against the files as this job wrote them, and nothing else.
    for (dir, lines) in written {
        match reviewed(&program, dir, &job.name) {
            Some((digest, now)) if now == *lines => {
                digests.retain(|(d, _)| d != dir);
                digests.push((dir.clone(), digest));
            }
            _ => return read_all(Saved::Changed, value),
        }
    }
    let digest = |dir: &String| digests.iter().find(|(d, _)| d == dir).map(|(_, digest)| digest.clone()).unwrap_or_default();
    let mut saved = Saved::Done { replaced: false };
    if let (true, Some(first)) = (job.store, job.targets.first()) {
        let also: Vec<(String, String)> = job.targets[1..].iter().map(|dir| (dir.clone(), digest(dir))).collect();
        let leave: Vec<(String, String)> = job.leave.iter().map(|dir| (dir.clone(), digest(dir))).collect();
        saved = save(&program, first, &job.name, &digest(first), &job.hosts, &also, &leave, value.as_ref());
    }
    // A project the person unticked no longer lists the secret.
    if matches!(saved, Saved::Done { .. }) {
        for dir in &job.leave {
            if let Err(why) = unlist_in_project(&program, dir, &job.name) {
                saved = Saved::Refused(why);
                break;
            }
        }
    }
    read_all(saved, value)
}

/// Runs a coop command that takes no value, in the project's folder: whether it succeeded.
fn coop(program: &Path, dir: &str, args: &[&str]) -> bool {
    use std::os::unix::process::CommandExt;
    let mut command = Command::new(program);
    command.args(args).current_dir(dir).env("PATH", live::child_path()).env("NO_COLOR", "1").stdin(Stdio::null()).stdout(Stdio::null()).stderr(Stdio::null());
    // A session of its own, so no terminal: coop refuses these to anyone who could type them.
    // SAFETY: only setsid runs between fork and exec, and it is async-signal-safe.
    unsafe {
        command.pre_exec(|| {
            libc::setsid();
            Ok(())
        });
    }
    command.status().is_ok_and(|s| s.success())
}

/// One row of the page: one saved value of a name with the projects that use it, or the projects
/// that list the name and have no value yet.
struct Named<'a> {
    name: &'a str,
    /// The projects on this value, or the ones with none.
    listed: Vec<(&'a Project, &'a SecretEntry)>,
    /// The other projects that list the name: each is on another value, or on none.
    others: Vec<(&'a Project, &'a SecretEntry)>,
    /// Folders that use this value and are no project of the app.
    shares: Vec<String>,
    /// An agent's open request for it, from any of the projects.
    ask: Option<&'a SecretAsk>,
}

impl<'a> Named<'a> {
    /// The entry that still needs the most from the person: the row says its state.
    fn worst(&self) -> &'a SecretEntry {
        let rank = |e: &SecretEntry| match (e.saved, e.covered, e.approved) {
            (false, _, _) if e.optional => 1,
            (false, _, _) => 4,
            (true, false, _) => 3,
            (true, true, false) => 2,
            (true, true, true) => 0,
        };
        self.listed.iter().map(|(_, e)| *e).max_by_key(|e| rank(e)).expect("a row has a project")
    }

    fn saved(&self) -> Option<&'a SecretEntry> {
        self.listed.iter().map(|(_, e)| *e).find(|e| e.saved)
    }

    fn has(&self, project: &str) -> bool {
        self.listed.iter().any(|(p, _)| p.name == project)
    }
}

/// Every value of every secret the projects list, by name; a name's saved values come before its
/// projects with none. `only` keeps the rows a project is in.
/// How long a deleted secret's row stays hidden while coop's reading still has it.
const DELETE_HIDES: std::time::Duration = std::time::Duration::from_secs(20);

fn named<'a>(w: &'a World, only: Option<&str>) -> Vec<Named<'a>> {
    let mut names: Vec<(&'a str, Vec<(&'a Project, &'a SecretEntry)>, Option<&'a SecretAsk>)> = Vec::new();
    for project in &w.projects {
        let Some(secrets) = project.secrets.as_ref() else { continue };
        for entry in &secrets.entries {
            let ask = secrets.asks.iter().find(|a| a.name == entry.name);
            match names.iter_mut().find(|(name, _, _)| *name == entry.name) {
                Some((_, listed, asked)) => {
                    listed.push((project, entry));
                    *asked = asked.or(ask);
                }
                None => names.push((&entry.name, vec![(project, entry)], ask)),
            }
        }
    }
    names.sort_by(|a, b| a.0.cmp(b.0));
    let mut all: Vec<Named<'a>> = Vec::new();
    for (name, listed, ask) in names {
        // Two projects are on one value when coop names either as sharing with the other.
        let mut groups: Vec<Vec<usize>> = Vec::new();
        let mut loose: Vec<usize> = Vec::new();
        for (i, (project, entry)) in listed.iter().enumerate() {
            if !entry.saved {
                loose.push(i);
                continue;
            }
            let same = |&j: &usize| listed[j].1.shares.contains(&project.path) || entry.shares.contains(&listed[j].0.path);
            match groups.iter_mut().find(|g| g.iter().any(same)) {
                Some(group) => group.push(i),
                None => groups.push(vec![i]),
            }
        }
        groups.extend((!loose.is_empty()).then_some(loose));
        for group in groups {
            let members: Vec<(&Project, &SecretEntry)> = group.iter().map(|&i| listed[i]).collect();
            let others = listed.iter().enumerate().filter(|(i, _)| !group.contains(i)).map(|(_, l)| *l).collect();
            let mut shares: Vec<String> = Vec::new();
            for folder in members.iter().flat_map(|(_, e)| e.shares.iter()) {
                if !listed.iter().any(|(p, _)| p.path == *folder) && !shares.contains(folder) {
                    shares.push(folder.clone());
                }
            }
            all.push(Named { name, listed: members, others, shares, ask });
        }
    }
    all.retain(|n| only.is_none_or(|project| n.has(project)));
    all
}

fn files(n: usize) -> String {
    if n == 1 { "1 project’s file".to_string() } else { format!("{n} projects’ files") }
}

/// A secret's state in two words, and its colour.
fn state(entry: &SecretEntry) -> (&'static str, gpui::Hsla) {
    match (entry.saved, entry.covered, entry.approved) {
        (false, _, _) if entry.optional => ("No value (optional)", theme::muted()),
        (false, _, _) => ("Needs a value", theme::attention()),
        (true, false, _) => ("Saved for other sites", theme::attention()),
        (true, true, false) => ("Waits for approval", theme::attention()),
        (true, true, true) => ("Ready", theme::success()),
    }
}

/// Every host the form offers: what the projects' lines need, then what the value is saved for now.
fn offered<'a>(entries: &[&'a SecretEntry]) -> Vec<&'a String> {
    let mut hosts: Vec<&String> = Vec::new();
    for host in entries.iter().flat_map(|e| e.hosts.iter()).chain(entries.iter().flat_map(|e| e.saved_hosts.iter())) {
        if !hosts.contains(&host) {
            hosts.push(host);
        }
    }
    hosts
}

/// How runs on this Mac used a secret, in a few words.
fn used(entry: &SecretEntry) -> String {
    let uses = |n: u64| if n == 1 { "1 use".to_string() } else { format!("{} uses", crate::model::fmt_count(n)) };
    let mut text = match (entry.uses, entry.last_use) {
        (0, _) => "never used".to_string(),
        (n, Some(at)) => format!("{} · {}", uses(n), crate::model::fmt_ago(at)),
        (n, None) => uses(n),
    };
    if entry.refused > 0 {
        text.push_str(&format!(" · {} refused", crate::model::fmt_count(entry.refused)));
    }
    text
}

/// What is wrong with a secret's name as typed, when something is. coop decides; this only says the
/// common faults at once.
/// What the Name field says when the chosen project already lists the name.
const NAME_TAKEN: &str = "This project already lists a secret by this name.";

/// Whether a project's file already lists a secret by this name.
fn listed_in(w: &World, project: &str, name: &str) -> bool {
    let name = name.trim();
    !name.is_empty() && w.project(project).and_then(|p| p.secrets.as_ref()).is_some_and(|s| s.entries.iter().any(|e| e.name == name))
}

pub fn name_fault(name: &str) -> Option<&'static str> {
    let name = name.trim();
    if name.is_empty() {
        None
    } else if name.starts_with("COOP_") {
        Some("Names that start with COOP_ are co:op’s own.")
    } else if name.chars().next().is_some_and(|c| c.is_ascii_digit()) || !name.chars().all(|c| c.is_ascii_uppercase() || c.is_ascii_digit() || c == '_') {
        Some("Use capital letters, digits and _, such as GH_TOKEN.")
    } else {
        None
    }
}

/// What is wrong with a request's URL as typed, when something is. The rules are the ones coop's
/// parser has for a line of box.secrets; coop still decides.
pub fn url_fault(url: &str) -> Option<&'static str> {
    let url = url.trim();
    if url.is_empty() {
        return None;
    }
    let Some(rest) = url.strip_prefix("https://") else { return Some("Start the URL with https://") };
    if url.contains(char::is_whitespace) {
        return Some("A URL has no spaces.");
    }
    let (host, path) = rest.find('/').map_or((rest, None), |i| (&rest[..i], Some(&rest[i..])));
    let site = host.split(['?', '#']).next().unwrap_or("");
    if site.is_empty() || !site.contains('.') {
        return Some("Name the site after https://, such as https://api.github.com/**");
    }
    if host.contains([':', '@', '[', ']']) {
        return Some("Leave out the port and the user name. Requests go to port 443.");
    }
    let Some(path) = path else { return Some("Add a path after the site, such as /** for every path.") };
    if path.contains(['?', '#']) {
        return Some("Leave out the ? and # parts. A request matches every query.");
    }
    if path == "/" {
        return None;
    }
    if path.ends_with('/') {
        return Some("Leave out the last /.");
    }
    for segment in path[1..].split('/') {
        match segment {
            "" => return Some("The path has an empty segment (//)."),
            "." | ".." => return Some("The path cannot hold a . or .. segment."),
            "*" | "**" => {}
            _ if segment.contains('*') => return Some("* and ** stand for whole segments, such as /repos/*/issues."),
            _ if segment.chars().any(|c| c <= ' ' || c == '%' || c == '\\' || !c.is_ascii()) => return Some("The path cannot hold %, \\ or a character outside ASCII."),
            _ => {}
        }
    }
    None
}

/// The small line under a field that cannot be used as typed.
fn fault_line(text: &'static str) -> Div {
    div().type_sm().text_color(theme::danger()).child(text)
}

fn label(text: &'static str) -> Div {
    div().type_sm().font_weight(FontWeight::MEDIUM).text_color(theme::muted()).child(text)
}

fn code(text: impl Into<gpui::SharedString>) -> Div {
    mono(text).type_base().text_color(theme::text())
}

/// The widths of the table's columns after the first, which takes the room left.
const COL_SITES: f32 = 180.;
const COL_USERS: f32 = 220.;
/// The same column beside an open side panel, where the name needs the room.
const COL_USERS_BESIDE: f32 = 200.;
const COL_USE: f32 = 190.;
const COL_ACTIONS: f32 = 128.;

/// How much a row still needs from the person: the rows that need the most come first.
fn need(entry: &SecretEntry) -> u8 {
    match (entry.saved, entry.covered, entry.approved) {
        (false, _, _) if entry.optional => 0,
        (false, _, _) => 3,
        (true, false, _) => 2,
        (true, true, false) => 1,
        (true, true, true) => 0,
    }
}

/// Whether a row matches the filter: its name, a site or a project, in any letter case.
fn matches(n: &Named, query: &str) -> bool {
    let has = |text: &str| text.to_lowercase().contains(query);
    query.is_empty()
        || has(n.name)
        || n.listed.iter().any(|(p, e)| has(&p.name) || e.hosts.iter().chain(e.saved_hosts.iter()).any(|h| has(h)))
        || n.shares.iter().any(|path| has(path))
}

/// The Secrets page: one table with a row per saved value, the rows that need the person first.
/// A selected project keeps the rows it is in, and the filter the rows it matches.
pub fn render(shell: &Shell, w: &World, window: &gpui::Window, cx: &mut Context<Shell>) -> impl IntoElement {
    let only = shell.scope.project.as_deref();
    let query = shell.secret_search.read(cx).content.trim().to_lowercase();
    let mut all = named(w, only);
    // A deleted row goes at the press, not when coop's next reading arrives.
    all.retain(|n| !shell.secret_deleting.iter().any(|(name, project, at)| at.elapsed() < DELETE_HIDES && *name == n.name && n.has(project)));
    let total = all.len();
    all.retain(|n| matches(n, &query));
    // Stable: within a group the rows stay by name.
    all.sort_by_key(|n| std::cmp::Reverse(n.ask.is_some() as u8 + need(n.worst())));
    let waiting = all.iter().filter(|n| n.ask.is_some() || need(n.worst()) > 0).count();
    let beside = super::network::has_side_panel(shell, w) && super::network::panel_fits(window);
    let at = only.unwrap_or("").to_string();
    let head = panel_head(
        "Secrets",
        div()
            .flex()
            .items_center()
            .gap(px(theme::SPACE_12))
            .when(total > 4 || !query.is_empty(), |d| d.child(div().w(px(260.)).child(search_field("secret-search-clear", &shell.secret_search, cx))))
            .when(shell.secret_add.is_none(), |d| {
                d.child(
                    ButtonSize::SMALL
                        .button("secret-add", "Add", false)
                        .tipped("Lists a new secret in a project’s .agent/project.yaml. You type its value and approve the change after.")
                        .on_click(cx.listener(move |this, _, window, cx| this.open_secret_add(&at, window, cx))),
                )
            }),
    );
    let column = |text: &'static str, width: f32| section_label(text, None).flex_none().w(px(width));
    let columns = div()
        .px(px(theme::SPACE_16))
        .pb(px(theme::SPACE_6))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_16))
        .child(section_label("Secret", None).flex_1().min_w_0())
        .when(!beside, |d| d.child(column("Sent to", COL_SITES)))
        .child(column("Used by", if beside { COL_USERS_BESIDE } else { COL_USERS }))
        .when(!beside, |d| d.child(column("Use", COL_USE)))
        .child(div().flex_none().w(px(COL_ACTIONS)));
    let group = |title: &'static str, count: usize, color: gpui::Hsla| {
        div()
            .px(px(theme::SPACE_16))
            .h(px(28.))
            .flex()
            .items_center()
            .gap(px(theme::SPACE_8))
            .border_t_1()
            .border_color(theme::rule())
            .bg(theme::wash_hover())
            .child(div().type_sm().font_weight(FontWeight::SEMIBOLD).text_color(color).child(title))
            .child(div().type_sm().text_color(theme::muted()).child(count.to_string()))
    };
    let mut rows: Vec<gpui::AnyElement> = Vec::new();
    // The two groups are named only when both have rows: one group alone needs no heading.
    let split = waiting > 0 && waiting < all.len();
    for (i, n) in all.iter().enumerate() {
        if split && i == 0 {
            rows.push(group("Needs you", waiting, theme::attention()).into_any_element());
        }
        if split && i == waiting {
            rows.push(group("Ready", all.len() - waiting, theme::muted()).into_any_element());
        }
        rows.push(row(shell, n, i, beside, cx).into_any_element());
    }
    // With no secret and no filter the page is its introduction alone, without the table's frame.
    let blank = all.is_empty() && query.is_empty();
    let none = all.is_empty().then(|| {
        if !query.is_empty() {
            return div().px(px(theme::SPACE_16)).py(px(theme::SPACE_12)).type_base().text_color(theme::muted()).child("No secret matches the filter.");
        }
        let title = match only {
            Some(project) => format!("{project} has no secrets yet"),
            None => "No secrets yet".to_string(),
        };
        let at = only.unwrap_or("").to_string();
        div()
            .w_full()
            .pt(px(96.))
            .pb(px(theme::SPACE_32))
            .flex()
            .flex_col()
            .items_center()
            .text_align(gpui::TextAlign::Center)
            .child(div().type_xl().font_weight(FontWeight::SEMIBOLD).text_color(theme::text()).child(title))
            .child(
                div()
                    .mt(px(theme::SPACE_12))
                    .max_w(px(460.))
                    .type_md()
                    .text_color(theme::muted())
                    .child("Agents need API keys, and with co:op they never hold one. The sandbox sends a placeholder, and co:op swaps in the real value on the requests you approved."),
            )
            .child(how_it_works().mt(px(theme::SPACE_32)))
            .when(shell.secret_add.is_none(), |d| {
                d.child(div().mt(px(theme::SPACE_32)).child(ButtonSize::REGULAR.button("secret-add-first", "Add a secret", true).on_click(cx.listener(move |this, _, window, cx| this.open_secret_add(&at, window, cx)))))
            })
    });
    let usage = usage_panel(&all, shell, window, cx);
    div()
        .id("secrets")
        .flex_1()
        .min_h_0()
        .overflow_y_scroll()
        .px(px(theme::SPACE_28))
        .pb(px(theme::SPACE_28))
        .when(beside, |d| d.pr(px(crate::ui::PANEL_WIDTH + 28.)))
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_16))
        .children(usage)
        .child(if blank { div().flex_none().children(none) } else { panel().flex_none().flex().flex_col().overflow_hidden().child(head).when(!all.is_empty(), |d| d.child(columns)).children(rows).children(none) })
        .scrolled(&shell.scroll("secrets"))
}

/// The path of a secret in three steps, for the page with none yet: what the sandbox holds, what
/// co:op does on the way out, and what the site receives.
fn how_it_works() -> Div {
    // One line of three stops: the label over what the request holds there, and a caption under it.
    let stop = |label: &'static str, holds: gpui::AnyElement, says: &'static str| {
        div()
            .flex_none()
            .w(px(188.))
            .flex()
            .flex_col()
            .items_center()
            .child(div().type_xs().font_weight(FontWeight::MEDIUM).text_color(theme::muted()).whitespace_nowrap().child(label.to_uppercase()))
            .child(div().mt(px(theme::SPACE_12)).h(px(32.)).flex().items_center().child(holds))
            .child(div().mt(px(theme::SPACE_12)).type_sm().text_color(theme::muted()).whitespace_nowrap().child(says))
    };
    let held = |text: &'static str, color: gpui::Hsla| {
        div().h(px(30.)).px(px(theme::SPACE_12)).flex().items_center().rounded(px(theme::RADIUS_6)).bg(theme::fill_control()).border_1().border_color(theme::rule()).child(mono(text).text_color(color)).into_any_element()
    };
    let swap = div().size(px(30.)).flex().items_center().justify_center().rounded_full().border_1().border_color(theme::ring()).child(icon(Glyph::SignIn, theme::ICON_SM, theme::amber())).into_any_element();
    // The lines join the three middles: the label above and the caption below are the same height on each stop.
    // One request and its answer, every seven seconds: a grey dot (the placeholder) to co:op, an
    // amber one (the real value) on to the site, and the answer back in green. Held still under
    // Reduce Motion and in a picture.
    const LINE: f32 = 72.;
    const DOT: f32 = 5.;
    let at = if crate::charts::still() { None } else { Some((crate::model::now() % 7.) as f32) };
    // The frame loop has no later wake, so the rest between two requests keeps the frames coming too.
    if at.is_some() {
        crate::charts::mark_moved();
    }
    // Each leg takes one second: out over the first line, out over the second, back over each.
    let dot = |second: bool| -> Option<(f32, gpui::Hsla)> {
        let t = at?;
        let ease = |x: f32| x * x * (3. - 2. * x);
        match (second, t) {
            (false, t) if t < 1. => Some((ease(t), theme::muted())),
            (true, t) if (1.1..2.1).contains(&t) => Some((ease(t - 1.1), theme::amber())),
            (true, t) if (2.2..3.2).contains(&t) => Some((1. - ease(t - 2.2), theme::success())),
            (false, t) if (3.2..4.2).contains(&t) => Some((1. - ease(t - 3.2), theme::success())),
            _ => None,
        }
    };
    let line = |second: bool| {
        div().flex_none().relative().w(px(LINE)).h(px(1.)).bg(theme::rule()).when_some(dot(second), |d, (x, color)| {
            d.child(div().absolute().top(px(-DOT / 2. + 0.5)).left(px(x * (LINE - DOT))).size(px(DOT)).rounded_full().bg(color))
        })
    };
    div()
        .flex()
        .items_center()
        .justify_center()
        .child(stop("Sandbox", held("Bearer placeholder", theme::muted()), "all the agent ever holds"))
        .child(line(false))
        .child(stop("co:op", swap, "swaps the value in"))
        .child(line(true))
        .child(stop("Site", held("Bearer ghp_••••••", theme::text()), "only the sites you chose"))
}

/// How runs on this Mac used each secret, one bar per name: the requests that carried it and the
/// ones co:op refused, on one scale. Nothing when no run used or was refused a secret yet.
fn usage_panel(all: &[Named], shell: &Shell, window: &gpui::Window, cx: &mut Context<Shell>) -> Option<Div> {
    const HOURS: u64 = 24;
    const PLOT: f32 = 56.;
    // A bar is a thin stroke in its hour's column, not the column's whole width.
    const BAR: f32 = 6.;
    // Usage is counted per name, so two values of a name are one series.
    let mut names: Vec<(&str, &SecretEntry)> = Vec::new();
    for n in all {
        let Some(saved) = n.saved() else { continue };
        if saved.uses + saved.refused > 0 && !names.iter().any(|(name, _)| *name == n.name) {
            names.push((n.name, saved));
        }
    }
    if names.is_empty() {
        return None;
    }
    names.sort_by_key(|(name, e)| (std::cmp::Reverse(e.uses + e.refused), *name));
    let colors = [theme::success(), theme::cyan(), theme::ansi_magenta(), theme::amber(), theme::ansi_blue(), theme::working()];
    let color = |i: usize| colors[i % colors.len()];
    let hour_of = |at: std::time::SystemTime| at.duration_since(std::time::UNIX_EPOCH).map(|d| d.as_secs() / 3600).unwrap_or(0);
    let now = hour_of(std::time::SystemTime::now());
    // One column an hour, oldest first: each name's sent count, and what was refused in all.
    let columns: Vec<(Vec<u64>, u64)> = (0..HOURS)
        .map(|i| {
            let hour = now + 1 + i - HOURS;
            let at = |e: &SecretEntry, refused: bool| e.hours.iter().filter(|(t, _, _)| hour_of(*t) == hour).map(|(_, uses, no)| if refused { *no } else { *uses }).sum::<u64>();
            (names.iter().map(|(_, e)| at(e, false)).collect(), names.iter().map(|(_, e)| at(e, true)).sum())
        })
        .collect();
    let most = columns.iter().map(|(sent, refused)| sent.iter().sum::<u64>() + refused).max().unwrap_or(0).max(1) as f32;
    let refused_any = names.iter().any(|(_, e)| e.refused > 0);
    let key = |color: gpui::Hsla, text: String| {
        div().flex().items_center().gap(px(theme::SPACE_6)).type_sm().text_color(theme::muted()).child(div().size(px(6.)).rounded_full().bg(color)).child(text)
    };
    let legend = div()
        .flex()
        .flex_wrap()
        .justify_end()
        .items_center()
        .gap_x(px(theme::SPACE_12))
        // Only the names with a bar in the window, the most used first. The numbers are on the bars.
        .children(names.iter().enumerate().filter(|(i, _)| columns.iter().any(|(sent, _)| sent[*i] > 0)).take(4).map(|(i, (name, _))| key(color(i), name.to_string())))
        .when(refused_any, |d| d.child(key(theme::danger(), "Refused".to_string())));
    let head = panel_head("Use in the last 24 hours", legend);
    // The plot is one Tab stop: Left and Right go from hour to hour and show the hour's card.
    let filled: Vec<usize> = columns.iter().enumerate().filter(|(_, (sent, refused))| refused + sent.iter().sum::<u64>() > 0).map(|(i, _)| i).collect();
    let (plot, keyed) = shell.bars_stop(div().id("secret-use-plot"), "secret-use-plot", filled, window, cx);
    let bars = columns.into_iter().enumerate().map(|(i, (sent, refused))| {
        let part = |n: u64| px((n as f32 / most * PLOT).max(2.));
        let ago = HOURS as usize - 1 - i;
        let mut says = if ago == 0 { "This hour".to_string() } else { format!("{ago}h ago") };
        for (k, n) in sent.iter().enumerate().filter(|(_, n)| **n > 0) {
            says.push_str(&format!("\n{} {} sent", names[k].0, crate::model::fmt_count(*n)));
        }
        if refused > 0 {
            says.push_str(&format!("\n{} refused", crate::model::fmt_count(refused)));
        }
        let any = refused + sent.iter().sum::<u64>() > 0;
        div()
            .id(("secret-use-hour", i))
            .flex_1()
            .min_w_0()
            .h_full()
            .flex()
            .flex_col()
            .items_center()
            .justify_end()
            .gap(px(1.))
            .when(refused > 0, |d| d.child(div().w(px(BAR)).h(part(refused)).rounded(px(theme::RADIUS_2)).bg(theme::danger())))
            // Drawn top down: the first name sits on the baseline. An hour with no use draws
            // nothing: the baseline under the plot is the zero.
            .children(sent.iter().enumerate().rev().filter(|(_, n)| **n > 0).map(|(k, n)| div().w(px(BAR)).h(part(*n)).rounded(px(theme::RADIUS_2)).bg(color(k))))
            .relative()
            .when(keyed == Some(i), |d| d.child(crate::controls::bar_card(says.clone())))
            .when(any, |d| d.tipped(says))
    });
    let tick = |text: &'static str| div().type_xs().text_color(theme::faint()).child(text);
    Some(
        panel()
            .flex_none()
            .flex()
            .flex_col()
            .child(head)
            .child(plot.mx(px(theme::SPACE_16)).h(px(PLOT)).flex().items_end().border_b_1().border_color(theme::rule()).children(bars))
            .child(div().px(px(theme::SPACE_16)).pt(px(theme::SPACE_6)).pb(px(theme::SPACE_12)).flex().justify_between().child(tick("24h ago")).child(tick("12h ago")).child(tick("now"))),
    )
}

/// One value in the table: its name and state, where it may go, the projects that use it, how
/// runs used it, and its actions. A press anywhere on the row opens it.
fn row(shell: &Shell, n: &Named, i: usize, beside: bool, cx: &mut Context<Shell>) -> gpui::Stateful<Div> {
    let entry = n.worst();
    let (words, color) = state(entry);
    let saved = n.saved();
    let ready = need(entry) == 0 && saved.is_some();
    // The form opens from the selected project when it lists the secret, else from the first.
    let from = n.listed.iter().map(|(p, _)| &p.name).find(|p| shell.scope.project.as_ref() == Some(*p)).unwrap_or(&n.listed[0].0.name).clone();
    let opens = |from: String, name: String| move |this: &mut Shell, cx: &mut Context<Shell>| this.open_secret(&from, &name, cx);
    let open_row = opens(from.clone(), n.name.to_string());
    let open_button = opens(from, n.name.to_string());
    // The project whose access request holds a saved value back: the row names it and opens it.
    let waiting: Option<String> = n.listed.iter().find(|(_, e)| e.saved && e.covered && !e.approved).map(|(p, _)| p.name.clone());
    let waits = n.listed.iter().filter(|(_, e)| e.saved && e.covered && !e.approved).count();
    let reviewing = shell.approval_here && shell.approval.is_some() && shell.approval == waiting;
    let review = waiting.clone().filter(|_| saved.is_some() && entry.covered && !reviewing).map(|project| {
        ButtonSize::SMALL.button(("secret-review", i), "Review", true).tipped(format!("Opens {project}’s access request. The secret works there once you approve it.")).on_click(cx.listener(move |this, _, _, cx| {
            cx.stop_propagation();
            this.open_approval_here(&project, cx);
        }))
    });
    // A press on the row opens it, so a row has a button only for what it still needs.
    let actions = div().children(review).children((saved.is_none() && !entry.optional).then(|| {
        ButtonSize::SMALL.button(("secret-open", i), "Add the value", true).tipped("Opens the form where you type the value. No agent sees it.").on_click(cx.listener(move |this, _, _, cx| {
            cx.stop_propagation();
            open_button(this, cx);
        }))
    }));
    // Where the value may go: the sites it is saved for, or the ones the projects ask for.
    let hosts: Vec<String> = match saved {
        Some(saved) => saved.saved_hosts.clone(),
        None => offered(&n.listed.iter().map(|(_, e)| *e).collect::<Vec<_>>()).into_iter().cloned().collect(),
    };
    let sites = match hosts.len() {
        0 => String::new(),
        1 | 2 => hosts.join(", "),
        more => format!("{}, {} +{}", hosts[0], hosts[1], more - 2),
    };
    // The projects that use it: the ones in the app by name, then the rest by their folder.
    let mut users: Vec<String> = n.listed.iter().map(|(p, _)| p.name.clone()).collect();
    users.extend(n.shares.iter().map(|path| Path::new(path).file_name().map_or(path.clone(), |f| f.to_string_lossy().into_owned())));
    let more = users.len().saturating_sub(2);
    let all_users = users.join("\n");
    let use_words = saved.map(used).unwrap_or_default();
    // The second line says what the row still needs, in its colour, and then an agent's own words.
    let why = (!ready).then(|| match (saved, entry.optional, &waiting) {
        (None, true, _) => "Optional. A box starts without it.".to_string(),
        (None, false, _) => "A box that needs it cannot start.".to_string(),
        (Some(_), _, _) if !entry.covered => "A request line names a site the value is not saved for.".to_string(),
        (Some(_), _, Some(project)) if waits > 1 => format!("Saved. {project} and {} more wait for your approval.", waits - 1),
        (Some(_), _, Some(project)) => format!("Saved. Works in {project} once you approve it."),
        (Some(_), _, None) => "Saved. Works once you approve the project’s access.".to_string(),
    });
    action(("secret-row", i))
        .px(px(theme::SPACE_16))
        .py(px(theme::SPACE_8))
        .min_h(px(44.))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_16))
        .border_t_1()
        .border_color(theme::rule())
        .hover(|s| s.bg(theme::wash_hover()))
        .on_click(cx.listener(move |this, _, _, cx| open_row(this, cx)))
        .child(
            div()
                .flex_1()
                .min_w_0()
                .flex()
                .flex_col()
                .gap(px(theme::SPACE_2))
                .child(
                    div()
                        .flex()
                        .items_center()
                        .gap(px(theme::SPACE_8))
                        .child(div().flex_none().size(px(6.)).rounded_full().bg(color))
                        .child(div().flex_shrink_0().max_w(gpui::relative(0.7)).truncate().font_family(theme::MONO).type_md().text_color(theme::text()).child(n.name.to_string()))
                        .when(!ready, |d| d.child(chip_sized(PillSize::Regular, color).min_w_0().child(div().truncate().child(words)))),
                )
                .when_some(why, |d, why| d.child(div().pl(px(theme::SPACE_16 - theme::SPACE_2)).type_sm().text_color(theme::muted()).truncate().child(why)))
                // The agent's own words, as a plain line under coop's facts.
                .when_some(n.ask, |d, ask| {
                    d.child(
                        div()
                            .pl(px(theme::SPACE_16 - theme::SPACE_2))
                            .flex()
                            .items_center()
                            .gap(px(theme::SPACE_6))
                            .child(icon(Glyph::Agent, theme::ICON_XS, theme::attention()))
                            .child(div().min_w_0().type_sm().text_color(theme::body()).truncate().child(format!("An agent asks: {}", ask.reason))),
                    )
                }),
        )
        .when(!beside, |d| {
            d.child(
                div()
                    .id(("secret-sites", i))
                    .flex_none()
                    .w(px(COL_SITES))
                    .truncate()
                    .type_base()
                    .text_color(if saved.is_some() { theme::body() } else { theme::muted() })
                    .child(sites)
                    .tipped(&format!("{}:\n{}", if saved.is_some() { "The value is sent only to" } else { "The projects ask to send it to" }, hosts.join("\n"))),
            )
        })
        .child(
            div()
                .id(("secret-users", i))
                .flex_none()
                .w(px(if beside { COL_USERS_BESIDE } else { COL_USERS }))
                .flex()
                .items_center()
                .gap(px(theme::SPACE_4))
                .overflow_hidden()
                .children(users.iter().take(2).map(|user| tag_sized(PillSize::Regular).max_w(px(if beside { 104. } else { 180. })).child(div().truncate().child(user.clone()))))
                .when(more > 0, |d| d.child(div().flex_none().type_sm().text_color(theme::muted()).child(format!("+{more}"))))
                .tipped(&format!("{}:\n{all_users}", if saved.is_some() { "Projects that use this value" } else { "Projects that list it and have no value" })),
        )
        .when(!beside, |d| d.child(div().flex_none().w(px(COL_USE)).truncate().type_base().text_color(theme::muted()).child(use_words)))
        .child(actions.flex_none().w(px(COL_ACTIONS)).flex().items_center().justify_end().gap(px(theme::SPACE_8)))
}

/// The form beside the Network page that lists a new secret in the project: its name and one row
/// per request it may be sent with.
pub fn add_panel(shell: &Shell, w: &World, cx: &mut Context<Shell>) -> Option<Div> {
    let add = shell.secret_add.as_ref()?;
    let choosing = shell.run_menu == Some(PROJECT_MENU);
    let project = div()
        .relative()
        .flex()
        .child(
            ButtonSize::REGULAR
                .chevron()
                .button("secret-project", if add.project.is_empty() { "Choose a project".to_string() } else { add.project.clone() }, false)
                .when(choosing, |d| d.bg(theme::wash_control_hover()))
                .tipped("The project whose .agent/project.yaml gets the entry. Add it to another project later the same way.")
                .on_click(cx.listener(|this, _, _, cx| {
                    this.run_menu = if this.run_menu == Some(PROJECT_MENU) { None } else { Some(PROJECT_MENU) };
                    cx.notify();
                })),
        )
        .when(choosing, |d| {
            let mut card = menu_card("menu-secret-project", 260., cx).top(gpui::relative(1.)).left_0().below_gap(4.);
            // One more project for a known secret: only the projects that do not list it yet.
            let known = shell.secret_name.read(cx).text();
            let lists = |p: &Project| p.secrets.as_ref().is_some_and(|s| s.entries.iter().any(|e| e.name == known));
            for (n, project) in w.projects.iter().enumerate().filter(|(_, p)| !lists(p)) {
                let name = project.name.clone();
                card = card.child(menu_row(("secret-project-choice", n), None, project.name.clone(), None, project.name == add.project).on_click(cx.listener(move |this, _, _, cx| {
                    if let Some(add) = this.secret_add.as_mut() {
                        add.project = name.clone();
                    }
                    this.run_menu = None;
                    cx.notify();
                })));
            }
            d.child(gpui::deferred(card))
        });
    let no_project = add.tried && add.project.is_empty();
    let close = icon_button("close-secret-add", Glyph::Close, "Closes the form. Nothing is added.").on_click(cx.listener(|this, _, _, cx| this.close_secret_add(cx)));
    let part = |title: &'static str, body: Div| div().flex().flex_col().gap(px(theme::SPACE_6)).child(label(title)).child(body);
    let menu_open = shell.run_menu == Some(METHOD_MENU);
    let rows = div().flex().flex_col().gap(px(theme::SPACE_8)).children(add.rows.iter().enumerate().map(|(i, (method, url))| {
        let open = menu_open && add.picking == i;
        let pick = div()
            .relative()
            .flex_none()
            .child(
                ButtonSize::REGULAR
                    .chevron()
                    .button(("secret-method", i), *method, false)
                    .w(px(104.))
                    .when(open, |d| d.bg(theme::wash_control_hover()))
                    .tipped("The method this request uses. GET also covers HEAD, and ANY covers every method.")
                    .on_click(cx.listener(move |this, _, _, cx| {
                        let open = this.run_menu == Some(METHOD_MENU) && this.secret_add.as_ref().is_some_and(|a| a.picking == i);
                        if let Some(add) = this.secret_add.as_mut() {
                            add.picking = i;
                        }
                        this.run_menu = if open { None } else { Some(METHOD_MENU) };
                        cx.notify();
                    })),
            )
            .when(open, |d| {
                let mut card = menu_card("menu-secret-method", 140., cx).top(gpui::relative(1.)).left_0().below_gap(4.);
                for (n, name) in METHODS.into_iter().enumerate() {
                    card = card.child(menu_row(("secret-method-choice", n), None, name.to_string(), None, name == *method).on_click(cx.listener(move |this, _, _, cx| {
                        if let Some(row) = this.secret_add.as_mut().and_then(|a| a.rows.get_mut(i)) {
                            row.0 = name;
                        }
                        this.run_menu = None;
                        cx.notify();
                    })));
                }
                d.child(gpui::deferred(card))
            });
        let drop = (i + 1 < add.rows.len()).then(|| {
            icon_button(("secret-row-drop", i), Glyph::Close, "Takes this request off the list.").on_click(cx.listener(move |this, _, _, cx| {
                if let Some(add) = this.secret_add.as_mut().filter(|a| a.rows.len() > 1 && i < a.rows.len()) {
                    add.rows.remove(i);
                }
                this.run_menu = None;
                cx.notify();
            }))
        });
        let fault = url_fault(&url.read(cx).text());
        div()
            .flex()
            .flex_col()
            .gap(px(theme::SPACE_4))
            .child(div().flex().items_center().gap(px(theme::SPACE_8)).child(pick).child(div().flex_1().min_w_0().child(url.clone())).child(match drop {
                    Some(drop) => drop.into_any_element(),
                    None => icon_button("secret-row-room", Glyph::Close, "").invisible().into_any_element(),
                }))
            .children(fault.map(fault_line))
    }));
    let name = shell.secret_name.read(cx).text();
    let name_says = name_fault(&name).or(listed_in(w, &add.project, &name).then_some(NAME_TAKEN)).or((add.tried && name.trim().is_empty()).then_some("Give the secret a name."));
    let none_typed = add.tried && add.rows.iter().all(|(_, url)| url.read(cx).text().trim().is_empty());
    let body = div()
        .id("secret-add-body")
        .flex_1()
        .min_h_0()
        .overflow_y_scroll()
        .px(px(theme::SPACE_20))
        .py(px(theme::SPACE_20))
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_16))
        .child(part("Project", project).children(no_project.then(|| fault_line("Choose the project that uses it."))))
        .child(part("Name", div().child(shell.secret_name.clone())).children(name_says.map(fault_line)))
        .children(add.focus.as_ref().map(|focus| {
            let field = value_field(ValueOf { value: &add.value, sent: add.sent, focus, empty: "Paste it now, or add it later" }, cx);
            part("Value", div().child(field)).children(short(&add.value).map(fault_line))
        }))
        .child(
            part("Requests that may carry it", rows)
                .children(none_typed.then(|| fault_line("Add at least one request URL.")))
                .child(div().type_sm().text_color(theme::muted()).child("co:op puts the value on these requests only. * stands for one path segment, ** for every path below.")),
        )
        .when_some(add.error.clone(), |d, error| d.child(notice(Tone::Warn, "Not added", error)))
        .scrolled(&shell.scroll("secret-add-body"));
    let save = match add.busy {
        true => ButtonSize::LARGE.busy("secret-add-save", "Adding…"),
        false => ButtonSize::LARGE
            .button("secret-add-save", "Add", true)
            .tipped("Writes the entry to the project’s file and saves the value on this Mac, then shows the access request for your approval.")
            .on_click(cx.listener(|this, _, _, cx| this.save_secret_add(cx))),
    };
    let foot = div()
        .flex_none()
        .px(px(theme::SPACE_20))
        .py(px(theme::SPACE_16))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        .border_t_1()
        .border_color(theme::rule())
        .child(div().flex_1())
        .child(ButtonSize::LARGE.button("secret-add-cancel", "Cancel", false).on_click(cx.listener(|this, _, _, cx| this.close_secret_add(cx))))
        .child(save);
    Some(super::network::review_frame(("New", theme::muted()), "Secret".to_string(), None, close, "Add a secret".to_string(), body, Some(foot)))
}

/// What a value field draws: the typed value of the open value form or of the form that adds a secret.
struct ValueOf<'a> {
    value: &'a SecretValue,
    /// The characters of a value a save holds now: drawn in place of the value it took.
    sent: usize,
    focus: &'a FocusHandle,
    empty: &'static str,
}

impl SecretForm {
    fn field(&self) -> ValueOf<'_> {
        ValueOf { value: &self.value, sent: self.sent, focus: &self.focus, empty: if self.saved { "Leave empty to keep the saved value" } else if self.inline.is_some() { "Paste the value. The agent never sees it" } else { "Type or paste the value" } }
    }
}

/// What is wrong with a value as typed, when something is.
fn short(value: &SecretValue) -> Option<&'static str> {
    (!value.is_empty() && value.0.len() < VALUE_MIN).then_some(VALUE_SHORT)
}

/// The field a value is typed or pasted into. It shows bullets and a count, never the value.
fn value_field(of: ValueOf, cx: &mut Context<Shell>) -> gpui::Stateful<Div> {
    let typed = if of.value.is_empty() { of.sent } else { of.value.chars() };
    let fault = short(of.value);
    div()
        .id("secret-value")
        .key_context("SecretInput")
        .track_focus(of.focus)
        .h(px(36.))
        .px(px(theme::SPACE_12))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        .rounded(px(theme::RADIUS_8))
        .bg(theme::inset())
        .border_1()
        .border_color(if fault.is_some() { theme::danger() } else { theme::border_field() })
        .when(fault.is_none(), |d| d.focus(|s| s.border_color(theme::cyan())))
        .cursor_text()
        // keys: Tab reaches the field
        .on_click(cx.listener(|this, _, window, cx| {
            let focus = this.secret_add.as_ref().and_then(|a| a.focus.clone()).or_else(|| this.secret_form.as_ref().map(|f| f.focus.clone()));
            if let Some(focus) = focus {
                window.focus(&focus, cx);
            }
            cx.notify();
        }))
        .on_key_down(cx.listener(|this, event: &KeyDownEvent, _, cx| this.secret_key(event, cx)))
        // Enter is the window's "open" key everywhere else: here it saves.
        .on_action(cx.listener(|this, _: &crate::OpenStep, _, cx| if this.secret_add.is_some() { this.save_secret_add(cx) } else { this.save_secret(cx) }))
        .child(if typed == 0 {
            div().flex_1().type_md().text_color(theme::placeholder()).child(of.empty)
        } else {
            div().flex_1().min_w_0().truncate().type_md().text_color(theme::text()).child("•".repeat(typed.min(BULLETS)))
        })
        .when(typed > 0, |d| d.child(div().flex_none().type_sm().text_color(theme::muted()).child(format!("{typed} characters"))))
}

/// A secret an agent offered in a conversation, as a card there. Every fact on it is coop's review
/// of the project file: the agent's offer gives only the name. The value is typed here, goes to
/// coop alone, and the agent is told only that one was saved.
/// Whether the card of secret `name` shows the way to the project's approval request itself: the
/// project file lists the secret and its approval waits. A card that only says "Not listed" does not.
pub fn chat_card_reviews(shell: &Shell, dir: &str, name: &str) -> bool {
    let facts = shell.offer_facts.borrow();
    let project = facts.paths.get(dir).cloned().unwrap_or_default();
    facts.projects.get(&project).is_some_and(|k| k.approval_waits && k.secrets.iter().any(|e| e.name == name))
}

pub fn chat_card(shell: &Shell, key: (usize, usize, usize), dir: &str, name: &str, uid: usize, cx: &mut Context<Shell>) -> Div {
    let facts = shell.offer_facts.borrow();
    let project = facts.paths.get(dir).cloned().unwrap_or_default();
    let known = facts.projects.get(&project);
    let entry = known.and_then(|k| k.secrets.iter().find(|e| e.name == name));
    let frame = || div().w_full().max_w(px(520.)).flex().flex_col().gap(px(theme::SPACE_8)).px(px(theme::SPACE_12)).py(px(theme::SPACE_12)).rounded(px(theme::RADIUS_8)).border_1().border_color(theme::ring()).bg(theme::inset());
    // The name and its state on one line, then every request that may carry the value: method,
    // then the address, one to a line.
    let head = |sends: &[String], note: String, words: &'static str, color: gpui::Hsla, buttons: Vec<gpui::AnyElement>| {
        // Every request is listed: one left out is one the value may go to unread. The list is
        // at most this many lines high and scrolls in place past that, so many requests, or one
        // long wrapped address, do not push the value's field and the buttons away.
        const MOST: usize = 12;
        let line = |text: &String| {
            let (method, url) = text.split_once(' ').unwrap_or(("", text.as_str()));
            div()
                .flex()
                .flex_none()
                .items_baseline()
                .gap(px(theme::SPACE_8))
                .child(crate::pieces::mono(method.to_string()).flex_none().w(px(52.)).text_color(theme::muted()))
                .child(crate::pieces::mono(url.to_string()).flex_1().text_color(theme::body()).whole())
        };
        div()
            .flex()
            .flex_col()
            .gap(px(theme::SPACE_6))
            .child(
                div()
                    .min_h(px(28.))
                    .flex()
                    .items_center()
                    .gap(px(theme::SPACE_8))
                    .child(icon(Glyph::SignIn, theme::ICON_SM, theme::muted()))
                    .child(code(name.to_string()).flex_1().min_w_0().truncate().font_weight(FontWeight::MEDIUM).text_color(theme::text()))
                    .child(div().flex_none().type_sm().text_color(color).child(words))
                    .children(buttons),
            )
            .when(!note.is_empty(), |d| d.child(div().pl(px(theme::SPACE_24)).type_sm().text_color(theme::muted()).child(note)))
            // How many there are, so a list that scrolls does not read as its first lines only.
            .when(sends.len() > 1, |d| d.child(div().pl(px(theme::SPACE_24)).type_sm().text_color(theme::muted()).child(format!("{} requests", sends.len()))))
            .when(!sends.is_empty(), |d| {
                d.child(
                    div()
                        .id(("secret-sends", uid))
                        .pl(px(theme::SPACE_24))
                        .pb(px(theme::SPACE_2))
                        .flex()
                        .flex_col()
                        .gap(px(theme::SPACE_2))
                        .max_h(px(theme::LINE_LG * (MOST as f32 + 0.5)))
                        .overflow_y_scroll()
                        .children(sends.iter().map(line)),
                )
            })
    };
    let Some(entry) = entry else {
        let why = if project.is_empty() { "co:op is still reading this project".to_string() } else { format!("not in {project}’s project file") };
        return frame().child(head(&[], why, "Not listed", theme::muted(), Vec::new()));
    };
    let sends = &entry.lines;
    let form = shell.secret_form.as_ref().filter(|f| f.inline == Some(key));
    let waits = known.is_some_and(|k| k.approval_waits);
    if waits {
        // The agent hears of the approval without a message from the person.
        shell.approval_watch.borrow_mut().insert((project.clone(), key.0));
    }
    if let Some(form) = form {
        let why_not = form.why_not(cx);
        let save = match (form.busy, why_not) {
            (true, _) => ButtonSize::SMALL.busy(("chat-secret-save", uid), "Saving…"),
            (false, Some(why)) => ButtonSize::SMALL.idle(("chat-secret-save", uid), "Save", why),
            (false, None) => ButtonSize::SMALL
                .button(("chat-secret-save", uid), "Save", true)
                .tipped("Saves the value on this Mac. The agent gets a stand-in and never the value.")
                .on_click(cx.listener(|this, _, _, cx| this.save_secret(cx))),
        };
        // One site needs no choice: the head line names it. Several are ticked one by one, and so
        // is a site the project file lists that the saved value does not go to yet.
        let choose = (entry.hosts.len() > 1 || entry.hosts.iter().any(|h| form.saved && !form.was.contains(h))).then(|| {
            div().flex().flex_wrap().gap_x(px(theme::SPACE_16)).gap_y(px(theme::SPACE_6)).children(entry.hosts.iter().enumerate().map(|(i, host)| {
                let pick = host.clone();
                checkbox_if(("chat-secret-host", uid * 64 + i), "", form.picked.contains(host), !form.busy, "Saving…").child(code(host.clone())).on_click(cx.listener(move |this, _, _, cx| {
                    if let Some(form) = this.secret_form.as_mut() {
                        match form.picked.iter().position(|h| *h == pick) {
                            Some(at) => drop(form.picked.remove(at)),
                            None => form.picked.push(pick.clone()),
                        }
                        cx.notify();
                    }
                }))
            }))
        });
        return frame()
            .child(head(sends, String::new(), "", theme::muted(), Vec::new()))
            .child(
                div()
                    .flex()
                    .items_center()
                    .gap(px(theme::SPACE_8))
                    .child(div().flex_1().min_w_0().child(value_field(form.field(), cx)))
                    .child(ButtonSize::SMALL.button(("chat-secret-cancel", uid), "Cancel", false).on_click(cx.listener(|this, _, _, cx| this.close_secret(cx))))
                    .child(save),
            )
            .children(choose)
            .when_some(form.error.clone(), |d, error| d.child(notice(Tone::Warn, "Not saved", error)));
    }
    let (project_, name_) = (project.clone(), name.to_string());
    let open = move |this: &mut Shell, window: &mut gpui::Window, cx: &mut Context<Shell>| this.open_secret_inline(key, &project_, &name_, window, cx);
    if entry.usable() {
        let (words, color) = if waits { ("Waits for approval", theme::attention()) } else { ("Saved", theme::success()) };
        let replace = ButtonSize::SMALL
            .ghost(("chat-secret-replace", uid), "Replace", false)
            .tipped("Opens a field for a new value. The agent never sees what you type.")
            .on_click(cx.listener(move |this, _, window, cx| open(this, window, cx)));
        let approve = waits.then(|| {
            ButtonSize::SMALL
                .button(("chat-secret-approve", uid), "Review", true)
                .tipped("Opens the project’s access request. The value works in a box started after you approve it.")
                .on_click(cx.listener(move |this, _, _, cx| this.open_approval(&project, cx)))
        });
        let buttons = std::iter::once(replace.into_any_element()).chain(approve.map(|b| b.into_any_element())).collect();
        return frame().child(head(sends, String::new(), words, color, buttons));
    }
    // Closed: the field's place is a button that opens the real field with the caret in it.
    let field = action(("chat-secret-open", uid))
        .h(px(36.))
        .px(px(theme::SPACE_12))
        .flex()
        .items_center()
        .rounded(px(theme::RADIUS_8))
        .bg(theme::surface())
        .border_1()
        .border_color(theme::border_field())
        .hover(|s| s.border_color(theme::border_hover()))
        .cursor_text()
        .type_md()
        .text_color(theme::placeholder())
        .child("Paste the value. The agent never sees it")
        .on_click(cx.listener(move |this, _, window, cx| open(this, window, cx)));
    frame().child(head(sends, String::new(), "Needs a value", theme::attention(), Vec::new())).child(field)
}

pub fn form_panel(shell: &Shell, w: &World, cx: &mut Context<Shell>) -> Option<Div> {
    let form = shell.secret_form.as_ref().filter(|f| f.inline.is_none())?;
    let close = icon_button("close-secret", Glyph::Close, "Closes the form. Nothing is saved.").on_click(cx.listener(|this, _, _, cx| this.close_secret(cx)));
    let headline = form.name.clone();
    let all = named(w, None);
    // The projects the form showed, as coop reads them now.
    let found = all.iter().find(|n| n.name == form.name && n.has(&form.project));
    let shown: Vec<(&Project, &SecretEntry)> = found.iter().flat_map(|n| n.listed.iter().copied()).filter(|(p, _)| form.shown().any(|(project, _, _)| project == p.name)).collect();
    let Some(n) = found.filter(|_| shown.iter().any(|(p, _)| p.name == form.project)) else {
        let gone = div().p(px(theme::SPACE_20)).child(notice(Tone::Warn, "No project lists this secret any more", "A project file changed. Nothing was saved."));
        return Some(super::network::review_frame(("Closed", theme::muted()), "Secret".to_string(), None, close, headline, gone, None));
    };
    // A form that is saving stays as it was: its own save is what changed the requests.
    let current = form.busy || form.shown().all(|(project, _, digest)| shown.iter().any(|(p, e)| p.name == project && e.digest == digest));
    let open = current && !form.busy;
    const CHANGED: &str = "A project’s request changed. Show the new request first.";
    let part = |title: &'static str, body: Div| div().flex().flex_col().gap(px(theme::SPACE_6)).child(label(title)).child(body);
    // The requests the value may go out on, as rows to edit. Projects with the same requests share
    // one list; a project with other requests has its own, under its name.
    let menu_open = shell.run_menu == Some(METHOD_MENU);
    let active: Vec<(usize, &RequestGroup)> = form.groups.iter().enumerate().filter(|(_, g)| form.active(g)).collect();
    let named = active.len() > 1;
    let requests = div().flex().flex_col().gap(px(theme::SPACE_12)).children(active.into_iter().map(|(gi, group)| {
        let who: Vec<&str> = group.projects.iter().filter(|(p, _)| form.serves(group, p)).map(|(p, _)| p.as_str()).collect();
        let head = named.then(|| div().type_sm().text_color(theme::body()).child(who.join(", ")));
        if group.fixed {
            return div()
                .flex()
                .flex_col()
                .gap(px(theme::SPACE_4))
                .children(head)
                .children(group.lines.iter().map(|line| mono(line.clone()).type_sm().text_color(theme::muted())))
                .child(div().type_sm().text_color(theme::muted()).child("These requests cannot be edited here. Change them in .agent/project.yaml."));
        }
        let rows = group.rows.iter().enumerate().map(|(ri, (method, url))| {
            let open_here = menu_open && form.picking == (gi, ri);
            let id = gi * 128 + ri;
            let pick = div()
                .relative()
                .flex_none()
                .child(
                    ButtonSize::REGULAR
                        .chevron()
                        .button(("secret-form-method", id), *method, false)
                        .w(px(104.))
                        .when(open_here, |d| d.bg(theme::wash_control_hover()))
                        .tipped("The method this request uses. GET also covers HEAD, and ANY covers every method.")
                        .on_click(cx.listener(move |this, _, _, cx| {
                            let was_open = this.run_menu == Some(METHOD_MENU) && this.secret_form.as_ref().is_some_and(|f| f.picking == (gi, ri));
                            if let Some(form) = this.secret_form.as_mut() {
                                form.picking = (gi, ri);
                            }
                            this.run_menu = if was_open { None } else { Some(METHOD_MENU) };
                            cx.notify();
                        })),
                )
                .when(open_here, |d| {
                    let mut card = menu_card("menu-secret-form-method", 140., cx).top(gpui::relative(1.)).left_0().below_gap(4.);
                    for (n, name) in METHODS.into_iter().enumerate() {
                        card = card.child(menu_row(("secret-form-method-choice", n), None, name.to_string(), None, name == *method).on_click(cx.listener(move |this, _, _, cx| {
                            if let Some(row) = this.secret_form.as_mut().and_then(|f| f.groups.get_mut(gi)).and_then(|g| g.rows.get_mut(ri)) {
                                row.0 = name;
                            }
                            this.run_menu = None;
                            cx.notify();
                        })));
                    }
                    d.child(gpui::deferred(card))
                });
            let drop = (ri + 1 < group.rows.len()).then(|| {
                icon_button(("secret-form-row-drop", id), Glyph::Close, "Takes this request off the list.").on_click(cx.listener(move |this, _, _, cx| {
                    if let Some(group) = this.secret_form.as_mut().and_then(|f| f.groups.get_mut(gi)).filter(|g| g.rows.len() > 1 && ri < g.rows.len()) {
                        group.rows.remove(ri);
                    }
                    this.run_menu = None;
                    cx.notify();
                }))
            });
            let fault = url_fault(&url.read(cx).text());
            div()
                .flex()
                .flex_col()
                .gap(px(theme::SPACE_4))
                .child(div().flex().items_center().gap(px(theme::SPACE_8)).child(pick).child(div().flex_1().min_w_0().child(url.clone())).child(match drop {
                    Some(drop) => drop.into_any_element(),
                    None => icon_button("secret-row-room", Glyph::Close, "").invisible().into_any_element(),
                }))
                .children(fault.map(fault_line))
        });
        div().flex().flex_col().gap(px(theme::SPACE_8)).children(head).children(rows)
    }));
    // A site a project file asks for and the value is not saved for: the one thing to decide here.
    let new_sites = form.new_sites();
    let allow = (!new_sites.is_empty()).then(|| {
        div().flex().flex_col().gap(px(theme::SPACE_6)).children(new_sites.into_iter().enumerate().map(|(i, host)| {
            let on = form.picked.contains(&host);
            let pick = host.clone();
            div()
                .flex()
                .flex_col()
                .gap(px(theme::SPACE_2))
                .child(checkbox_if(("secret-host", i), "", on, open, CHANGED).child(div().flex().items_center().gap(px(theme::SPACE_6)).child(div().type_md().text_color(theme::text()).child("Send the value to")).child(code(host.clone()))).on_click(
                    cx.listener(move |this, _, _, cx| {
                        if let Some(form) = this.secret_form.as_mut() {
                            match form.picked.iter().position(|h| *h == pick) {
                                Some(at) => drop(form.picked.remove(at)),
                                None => form.picked.push(pick.clone()),
                            }
                            cx.notify();
                        }
                    }),
                ))
                .children((!on).then(|| div().pl(px(32.)).type_sm().text_color(theme::attention()).child("A project file asks for this site. The value does not go there until you tick it.")))
        }))
    });
    // The projects on this value as chips: one that lists the secret, and one added here. A chip's
    // × takes the project off; a save then takes the secret out of that project's file.
    let on_chips = shown.iter().filter(|(project, _)| !form.dropped.contains(&project.name)).map(|(project, _)| (project.name.clone(), false));
    let chips: Vec<(String, bool)> = on_chips.chain(form.joins.iter().map(|(project, _)| (project.clone(), true))).collect();
    let chip_row: Vec<Div> = chips.iter().enumerate().map(|(i, (project, joined))| {
        let (pick, joined) = (project.clone(), *joined);
        if !open {
            return tag(project.clone());
        }
        tag_removable(
            project.clone(),
            crate::controls::remove_x(("secret-project-drop", i)).tipped("Takes this project off the secret").on_click(cx.listener(move |this, _, _, cx| {
                if let Some(form) = this.secret_form.as_mut() {
                    match joined {
                        true => form.joins.retain(|(p, _)| *p != pick),
                        false => form.dropped.push(pick.clone()),
                    }
                    cx.notify();
                }
            })),
        )
    }).collect();
    // What a save does to project files, in one line under the chips.
    let names = |all: Vec<String>| all.join(", ");
    let leaves = names(form.dropped.clone());
    let joins = names(form.joins.iter().map(|(p, _)| p.clone()).collect());
    let mut saves: Vec<String> = Vec::new();
    if form.none_left() {
        saves.push("No project is left: Save deletes this secret.".to_string());
    } else if !leaves.is_empty() {
        saves.push(format!("Save takes the secret out of {leaves}."));
    }
    if !joins.is_empty() {
        saves.push(format!("Save lists the secret in {joins}, with the requests above."));
    }
    // The other projects that list the name: ticked, a save puts them on this value.
    let rest = (!n.others.is_empty()).then(|| {
        div().flex().flex_col().gap(px(theme::SPACE_8)).children(n.others.iter().enumerate().map(|(i, (project, entry))| {
            let on = form.adds.contains(&project.name);
            let pick = project.name.clone();
            let says = match (on, entry.saved) {
                (true, true) => "Save moves it from its own value to this one.",
                (true, false) => "Save gives it this value.",
                (false, true) => "Has a value of its own.",
                (false, false) => "Has no value yet.",
            };
            div()
                .flex()
                .flex_col()
                .gap(px(theme::SPACE_2))
                .child(checkbox_if(("secret-project-add", i), "", on, open, CHANGED).child(div().type_md().text_color(theme::text()).child(project.name.clone())).on_click(cx.listener(
                    move |this, _, _, cx| {
                        if let Some(form) = this.secret_form.as_mut() {
                            match form.adds.iter().position(|p| *p == pick) {
                                Some(at) => drop(form.adds.remove(at)),
                                None => form.adds.push(pick.clone()),
                            }
                            cx.notify();
                        }
                    },
                )))
                .child(div().pl(px(32.)).type_sm().text_color(if on { theme::attention() } else { theme::muted() }).child(says))
        }))
    });
    // Folders that use this value and are no project of the app: they are changed from their own project.
    let others = (!n.shares.is_empty()).then(|| {
        div()
            .flex()
            .flex_col()
            .gap(px(theme::SPACE_6))
            .child(label("Also uses this value"))
            .children(n.shares.iter().enumerate().map(|(i, path)| {
                let (name, folder) = (form.name.clone(), path.clone());
                let around: Vec<String> = n.listed.iter().map(|(p, _)| p.path.clone()).collect();
                div()
                    .flex()
                    .items_center()
                    .gap(px(theme::SPACE_8))
                    .child(div().flex_1().min_w_0().type_md().text_color(theme::body()).truncate().child(crate::onboard::tilde(Path::new(path))))
                    .child(
                        icon_button(("secret-share-drop", i), Glyph::Close, "Takes this folder off the value. Its files stay as they are.")
                            .on_click(cx.listener(move |this, _, _, cx| this.detach_share(&name, &folder, around.clone(), cx))),
                    )
            }))
    });
    let fault = form.value_fault();
    let field = value_field(form.field(), cx);
    let ask = n.ask;
    // A project that does not list the name yet can be given it from here.
    let can_join = |p: &Project| !p.secrets.as_ref().is_some_and(|s| s.entries.iter().any(|e| e.name == form.name)) && !form.joins.iter().any(|(joined, _)| *joined == p.name);
    let joinable = open && w.projects.iter().any(|p| can_join(p) || form.dropped.contains(&p.name));
    let body = div()
        .id("secret-body")
        .flex_1()
        .min_h_0()
        .overflow_y_scroll()
        .px(px(theme::SPACE_20))
        .py(px(theme::SPACE_20))
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_16))
        .when(!current, |d| {
            d.child(notice(Tone::Warn, "A request changed while this form was open", "Read it again before you save. What you ticked and typed is cleared.")).child(
                div().flex().child(
                    ButtonSize::LARGE.button("secret-reread", "Show the new request", true).on_click(cx.listener(|this, _, _, cx| this.reread_secret(cx))),
                ),
            )
        })
        .child(part("Value", div().child(field)).children(fault.map(fault_line)))
        .child(
            part("Requests that may carry it", requests)
                .children(allow)
                .child(div().type_sm().text_color(theme::muted()).child("co:op puts the value on these requests only. * stands for one path segment, ** for every path below.")),
        )
        .child(
            part(
                "Projects",
                div().flex().flex_wrap().items_center().gap(px(theme::SPACE_6)).children(chip_row).children(joinable.then(|| {
                    let pick_open = shell.run_menu == Some(JOIN_MENU);
                    let offers: Vec<&Project> = w.projects.iter().filter(|p| can_join(p) || form.dropped.contains(&p.name)).collect();
                    let found = crate::views::tasks::matching(offers.iter().map(|p| p.name.as_str()), &shell.menu_filter.read(cx).text());
                    div()
                        .relative()
                        .child(
                            crate::views::tasks::add_chip("secret-join", "Add project", pick_open)
                                .tipped("One more project uses this value, with the same requests. Its file then asks for your approval.")
                                .on_click(cx.listener(|this, _, window, cx| this.toggle_filter_menu(JOIN_MENU, window, cx))),
                        )
                        .when(pick_open, |d| {
                            let card = menu_card("menu-secret-join", 240., cx)
                                .top(gpui::relative(1.))
                                .left_0()
                                .below_gap(4.)
                                .child(crate::controls::search_field("menu-filter-clear", &shell.menu_filter, cx).mb(px(theme::SPACE_4)))
                                .when(found.is_empty(), |d| d.child(menu_head("No project matches")))
                                .child(menu_rows("secret-join-rows").children(found.into_iter().map(|n| {
                                    let project = offers[n].name.clone();
                                    menu_row(("secret-join-choice", n), None, project.clone(), None, false).on_click(cx.listener(move |this, _, _, cx| {
                                        this.shut_run_menu(cx);
                                        // A project taken off a moment ago goes back on; any other is added.
                                        let back = this.secret_form.as_mut().is_some_and(|form| {
                                            let had = form.dropped.len();
                                            form.dropped.retain(|p| *p != project);
                                            form.dropped.len() < had
                                        });
                                        if !back {
                                            this.join_secret(&project, cx);
                                        }
                                        cx.notify();
                                    }))
                                })));
                            d.child(gpui::deferred(card).with_priority(2))
                        })
                })),
            )
            .children((!saves.is_empty()).then(|| div().type_sm().text_color(theme::attention()).child(saves.join(" ")))),
        )
        .children(rest.map(|rest| part("Other projects that list it", rest)))
        .children(others)
        .when_some(form.error.clone(), |d, error| d.child(notice(Tone::Warn, "Not saved", error)))
        // Last, and labelled: the only text here that an agent wrote.
        .when_some(ask, |d, ask| {
            let id = ask.id.clone();
            d.child(
                part("An agent’s reason, in its own words", div().type_base().text_color(theme::text()).child(ask.reason.clone())).child(
                    div().flex().child(
                        ButtonSize::SMALL
                            .button("secret-decline", "Decline the request", false)
                            .tipped("Tells the agent no. Nothing is saved, and it cannot ask for this secret again today.")
                            .on_click(cx.listener(move |this, _, _, cx| this.decline_secret(&id, cx))),
                    ),
                ),
            )
        })
        .scrolled(&shell.scroll("secret-body"));
    // Delete asks once more in place: the second press deletes and closes the panel.
    let armed = shell.secret_remove.as_ref().is_some_and(|(secret, project)| *secret == form.name && n.has(project));
    let (name, at) = (form.name.clone(), form.project.clone());
    let remove: Vec<gpui::AnyElement> = if armed {
        let why = match n.saved() {
            Some(_) => format!("Deletes this saved value from this Mac and takes {} out of {}. co:op cannot show or restore the value.", n.name, files(n.listed.len())),
            None => format!("Takes {} out of {}.", n.name, files(n.listed.len())),
        };
        vec![
            // The armed button deletes: the keyboard that armed it does not stay on it.
            crate::controls::destroys(ButtonSize::LARGE.button("secret-remove", if n.listed.len() > 1 { "Delete everywhere" } else { "Delete it" }, false), "secret-remove")
                .text_color(theme::danger())
                .tipped(&why)
                .on_click(cx.listener(move |this, _, _, cx| {
                    this.secret_form = None;
                    this.delete_secret(&name, &at, cx);
                }))
                .into_any_element(),
            ButtonSize::LARGE
                .button("secret-remove-cancel", "Keep", false)
                .on_click(cx.listener(|this, _, _, cx| {
                    this.secret_remove = None;
                    cx.notify();
                }))
                .into_any_element(),
        ]
    } else {
        vec![ButtonSize::LARGE
            .button("secret-remove", "Delete", false)
            .text_color(theme::danger())
            .tipped("Deletes this value and its entry in the projects that use it. Asks once more first.")
            .on_click(cx.listener(move |this, _, _, cx| {
                this.secret_remove = Some((name.clone(), at.clone()));
                cx.notify();
            }))
            .into_any_element()]
    };
    let why_not = if current { form.why_not(cx) } else { Some(CHANGED) };
    let save = match (form.busy, why_not) {
        (true, _) => ButtonSize::LARGE.busy("secret-save", "Saving…"),
        (false, Some(why)) => ButtonSize::LARGE.idle("secret-save", "Save", why),
        (false, None) if form.none_left() => ButtonSize::LARGE
            .button("secret-save", "Delete the secret", false)
            .text_color(theme::danger())
            .tipped("No project is ticked. Deletes this value from this Mac and takes the secret out of the project files.")
            .on_click(cx.listener(|this, _, _, cx| this.save_secret(cx))),
        (false, None) => ButtonSize::LARGE
            .button("secret-save", "Save", true)
            .tipped("Saves on this Mac what you changed here. Agents get a placeholder and never the value.")
            .on_click(cx.listener(|this, _, _, cx| this.save_secret(cx))),
    };
    let foot = div()
        .flex_none()
        .px(px(theme::SPACE_20))
        .py(px(theme::SPACE_16))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        .border_t_1()
        .border_color(theme::rule())
        .children(remove)
        .child(div().flex_1())
        .child(ButtonSize::LARGE.button("secret-cancel", "Cancel", false).on_click(cx.listener(|this, _, _, cx| this.close_secret(cx))))
        .child(save);
    let (words, color) = match form.chip.get().filter(|_| form.busy) {
        Some(was) => was,
        None => state(n.worst()),
    };
    form.chip.set(Some((words, color)));
    let where_ = if shown.len() == 1 { shown[0].0.name.clone() } else { format!("{} projects", shown.len()) };
    Some(super::network::review_frame((words, color), where_, None, close, headline, body, Some(foot)))
}

/// Part of coop's notice that a session moved to a box with the approved rules.
const BOX_MOVED: &str = "moved this session to a new box";
/// Part of coop's notice that it could not move a session.
const BOX_KEPT: &str = "kept this session";
/// How long a conversation waits for coop to move its box before its agent is told anyway.
const MOVE_WAIT: std::time::Duration = std::time::Duration::from_secs(45);

impl Shell {
    /// Tells each conversation that showed a waiting access request once the request no longer
    /// waits, so its agent goes on without a message from the person.
    pub fn note_approvals(&mut self) {
        // Only an approval the person gave in this window counts: a project file an agent put
        // back by itself, or a decline, tells no agent to go on.
        if let Some(session) = self.approve.as_ref().filter(|s| self.approval_fork.is_none() && !self.approval_files && s.review().done == Some(true)) {
            self.approved_here.insert(session.project.clone());
        }
        if !self.approval_watch.borrow().is_empty() {
            let settled: Vec<(String, bool)> = {
                let world = self.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                world
                    .projects
                    .iter()
                    .filter_map(|p| p.policy.as_ref().filter(|policy| policy.pending.is_none()).map(|policy| (p.name.clone(), policy.mode == "filtered")))
                    .collect()
            };
            let settled: Vec<(String, bool)> = settled.into_iter().filter(|(p, _)| self.approved_here.remove(p)).collect();
            let told: Vec<(String, usize)> = self.approval_watch.borrow().iter().filter(|(project, _)| settled.iter().any(|(p, _)| p == project)).cloned().collect();
            for watched in told {
                self.approval_watch.borrow_mut().remove(&watched);
                let moves = settled.iter().any(|(p, filtered)| *p == watched.0 && *filtered);
                let Some(found) = self.thread_of_key(watched.1) else { continue };
                self.approval_tell.push((watched.1, std::time::Instant::now(), found.items().len(), moves));
            }
        }
        // coop moves an idle filtered session to a new box a few seconds after the approval. A
        // message sent before that runs in the old box and holds the move back, so the agent is
        // told only once the session moved, or once it is clear that no move comes.
        let held = std::mem::take(&mut self.approval_tell);
        for hold in held {
            let (key, since, len, moves) = hold;
            let Some(found) = self.thread_of_key(key) else { continue };
            let items = found.items();
            let notice = |part: &str| items.iter().skip(len).any(|i| matches!(i, crate::acp::Item::Coop(text) if text.contains(part)));
            let moved = notice(BOX_MOVED);
            let no_box = matches!(found.state(), crate::acp::State::Off | crate::acp::State::Failed(_));
            if !(moved || no_box || !moves || notice(BOX_KEPT) || since.elapsed() > MOVE_WAIT) || found.busy() {
                self.approval_tell.push(hold);
                continue;
            }
            // text: written for an agent
            let text = if moved || no_box {
                "co:op: the person approved the project’s access request. This session’s box now has the approved access and secrets. Go on with what waited for it."
            } else {
                "co:op: the person approved the project’s access request. A box started from now on has the approved access and secrets. Go on with what waited for it."
            };
            found.send_as(text.to_string(), crate::acp::Item::Coop("Told the agent that the access request is approved".into()));
        }
    }

    fn thread_of_key(&self, key: usize) -> Option<std::sync::Arc<crate::acp::Thread>> {
        self.threads.values().chain(self.fork_threads.values()).chain(self.project_threads.values()).find(|t| t.key() == key).cloned()
    }

    /// Reads each secret's use count and keeps every growth as a mark for the throughput chart.
    /// The first reading of a name is its starting count and marks nothing.
    pub fn note_secret_uses(&mut self) {
        let read: Vec<(String, bool, u64, Option<std::time::SystemTime>)> = {
            let world = self.shared().world.lock().unwrap_or_else(|e| e.into_inner());
            world.projects.iter().filter_map(|p| p.secrets.as_ref()).flat_map(|s| s.entries.iter()).map(|e| (e.name.clone(), e.saved, e.uses, e.last_use)).collect()
        };
        let demo = self.mode == Mode::Demo;
        for (name, saved, uses, last) in read {
            match self.secret_seen.get(&name).copied() {
                // A deleted value starts over at its next save.
                _ if !saved => drop(self.secret_seen.remove(&name)),
                // Projects are read at different times: an older reading never lowers the count.
                Some(before) if uses > before => {
                    let at = last.unwrap_or_else(std::time::SystemTime::now);
                    self.secret_marks.push_back(UseMark { t: app_time(at), at, name: name.clone(), uses: uses - before });
                    self.secret_seen.insert(name, uses);
                }
                Some(_) => {}
                None => {
                    // The demo's chart shows one use, so the mark can be seen there.
                    if demo && uses > 0 && self.secret_marks.is_empty() {
                        let at = std::time::SystemTime::now() - std::time::Duration::from_secs(40);
                        self.secret_marks.push_back(UseMark { t: app_time(at), at, name: name.clone(), uses: 1 });
                    }
                    self.secret_seen.insert(name, uses);
                }
            }
        }
        while self.secret_marks.len() > USE_MARKS {
            self.secret_marks.pop_front();
        }
    }

    /// Opens the form of one secret beside the Secrets page. `project` is the one it opens from.
    pub fn open_secret(&mut self, project: &str, name: &str, cx: &mut Context<Self>) {
        self.secret_remove = None;
        let Some(form) = self.secret_form_of(project, name, cx) else {
            return self.warn("No project lists this secret any more", cx);
        };
        self.clear_network_panel();
        self.page = Page::Secrets;
        self.secret_remove = None;
        self.secret_form = Some(form);
        cx.notify();
    }

    /// Opens the value's field inside a conversation's secret card. The sites the project file
    /// names start ticked: the card lists them above the Save button.
    pub fn open_secret_inline(&mut self, key: (usize, usize, usize), project: &str, name: &str, window: &mut gpui::Window, cx: &mut Context<Self>) {
        let Some(mut form) = self.secret_form_of(project, name, cx).filter(|f| f.project == project) else {
            return self.warn("No project lists this secret any more", cx);
        };
        let asked = {
            let facts = self.offer_facts.borrow();
            facts.projects.get(project).and_then(|k| k.secrets.iter().find(|e| e.name == name)).map(|e| e.hosts.clone()).unwrap_or_default()
        };
        // A new secret starts with the sites its project file lists, which the card shows. A saved
        // value keeps its own sites: one the file added since needs the person's tick.
        if !form.saved {
            for host in asked {
                if !form.picked.contains(&host) {
                    form.picked.push(host);
                }
            }
        }
        form.inline = Some(key);
        // The card takes the value only: the requests are the project file's.
        form.groups.clear();
        window.focus(&form.focus, cx);
        self.secret_remove = None;
        self.secret_form = Some(form);
        cx.notify();
    }

    /// The project whose access request to open after a form's save: the first of the form's
    /// projects with a request that waits, which is the one the save changed, else its own.
    fn approval_after(&self, form: &SecretForm) -> String {
        let shared = self.shared();
        let world = shared.world.lock().unwrap_or_else(|e| e.into_inner());
        let waits = |name: &str| world.project(name).and_then(|p| p.policy.as_ref()).is_some_and(|policy| policy.pending.is_some());
        let names = form.shown().map(|(project, _, _)| project).chain(form.adds.iter().map(String::as_str)).chain(form.joins.iter().map(|(project, _)| project.as_str()));
        names.into_iter().find(|name| waits(name)).unwrap_or(&form.project).to_string()
    }

    /// A fresh form of one secret, from coop's review of every project that lists it now.
    fn secret_form_of(&self, project: &str, name: &str, cx: &mut Context<Self>) -> Option<SecretForm> {
        let shared = self.shared();
        let world = shared.world.lock().unwrap_or_else(|e| e.into_inner());
        let all = named(&world, None);
        let n = all.iter().find(|n| n.name == name && n.has(project)).or_else(|| all.iter().find(|n| n.name == name))?;
        let at = n.listed.iter().position(|(p, _)| p.name == project).unwrap_or(0);
        let (first, entry) = n.listed[at];
        let also = n.listed.iter().enumerate().filter(|(i, _)| *i != at).map(|(_, (p, e))| (p.name.clone(), p.path.clone(), e.digest.clone())).collect();
        let was = n.saved().map(|e| e.saved_hosts.clone()).unwrap_or_default();
        let mut groups: Vec<RequestGroup> = Vec::new();
        for (other, (project, entry)) in n.listed.iter().map(|at| (false, at)).chain(n.others.iter().map(|at| (true, at))) {
            // Projects with the same requests share one list, whichever value they are on.
            if let Some(group) = groups.iter_mut().find(|g| g.lines == entry.lines) {
                group.projects.push((project.name.clone(), project.path.clone()));
                if other {
                    group.others.push(project.name.clone());
                }
                continue;
            }
            let mut rows = Vec::new();
            let mut whole = true;
            for line in &entry.lines {
                match line.split_once(' ').and_then(|(method, url)| METHODS.into_iter().find(|m| *m == method).map(|m| (m, url))) {
                    Some((method, url)) => {
                        let field = request_field(cx);
                        field.update(cx, |i, cx| i.set_text(url, cx));
                        rows.push((method, field));
                    }
                    None => whole = false,
                }
            }
            groups.push(RequestGroup { projects: vec![(project.name.clone(), project.path.clone())], lines: entry.lines.clone(), rows, fixed: !whole, others: if other { vec![project.name.clone()] } else { Vec::new() } });
        }
        // An entry the person typed in this window: its sites are theirs, and need no tick.
        let own: Vec<String> = if self.secret_typed.iter().any(|(dir, typed, lines)| *dir == first.path && typed == name && *lines == entry.lines) { entry.lines.iter().filter_map(|l| line_host(l)).collect() } else { Vec::new() };
        let mut picked = was.clone();
        picked.extend(own.iter().filter(|host| !was.contains(host)).cloned());
        Some(SecretForm {
            project: first.name.clone(),
            dir: first.path.clone(),
            name: name.to_string(),
            digest: entry.digest.clone(),
            also,
            saved: n.saved().is_some(),
            picked,
            was,
            dropped: Vec::new(),
            adds: Vec::new(),
            joins: Vec::new(),
            own,
            value: SecretValue::new(),
            sent: 0,
            chip: Default::default(),
            focus: cx.focus_handle(),
            busy: false,
            error: None,
            opened: OPENED.fetch_add(1, std::sync::atomic::Ordering::Relaxed),
            then_approve: false,
            focus_wanted: true,
            inline: None,
            groups,
            picking: (0, 0),
        })
    }

    /// Opens the form that lists a new secret in a project, beside the Network page.
    pub fn open_secret_add(&mut self, project: &str, window: &mut gpui::Window, cx: &mut Context<Self>) {
        self.clear_network_panel();
        self.secret_remove = None;
        self.secret_name.update(cx, |i, cx| i.set_text("", cx));
        self.secret_add = Some(SecretAdd { project: project.to_string(), rows: vec![("GET", request_field(cx))], focus: Some(cx.focus_handle()), ..Default::default() });
        let focus = gpui::Focusable::focus_handle(self.secret_name.read(cx), cx);
        window.focus(&focus, cx);
        cx.notify();
    }

    /// Keeps one empty request row at the end: typing in the last row adds the next one, and
    /// emptied rows above it go away. The row being typed in is never removed.
    pub fn secret_rows_follow(&mut self, window: &mut gpui::Window, cx: &mut Context<Self>) {
        // The value form opens with the caret in its field.
        if let Some(form) = self.secret_form.as_mut().filter(|f| f.focus_wanted) {
            form.focus_wanted = false;
            window.focus(&form.focus, cx);
        }
        // The value form's request rows grow and shrink as the add form's do.
        let mut moved = false;
        if let Some(form) = self.secret_form.as_mut().filter(|f| !f.busy) {
            for group in form.groups.iter_mut().filter(|g| !g.fixed) {
                moved |= follow_rows(&mut group.rows, window, cx);
            }
        }
        if moved {
            if self.run_menu == Some(METHOD_MENU) {
                self.run_menu = None;
            }
            cx.notify();
        }
        let Some(add) = self.secret_add.as_ref().filter(|a| !a.busy) else { return };
        // A field that cannot be used as typed gets a red frame.
        let tried = add.tried;
        let mut marks: Vec<(gpui::Entity<crate::input::TextInput>, bool)> = add.rows.iter().map(|(_, url)| (url.clone(), url_fault(&url.read(cx).text()).is_some())).collect();
        let name = self.secret_name.read(cx).text();
        let taken = {
            let shared = self.shared();
            let world = shared.world.lock().unwrap_or_else(|e| e.into_inner());
            listed_in(&world, &add.project, &name)
        };
        marks.push((self.secret_name.clone(), taken || name_fault(&name).is_some() || tried && name.trim().is_empty()));
        for (field, bad) in marks {
            if field.read(cx).invalid != bad {
                field.update(cx, |i, cx| {
                    i.invalid = bad;
                    cx.notify();
                });
            }
        }
        let Some(add) = self.secret_add.as_ref() else { return };
        let filled: Vec<bool> = add.rows.iter().map(|(_, url)| !url.read(cx).text().trim().is_empty()).collect();
        let focused: Vec<bool> = add.rows.iter().map(|(_, url)| gpui::Focusable::focus_handle(url.read(cx), cx).is_focused(window)).collect();
        let last = filled.len().saturating_sub(1);
        let grow = filled.last() == Some(&true) && filled.len() < 64;
        let field = grow.then(|| request_field(cx));
        let Some(add) = self.secret_add.as_mut() else { return };
        let before = add.rows.len();
        let mut at = 0;
        add.rows.retain(|_| {
            let keep = at == last || filled[at] || focused[at];
            at += 1;
            keep
        });
        if let Some(field) = field {
            add.rows.push(("GET", field));
        }
        if add.rows.len() != before {
            add.picking = 0;
            if self.run_menu == Some(METHOD_MENU) {
                self.run_menu = None;
            }
            cx.notify();
        }
    }

    pub fn close_secret_add(&mut self, cx: &mut Context<Self>) {
        self.secret_add = None;
        if self.run_menu == Some(METHOD_MENU) || self.run_menu == Some(PROJECT_MENU) {
            self.run_menu = None;
        }
        cx.notify();
    }

    /// Asks coop to list the secret in the project file and, when the person typed the value, to
    /// save it for the sites of the requests they typed: one step, then the project's access
    /// request shows beside the page. coop's parser decides what is allowed.
    pub fn save_secret_add(&mut self, cx: &mut Context<Self>) {
        let name = self.secret_name.read(cx).text().trim().to_string();
        let requests: Vec<String> = self.secret_add.iter().flat_map(|a| a.rows.iter()).map(|(method, url)| (method, url.read(cx).text().trim().to_string())).filter(|(_, url)| !url.is_empty()).map(|(method, url)| format!("{method} {url}")).collect();
        let demo = self.mode == Mode::Demo;
        let dir = self.secret_add.as_ref().and_then(|a| self.project_path(&a.project)).filter(|_| !demo);
        let taken = {
            let shared = self.shared();
            let world = shared.world.lock().unwrap_or_else(|e| e.into_inner());
            self.secret_add.as_ref().is_some_and(|a| listed_in(&world, &a.project, &name))
        };
        let Some(add) = self.secret_add.as_mut().filter(|a| !a.busy) else { return };
        add.tried = true;
        let faulty = taken || name_fault(&name).is_some() || short(&add.value).is_some() || requests.iter().any(|r| r.split_once(' ').is_some_and(|(_, url)| url_fault(url).is_some()));
        if name.is_empty() || requests.is_empty() || faulty || add.project.is_empty() {
            // Each field says its own fault under itself.
            add.error = None;
            return cx.notify();
        }
        if demo {
            self.secret_add = None;
            return self.say("The demo adds nothing", cx);
        }
        let Some(dir) = dir else {
            add.error = Some("The project’s folder is not on this Mac.".into());
            return cx.notify();
        };
        add.busy = true;
        add.error = None;
        let project = add.project.clone();
        let typed = !add.value.is_empty();
        add.sent = add.value.chars();
        let value = typed.then(|| std::mem::take(&mut add.value));
        let mut hosts: Vec<String> = Vec::new();
        for host in requests.iter().filter_map(|l| line_host(l)) {
            if !hosts.contains(&host) {
                hosts.push(host);
            }
        }
        let job = Job { name: name.clone(), seen: Vec::new(), joins: vec![(dir.clone(), requests.clone())], edits: Vec::new(), targets: vec![dir.clone()], leave: Vec::new(), hosts, store: typed };
        cx.spawn(async move |this, cx| {
            // The new status is applied in the step that changes the form, not a frame before it.
            let (hold, (saved, back)) = cx.background_executor().spawn(async move { (live::hold(), run(&job, value)) }).await;
            let _ = this.update(cx, |this, cx| {
                let hold = Some(hold);
                match saved {
                    Saved::Done { .. } => {
                        let cover = this.secret_add.take();
                        // The sites of an entry typed here are the person's own from now on.
                        this.secret_typed.retain(|(d, n, _)| !(*d == dir && *n == name));
                        this.secret_typed.push((dir.clone(), name.clone(), requests.clone()));
                        crate::diagnostics::note(&dir, "Save secret", 0., if typed { "Saved" } else { "Listed" });
                        this.say(if typed { format!("Added {name}. It works after you approve the access request") } else { format!("Listed {name}. It still needs its value") }, cx);
                        this.open_approval_here(&project, cx);
                        this.cover_approval(None, cover, hold, cx);
                        return;
                    }
                    Saved::Changed | Saved::Refused(_) => {
                        let why = match saved {
                            Saved::Refused(why) => why,
                            _ => "The project file changed while you typed. Nothing was saved. Try again.".to_string(),
                        };
                        if let Some(add) = this.secret_add.as_mut() {
                            add.busy = false;
                            add.sent = 0;
                            add.error = Some(why);
                            if let Some(value) = back {
                                add.value = value;
                            }
                        }
                    }
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }

    pub fn close_secret(&mut self, cx: &mut Context<Self>) {
        self.secret_remove = None;
        let next = self.secret_form.take().filter(|f| f.then_approve).map(|f| self.approval_after(&f));
        if let Some(project) = next {
            self.open_approval_here(&project, cx);
        }
        cx.notify();
    }

    /// A request changed under the form: take coop's new review, and start the answer over.
    fn reread_secret(&mut self, cx: &mut Context<Self>) {
        let Some(old) = self.secret_form.take() else { return };
        self.secret_form = self.secret_form_of(&old.project, &old.name, cx).map(|fresh| old.reread_from(fresh));
        cx.notify();
    }

    /// A key in the value field. The field takes typed characters, a paste, Backspace and
    /// Command-Backspace. It has no selection, no copy, no cut and no undo.
    fn secret_key(&mut self, event: &KeyDownEvent, cx: &mut Context<Self>) {
        let (value, error) = match (self.secret_add.as_mut().filter(|a| !a.busy), self.secret_form.as_mut().filter(|f| !f.busy)) {
            (Some(add), _) => (&mut add.value, &mut add.error),
            (None, Some(form)) => (&mut form.value, &mut form.error),
            _ => return,
        };
        let key = &event.keystroke;
        let mods = key.modifiers;
        let fits = match key.key.as_str() {
            "backspace" if mods.platform => {
                value.clear();
                true
            }
            "backspace" => {
                value.pop();
                true
            }
            "v" if mods.platform && !mods.control && !mods.alt => match cx.read_from_clipboard().and_then(|item| item.text()) {
                Some(mut text) => {
                    let fits = value.push(text.trim_end_matches(['\r', '\n']));
                    // SAFETY: zero bytes are valid UTF-8, and the string is dropped right after.
                    wipe(unsafe { text.as_bytes_mut() });
                    fits
                }
                None => true,
            },
            _ if mods.platform || mods.control => return,
            _ => match &key.key_char {
                Some(typed) if !typed.chars().any(char::is_control) => value.push(typed),
                _ => return,
            },
        };
        *error = (!fits).then(|| "A value can be 32 KiB at most. Nothing was added.".to_string());
        cx.stop_propagation();
        cx.notify();
    }

    /// Adds one more project to the open form. Nothing is written until Save, which lists the
    /// secret in that project's file with the form's requests and puts it on this value.
    fn join_secret(&mut self, project: &str, cx: &mut Context<Self>) {
        let dir = self.project_path(project);
        let Some((form, dir)) = self.secret_form.as_mut().filter(|f| !f.busy).zip(dir) else { return };
        if !form.joins.iter().any(|(joined, _)| joined == project) {
            form.joins.push((project.to_string(), dir));
        }
        cx.notify();
    }

    /// The open form again from coop's review as it is now, with what the person typed and ticked.
    fn refresh_secret_form(&mut self, mut old: SecretForm, value: Option<SecretValue>, error: String, cx: &mut Context<Self>) {
        old.busy = false;
        old.sent = 0;
        old.error = Some(error.clone());
        if let Some(value) = value {
            old.value = value;
        }
        let Some(mut fresh) = self.secret_form_of(&old.project, &old.name, cx).filter(|f| f.project == old.project) else {
            self.secret_form = Some(old);
            return;
        };
        fresh.value = std::mem::take(&mut old.value);
        // A project that left the form meanwhile is no longer one to untick, and one that lists
        // the name now is no longer one to add.
        let still: Vec<String> = fresh.shown().map(|(project, _, _)| project.to_string()).collect();
        fresh.dropped = std::mem::take(&mut old.dropped);
        fresh.dropped.retain(|p| still.contains(p));
        fresh.joins = std::mem::take(&mut old.joins);
        fresh.joins.retain(|(p, _)| !still.contains(p));
        fresh.adds = std::mem::take(&mut old.adds);
        fresh.opened = old.opened;
        fresh.then_approve = true;
        fresh.focus_wanted = false;
        fresh.error = Some(error);
        self.secret_form = Some(fresh);
    }

    /// Sends what the person changed to coop in one step: the requests they edited and the
    /// projects they added go into the project files, the value and its sites are saved against
    /// those files, and the projects they unticked no longer list the secret. The window shows
    /// the result once, when all of it is done.
    pub fn save_secret(&mut self, cx: &mut Context<Self>) {
        let demo = self.mode == Mode::Demo;
        let Some(form) = self.secret_form.as_mut().filter(|f| !f.busy && f.why_not(cx).is_none()) else { return };
        if demo {
            self.secret_form = None;
            return self.say("The demo saves nothing", cx);
        }
        // Every project unticked: the save is the delete of this value and its entries.
        if form.none_left() {
            let (name, project) = (form.name.clone(), form.project.clone());
            self.secret_form = None;
            return self.delete_secret(&name, &project, cx);
        }
        let unticked = |project: &str| form.dropped.iter().any(|d| d == project);
        // Requests the person edited go into the files of the projects that stay on the value.
        let mut edits: Vec<(String, Vec<String>)> = Vec::new();
        for group in form.groups.iter().filter(|g| !g.fixed) {
            let lines = group_lines(group, cx);
            if lines != group.lines {
                edits.extend(group.projects.iter().filter(|(project, _)| form.serves(group, project)).map(|(_, dir)| (dir.clone(), lines.clone())));
            }
        }
        // A project the person added gets the requests of the form's own project, as they stand here.
        let own = form.groups.iter().find(|g| g.projects.iter().any(|(project, _)| *project == form.project)).map(|g| form.lines_of(g, cx)).unwrap_or_default();
        let joins: Vec<(String, Vec<String>)> = form.joins.iter().map(|(_, dir)| (dir.clone(), own.clone())).collect();
        let typed = !form.value.is_empty();
        let (name, hosts, opened) = (form.name.clone(), form.final_hosts(cx), form.opened);
        let (inline, project) = (form.inline, form.project.clone());
        let mut seen: Vec<(String, String)> = form.shown().map(|(_, dir, digest)| (dir.to_string(), digest.to_string())).collect();
        let mut targets: Vec<String> = form.shown().filter(|(project, _, _)| !unticked(project)).map(|(_, dir, _)| dir.to_string()).collect();
        let leave: Vec<String> = form.shown().filter(|(project, _, _)| unticked(project)).map(|(_, dir, _)| dir.to_string()).collect();
        let store = typed || (form.saved && (form.hosts_changed(cx) || !form.adds.is_empty() || !joins.is_empty() || !leave.is_empty()));
        let wrote = !edits.is_empty() || !joins.is_empty();
        let adds = form.adds.clone();
        {
            let shared = self.shared();
            let world = shared.world.lock().unwrap_or_else(|e| e.into_inner());
            for project in world.projects.iter().filter(|p| adds.contains(&p.name)) {
                if let Some(entry) = project.secrets.as_ref().and_then(|s| s.entries.iter().find(|e| e.name == name)) {
                    seen.push((project.path.clone(), entry.digest.clone()));
                    targets.push(project.path.clone());
                }
            }
        }
        targets.extend(joins.iter().map(|(dir, _)| dir.clone()));
        let Some(form) = self.secret_form.as_mut() else { return };
        form.busy = true;
        form.error = None;
        form.sent = form.value.chars();
        let value = typed.then(|| std::mem::take(&mut form.value));
        let job = Job { name: name.clone(), seen, joins, edits, targets, leave, hosts, store };
        cx.spawn(async move |this, cx| {
            // The new status is applied in the step that changes the form, not a frame before it.
            let (hold, (saved, back)) = cx.background_executor().spawn(async move { (live::hold(), run(&job, value)) }).await;
            let _ = this.update(cx, |this, cx| {
                // Which requests wait is read from the new status, so it is applied here.
                drop(hold);
                let hold = None;
                // The form the answer belongs to may have been closed or opened for another secret.
                let mine = this.secret_form.take_if(|f| f.opened == opened);
                match (saved, mine) {
                    (Saved::Done { replaced }, mine) => {
                        if let (Some(key), true) = (inline, store) {
                            this.tell_secret_saved(key.0, &project, &name);
                        }
                        // Every project of the form whose request waits now, the form's own first.
                        let waiting: Vec<String> = mine
                            .as_ref()
                            .filter(|f| f.inline.is_none() && (wrote || f.then_approve))
                            .map(|f| f.shown().map(|(project, _, _)| project.to_string()).chain(f.adds.iter().cloned()).chain(f.joins.iter().map(|(project, _)| project.clone())).filter(|project| this.approval_waits(project)).collect())
                            .unwrap_or_default();
                        let next = waiting.first().cloned();
                        let waits = next.is_some();
                        this.approval_next = waiting;
                        crate::diagnostics::note("", "Save secret", 0., if typed { "Saved" } else { "Updated" });
                        this.say(format!("{} {name}{}", if !typed { "Updated" } else if replaced { "Replaced" } else { "Saved" }, if waits { ". The change works after you approve it" } else { "" }), cx);
                        if let Some(project) = next.filter(|_| waits) {
                            this.open_approval_here(&project, cx);
                            this.cover_approval(mine, None, hold, cx);
                            return;
                        }
                    }
                    (_, None) => {}
                    (Saved::Changed, Some(form)) => this.refresh_secret_form(form, back, "A request changed while you typed. Nothing was saved. Read it again, then save once more.".into(), cx),
                    (Saved::Refused(why), Some(form)) => this.refresh_secret_form(form, back, why, cx),
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }

    /// Keeps the form that was saved over the approval panel it opened, and the rows as they
    /// were, until the review is read: the form, the rows and the panel then change in one step.
    fn cover_approval(&mut self, form: Option<SecretForm>, add: Option<SecretAdd>, hold: Option<live::Hold>, cx: &mut Context<Self>) {
        if !self.approval_here || (form.is_none() && add.is_none()) {
            return;
        }
        self.secret_form = form;
        self.secret_add = add;
        self.approval_covered = true;
        self.approval_hold = hold;
        cx.notify();
    }

    /// Whether a project's access request waits for the person now.
    pub(crate) fn approval_waits(&self, project: &str) -> bool {
        let shared = self.shared();
        let world = shared.world.lock().unwrap_or_else(|e| e.into_inner());
        world.project(project).and_then(|p| p.policy.as_ref()).is_some_and(|policy| policy.pending.is_some())
    }

    /// Tells a conversation's agent that the person saved a value for a secret it offered, so it
    /// can try the secret. The sentence is the app's own and holds the name only.
    fn tell_secret_saved(&mut self, thread: usize, project: &str, name: &str) {
        let waits = self.offer_facts.borrow().projects.get(project).is_some_and(|k| k.approval_waits);
        let found = self.threads.values().chain(self.fork_threads.values()).chain(self.project_threads.values()).find(|t| t.key() == thread).cloned();
        let Some(found) = found else { return };
        let when = if waits { "The access request of the project still waits for the approval of the person: the secret works in a box started after they approve it, so offer `approve` if you have not." } else { "It works in a box started from now on, not in one that is already running." };
        // text: written for an agent
        let text = format!("co:op: the person saved a value for the secret {name}. You never see the value: requests the project file lists for it carry it. {when} Call `secrets_request` to read where it stands, then check that it works.");
        found.send_as(text, crate::acp::Item::Coop(format!("Told the agent that a value for {name} is saved")));
    }

    /// Deletes one value of a secret: the value `project` uses goes from this Mac, for every
    /// project on it, and the entry goes from each of those projects' files. With no value saved
    /// only the entries go. coop decides and writes each part.
    pub fn delete_secret(&mut self, name: &str, project: &str, cx: &mut Context<Self>) {
        self.secret_remove = None;
        if self.mode == Mode::Demo {
            return self.say("The demo deletes nothing", cx);
        }
        // The first project's review names every project on the value, so its digest binds the
        // delete to the row the person saw.
        let (dirs, digest, saved) = {
            let shared = self.shared();
            let world = shared.world.lock().unwrap_or_else(|e| e.into_inner());
            let all = named(&world, None);
            all.iter()
                .find(|n| n.name == name && n.has(project))
                .map(|n| {
                    let here: Vec<_> = n.listed.iter().filter(|(p, _)| Path::new(&p.path).is_dir()).collect();
                    (here.iter().map(|(p, _)| p.path.clone()).collect::<Vec<_>>(), here.first().map(|(_, e)| e.digest.clone()).unwrap_or_default(), n.saved().is_some())
                })
                .unwrap_or_default()
        };
        if dirs.is_empty() {
            return cx.notify();
        }
        if self.secret_form.as_ref().is_some_and(|f| f.name == name && (f.project == project || f.also.iter().any(|(p, _, _)| p == project))) {
            self.secret_form = None;
        }
        let name = name.to_string();
        self.secret_deleting.retain(|(_, _, at)| at.elapsed() < DELETE_HIDES);
        self.secret_deleting.push((name.clone(), project.to_string(), std::time::Instant::now()));
        let hidden = (name.clone(), project.to_string());
        cx.spawn(async move |this, cx| {
            let said = name.clone();
            let fault = cx
                .background_executor()
                .spawn(async move {
                    let hold = live::hold();
                    let program = live::find("coop");
                    let mut fault = None;
                    if saved {
                        fault = drop_value(&program, &dirs[0], &name, &digest).err();
                    }
                    if fault.is_none() {
                        fault = dirs.iter().find_map(|dir| unlist_in_project(&program, dir, &name).err());
                    }
                    for dir in &dirs {
                        live::refresh_now(dir);
                    }
                    (hold, fault)
                })
                .await;
            let (hold, fault) = fault;
            let _ = this.update(cx, |this, cx| match (fault, drop(hold)).0 {
                None => {
                    crate::diagnostics::note("", "Delete secret", 0., "Deleted");
                    this.say(format!("Deleted {said}"), cx)
                }
                Some(why) => {
                    // Not deleted: the row comes back.
                    this.secret_deleting.retain(|(name, project, _)| (name, project) != (&hidden.0, &hidden.1));
                    this.warn(why, cx)
                }
            });
        })
        .detach();
        cx.notify();
    }

    /// Takes a folder off the value it shares, at the person's press on its row. It only narrows
    /// who uses the value, and it is the one way out for a folder that no longer lists the secret.
    fn detach_share(&mut self, name: &str, folder: &str, around: Vec<String>, cx: &mut Context<Self>) {
        if self.mode == Mode::Demo {
            return self.say("The demo changes nothing", cx);
        }
        let (name, folder) = (name.to_string(), folder.to_string());
        cx.spawn(async move |this, cx| {
            let said = Path::new(&folder).file_name().map_or(folder.clone(), |f| f.to_string_lossy().into_owned());
            let done = cx
                .background_executor()
                .spawn(async move {
                    let hold = live::hold();
                    let done = coop(&live::find("coop"), &folder, &["__desktop-secrets", "detach", &name]);
                    for dir in &around {
                        live::refresh_now(dir);
                    }
                    (hold, done)
                })
                .await;
            let _ = this.update(cx, |this, cx| match (done.1, drop(done.0)).0 {
                true => this.say(format!("Took {said} off the value"), cx),
                false => this.warn(format!("co:op could not take {said} off the value. Nothing changed."), cx),
            });
        })
        .detach();
    }

    /// Declines an agent's request for a secret. Nothing is saved.
    fn decline_secret(&mut self, id: &str, cx: &mut Context<Self>) {
        let Some(dir) = self.secret_form.take().map(|f| f.dir) else { return };
        if self.mode == Mode::Demo {
            return self.say("The demo declines nothing", cx);
        }
        let id = id.to_string();
        cx.spawn(async move |this, cx| {
            let done = cx
                .background_executor()
                .spawn(async move {
                    let done = coop(&live::find("coop"), &dir, &["__desktop-secrets", "decline", &id]);
                    live::refresh_now(&dir);
                    done
                })
                .await;
            let _ = this.update(cx, |this, cx| match done {
                true => this.say("Declined. Nothing was saved", cx),
                false => this.warn("co:op could not decline the request", cx),
            });
        })
        .detach();
        cx.notify();
    }
}

/// The steps of a scripted check of the Secrets page (`COOP_GUI_SECRETS`), for a scratch project
/// with a throwaway config folder. Each does what one press or one typed field does.
#[cfg(feature = "shots")]
impl Shell {
    pub fn secret_step(&mut self, name: &str, value: &str, window: &mut gpui::Window, cx: &mut Context<Self>) {
        let parts: Vec<&str> = value.split('|').collect();
        let method = |m: &str| METHODS.into_iter().find(|k| *k == m).unwrap_or("GET");
        match name {
            "page" => {
                self.page = Page::Secrets;
                self.set_scope((!value.is_empty()).then(|| value.to_string()), None, cx);
            }
            "add" => {
                self.page = Page::Secrets;
                self.open_secret_add(parts[0], window, cx);
                self.secret_name.update(cx, |i, cx| i.set_text(parts.get(1).copied().unwrap_or(""), cx));
                let mut rows = Vec::new();
                for line in parts.iter().skip(2) {
                    let (m, url) = line.split_once(' ').unwrap_or(("GET", line));
                    let field = request_field(cx);
                    field.update(cx, |i, cx| i.set_text(url, cx));
                    rows.push((method(m), field));
                }
                if let Some(add) = self.secret_add.as_mut().filter(|_| !rows.is_empty()) {
                    add.rows = rows;
                }
            }
            "save-add" => self.save_secret_add(cx),
            "open" => self.open_secret(parts[0], parts.get(1).copied().unwrap_or(""), cx),
            "type" => match (self.secret_add.as_mut(), self.secret_form.as_mut()) {
                (Some(add), _) => drop(add.value.push(value)),
                (None, Some(form)) => drop(form.value.push(value)),
                _ => {}
            },
            "req" => {
                let (gi, ri) = (parts[0].parse::<usize>().unwrap_or(0), parts[1].parse::<usize>().unwrap_or(0));
                let (m, url) = parts[2].split_once(' ').unwrap_or(("GET", parts[2]));
                let field = self.secret_form.as_ref().and_then(|f| f.groups.get(gi)).and_then(|g| g.rows.get(ri)).map(|(_, f)| f.clone()).unwrap_or_else(|| request_field(cx));
                field.update(cx, |i, cx| i.set_text(url, cx));
                if let Some(group) = self.secret_form.as_mut().and_then(|f| f.groups.get_mut(gi)) {
                    match group.rows.get_mut(ri) {
                        Some(row) => row.0 = method(m),
                        None => group.rows.push((method(m), field)),
                    }
                }
            }
            "join" => self.join_secret(value, cx),
            "untick" => {
                if let Some(form) = self.secret_form.as_mut() {
                    match form.dropped.iter().position(|p| p == value) {
                        Some(at) => drop(form.dropped.remove(at)),
                        None => form.dropped.push(value.to_string()),
                    }
                }
            }
            "host" => {
                if let Some(form) = self.secret_form.as_mut() {
                    match form.picked.iter().position(|h| h == value) {
                        Some(at) => drop(form.picked.remove(at)),
                        None => form.picked.push(value.to_string()),
                    }
                }
            }
            "save" => self.save_secret(cx),
            "delete" => {
                if let Some((name, project)) = self.secret_form.as_ref().map(|f| (f.name.clone(), f.project.clone())) {
                    self.delete_secret(&name, &project, cx);
                }
            }
            "close" => self.close_secret(cx),
            "review" => self.open_approval_here(value, cx),
            "approve" => self.answer_approval(true, cx),
            "decline" => self.answer_approval(false, cx),
            _ => eprintln!("coop-gui: COOP_GUI_SECRETS has no step named {name:?}"),
        }
        if let Some(form) = self.secret_form.as_ref() {
            eprintln!("  form {} busy={} error={:?} why_not={:?} dropped={:?} adds={:?} picked={:?}", form.name, form.busy, form.error, form.why_not(cx), form.dropped, form.adds, form.picked);
        }
        if let Some(add) = self.secret_add.as_ref() {
            eprintln!("  add busy={} error={:?}", add.busy, add.error);
        }
        cx.notify();
    }

    /// One line on where the secret forms stand, for the scripted check's log.
    pub fn secret_trace(&self) -> String {
        let form = self.secret_form.as_ref().map(|f| format!("form {} busy={} error={:?}", f.name, f.busy, f.error)).unwrap_or_else(|| "no form".into());
        format!("page={:?} approval={:?} {form}", self.page, self.approval)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    /// A form of project `a` with nothing saved, typed or ticked.
    fn form(cx: &mut gpui::App) -> SecretForm {
        SecretForm {
            project: "a".into(),
            dir: "/p/a".into(),
            name: "GH_TOKEN".into(),
            digest: String::new(),
            also: Vec::new(),
            saved: false,
            picked: Vec::new(),
            was: Vec::new(),
            dropped: Vec::new(),
            adds: Vec::new(),
            joins: Vec::new(),
            own: Vec::new(),
            value: SecretValue::new(),
            sent: 0,
            chip: Default::default(),
            focus: cx.focus_handle(),
            busy: false,
            error: None,
            opened: 0,
            then_approve: false,
            focus_wanted: false,
            inline: None,
            groups: Vec::new(),
            picking: (0, 0),
        }
    }

    fn group(project: &str, lines: &[&str], other: bool) -> RequestGroup {
        RequestGroup { projects: vec![(project.to_string(), format!("/p/{project}"))], lines: lines.iter().map(|l| l.to_string()).collect(), rows: Vec::new(), fixed: true, others: if other { vec![project.to_string()] } else { Vec::new() } }
    }

    #[test]
    fn a_save_keeps_a_saved_site_no_project_file_lists() {
        let app = gpui::TestAppContext::single();
        app.update(|cx| {
            let mut f = form(cx);
            f.saved = true;
            f.was = vec!["api.x.dev".into(), "old.x.dev".into(), "b.dev".into()];
            f.picked = f.was.clone();
            f.also = vec![("b".into(), "/p/b".into(), String::new())];
            f.groups = vec![group("a", &["GET https://api.x.dev/v1/**"], false), group("b", &["GET https://b.dev/**"], false)];
            // No file lists old.x.dev, so it stays. Both listed sites are saved and stay.
            assert_eq!(f.final_hosts(cx), ["api.x.dev", "b.dev", "old.x.dev"]);
            assert!(!f.hosts_changed(cx));
            // A project that leaves takes the site only its file lists with it.
            f.dropped = vec!["b".into()];
            assert_eq!(f.final_hosts(cx), ["api.x.dev", "old.x.dev"]);
            // A site a file lists that the value was never saved for still needs the tick.
            f.dropped.clear();
            f.groups.push(group("a", &["GET https://new.dev/**"], false));
            assert!(!f.final_hosts(cx).contains(&"new.dev".to_string()));
        });
    }

    #[test]
    fn a_form_read_again_stays_in_its_card() {
        let app = gpui::TestAppContext::single();
        app.update(|cx| {
            let mut old = form(cx);
            old.inline = Some((7, 2, 0));
            old.then_approve = true;
            let fresh = old.reread_from(form(cx));
            assert_eq!((fresh.inline, fresh.then_approve), (Some((7, 2, 0)), true));
        });
    }

    #[test]
    fn a_project_cannot_be_ticked_onto_a_value_that_is_not_saved() {
        let app = gpui::TestAppContext::single();
        app.update(|cx| {
            let mut f = form(cx);
            f.picked = vec!["api.x.dev".into()];
            f.also = vec![("b".into(), "/p/b".into(), String::new())];
            // One project unticked and another ticked, with no value saved or typed.
            f.dropped = vec!["b".into()];
            f.adds = vec!["c".into()];
            assert_eq!(f.why_not(cx), Some("Type or paste the value"));
            // The untick alone only takes the project's entry out, and needs no value.
            f.adds.clear();
            assert_eq!(f.why_not(cx), None);
            // With a value typed the tick is saved with it.
            f.adds = vec!["c".into()];
            assert!(f.value.push("12345678"));
            assert_eq!(f.why_not(cx), None);
        });
    }

    #[test]
    fn a_listing_is_done_only_when_coop_says_so() {
        assert_eq!(listed(br#"{"listed":true}"#, "listed"), Ok(()));
        assert_eq!(listed(br#"{"error":"The project already lists a secret by this name."}"#, "listed"), Err(Some("The project already lists a secret by this name.".to_string())));
        assert_eq!(listed(br#"{"listed":false}"#, "listed"), Err(None));
        assert_eq!(listed(b"", "listed"), Err(None));
        assert_eq!(listed(b"listed", "listed"), Err(None));
        assert_eq!(listed(br#"{"unlisted":true}"#, "unlisted"), Ok(()));
        assert_eq!(listed(br#"{"listed":true}"#, "unlisted"), Err(None));
    }

    #[test]
    fn a_typed_value_is_bounded_and_wiped() {
        let mut value = SecretValue::new();
        let room = value.0.capacity();
        assert!(value.push("pä"));
        assert_eq!(value.chars(), 2);
        value.pop();
        assert_eq!((value.chars(), value.0.as_slice()), (1, b"p".as_slice()));
        // The removed character's two bytes are overwritten, not only cut off.
        // SAFETY: the buffer keeps its capacity, and both bytes were initialized by the push.
        assert_eq!(unsafe { std::slice::from_raw_parts(value.0.as_ptr().add(1), 2) }, [0, 0]);
        // One byte too many adds nothing, and the buffer never moves.
        assert!(!value.push(&"x".repeat(VALUE_LIMIT)));
        assert!(value.push(&"x".repeat(VALUE_LIMIT - 1)));
        assert_eq!((value.0.len(), value.0.capacity()), (VALUE_LIMIT, room));
        let at = value.0.as_ptr();
        value.clear();
        assert!(value.is_empty());
        // SAFETY: the buffer is still allocated with this capacity; clear only reset its length.
        assert!(unsafe { std::slice::from_raw_parts(at, VALUE_LIMIT) }.iter().all(|b| *b == 0));
    }

    #[test]
    fn a_secret_s_state_says_what_the_person_still_has_to_do() {
        let entry = |saved, covered, approved, optional| SecretEntry { saved, covered, approved, optional, ..Default::default() };
        assert_eq!(state(&entry(false, false, false, false)).0, "Needs a value");
        assert_eq!(state(&entry(false, false, false, true)).0, "No value (optional)");
        assert_eq!(state(&entry(true, false, true, false)).0, "Saved for other sites");
        assert_eq!(state(&entry(true, true, false, false)).0, "Waits for approval");
        assert_eq!(state(&entry(true, true, true, false)).0, "Ready");
    }

    #[test]
    fn the_form_offers_asked_hosts_then_saved_ones_once() {
        let entry = SecretEntry { hosts: vec!["api.x.dev".into()], saved_hosts: vec!["api.x.dev".into(), "x.dev".into()], ..Default::default() };
        let other = SecretEntry { hosts: vec!["y.dev".into(), "api.x.dev".into()], ..Default::default() };
        assert_eq!(offered(&[&entry, &other]), [&"api.x.dev".to_string(), &"y.dev".to_string(), &"x.dev".to_string()]);
    }

    #[test]
    fn a_name_has_one_row_per_value_and_one_for_the_projects_without() {
        let entry = |saved: bool, shares: &[&str]| SecretEntry { name: "GH_TOKEN".into(), saved, shares: shares.iter().map(|s| s.to_string()).collect(), ..Default::default() };
        let project = |name: &str, e: SecretEntry| Project { name: name.into(), path: format!("/p/{name}"), secrets: Some(Secrets { entries: vec![e], asks: Vec::new() }), ..Default::default() };
        let w = World {
            projects: vec![
                project("a", entry(true, &["/p/c", "/gone/x"])),
                project("b", entry(true, &[])),
                project("c", entry(true, &["/p/a", "/gone/x"])),
                project("d", entry(false, &[])),
                project("e", entry(false, &[])),
            ],
            ..Default::default()
        };
        let rows = named(&w, None);
        let who = |n: &Named| n.listed.iter().map(|(p, _)| p.name.as_str()).collect::<Vec<_>>().join(",");
        assert_eq!(rows.iter().map(who).collect::<Vec<_>>(), ["a,c", "b", "d,e"]);
        assert_eq!(rows[0].shares, ["/gone/x"]);
        assert_eq!(rows[0].others.len(), 3);
        assert!(rows[2].saved().is_none());
        // A selected project keeps the row it is in.
        assert_eq!(named(&w, Some("c")).iter().map(who).collect::<Vec<_>>(), ["a,c"]);
    }

    #[test]
    fn a_request_url_says_its_fault_as_coop_would() {
        for good in ["", "https://api.github.com/", "https://api.github.com/**", "https://api.github.com/repos/*/issues", "https://*.example.com/v1/x"] {
            assert_eq!(url_fault(good), None, "{good}");
        }
        for (bad, says) in [
            ("example.com", "https://"),
            ("https://example", "Name the site"),
            ("https://example.com", "Add a path"),
            ("https://example.com:8443/x", "port"),
            ("https://example.com/x?y=1", "query"),
            ("https://example.com/x/", "last /"),
            ("https://example.com/a//b", "empty segment"),
            ("https://example.com/a*/b", "whole segments"),
            ("https://example.com/a%20b", "ASCII"),
        ] {
            assert!(url_fault(bad).is_some_and(|fault| fault.contains(says)), "{bad}: {:?}", url_fault(bad));
        }
    }
}
