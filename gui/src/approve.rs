//! A `coop approve` review for the side panel of the Network page.
//!
//! coop prints the review a terminal would show as JSON with `coop approve --json`, with a digest
//! of everything a yes saves, and saves it with `coop approve --digest <digest> --yes` only while
//! the review still has that digest. So the panel shows exactly what a yes saves, and a request
//! that changed after it was shown is refused instead of approved. Only an explicit approval
//! runs the second command, including Save and approve for a previewed mode change.
//!
//! A project whose services have no network rules gets coop's offer to add them (`service_rules`):
//! a yes writes them to `.agent/project.yaml` and approves them. A save can leave another review
//! waiting, as a terminal asks the access first and the rules after, so the session reads the next one.
//!
//! A review with `box.ssh` questions after the yes (`ssh_after_yes`) asks them after the person's
//! Approve, as a terminal does: coop reads the servers' host keys only then, with
//! `coop approve --digest <digest> --host-keys`, the panel shows them and asks which to trust, and the
//! save passes the answers with the keys' own digest, so it pins only the keys shown.
//!
//! A launch coop refuses because hidden files stay readable under another letter case has its own
//! review, `coop approve --case-exposure --json`. A session made with `start_files` reads and saves
//! with that flag, so the panel shows the paths in coop's display text and a yes saves that digest.
//! Whether that review waits is coop's answer to the same command (`probe_files`), asked after a
//! launch failed: never a guess from what a launch printed, which an agent or a dev server writes too.
//!
//! The changes boxes propose to the files Claude Code runs on this computer (`host_files`) are a
//! review of their own inside the same document, with their own digest. The panel draws them as
//! their own section and answers them with `coop approve --host-files-digest <digest> --yes` or
//! `--no`, apart from the access review: neither answer carries the other's digest.
//!
//! A review coop can answer only at a terminal (`needs_terminal`: a path JSON cannot carry) goes to
//! `coop approve` in the window's console.

use std::path::PathBuf;
use std::process::{Command, Stdio};
use std::sync::atomic::AtomicBool;
use std::sync::{Arc, Mutex};

use serde_json::Value;

use crate::live::{self, list, text};

pub mod lfs;
mod settings;
pub use settings::Settings;

pub struct Session {
    pub project: String,
    /// The project's folder; empty for the simulated data, which runs no command.
    dir: String,
    /// The coop it runs.
    program: PathBuf,
    /// The file-access review (`--case-exposure`), not the network one.
    files: bool,
    state: Mutex<State>,
    /// The window has shown this session's end.
    pub told: AtomicBool,
}

#[derive(Default)]
struct State {
    settings: Option<Settings>,
    settings_saved: bool,
    editing: Option<&'static str>,
    /// `coop approve --json`, once it has printed.
    doc: Option<Value>,
    /// Why it printed no review.
    failed: Option<String>,
    /// The yes is being saved.
    saving: bool,
    /// What coop said after the answer, and whether it saved the review.
    after: Vec<String>,
    done: Option<bool>,
    /// The person declined.
    declined: bool,
    /// What coop said after each review saved before the one shown, in order.
    earlier: Vec<String>,
    /// The person said yes to the review shown; its box.ssh questions follow.
    said_yes: bool,
    /// Each box.ssh question answered since, with its words and the answer.
    ssh: Vec<(Ssh, String, bool)>,
    /// `coop approve --digest <digest> --host-keys`, once it has printed, and whether it is running.
    keys: Option<Value>,
    reading: bool,
    /// The host keys the simulated data reads after the yes.
    simulated_keys: Option<Value>,
    /// The answer to the proposed host files that coop is applying now.
    files_answer: Option<bool>,
    /// The same press also answers the access review, once coop did what it said of the files.
    files_then_access: bool,
    /// What coop said after the last answer to them, and whether it did what was asked.
    files_after: Vec<String>,
    files_ok: Option<bool>,
    /// An answer to them finished since the window last asked.
    files_answered: bool,
    /// The arguments of the last answer to them, for the self-test.
    files_args: Vec<String>,
    /// The proposed files changed under the person while another answer was saved: Apply waits
    /// until they say they read the new ones.
    files_moved: bool,
    /// The tracked file coop is showing to boxes or hiding again now, and why it refused the last.
    hidden_busy: Option<String>,
    hidden_failed: Option<String>,
    /// An answer about one finished since the window last asked.
    hidden_answered: bool,
    /// The arguments of the last one, for the self-test.
    hidden_args: Vec<String>,
    lfs: lfs::LfsFiles,
}

/// A box.ssh question a terminal asks after the yes.
#[derive(Clone, PartialEq, Debug)]
enum Ssh {
    /// Use the one key the SSH agent holds now for this host:port.
    AgentKey(String),
    /// Trust the host keys that match known_hosts or are new to it.
    Trust,
    /// Also trust this host:port's keys that differ from known_hosts.
    Changed(String),
}

/// One line of the review.
#[derive(Clone)]
pub struct Row {
    /// '+' for what a yes adds, '-' for what it removes, ' ' for everything else.
    pub mark: char,
    /// How far in it sits, in levels below the section.
    pub depth: usize,
    pub text: String,
}

/// A section of the review.
#[derive(Clone, Default)]
pub struct Part {
    pub title: String,
    pub legend: String,
    pub rows: Vec<Row>,
}

/// One change a box proposes to a file that runs on this computer.
#[derive(Clone, Default)]
pub struct FileChange {
    /// What kind of an agent's own file it is, such as "settings"; empty for a project's file.
    pub kind: String,
    /// A fork whose loop applies the entire Git update on resume.
    pub rebase_fork: String,
    pub fork_review: bool,
    pub session_update: bool,
    pub worker_task: String,
    pub setup: bool,
    /// The path as coop prints it for a person, and create, modify, delete or mode.
    pub path: String,
    pub operation: String,
    /// coop refuses it or cannot apply it: shown with the reason, and no part of the answer.
    pub left_out: bool,
    /// Whose session changed a personal file, such as "codex account work", and where its full
    /// text is on this computer when the review does not show it.
    pub origin: String,
    pub location: String,
    pub rows: Vec<Row>,
}

impl State {
    /// A review read again replaces the one drawn. When the proposed host files in it are not the
    /// ones the person was looking at, a yes to them waits for a new look.
    fn take_review(&mut self, doc: Value) {
        let was = self.doc.as_ref().map(host_files_digest).unwrap_or_default();
        if !was.is_empty() && !host_files_changes(&doc).is_empty() && host_files_digest(&doc) != was {
            self.files_moved = true;
        }
        self.doc = Some(doc);
    }
}

/// The proposed changes to files that run on this computer, answered apart from the access.
#[derive(Clone, Default)]
pub struct HostFiles {
    /// The changes of every group, one group after the other.
    pub changes: Vec<FileChange>,
    /// How many of them a yes writes.
    pub applicable: usize,
    /// The answer coop is applying now.
    pub busy: Option<bool>,
    /// What coop said after the last answer, and whether it did what was asked.
    pub after: Vec<String>,
    pub ok: Option<bool>,
    /// The changes are not the ones drawn before the last answer to the access review, so a yes
    /// waits until the person says they read them.
    pub moved: bool,
}

/// One file Git tracks that boxes do not see, because its name looks like a secret, or that they
/// see since a person showed it to them.
#[derive(Clone, Default)]
pub struct HiddenFile {
    /// The path an answer names, and the same as coop prints it for a person.
    pub path: String,
    pub display: String,
    /// The content the answer is about: coop refuses it once the file holds anything else.
    digest: String,
    /// Boxes can read this content.
    pub shown: bool,
    /// Another content was shown, so the file is hidden again and waits for the person.
    pub changed: bool,
    /// It was shown, and no approval can show what is there now.
    pub gone: bool,
    pub private_key: bool,
    /// More than a certificate: a private key, or another name for a secret such as `.env`.
    pub secret: bool,
    pub size: u64,
}

impl HiddenFile {
    /// Which version the row is about: its size and the start of its digest.
    pub fn version(&self) -> String {
        let digest: String = self.digest.chars().take(12).collect();
        if self.gone { digest } else { format!("{} · {digest}", crate::model::fmt_bytes(self.size as f64)) }
    }
}

/// The tracked files with secret-looking names, each answered on its own.
#[derive(Clone, Default)]
pub struct HiddenFiles {
    pub files: Vec<HiddenFile>,
    /// How many more there are than coop listed.
    pub more: u64,
    /// The path of the one coop is saving now.
    pub busy: Option<String>,
    /// Why coop refused the last answer.
    pub failed: Option<String>,
    /// Why coop could not list the files.
    pub unread: Option<String>,
    /// That is because coop's record of the approvals is damaged, which a reset answers.
    pub damaged: bool,
}

impl HiddenFiles {
    /// How many wait for the person: shown before, and changed since.
    pub fn waiting(&self) -> usize {
        self.files.iter().filter(|f| f.changed).count()
    }
}

/// What the panel draws.
#[derive(Clone, Default)]
pub struct Review {
    pub hidden_files: HiddenFiles,
    /// The Git LFS files boxes get as pointers, once the hidden files panel asked for them.
    pub lfs: lfs::LfsFiles,
    /// The files boxes propose to change, while any wait or an answer to them is shown.
    pub host_files: Option<HostFiles>,
    pub settings: Option<Settings>,
    pub settled: bool,
    pub loaded: bool,
    /// coop refused or failed before it printed any review: there is nothing to show.
    pub unread: bool,
    pub service_rules: bool,
    pub parts: Vec<Part>,
    /// The network access a first approval gives, which no earlier approval holds.
    pub first_mode: Option<String>,
    /// Questions already answered, with the answer.
    pub answered: Vec<(String, bool)>,
    /// The question that waits for the person's answer.
    pub question: Option<String>,
    /// Why only `coop approve` at a terminal can answer this review.
    pub needs_terminal: Option<String>,
    /// What only a person can do, in the project's file, when coop has no rule to offer.
    pub by_hand: Vec<String>,
    /// The project services coop offers a rule for with no known port (`<port>` in the rule to
    /// paste), by the label coop names: the panel asks for each port.
    pub port_services: Vec<String>,
    /// The yes button's words.
    pub yes: &'static str,
    /// What coop said after each review this session saved before this one.
    pub earlier: Vec<String>,
    /// What coop said after the answer: its result, or its reason for refusing.
    pub after: Vec<String>,
    pub done: Option<bool>,
    /// What coop is doing while no question waits, such as reading host keys.
    pub working: Option<&'static str>,
    /// The review asks for file access and nothing else.
    pub files_only: bool,
    /// Every question is shown above its buttons, the first too, and they answer No and Yes: a
    /// review whose headline is not its question, such as coop up's.
    pub asks: bool,
}

impl Review {
    /// Keep the last preview on screen while coop computes its replacement.
    pub fn settings_preview(&self) -> Option<&Settings> {
        self.settings.as_ref().filter(|s| s.changed() || self.working.is_some())
    }
}

/// The questions the two buttons answer. coop asks them in these words at a terminal, one for each
/// part of the review; the panel asks once when several wait.
const QUESTION: &str = "Approve this access for new runs and running editor sessions?";
const RULES_QUESTION: &str = "Add these rules and approve them for new runs and running editor sessions?";
/// coop's question when only file access waits (netCaseExposurePrompt, internal/cli/net_approve.go).
const FILES_QUESTION: &str = "Remember this file access for future runs and service starts using mount protection?";
/// What approving file access does, under its paths.
const FILES_NOTE: &str = "Where co:op hides files with mount protection, such as on Apple Container, a box could read these under another letter case. With eBPF protection they stay hidden. Approving accepts this for new runs and service starts.";
/// The flag of coop's file-access review.
pub const FILES_FLAG: &str = "--case-exposure";
const USES_QUESTION: &str = "Approve these dependencies for coop up and new runs?";
const ACCOUNTS_QUESTION: &str = "Allow these project settings to select the listed accounts?";
const FOLDERS_QUESTION: &str = "Allow boxes to read and write the computer’s copies of these folders?";
const MCP_QUESTION: &str = "Run these MCP servers in this project’s boxes?";
const ALL_QUESTION: &str = "Approve all of the above for this project?";
/// coop's questions after the yes, in its words.
const TRUST_QUESTION: &str = "Trust these host keys?";
const READING_KEYS: &str = "Reading the servers’ host keys…";

impl Session {
    /// Reads the project's review with `coop approve --json` in `dir`, in the background.
    pub fn start(project: &str, dir: &str) -> Arc<Session> {
        Session::start_with(project, dir, live::find("coop"))
    }

    /// Reads the project's file-access review with `coop approve --case-exposure --json`.
    pub fn start_files(project: &str, dir: &str) -> Arc<Session> {
        Session::start_as(project, dir, live::find("coop"), true)
    }

    fn start_with(project: &str, dir: &str, program: PathBuf) -> Arc<Session> {
        Session::start_as(project, dir, program, false)
    }

    fn start_as(project: &str, dir: &str, program: PathBuf, files: bool) -> Arc<Session> {
        let session = Arc::new(Session {
            project: project.to_string(),
            dir: dir.to_string(),
            program,
            files,
            state: Mutex::new(State::default()),
            told: AtomicBool::new(false),
        });
        let shared = session.clone();
        std::thread::spawn(move || {
            let read = shared.read_review();
            // The file-access review changes no network setting, so it offers none.
            let settings = if shared.files { Err(String::new()) } else { shared.read_settings() };
            let mut state = shared.lock();
            match settings {
                _ if shared.files => {}
                Ok(settings) => state.settings = Some(settings),
                Err(why) if read.as_ref().is_ok_and(|doc| !pending(doc) && !doc["service_rules"].is_object()) => {
                    state.failed = Some(why);
                    state.done = Some(false);
                }
                Err(_) => {} // An older CLI can still answer the original approval.
            }
            match read {
                Ok(doc) => state.take_review(doc),
                Err(why) => {
                    state.failed = Some(why);
                    if state.settings.is_none() {
                        state.done = Some(false);
                    }
                }
            }
        });
        session
    }

    /// A session that runs no command, on a review the simulated data made.
    pub fn simulated(project: &str, doc: Option<Value>) -> Arc<Session> {
        Session::simulated_with_keys(project, doc, None)
    }

    /// The same, with the host keys its servers offer after the yes.
    pub fn simulated_with_keys(project: &str, doc: Option<Value>, keys: Option<Value>) -> Arc<Session> {
        Arc::new(Session {
            project: project.to_string(),
            dir: String::new(),
            program: PathBuf::new(),
            files: false,
            state: Mutex::new(State { settings: doc.as_ref().map(Settings::simulated), doc, simulated_keys: keys, ..Default::default() }),
            told: AtomicBool::new(false),
        })
    }

    /// A simulated file-access review: it has no network settings.
    pub fn simulated_files(project: &str, doc: Value) -> Arc<Session> {
        Arc::new(Session {
            project: project.to_string(),
            dir: String::new(),
            program: PathBuf::new(),
            files: true,
            state: Mutex::new(State { doc: Some(doc), ..Default::default() }),
            told: AtomicBool::new(false),
        })
    }

    /// The same, as it is while coop saves the yes, for the shot hooks: the real save takes a
    /// moment, the simulated one none.
    pub fn simulated_saving(project: &str, doc: Option<Value>) -> Arc<Session> {
        let session = Session::simulated(project, doc);
        {
            let mut state = session.lock();
            state.said_yes = true;
            state.saving = true;
        }
        session
    }

    /// The same, after coop refused the review `doc` (None: before printing one) with `why`, for
    /// the shot hooks.
    pub fn simulated_refused(project: &str, doc: Option<Value>, why: &str) -> Arc<Session> {
        let session = Session::simulated(project, doc);
        {
            let mut state = session.lock();
            state.failed = Some(why.to_string());
            state.done = Some(false);
        }
        session
    }

    fn lock(&self) -> std::sync::MutexGuard<'_, State> {
        self.state.lock().unwrap_or_else(|e| e.into_inner())
    }

    /// The person's answer to the question shown. A no to the review saves nothing; a yes saves it
    /// by its digest once its box.ssh questions, if any, are answered too.
    pub fn answer(self: &Arc<Session>, yes: bool) {
        let read = {
            let mut state = self.lock();
            if !state.doc.as_ref().is_some_and(pending)
                || state.done.is_some()
                || state.saving
                || state.editing.is_some()
                || state.failed.is_some()
                || state.settings.as_ref().is_some_and(Settings::changed)
            {
                return;
            }
            if state.said_yes {
                let Some((question, words)) = next_ssh(&state) else { return };
                state.ssh.push((question, words, yes));
                None
            } else if !yes {
                state.declined = true;
                state.after = vec!["Nothing was approved.".into()];
                state.done = Some(false);
                return;
            } else {
                state.said_yes = true;
                // The servers' host keys are read only now, after the yes: the project file chose them.
                let doc = state.doc.clone().unwrap_or_default();
                if !reads_host_keys(&doc) {
                    None
                } else if self.dir.is_empty() {
                    state.keys = state.simulated_keys.clone();
                    None
                } else {
                    state.reading = true;
                    Some(digest(&doc))
                }
            }
        };
        if let Some(digest) = read {
            let shared = self.clone();
            std::thread::spawn(move || {
                let out = shared.coop(&shared.args(&["--digest", &digest, "--host-keys"]));
                {
                    let mut state = shared.lock();
                    state.reading = false;
                    match out {
                        Ok((true, stdout, _)) => match serde_json::from_str::<Value>(&stdout) {
                            Ok(keys) => state.keys = Some(keys),
                            Err(_) => {
                                state.after = vec!["coop approve --host-keys printed no host keys.".into()];
                                state.done = Some(false);
                            }
                        },
                        Ok((false, stdout, stderr)) => {
                            state.after = vec![
                                crate::model::command_failure(stdout.as_bytes(), stderr.as_bytes())
                                    .unwrap_or_else(|| "co:op could not read the host keys.".into()),
                            ];
                            state.done = Some(false);
                        }
                        Err(err) => {
                            state.after = vec![format!("Could not run coop: {err}")];
                            state.done = Some(false);
                        }
                    }
                }
                shared.save_when_answered();
            });
        }
        self.save_when_answered();
    }

    /// Saves the review once every question about it is answered and its host keys are read.
    fn save_when_answered(self: &Arc<Session>) {
        let args = {
            let mut state = self.lock();
            if !state.said_yes || state.done.is_some() || state.saving || state.reading || next_ssh(&state).is_some() {
                return;
            }
            let doc = state.doc.clone().unwrap_or_default();
            if self.dir.is_empty() {
                state.after = simulated_after(&doc, &state.ssh);
                state.done = Some(true);
                return;
            }
            state.saving = true;
            let mut args = save_args(&doc, state.keys.as_ref(), &state.ssh);
            if self.files {
                args.insert(1, FILES_FLAG.into());
            }
            args
        };
        let shared = self.clone();
        std::thread::spawn(move || {
            let args: Vec<&str> = args.iter().map(String::as_str).collect();
            let out = shared.coop(&args);
            // A terminal would ask its next question now, such as the rules after the access. It is
            // read while the panel still shows the save, so the buttons of the review just saved
            // never come back in between.
            let next = match &out {
                Ok((true, _, _)) => shared.read_review().ok().filter(|doc| pending(doc) || doc["service_rules"].is_object()),
                _ => None,
            };
            let lines = |text: &str| {
                text.lines()
                    .map(|l| crate::model::plain_line(l).trim().trim_start_matches(['✓', '✗']).trim().to_string())
                    .filter(|l| !l.is_empty())
                    .collect::<Vec<_>>()
            };
            // A line for each part the yes saved, a ✓ or a ⚠ for hosts it left out. A blank line then
            // comes before what coop says about the next review.
            let saved = |text: &str| lines(text.trim_start_matches('\n').split("\n\n").next().unwrap_or(""));
            let settings = next.as_ref().filter(|_| !shared.files).and_then(|_| shared.read_settings().ok());
            let mut state = shared.lock();
            state.saving = false;
            match out {
                Ok((ok, stdout, stderr)) => {
                    let mut after = if ok { lines(&format!("{stdout}\n{stderr}")) } else { lines(&stderr) };
                    if after.is_empty() {
                        after = vec![if ok { "Approved".into() } else { "co:op saved nothing.".into() }];
                    }
                    match next {
                        Some(doc) => {
                            let done = saved(&stderr);
                            if done.is_empty() {
                                state.earlier.push(after.swap_remove(0));
                            }
                            state.earlier.extend(done);
                            state.take_review(doc);
                            state.settings = settings;
                            state.said_yes = false;
                            state.ssh.clear();
                            state.keys = None;
                        }
                        None => {
                            state.after = after;
                            state.done = Some(ok);
                        }
                    }
                }
                Err(err) => {
                    state.after = vec![format!("Could not run coop: {err}")];
                    state.done = Some(false);
                }
            }
        });
    }

    /// The review as coop printed it, for the shot hooks.
    pub fn doc(&self) -> Option<Value> {
        self.lock().doc.clone()
    }

    /// The settings the review showed, also after the answer: for a panel that keeps its shape
    /// until the window closes it.
    pub fn shown_settings(&self) -> Option<Settings> {
        self.lock().settings.clone()
    }

    pub fn take_settings_saved(&self) -> bool {
        std::mem::take(&mut self.lock().settings_saved)
    }

    pub fn done(&self) -> Option<bool> {
        self.lock().done
    }

    /// The same success condition as the review panel, without rebuilding
    /// its file diffs and rule lists on every frame.
    pub fn approved(&self) -> bool {
        let state = self.lock();
        state.done == Some(true) && state.failed.is_none()
    }

    /// The person pressed Decline: nothing was approved, by their choice.
    pub fn declined(&self) -> bool {
        self.lock().declined
    }

    /// The person's answer to the proposed host files: apply the ones coop can apply, or decline
    /// them. It is saved by the files' own digest, apart from the access review, and the review is
    /// read again after it.
    pub fn answer_host_files(self: &Arc<Session>, yes: bool) {
        let args = {
            let mut state = self.lock();
            let Some(doc) = state.doc.as_ref() else { return };
            let args = host_files_args(doc, yes);
            if args.is_empty() {
                return;
            }
            let applied = host_files_changes(doc).iter().filter(|c| !c.left_out).count();
            // A yes is to the changes the person read, never to ones swapped in under the button.
            if state.files_answer.is_some() || (yes && (applied == 0 || state.files_moved)) {
                return;
            }
            state.files_moved = false;
            state.files_args = args.concat();
            state.files_after.clear();
            state.files_ok = None;
            if self.dir.is_empty() {
                state.files_after = vec![if yes { format!("Files applied: {applied}") } else { FILES_DECLINED.into() }];
                state.files_ok = Some(true);
                state.files_answered = true;
                if let Some(doc) = state.doc.as_mut().and_then(Value::as_object_mut) {
                    doc.remove("host_files");
                    doc.remove("more_host_files");
                }
                return;
            }
            state.files_answer = Some(yes);
            args
        };
        let shared = self.clone();
        std::thread::spawn(move || {
            // Every group gets its answer. One that coop refuses never undoes or stops the others.
            let (mut said, mut refused) = (Vec::new(), None);
            for args in &args {
                let args: Vec<&str> = args.iter().map(String::as_str).collect();
                match shared.coop(&args) {
                    Ok((true, stdout, stderr)) => said.extend(said_lines(&format!("{stdout}\n{stderr}"))),
                    Ok((false, stdout, stderr)) => {
                        refused.get_or_insert(crate::model::command_failure(stdout.as_bytes(), stderr.as_bytes()).unwrap_or_else(|| "co:op applied nothing.".into()));
                    }
                    Err(err) => {
                        refused.get_or_insert(format!("Could not run coop: {err}"));
                    }
                }
            }
            // What still waits, read before the panel changes: the section then shows the result
            // and the new review in one step.
            let next = shared.read_review().ok();
            let mut state = shared.lock();
            // coop answers only the reviews it showed: with nothing saved, another digest means the
            // files changed.
            let was = state.doc.as_ref().map(host_files_digest).unwrap_or_default();
            let moved = said.is_empty() && next.as_ref().is_some_and(|doc| host_files_digest(doc) != was);
            state.files_answer = None;
            state.files_answered = true;
            (state.files_after, state.files_ok) = match refused {
                None => (files_said(said, yes), Some(true)),
                Some(_) if moved => (vec![FILES_CHANGED.into()], Some(false)),
                Some(why) if said.is_empty() => (vec![why], Some(false)),
                Some(why) => (files_said(said, yes).into_iter().chain([why]).collect(), Some(false)),
            };
            // Only this section is replaced: the access review beside it keeps the digest shown.
            if let Some(next) = next {
                match state.doc.as_mut().and_then(Value::as_object_mut) {
                    Some(doc) => {
                        for key in ["host_files", "more_host_files"] {
                            match next.get(key).filter(|v| !v.is_null()).cloned() {
                                Some(files) => drop(doc.insert(key.into(), files)),
                                None => drop(doc.remove(key)),
                            }
                        }
                    }
                    None => state.doc = Some(next),
                }
            }
            drop(state);
            shared.access_after_files(yes);
        });
    }

    /// One press for all the panel lists: the proposed files by their own digest, then the access by
    /// its own. The access waits while the files' answer fails, so nothing is half done unseen.
    pub fn answer_all(self: &Arc<Session>, yes: bool) {
        {
            let mut state = self.lock();
            if state.files_answer.is_some() {
                return;
            }
            // A question after the yes, such as a server's host key, is about the access alone.
            let listed = !state.said_yes && state.done.is_none() && state.doc.as_ref().is_some_and(|doc| !host_files_digest(doc).is_empty());
            let changes = state.doc.as_ref().map(host_files_changes).unwrap_or_default();
            if !listed || changes.is_empty() || (yes && changes.iter().all(|c| c.left_out)) {
                drop(state);
                return self.answer(yes);
            }
            if yes && state.files_moved {
                return;
            }
            state.files_then_access = true;
        }
        self.answer_host_files(yes);
        if self.dir.is_empty() {
            self.access_after_files(yes);
        }
    }

    fn access_after_files(self: &Arc<Session>, yes: bool) {
        let go = {
            let mut state = self.lock();
            std::mem::take(&mut state.files_then_access) && state.files_ok == Some(true)
        };
        if go {
            self.answer(yes);
        }
    }

    /// The person read the proposed files that replaced the ones they had read: Apply works again.
    pub fn read_host_files_again(&self) {
        self.lock().files_moved = false;
    }

    /// An answer to the proposed host files finished since the last call.
    pub fn take_host_files_answered(&self) -> bool {
        std::mem::take(&mut self.lock().files_answered)
    }

    /// The arguments of the last answer to the proposed host files, for the self-test.
    pub fn host_files_args(&self) -> Vec<String> {
        self.lock().files_args.clone()
    }

    /// Shows one hidden file to boxes, or hides it again: for the content the panel listed, which
    /// coop checks. It answers nothing else, and the list is read again after it.
    pub fn answer_hidden_file(self: &Arc<Session>, path: &str, show: bool) {
        let args = {
            let mut state = self.lock();
            let Some(file) = state.doc.as_ref().and_then(|doc| hidden_files(doc).into_iter().find(|f| f.path == path)) else { return };
            // Only what its row offers: a file not there now cannot be shown, one already hidden has nothing to hide.
            let can = if show { !file.shown && !file.gone } else { file.shown || file.changed || file.gone };
            if state.hidden_busy.is_some() || file.digest.is_empty() || !can {
                return;
            }
            let args = hidden_file_args(&file, show);
            state.hidden_args = args.clone();
            state.hidden_failed = None;
            if self.dir.is_empty() {
                state.hidden_answered = true;
                let rows = state.doc.as_mut().and_then(|doc| doc["hidden_files"].as_array_mut());
                for row in rows.into_iter().flatten().filter(|r| r["path"] == path) {
                    row["approved"] = Value::Bool(show);
                    row["changed"] = Value::Bool(false);
                }
                return;
            }
            state.hidden_busy = Some(path.to_string());
            args
        };
        self.run_hidden_files(args);
    }

    /// Starts a new record of the approvals when coop's is damaged: every file is hidden after it.
    pub fn reset_hidden_files(self: &Arc<Session>) {
        let args = ["approve", "--reset-hidden-files", "--yes"].map(String::from).to_vec();
        {
            let mut state = self.lock();
            if state.hidden_busy.is_some() || !state.doc.as_ref().is_some_and(hidden_record_damaged) {
                return;
            }
            state.hidden_args = args.clone();
            state.hidden_failed = None;
            if self.dir.is_empty() {
                state.hidden_answered = true;
                if let Some(doc) = state.doc.as_mut().and_then(Value::as_object_mut) {
                    doc.remove("hidden_files_error");
                    doc.remove("hidden_files_error_reason");
                }
                return;
            }
            // No file has an empty path.
            state.hidden_busy = Some(String::new());
        }
        self.run_hidden_files(args);
    }

    /// Runs one answer about the hidden files, then reads their list again.
    fn run_hidden_files(self: &Arc<Session>, args: Vec<String>) {
        let shared = self.clone();
        std::thread::spawn(move || {
            let args: Vec<&str> = args.iter().map(String::as_str).collect();
            let failed = match shared.coop(&args) {
                Ok((true, ..)) => None,
                Ok((false, stdout, stderr)) => Some(crate::model::command_failure(stdout.as_bytes(), stderr.as_bytes()).unwrap_or_else(|| "co:op saved nothing.".into())),
                Err(err) => Some(format!("Could not run coop: {err}")),
            };
            let next = shared.read_review();
            let mut state = shared.lock();
            state.hidden_busy = None;
            state.hidden_answered = true;
            // Only this list is replaced: a review beside it keeps the digest shown.
            match (next, state.doc.as_mut().and_then(Value::as_object_mut)) {
                (Ok(mut next), Some(doc)) => {
                    for key in HIDDEN_FILES_KEYS {
                        match next.get_mut(key).map(Value::take) {
                            Some(now) => drop(doc.insert(key.into(), now)),
                            None => drop(doc.remove(key)),
                        }
                    }
                    state.hidden_failed = failed;
                }
                (Err(why), _) => state.hidden_failed = failed.or(Some(why)),
                _ => state.hidden_failed = failed,
            }
        });
    }

    /// An answer about a hidden file finished since the last call.
    pub fn take_hidden_file_answered(&self) -> bool {
        std::mem::take(&mut self.lock().hidden_answered)
    }

    /// The arguments of the last answer about a hidden file, for the self-test.
    pub fn hidden_file_args(&self) -> Vec<String> {
        self.lock().hidden_args.clone()
    }

    pub fn review(&self) -> Review {
        let state = self.lock();
        let mut review =
            Review { done: state.done, after: state.after.clone(), earlier: state.earlier.clone(), yes: "Approve", ..Default::default() };
        review.hidden_files = HiddenFiles {
            files: state.doc.as_ref().map(hidden_files).unwrap_or_default(),
            more: state.doc.as_ref().and_then(|doc| doc["more_hidden_files"].as_u64()).unwrap_or_default(),
            busy: state.hidden_busy.clone(),
            failed: state.hidden_failed.clone(),
            unread: state.doc.as_ref().and_then(|doc| doc["hidden_files_error"].as_str()).filter(|why| !why.is_empty()).map(String::from),
            damaged: state.doc.as_ref().is_some_and(hidden_record_damaged),
        };
        review.lfs = state.lfs.clone();
        // A review of its own: shown whatever the access review beside it is doing.
        let changes = state.doc.as_ref().map(host_files_changes).unwrap_or_default();
        if !changes.is_empty() || !state.files_after.is_empty() || state.files_answer.is_some() {
            review.host_files = Some(HostFiles {
                applicable: changes.iter().filter(|c| !c.left_out).count(),
                changes,
                busy: state.files_answer,
                after: state.files_after.clone(),
                ok: state.files_ok,
                moved: state.files_moved,
            });
        }
        review.loaded = state.doc.is_some() || state.failed.is_some();
        review.files_only = self.files && state.doc.as_ref().is_some_and(|doc| asked(doc) == [FILES_QUESTION]);
        // Keep the clicked preview in place through both writes.
        if state.said_yes && state.done.is_none() && state.settings.as_ref().is_some_and(Settings::changed) {
            review.settings = state.settings.clone();
            review.working = Some("Approving…");
            review.earlier.clear();
            return review;
        }
        // Shown after the yes too, where the panel cannot change them, so it keeps its shape.
        if state.done.is_none() {
            review.settings = state.settings.clone();
        }
        if let Some(working) = state.editing {
            review.working = Some(working);
            return review;
        }
        if let Some(why) = &state.failed {
            review.done = Some(false);
            review.after = vec![why.clone()];
            // A changed preview would offer Save and approve: never after a refusal.
            review.settings = review.settings.filter(|s| !s.changed());
            // The last review read stays on screen, as after a decline. Nothing in it can be
            // answered: `answer` and the settings refuse a failed session, so only Review again,
            // which reads a new review and digest, leads on.
            match &state.doc {
                Some(doc) => review.parts = parts(doc, review.settings.as_ref()),
                None => review.unread = review.settings.is_none(),
            }
            return review;
        }
        if review.settings.as_ref().is_some_and(Settings::changed) {
            return review;
        }
        let Some(doc) = &state.doc else { return review };
        review.service_rules = doc["service_rules"].is_object();
        review.parts = parts(doc, review.settings.as_ref());
        review.first_mode = first_mode(doc);
        review.port_services = port_services(doc);
        let terminal = doc.get("needs_terminal").and_then(Value::as_str).unwrap_or("").trim().to_string();
        if !pending(doc) {
            match doc.get("service_rules").filter(|o| o.is_object()) {
                // Rules coop cannot write: the person adds them, or starts without the services.
                Some(offer) if state.done.is_none() => {
                    let paste = offer.get("paste").and_then(Value::as_array).cloned().unwrap_or_default();
                    let rule = |r: &Value| r.get("rule").and_then(Value::as_str).unwrap_or("").to_string();
                    if !review.port_services.is_empty() {
                        review.by_hand.push("Type the port each service listens on, then add its rule.".into());
                    }
                    let asked = |r: &Value| r.get("service").and_then(Value::as_str).is_some_and(|l| review.port_services.iter().any(|a| a == l));
                    let left: Vec<&Value> = paste.iter().filter(|r| !asked(r)).collect();
                    if left.iter().any(|r| rule(r).contains("<port>")) {
                        review.by_hand.push(format!("Add these rules to {PROJECT_FILE} yourself, with the port each service listens on."));
                    } else if !left.is_empty() {
                        review.by_hand.push(format!("Add these rules to {PROJECT_FILE} yourself."));
                    }
                    if review.settings.is_some() && !paste.is_empty() {
                        review.by_hand.push(format!("If you don’t need these services, turn off {} above.", crate::model::PROJECT_SERVICES));
                    } else {
                        review.by_hand.extend(offer.get("turn_off").and_then(Value::as_str).map(str::to_string));
                    }
                }
                Some(_) => {}
                None => {
                    review.settled = true;
                }
            }
            return review;
        }
        if !terminal.is_empty() {
            review.needs_terminal = Some(terminal);
            return review;
        }
        let question = if offers_rules(doc) {
            review.yes = "Add and approve";
            RULES_QUESTION
        } else {
            match asked(doc).as_slice() {
                [one] => *one,
                _ => ALL_QUESTION,
            }
        };
        // The keys read after the yes come first: the questions now waiting are about them.
        if let Some(keys) = &state.keys {
            review.parts.insert(0, host_keys_part(keys));
        }
        if !state.said_yes && !state.saving && state.done.is_none() {
            review.question = Some(question.into());
            return review;
        }
        review.answered.push((question.into(), !state.declined));
        review.answered.extend(state.ssh.iter().map(|(_, words, yes)| (words.clone(), *yes)));
        if !state.saving && state.done.is_none() {
            review.question = next_ssh(&state).map(|(_, words)| words);
            review.working = state.reading.then_some(READING_KEYS);
        }
        review
    }
}

/// The network mode's name, the same in the settings row before the answer and in the review after
/// it. Its rules reach private addresses, subnets and project services as well as public sites.
pub const MODE_TITLE: &str = "Network access";

/// The section that holds coop's own sentence for why it asks.
pub const WHY_TITLE: &str = "Why approval is needed";

/// Where coop writes the rules it adds, relative to the project.
pub const PROJECT_FILE: &str = ".agent/project.yaml";

/// What a network mode allows, in one sentence.
fn mode_words(mode: &str) -> String {
    match mode {
        "filtered" => "Filtered: only approved network traffic is allowed.".to_string(),
        "open" => "Open: the box may reach any address.".to_string(),
        "none" | "offline" => "Offline: the box has no network.".to_string(),
        other => other.to_string(),
    }
}

fn first_mode(doc: &Value) -> Option<String> {
    let after = doc.get("approve").filter(|a| a.is_object())?;
    doc.get("approved").is_none_or(Value::is_null).then(|| text(after, "mode")).filter(|m| !m.is_empty()).map(|m| mode_words(&m))
}

/// Rows about one thing: a site, a secret with its requests, or a server with its key.
#[derive(Clone)]
pub struct Item {
    pub head: Row,
    pub details: Vec<Row>,
}

impl Part {
    /// The things this section lists, and its sentences about all of them.
    pub fn items(&self) -> (Vec<Item>, Vec<String>) {
        let (mut items, mut notes) = (Vec::<Item>::new(), Vec::new());
        for row in &self.rows {
            // "name · command": a command may end in a full stop, and is never a sentence of coop's.
            if row.mark == ' ' && row.depth == 0 && row.text.ends_with('.') && !row.text.contains(" · ") && row.text.split(' ').count() > 3 {
                notes.push(row.text.clone());
            } else if let Some(item) = items.last_mut().filter(|_| row.depth > 0) {
                item.details.push(row.clone());
            } else {
                items.push(Item { head: row.clone(), details: Vec::new() });
            }
        }
        (items, notes)
    }

    /// This section as what a yes changes and what it leaves as it is. Only the sections coop
    /// compares with the last approval have a second half; every other row is part of the request.
    pub fn split(&self) -> (Part, Part) {
        let compared = matches!(self.title.as_str(), MODE_TITLE | "Network rules" | "Secrets" | "SSH");
        let (items, notes) = self.items();
        let (changed, same): (Vec<_>, Vec<_>) = items.into_iter().partition(|item| {
            !compared
                || item.head.mark != ' '
                || item.details.iter().any(|d| d.mark != ' ')
                // A server coop leaves out, or whose keys it asks about after the yes.
                || (self.title == "SSH" && !item.details.is_empty())
        });
        let part = |items: Vec<Item>, notes: Vec<String>| Part {
            title: self.title.clone(),
            legend: self.legend.clone(),
            rows: notes
                .into_iter()
                .map(|text| Row { mark: ' ', depth: 0, text })
                .chain(items.into_iter().flat_map(|i| std::iter::once(i.head).chain(i.details)))
                .collect(),
        };
        if changed.is_empty() && compared { (part(changed, Vec::new()), part(same, notes)) } else { (part(changed, notes), part(same, Vec::new())) }
    }
}

fn digest(doc: &Value) -> String {
    doc.get("digest").and_then(Value::as_str).unwrap_or("").to_string()
}

/// The section's title, and what the panel says after a decline and after coop refused an answer
/// because the proposals changed.
pub const HOST_FILES_TITLE: &str = "Files that run on this computer";
const FILES_DECLINED: &str = "Files not applied.";
/// Shown over the proposed files when they are not the ones drawn before the access review was answered.
pub const FILES_MOVED: &str = "The proposed files changed while co:op saved your answer. Read them again before you apply them.";
const FILES_CHANGED: &str = "The proposed files changed after you read them, so nothing was applied. This is the new review.";

/// Every group of proposed files: the project's own, then each agent's. All of them are asked about
/// at once, and coop saves the answer to each by its own digest.
fn file_groups(doc: &Value) -> Vec<&Value> {
    doc.get("host_files").into_iter().chain(list(doc, "more_host_files")).filter(|g| g.is_object()).collect()
}

const HIDDEN_FILES_KEYS: [&str; 4] = ["hidden_files", "more_hidden_files", "hidden_files_error", "hidden_files_error_reason"];

fn hidden_record_damaged(doc: &Value) -> bool {
    doc["hidden_files_error"].is_string() && doc["hidden_files_error_reason"] == "damaged_record"
}

/// The tracked files whose names look like secrets, in the order coop printed, so an answer moves
/// no row.
fn hidden_files(doc: &Value) -> Vec<HiddenFile> {
    if doc["hidden_files_error"].is_string() {
        return Vec::new();
    }
    list(doc, "hidden_files")
        .iter()
        .filter_map(|f| {
            let words = |key: &str| f.get(key).and_then(Value::as_str).unwrap_or_default().to_string();
            let is = |key: &str| f.get(key).and_then(Value::as_bool).unwrap_or(false);
            let (path, display) = (words("path"), words("path_display"));
            // A path coop did not escape is never drawn as if it were the file's name.
            (!path.is_empty() && !display.is_empty()).then(|| HiddenFile {
                digest: words("digest"),
                shown: is("approved"),
                changed: is("changed"),
                gone: is("gone"),
                private_key: is("private_key"),
                secret: is("secret"),
                size: f.get("size").and_then(Value::as_u64).unwrap_or_default(),
                path,
                display,
            })
        })
        .collect()
}

/// `coop approve --share-file <path> --digest <digest> --yes`, with `--secret` for a private key or
/// another secret, or `--unshare-file`.
fn hidden_file_args(file: &HiddenFile, show: bool) -> Vec<String> {
    let mut args = ["approve", if show { "--share-file" } else { "--unshare-file" }, &file.path, "--digest", &file.digest, "--yes"].map(String::from).to_vec();
    if show && file.secret {
        args.push("--secret".into());
    }
    args
}

/// The digests of the proposed files, which name what a yes to them applies; empty when the review
/// has none.
fn host_files_digest(doc: &Value) -> String {
    file_groups(doc).into_iter().map(digest).filter(|d| !d.is_empty()).collect::<Vec<_>>().join(" ")
}

/// `coop approve --host-files-digest <digest> --yes` or `--no`: the answer to the proposed host
/// files and to nothing else, one for each group. A yes skips a group with nothing coop can apply.
fn host_files_args(doc: &Value, yes: bool) -> Vec<Vec<String>> {
    file_groups(doc)
        .into_iter()
        .filter(|group| !yes || group_changes(group).iter().any(|c| !c.left_out))
        .map(digest)
        .filter(|d| !d.is_empty())
        .map(|digest| ["approve", "--host-files-digest", &digest, if yes { "--yes" } else { "--no" }].map(String::from).to_vec())
        .collect()
}

/// What coop said about each group, as one result: how many files it applied, then their names.
fn files_said(said: Vec<String>, yes: bool) -> Vec<String> {
    let count = |line: &str| line.strip_prefix("Files applied: ").and_then(|n| n.parse::<usize>().ok());
    let applied: usize = said.iter().filter_map(|l| count(l)).sum();
    let mut rest: Vec<String> = Vec::new();
    for line in said {
        if count(&line).is_none() && !rest.contains(&line) {
            rest.push(line);
        }
    }
    if applied > 0 {
        rest.insert(0, format!("Files applied: {applied}"));
    } else if rest.is_empty() {
        rest.push(if yes { "Files applied".into() } else { FILES_DECLINED.into() });
    }
    rest
}

/// Each change with the lines coop read for it. A plugin folder is one change with many files, and
/// each file gets a place of its own. A change whose lines could not be read says so.
fn with_lines(changes: &[Value], read: Option<&Value>) -> Vec<Value> {
    let files = read.map(|r| list(r, "files").to_vec()).unwrap_or_default();
    let mut out = Vec::new();
    for change in changes {
        let mut own = files.iter().filter(|f| f["change"].is_string() && f["change"] == change["path"]).peekable();
        if own.peek().is_none() {
            let mut change = change.clone();
            if text(&change, "refused").is_empty() {
                let mut rows = list(&change, "diff").to_vec();
                rows.push(serde_json::json!({"kind": "note", "text": "co:op could not show the changed lines. Open the file to read them."}));
                change["diff"] = Value::Array(rows);
            }
            out.push(change);
            continue;
        }
        for file in own {
            let mut one = change.clone();
            let mut rows = if file["path"] == change["path_display"] { list(change, "diff").to_vec() } else { Vec::new() };
            rows.extend(list(file, "diff").iter().cloned());
            one["diff"] = Value::Array(rows);
            one["path_display"] = file["path"].clone();
            one["operation"] = file["operation"].clone();
            out.push(one);
        }
    }
    out
}

/// Whether the files are an agent's own settings or plugins, whose text the review leaves out.
fn lists_personal(group: &Value) -> bool {
    matches!(group["personal_kind"].as_str(), Some("settings" | "plugins"))
}

/// Each proposed change as the panel draws it: what runs the file, who proposes it, why coop
/// leaves it out when it does, and every changed line with the marks the other parts use.
fn host_files_changes(doc: &Value) -> Vec<FileChange> {
    file_groups(doc).into_iter().flat_map(group_changes).collect()
}

pub(crate) fn group_changes(files: &Value) -> Vec<FileChange> {
    list(files, "changes")
        .iter()
        .map(|c| {
            let row = |mark: char, depth: usize, text: String| Row { mark, depth, text };
            // coop escapes every string it gives for display; `drawn` holds that for any coop.
            let text = |v: &Value, k: &str| drawn(&text(v, k));
            let strings = |k: &str| list(c, k).iter().filter_map(Value::as_str).map(drawn).collect::<Vec<_>>();
            let (refused, conflict) = (text(c, "refused"), text(c, "conflict"));
            let mut rows = Vec::new();
            // The section's own sentence says what runs an agent's files, and whose they are.
            let trigger = text(c, "trigger");
            if !trigger.is_empty() && !files["personal_kind"].is_string() {
                rows.push(row(' ', 0, trigger));
            }
            if files["personal_kind"].is_string() && text(c, "operation") == "create" && text(c, "mode") == "0700" {
                rows.push(row(' ', 1, "Executable by the owner (0700)".into()));
            }
            if !refused.is_empty() {
                rows.push(row('!', 0, format!("Not applied: {refused}.")));
            }
            if !conflict.is_empty() {
                rows.push(row('!', 0, format!("Cannot be applied: {conflict}.")));
            }
            let folder = text(c, "candidate_folder");
            if !folder.is_empty() {
                rows.push(row(' ', 1, format!("proposal in {folder}")));
            }
            if c.get("applied").and_then(Value::as_bool).unwrap_or(false) {
                rows.push(row(' ', 0, "The project already holds this version.".into()));
            }
            for name in strings("names") {
                rows.push(row('!', 0, format!("These settings also run {name}, which running boxes can still write.")));
            }
            for command in strings("unread") {
                rows.push(row('!', 0, format!("co:op could not read this command to its end: {command}")));
            }
            if text(c, "operation") == "delete" && refused.is_empty() && conflict.is_empty() {
                let removed = match files["personal_kind"].as_str() {
                    _ if files["directory"].is_string() => "No longer included in the build.",
                    Some("roles" | "skills" | "commands" | "rules" | "hooks" | "plugins" | "settings") => "Future sessions stop using this file.",
                    _ => "The file is removed from the project.",
                };
                rows.push(row(' ', 0, removed.into()));
            }
            for line in list(c, "diff") {
                let said = text(&line, "text");
                rows.push(match text(&line, "kind").as_str() {
                    "add" => row('+', 0, said),
                    "remove" => row('-', 0, said),
                    "gap" => row('$', 0, "⋯".into()),
                    "note" => row(' ', 1, said),
                    // '$': a line both versions hold, in the fixed font whatever it ends with.
                    _ => row('$', 0, said),
                });
            }
            FileChange { session_update: files["session_update"].as_bool().unwrap_or(false), setup: files["setup"].as_bool().unwrap_or(false), worker_task: files["worker_task"].as_str().map(drawn).unwrap_or_default(), fork_review: files["fork_review"].as_bool().unwrap_or(false), rebase_fork: files["rebase_fork"].as_str().map(drawn).unwrap_or_default(), kind: files["personal_kind"].as_str().unwrap_or("").to_string(), path: text(c, "path_display"), operation: text(c, "operation"), left_out: !refused.is_empty() || !conflict.is_empty(), origin: text(c, "origin"), location: c["location"].as_str().unwrap_or("").to_string(), rows }
        })
        .collect()
}

/// A string of the host files review as the panel draws it. coop gives each one escaped for
/// display, with the characters a line cannot show written as their codes (`\u202E`) and tabs
/// kept. The same is done here, so that text which runs the other way or draws as nothing never
/// reaches the panel from a coop that did not escape it: a line must read as the bytes a yes
/// writes. A tab has no width in the panel's font and is drawn as four spaces.
fn drawn(text: &str) -> String {
    let hidden = |c: char| {
        c.is_control()
            || matches!(c,
                '\u{00AD}' | '\u{034F}' | '\u{061C}' | '\u{115F}' | '\u{1160}' | '\u{17B4}' | '\u{17B5}' | '\u{180B}'..='\u{180F}'
                | '\u{200B}'..='\u{200F}' | '\u{2028}'..='\u{202E}' | '\u{2060}'..='\u{206F}' | '\u{3164}' | '\u{FEFF}' | '\u{FFA0}'
                | '\u{FFF0}'..='\u{FFFB}' | '\u{1BCA0}'..='\u{1BCA3}' | '\u{1D173}'..='\u{1D17A}' | '\u{E0000}'..='\u{E0FFF}')
    };
    let mut out = String::with_capacity(text.len());
    for c in text.chars() {
        match c {
            '\t' => out.push_str("    "),
            c if hidden(c) && (c as u32) > 0xFFFF => out.push_str(&format!("\\U{:08X}", c as u32)),
            c if hidden(c) => out.push_str(&format!("\\u{:04X}", c as u32)),
            c => out.push(c),
        }
    }
    out
}

/// coop's lines after an answer, without their marks.
fn said_lines(text: &str) -> Vec<String> {
    text.lines().map(|l| crate::model::plain_line(l).trim().trim_start_matches(['✓', '✗']).trim().to_string()).filter(|l| !l.is_empty()).collect()
}

/// A box.ssh host as `host:port`, as coop names it in its answers.
fn address(host: &Value) -> String {
    format!("{}:{}", text(host, "host"), host.get("port").and_then(Value::as_i64).unwrap_or(22))
}

/// Whether coop reads a box.ssh server's host keys after the yes to this review.
fn reads_host_keys(doc: &Value) -> bool {
    list(doc, "ssh_after_yes").iter().any(|h| h.get("read_host_keys").and_then(Value::as_bool).unwrap_or(false))
}

/// The box.ssh questions a terminal asks after the yes, in its order and words: each offer of the
/// agent's one key, then, once the host keys are read, whether to trust the ones that match
/// known_hosts or are new to it, and each server's keys that differ from it.
fn ssh_questions(doc: &Value, keys: Option<&Value>) -> Vec<(Ssh, String)> {
    let mut questions = Vec::new();
    for host in list(doc, "ssh_after_yes") {
        let offer = text(&host, "agent_key");
        if !offer.is_empty() {
            let label = if host.get("port").and_then(Value::as_i64) == Some(22) { text(&host, "host") } else { address(&host) };
            let words =
                format!("{label} uses {}, which your SSH agent no longer holds. Use {offer}, the one key it holds now?", text(&host, "use_key"));
            questions.push((Ssh::AgentKey(address(&host)), words));
        }
    }
    let Some(keys) = keys else { return questions };
    let hosts = list(keys, "hosts");
    let known = |h: &Value, states: &[&str]| list(h, "keys").iter().any(|k| states.contains(&text(k, "known").as_str()));
    if hosts.iter().any(|h| known(h, &["match", "new"])) {
        questions.push((Ssh::Trust, TRUST_QUESTION.into()));
    }
    for host in hosts.iter().filter(|h| known(h, &["different"])) {
        let words = format!("Pin the key that differs from your known_hosts for {}? Only if its owner told you it changed.", address(host));
        questions.push((Ssh::Changed(address(host)), words));
    }
    questions
}

/// The next question after the yes that waits for an answer. After a no to trusting the keys, a
/// terminal asks about none that differ.
fn next_ssh(state: &State) -> Option<(Ssh, String)> {
    let doc = state.doc.as_ref()?;
    let distrusted = state.ssh.iter().any(|(q, _, yes)| *q == Ssh::Trust && !yes);
    ssh_questions(doc, state.keys.as_ref())
        .into_iter()
        .filter(|(q, _)| !(distrusted && matches!(q, Ssh::Changed(_))))
        .find(|(q, _)| !state.ssh.iter().any(|(answered, _, _)| answered == q))
}

/// `coop approve --digest <digest> --yes` with the answers to the questions after the yes.
fn save_args(doc: &Value, keys: Option<&Value>, ssh: &[(Ssh, String, bool)]) -> Vec<String> {
    let mut args: Vec<String> = ["approve", "--digest", &digest(doc), "--yes"].map(String::from).to_vec();
    if doc["project_accounts"].is_object() {
        args.push("--use-accounts".into());
    }
    if doc["private_folders"].is_object() {
        args.push("--share-folders".into());
    }
    if let Some(keys) = keys {
        args.extend(["--host-keys-digest".into(), digest(keys)]);
    }
    for (question, _, _) in ssh.iter().filter(|(_, _, yes)| *yes) {
        match question {
            Ssh::AgentKey(at) => args.extend(["--use-agent-key".into(), at.clone()]),
            Ssh::Trust => args.push("--trust-host-keys".into()),
            Ssh::Changed(at) => args.extend(["--trust-changed-key".into(), at.clone()]),
        }
    }
    args
}

/// What the simulated data says after a save: coop's words for each part it saved.
fn simulated_after(doc: &Value, ssh: &[(Ssh, String, bool)]) -> Vec<String> {
    if offers_rules(doc) {
        return vec!["Rules added and approved for new runs and running editor sessions".into()];
    }
    let trusted = ssh.iter().any(|(q, _, yes)| *q == Ssh::Trust && *yes);
    let left: Vec<String> = list(doc, "ssh_after_yes")
        .iter()
        .filter(|h| h.get("read_host_keys").and_then(Value::as_bool).unwrap_or(false) && !trusted)
        .map(address)
        .collect();
    asked(doc)
        .iter()
        .map(|part| match *part {
            USES_QUESTION => "Dependencies approved".to_string(),
            MCP_QUESTION => "MCP servers approved".to_string(),
            _ if !left.is_empty() => format!(
                "⚠ Approved, except SSH to {}, which still needs a trusted host key. Runs stop until you approve it.",
                left.join(" and ")
            ),
            FILES_QUESTION => "File access approved for future runs and service starts using mount protection".to_string(),
            _ => "Approved for new runs and running editor sessions".to_string(),
        })
        .collect()
}

/// The host keys coop read after the yes, as a terminal lists them under SSH HOST KEYS.
fn host_keys_part(keys: &Value) -> Part {
    const KNOWN: &str = "~/.ssh/known_hosts";
    let mut rows = Vec::new();
    let problem = text(keys, "known_hosts_problem");
    if !problem.is_empty() {
        rows.push(Row { mark: '!', depth: 0, text: problem });
    }
    for host in list(keys, "hosts") {
        rows.push(Row { mark: ' ', depth: 0, text: address(&host) });
        let problem = text(&host, "problem");
        if !problem.is_empty() {
            rows.push(Row { mark: '!', depth: 1, text: problem });
            continue;
        }
        let read = list(&host, "keys");
        // One state for every key is said once, above them.
        let common =
            read.first().map(|k| (text(k, "known"), via(k))).filter(|(known, at)| read.iter().all(|k| text(k, "known") == *known && via(k) == *at));
        match &common {
            Some((known, via)) if known == "match" => rows.push(Row { mark: ' ', depth: 1, text: format!("✓ match your {KNOWN}{via}") }),
            Some((known, _)) if known == "new" => rows.push(Row {
                mark: ' ',
                depth: 1,
                text: format!("New to your {KNOWN}: compare them with the fingerprints the server’s owner publishes."),
            }),
            _ => {}
        }
        let plain = common.as_ref().is_some_and(|(known, _)| known == "match" || known == "new");
        for k in read {
            let head = format!("{}  {}", text(k, "type"), text(k, "fingerprint"));
            let (mark, line) = match text(k, "known").as_str() {
                _ if plain => (' ', head),
                "match" => (' ', format!("{head}  matches your {KNOWN}{}", via(k))),
                "new" => (' ', format!("{head}  new to your {KNOWN}")),
                "different" => (
                    '!',
                    format!(
                        "{head}  DIFFERENT from the key in your {KNOWN}{} ({}, line {})",
                        via(k),
                        text(k, "known_fingerprint"),
                        k.get("known_line").and_then(Value::as_i64).unwrap_or(0)
                    ),
                ),
                "other_type" => (' ', format!("{head}  not pinned: your {KNOWN} knows this server by other keys")),
                _ => ('!', format!("{head}  not pinned: revoked in your {KNOWN}")),
            };
            rows.push(Row { mark, depth: 1, text: line });
        }
    }
    Part { title: "SSH host keys".into(), legend: "read after you approve".into(), rows }
}

/// The address known_hosts knows a server by, when it is not the host name, as " (as …)".
fn via(k: &Value) -> String {
    let via = text(k, "via");
    if via.is_empty() { String::new() } else { format!(" (as {via})") }
}

/// Whether a yes on this review saves anything.
fn pending(doc: &Value) -> bool {
    doc.get("pending").and_then(Value::as_bool).unwrap_or(false)
}

/// The terminal's question for each part of the review a yes saves, in the order coop saves them.
fn asked(doc: &Value) -> Vec<&'static str> {
    let has = |k: &str| doc.get(k).is_some_and(|v| !v.is_null() && v.as_array().is_none_or(|a| !a.is_empty()));
    let mut parts = Vec::new();
    if has("approve") {
        parts.push(QUESTION);
    } else if has("file_access") {
        parts.push(FILES_QUESTION);
    }
    if has("uses") {
        parts.push(USES_QUESTION);
    }
    if has("mcp") {
        parts.push(MCP_QUESTION);
    }
    if has("project_accounts") {
        parts.push(ACCOUNTS_QUESTION);
    }
    if has("private_folders") {
        parts.push(FOLDERS_QUESTION);
    }
    parts
}

/// Whether this review is coop's offer to add service rules, rather than access a file asks for.
fn offers_rules(doc: &Value) -> bool {
    doc.get("approve").is_none_or(Value::is_null)
        && doc.get("service_rules").and_then(|o| o.get("add")).and_then(Value::as_array).is_some_and(|a| !a.is_empty())
}

impl Session {
    /// `coop approve --json` in the project's folder: the review, or why there is none.
    fn read_review(&self) -> Result<Value, String> {
        match self.coop(&self.args(&["--json"])) {
            Ok((true, stdout, _)) => {
                let doc = serde_json::from_str::<Value>(&stdout).map_err(|_| "coop approve --json printed no review.".to_string())?;
                // A yes saves `file_access`; the panel draws `file_access_display`. One path
                // without its display text would be approved unseen.
                if list(&doc, "file_access").len() != list(&doc, "file_access_display").len() {
                    return Err("co:op printed a file-access review this panel cannot show in full.".into());
                }
                if self.files {
                    note_files(&self.dir, files_asked(&doc));
                }
                Ok(self.with_changed_lines(doc))
            }
            Ok((false, stdout, stderr)) => Err(crate::model::command_failure(stdout.as_bytes(), stderr.as_bytes())
                .unwrap_or_else(|| "coop approve --json failed.".into())),
            Err(err) => Err(format!("Could not run coop: {err}")),
        }
    }

    /// An agent's own settings and plugins come without their text, which can hold keys. Their
    /// changed lines are read apart, for this digest, with every key hidden, and kept only here.
    fn with_changed_lines(&self, mut doc: Value) -> Value {
        let Some(doc_map) = doc.as_object_mut() else { return doc };
        for key in ["host_files", "more_host_files"] {
            let groups = match doc_map.get_mut(key) {
                Some(Value::Array(groups)) => groups.iter_mut().collect(),
                Some(group @ Value::Object(_)) => vec![group],
                _ => Vec::new(),
            };
            for group in groups {
                let digest = digest(group);
                if digest.is_empty() || !lists_personal(group) {
                    continue;
                }
                let read = match self.coop(&["__desktop-approval-files", &digest]) {
                    Ok((true, stdout, _)) => serde_json::from_str::<Value>(&stdout).ok(),
                    _ => None,
                };
                if let Some(changes) = group["changes"].as_array_mut() {
                    *changes = with_lines(changes, read.as_ref());
                }
            }
        }
        doc
    }

    /// `coop approve` with `rest`, for this session's review.
    fn args<'a>(&self, rest: &[&'a str]) -> Vec<&'a str> {
        let mut args = vec!["approve"];
        if self.files {
            args.push(FILES_FLAG);
        }
        args.extend(rest);
        args
    }

    /// Whether this is the file-access review.
    pub fn files(&self) -> bool {
        self.files
    }

    /// Runs coop in the project's folder with no terminal: (success, stdout, stderr).
    fn coop(&self, args: &[&str]) -> std::io::Result<(bool, String, String)> {
        let out = Command::new(&self.program)
            .args(args)
            .current_dir(&self.dir)
            .env("PATH", live::child_path())
            .env("NO_COLOR", "1")
            .stdin(Stdio::null())
            .output()?;
        Ok((out.status.success(), String::from_utf8_lossy(&out.stdout).into_owned(), String::from_utf8_lossy(&out.stderr).into_owned()))
    }
}

/// A rule as one line: its destination, ports and protocol, "api.stripe.com:8443 (other)".
fn rule_line(rule: &Value) -> String {
    let to = rule.get("to").cloned().unwrap_or(Value::Null);
    let s = |k: &str| to.get(k).and_then(Value::as_str).unwrap_or("").to_string();
    let mut place = ["domain", "ip", "cidr"].iter().map(|k| s(k)).find(|v| !v.is_empty()).unwrap_or_default();
    if place.is_empty() && !s("service").is_empty() {
        place = format!("service {}", s("service"));
    }
    if place.is_empty() && !s("provider").is_empty() {
        let features: Vec<&str> =
            to.get("features").and_then(Value::as_array).map(|f| f.iter().filter_map(Value::as_str).collect()).unwrap_or_default();
        place = if features.is_empty() {
            format!("provider {}", s("provider"))
        } else {
            format!("provider {} ({})", s("provider"), features.join(", "))
        };
    }
    let ports: Vec<i64> =
        rule.get("ports").and_then(Value::as_array).map(|p| p.iter().filter_map(Value::as_i64).collect()).unwrap_or_default();
    let proto = rule.get("protocol").and_then(Value::as_str).unwrap_or("");
    let mut line = destination_line(&place, &ports, proto);
    // An ICMP rule names message types, and codes for some: both are part of what a yes saves.
    let words = |k: &str| -> Vec<String> {
        let items = rule.get(k).and_then(Value::as_array).cloned().unwrap_or_default();
        items.iter().filter_map(|v| v.as_str().map(str::to_string).or_else(|| v.as_i64().map(|n| n.to_string()))).collect()
    };
    let (types, codes) = (words("types"), words("codes"));
    if !types.is_empty() {
        line.push_str(&format!(" · {} {}", if types.len() == 1 { "type" } else { "types" }, types.join(", ")));
    }
    if !codes.is_empty() {
        line.push_str(&format!(" · {} {}", if codes.len() == 1 { "code" } else { "codes" }, codes.join(", ")));
    }
    line
}

/// A rule's row and, for an address range, how many addresses it reaches and whether a private
/// network is among them, so a wide range never passes as one address.
fn rule_rows(rule: &Value, mark: char) -> Vec<Row> {
    let mut rows = vec![Row { mark, depth: 0, text: rule_line(rule) }];
    let cidr = rule.get("to").and_then(|t| t.get("cidr")).and_then(Value::as_str).unwrap_or("");
    if let Some(range) = crate::net_rule::range(cidr) {
        rows.push(Row { mark: ' ', depth: 1, text: range.words });
        if range.private {
            rows.push(Row { mark: ' ', depth: 1, text: crate::net_rule::PRIVATE_SENTENCE.into() });
        }
    }
    rows
}

/// The services coop offers a rule for with no known port, whose labels the app can write a rule
/// for: coop's own `[a-z0-9-]` labels only.
fn port_services(doc: &Value) -> Vec<String> {
    let paste = doc.get("service_rules").and_then(|o| o.get("paste")).and_then(Value::as_array);
    paste
        .into_iter()
        .flatten()
        .filter(|r| r.get("rule").and_then(Value::as_str).is_some_and(|rule| rule.contains("<port>")))
        .filter_map(|r| r.get("service").and_then(Value::as_str))
        .filter(|label| crate::net_rule::Draft::service(label).is_some())
        .map(str::to_string)
        .collect()
}

/// A destination written as an address, in one form everywhere: protocol, host, port.
/// "tls://example.com:443". The scheme is the rule's own protocol, never "https": a TLS rule
/// allows any protocol inside TLS on that port. The port is always said, the usual one too.
pub fn destination_line(place: &str, ports: &[impl ToString], proto: &str) -> String {
    let ports: Vec<String> = ports.iter().map(ToString::to_string).collect();
    let mut line = String::new();
    if !proto.is_empty() {
        line.push_str(&proto.to_lowercase());
        line.push_str("://");
    }
    line.push_str(place);
    if !ports.is_empty() {
        line.push(':');
        line.push_str(&ports.join(","));
    }
    line
}

/// What differs in two approvals of one server besides its address: your key and the server's own.
fn ssh_key_changes(old: &Value, new: &Value) -> Vec<Row> {
    let mut rows = Vec::new();
    for (field, name) in [("use_key", "your key"), ("host_key", "server key")] {
        let (was, now) = (text(old, field), text(new, field));
        if was != now {
            let row = |mark: char, value: String| (!value.is_empty()).then(|| Row { mark, depth: 1, text: format!("{name} {value}") });
            rows.extend(row('-', was));
            rows.extend(row('+', now));
        }
    }
    let keys = |v: &Value| list(v, "host_keys").to_vec();
    for (mark, one, other) in [('-', keys(old), keys(new)), ('+', keys(new), keys(old))] {
        rows.extend(one.iter().filter(|k| !other.contains(k)).filter_map(Value::as_str).map(|k| Row { mark, depth: 1, text: format!("server key {}", drawn(k)) }));
    }
    rows
}

/// The review's sections from `coop approve --json`: what a yes saves (`approve`) against what it
/// replaces (`approved`), then the file access it approves, as coop prints it for display.
fn parts(doc: &Value, settings: Option<&Settings>) -> Vec<Part> {
    let empty = Value::Null;
    let before = doc.get("approved").unwrap_or(&empty);
    let after = doc.get("approve").unwrap_or(&empty);
    let list = |v: &Value, k: &str| v.get(k).and_then(Value::as_array).cloned().unwrap_or_default();
    let mut parts = Vec::new();
    // coop's own sentence for why it asks, as a terminal prints it under "Why approval is needed".
    // One row whatever it holds: a line break inside it must not read as a second row of the app's.
    let why = text(doc, "why").split_whitespace().collect::<Vec<_>>().join(" ");
    // "API secret use is not approved yet." says no more than the panel's own title: it is left out
    // below when the review lists what a yes adds.
    let plain_why = why.ends_with("not approved yet.");
    if !why.is_empty() {
        parts.push(Part { title: WHY_TITLE.into(), legend: String::new(), rows: vec![Row { mark: ' ', depth: 0, text: why }] });
    }
    if !after.is_null() {
        let mode = |v: &Value| v.get("mode").and_then(Value::as_str).unwrap_or("").to_string();
        let said = mode_words;
        let mut rows = Vec::new();
        if !before.is_null() && mode(before) != mode(after) {
            rows.push(Row { mark: '-', depth: 0, text: said(&mode(before)) });
            rows.push(Row { mark: '+', depth: 0, text: said(&mode(after)) });
        } else if !settings.is_some_and(|s| s.approval_mode() == mode(after)) {
            rows.push(Row { mark: ' ', depth: 0, text: said(&mode(after)) });
        }
        parts.push(Part { title: MODE_TITLE.into(), legend: String::new(), rows });

        let (was, now) = (list(before, "rules"), list(after, "rules"));
        let mut rows: Vec<Row> = now.iter().flat_map(|r| rule_rows(r, if was.contains(r) { ' ' } else { '+' })).collect();
        rows.extend(was.iter().filter(|r| !now.contains(r)).flat_map(|r| rule_rows(r, '-')));
        // As a terminal says it under NETWORK RULES, once: what a rule for an address allows.
        let by_address = |r: &Value| crate::net_rule::Rule::from_json(r).is_some_and(|r| r.by_address());
        if now.iter().any(|r| !was.contains(r) && by_address(r)) {
            rows.push(Row { mark: ' ', depth: 0, text: crate::net_rule::ADDRESS_SENTENCE.into() });
        }
        parts.push(Part { title: "Network rules".into(), legend: "+ new, − removed".into(), rows });

        // A service rule pins its Compose definition by a digest. A definition that changed asks
        // again with the same rules, so the change is said here: only the name, never the digest.
        let pinned = |v: &Value| v.get("services").and_then(Value::as_object).cloned().unwrap_or_default();
        let (was, now) = (pinned(before), pinned(after));
        let mut rows = Vec::new();
        for (name, digest) in &now {
            match was.get(name) {
                Some(old) if old == digest => {}
                Some(_) => rows.push(Row { mark: '+', depth: 0, text: format!("service {name}: its definition changed") }),
                None => rows.push(Row { mark: '+', depth: 0, text: format!("service {name}: its definition") }),
            }
        }
        rows.extend(was.keys().filter(|name| !now.contains_key(*name)).map(|name| Row { mark: '-', depth: 0, text: format!("service {name}: its definition") }));
        if !rows.is_empty() {
            parts.push(Part { title: "Service definitions".into(), legend: "+ new or changed, − removed".into(), rows });
        }

        let secrets = |v: &Value| v.get("secrets").and_then(Value::as_object).cloned().unwrap_or_default();
        let (was, now) = (secrets(before), secrets(after));
        // A secret the project marks optional: a box starts without it when it is not set.
        let optional = |v: &Value| list(v, "optional_secrets").iter().filter_map(Value::as_str).map(str::to_string).collect::<Vec<_>>();
        let (was_optional, now_optional) = (optional(before), optional(after));
        let mut rows = Vec::new();
        let names: std::collections::BTreeSet<&String> = was.keys().chain(now.keys()).chain(&was_optional).chain(&now_optional).collect();
        for name in names {
            let lines = |m: &serde_json::Map<String, Value>| {
                m.get(name)
                    .and_then(Value::as_array)
                    .map(|l| l.iter().filter_map(Value::as_str).map(str::to_string).collect::<Vec<_>>())
                    .unwrap_or_default()
            };
            let (old, new) = (lines(&was), lines(&now));
            // Becoming optional or required changes what a yes saves, with the same request lines.
            let moved = !before.is_null() && was.contains_key(name) && was_optional.contains(name) != now_optional.contains(name);
            // The project file no longer lists it: said as a removal, never as a changed secret.
            if !now.contains_key(name) && !now_optional.contains(name) {
                rows.push(Row { mark: '-', depth: 0, text: name.clone() });
                rows.extend(old.iter().map(|l| Row { mark: '-', depth: 1, text: l.clone() }));
                continue;
            }
            let said = match (moved, now_optional.contains(name)) {
                (true, true) => format!("{name} (now optional)"),
                (true, false) => format!("{name} (now required)"),
                (false, true) => format!("{name} (optional)"),
                (false, false) => name.clone(),
            };
            rows.push(Row { mark: if moved { '+' } else { ' ' }, depth: 0, text: said });
            rows.extend(new.iter().map(|l| Row { mark: if old.contains(l) { ' ' } else { '+' }, depth: 1, text: l.clone() }));
            rows.extend(old.iter().filter(|l| !new.contains(l)).map(|l| Row { mark: '-', depth: 1, text: l.clone() }));
        }
        // The CLI explains only the methods and wildcards still in scope.
        if !now.is_empty() {
            for note in list(doc, "secret_scope").iter().filter_map(Value::as_str) {
                rows.push(Row { mark: ' ', depth: 0, text: note.into() });
            }
        }
        parts.push(Part { title: "Secrets".into(), legend: "+ new, − removed".into(), rows });

        let host = |g: &Value| {
            let s = |k: &str| g.get(k).and_then(Value::as_str).unwrap_or("").to_string();
            let user = s("user");
            let port = g.get("port").and_then(Value::as_i64).unwrap_or(22);
            if user.is_empty() { format!("{}:{port}", s("host")) } else { format!("{user}@{}:{port}", s("host")) }
        };
        // A host asked about after the yes is listed once, with those questions, never as removed.
        let asked: Vec<String> = list(doc, "ssh_after_yes").iter().map(address).collect();
        let listed = |v: &Value| list(v, "ssh").iter().filter(|g| !asked.contains(&address(g))).map(|g| (host(g), g.clone())).collect::<Vec<_>>();
        let (was, now) = (listed(before), listed(after));
        let mut rows = Vec::new();
        for (name, grant) in &now {
            let old = was.iter().find(|(h, _)| h == name).map(|(_, g)| g);
            // The same address with another key is another access: both keys show.
            let moved = old.map(|old| ssh_key_changes(old, grant)).unwrap_or_default();
            rows.push(Row { mark: if old.is_none() || !moved.is_empty() { '+' } else { ' ' }, depth: 0, text: name.clone() });
            rows.extend(moved);
        }
        rows.extend(was.iter().filter(|(h, _)| !now.iter().any(|(n, _)| n == h)).map(|(h, _)| Row { mark: '-', depth: 0, text: h.clone() }));
        for entry in list(doc, "ssh_after_yes") {
            let changed = entry.get("changed").and_then(Value::as_bool).unwrap_or(false);
            rows.push(Row { mark: if changed { '+' } else { ' ' }, depth: 0, text: host(&entry) });
            rows.push(Row { mark: ' ', depth: 1, text: format!("key {}", text(&entry, "use_key_display")) });
            rows.extend(text(&entry, "key_note").lines().map(|l| Row { mark: ' ', depth: 1, text: l.trim().to_string() }));
            if entry.get("read_host_keys").and_then(Value::as_bool).unwrap_or(false) {
                rows.push(Row { mark: ' ', depth: 1, text: "host keys are read from the server after you approve".into() });
            }
            let offer = text(&entry, "agent_key_display");
            if !offer.is_empty() {
                rows.push(Row { mark: ' ', depth: 1, text: format!("your SSH agent now holds {offer}") });
            }
        }
        for left in list(doc, "ssh_not_approved") {
            rows.push(Row { mark: ' ', depth: 0, text: format!("Left out: {}", host(&left)) });
            rows.push(Row { mark: ' ', depth: 1, text: left.get("reason").and_then(Value::as_str).unwrap_or("").to_string() });
        }
        if !rows.is_empty() {
            // As a terminal says it under SSH, once: what one approved host allows.
            rows.push(Row {
                mark: ' ',
                depth: 0,
                text: "A sign-in gives a full shell on the server and everything the server can reach. Every server with the same host key is covered too.".into(),
            });
        }
        parts.push(Part { title: "SSH".into(), legend: "+ new, − removed".into(), rows });
    }
    // The paths as coop prints them for a person, hidden characters written as codes. The raw
    // paths stay unread: they are what coop saves, not what a person should be shown.
    let files: Vec<Row> = list(doc, "file_access_display")
        .iter()
        .filter_map(Value::as_str)
        .map(|p| Row { mark: '+', depth: 0, text: p.to_string() })
        .collect();
    let mut files = files;
    if !files.is_empty() {
        // What a yes does, as coop's question says it (netCaseExposurePrompt).
        files.push(Row { mark: ' ', depth: 0, text: FILES_NOTE.into() });
    }
    parts.push(Part { title: "File access".into(), legend: "+ new".into(), rows: files });
    // Dependencies and MCP servers as a terminal lists them, with coop's display text for anything a
    // project file or a path could hide characters in.
    let s = |v: &Value, k: &str| v.get(k).and_then(Value::as_str).unwrap_or("").to_string();
    let mut rows = Vec::new();
    // Dependencies that do not resolve: no approval, but coop up refuses until they do.
    let problem = s(doc, "uses_problem");
    if !problem.is_empty() {
        rows.push(Row { mark: ' ', depth: 0, text: problem });
    }
    for use_ in list(doc, "uses") {
        rows.push(Row { mark: ' ', depth: 0, text: format!("{} · {}", s(&use_, "name"), s(&use_, "repo")) });
        let at = s(&use_, "location_display");
        rows.push(Row {
            mark: ' ',
            depth: 1,
            text: match () {
                _ if at.is_empty() => "not on this computer".into(),
                _ if use_.get("remote").and_then(Value::as_bool).unwrap_or(false) => {
                    format!("at {at} (outbound access to a remote dev server)")
                }
                _ => format!("at {at}"),
            },
        });
        rows.push(Row { mark: ' ', depth: 1, text: format!("start {}, in loops {}", s(&use_, "start"), s(&use_, "in_loops")) });
        let ports: Vec<String> = list(&use_, "ports")
            .iter()
            .map(|p| {
                let n = |k: &str| p.get(k).and_then(Value::as_i64).unwrap_or(0);
                format!("localhost:{} (port {})", n("host_port"), n("port"))
            })
            .collect();
        if !ports.is_empty() {
            rows.push(Row { mark: ' ', depth: 1, text: format!("ports {}", ports.join(", ")) });
        }
    }
    parts.push(Part { title: "Dependencies".into(), legend: "uses:".into(), rows });
    let mcp = doc.get("mcp").cloned().unwrap_or(Value::Null);
    let mut rows = Vec::new();
    for server in list(&mcp, "servers") {
        rows.push(Row { mark: ' ', depth: 0, text: format!("{} · {}", s(&server, "name"), s(&server, "command_line")) });
        rows.extend(list(&server, "env_display").iter().filter_map(Value::as_str).map(|e| Row { mark: ' ', depth: 1, text: format!("env {e}") }));
        let instead = match s(&server, "skipped").as_str() {
            "shared" => "Skipped: your mcp.json has a server with this name, which runs instead.",
            "agent" => "Skipped when the selected agent already has a server with this name.",
            _ => "",
        };
        if !instead.is_empty() {
            rows.push(Row { mark: ' ', depth: 1, text: instead.into() });
        }
    }
    if mcp.get("replaces_agent_servers").and_then(Value::as_bool).unwrap_or(false) {
        rows.push(Row {
            mark: ' ',
            depth: 0,
            text: "The MCP servers in your Codex, Grok and Antigravity config are not used in this project’s boxes.".into(),
        });
    }
    parts.push(Part { title: "MCP servers".into(), legend: "mcp:".into(), rows });
    if let Some(accounts) = doc.get("project_accounts") {
        let rows = list(accounts, "requests")
            .iter()
            .map(|pin| Row {
                mark: ' ',
                depth: 0,
                text: format!("{}  {}@{}", s(pin, "source"), s(pin, "provider"), s(pin, "account")),
            })
            .collect();
        parts.push(Part { title: "Project accounts".into(), legend: "Presets and loop steps".into(), rows });
    }
    if let Some(folders) = doc.get("private_folders") {
        let mut rows = vec![Row { mark: ' ', depth: 0, text: "Boxes can read and change shared folders on this computer.".into() }];
        rows.extend(list(folders, "display").iter().filter_map(Value::as_str).map(|s| Row { mark: ' ', depth: 0, text: s.to_string() }));
        parts.push(Part { title: "Private folders".into(), legend: "box.private".into(), rows });
    }
    if let Some(offer) = doc.get("service_rules") {
        let ports = |r: &Value| -> Vec<String> {
            r.get("ports").and_then(Value::as_array).map(|p| p.iter().filter_map(Value::as_i64).map(|p| p.to_string()).collect()).unwrap_or_default()
        };
        let rows = list(offer, "add")
            .iter()
            .map(|r| Row {
                mark: '+',
                depth: 0,
                text: destination_line(&format!("service {}", r.get("service").and_then(Value::as_str).unwrap_or("")), &ports(r), "tcp"),
            })
            .collect();
        parts.push(Part { title: format!("Rules to add to {PROJECT_FILE}"), legend: "+ new".into(), rows });
        // A rule only a person can finish, as the lines to paste under box.egress_rules. A service
        // with no known port gets a port field in the panel instead.
        let asked = port_services(doc);
        let rows = list(offer, "paste")
            .iter()
            .filter(|r| !r.get("service").and_then(Value::as_str).is_some_and(|l| asked.iter().any(|a| a == l)))
            .flat_map(|r| {
                let rule = r.get("rule").and_then(Value::as_str).unwrap_or("");
                // coop indents the rule to sit under box.egress_rules; the section title says where.
                rule.lines().map(|l| Row { mark: ' ', depth: 1, text: l.strip_prefix("    ").unwrap_or(l).to_string() }).collect::<Vec<_>>()
            })
            .collect();
        parts.push(Part { title: "Rules to add yourself, under box.egress_rules".into(), legend: String::new(), rows });
    }
    if plain_why && parts.iter().any(|p| p.rows.iter().any(|r| r.mark != ' ')) {
        parts.remove(0);
    }
    parts
}

/// `--approve-probe <dir> <y|n|wait-y|wait-n>[,…]`: reads one review with no window, prints what the panel
/// would show, then answers it and each question after it in turn. For checking against a real coop in a
/// scratch project.
pub fn probe(dir: &str, answer: &str) -> i32 {
    let session = Session::start("probe", dir);
    let wait = |until: &dyn Fn(&Review) -> bool| {
        for _ in 0..300 {
            if until(&session.review()) {
                return true;
            }
            std::thread::sleep(std::time::Duration::from_millis(100));
        }
        false
    };
    if !wait(&|r| r.loaded) {
        // text: console output of a probe
        println!("no review within 30 s");
        return 1;
    }
    let show = |r: &Review| {
        if let Some(settings) = &r.settings {
            println!("Outbound access: {}", settings.mode);
        }
        for part in &r.parts {
            println!("[{}] ({})", part.title, part.legend);
            for row in &part.rows {
                println!("  {}{}{}", row.mark, "  ".repeat(row.depth), row.text);
            }
        }
        println!("answered: {:?}", r.answered);
        println!("question: {:?}", r.question);
        println!("needs terminal: {:?}", r.needs_terminal);
        if r.settled {
            println!("No permissions need approval.");
        }
        for line in &r.by_hand {
            println!("{line}");
        }
        println!("after: {:?}", r.after);
        println!("done: {:?}", r.done);
    };
    show(&session.review());
    // "y,n": one answer for each question in turn, such as the review and then its host keys.
    for answer in answer.split(',') {
        let Some(asked) = session.review().question else { break };
        // "wait-y": answers after 8 s, time to change the project and see the refusal.
        let answer = match answer.strip_prefix("wait-") {
            Some(rest) => {
                // text: console output of a probe
                println!("answering in 8 s");
                std::thread::sleep(std::time::Duration::from_secs(8));
                rest
            }
            None => answer,
        };
        session.answer(answer == "y");
        wait(&|r| r.done.is_some() || r.settled || !r.by_hand.is_empty() || r.question.as_ref().is_some_and(|q| *q != asked));
        println!("---");
        show(&session.review());
    }
    if session.done() == Some(true) { 0 } else { 1 }
}

/// The project folders whose file-access review waits, with how many paths coop lists, as coop
/// answered the last time the window asked.
static FILES_WAIT: Mutex<std::collections::BTreeMap<String, usize>> = Mutex::new(std::collections::BTreeMap::new());
/// The folders being asked about now, each with whether to ask once more when the answer comes:
/// an answer read before an approval was saved is out of date.
static FILES_ASKED: Mutex<std::collections::BTreeMap<String, bool>> = Mutex::new(std::collections::BTreeMap::new());
/// How long one read may take before it is ended.
const PROBE_LIMIT: std::time::Duration = std::time::Duration::from_secs(120);

/// Keeps coop's answer for the project in `dir`: how many paths its file-access review asks about.
fn note_files(dir: &str, asked: usize) {
    let mut wait = FILES_WAIT.lock().unwrap_or_else(|e| e.into_inner());
    match asked {
        0 => wait.remove(dir),
        n => wait.insert(dir.to_string(), n),
    };
}

/// coop's file-access review of `dir`, read with a time limit: how many paths it asks about.
fn read_files(dir: &str) -> usize {
    let child = Command::new(live::find("coop"))
        .args(["approve", FILES_FLAG, "--json"])
        .current_dir(dir)
        .env("PATH", live::child_path())
        .env("NO_COLOR", "1")
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::null())
        .spawn();
    let Ok(mut child) = child else { return 0 };
    let Some(mut stdout) = child.stdout.take() else { return 0 };
    let (send, recv) = std::sync::mpsc::channel();
    std::thread::spawn(move || {
        let mut out = Vec::new();
        let _ = std::io::Read::read_to_end(&mut stdout, &mut out);
        let _ = send.send(out);
    });
    let Ok(out) = recv.recv_timeout(PROBE_LIMIT) else {
        let _ = child.kill();
        let _ = child.wait();
        return 0;
    };
    // A read coop refuses asks nothing here: its launch error already names the fix.
    match child.wait() {
        Ok(status) if status.success() => serde_json::from_slice::<Value>(&out).map_or(0, |doc| files_asked(&doc)),
        _ => 0,
    }
}

/// How many paths the file-access review of the project in `dir` lists, when it waits.
pub fn files_waiting(dir: &str) -> Option<usize> {
    FILES_WAIT.lock().unwrap_or_else(|e| e.into_inner()).get(dir).copied()
}

/// How many paths a file-access review asks about: none when nothing waits.
fn files_asked(doc: &Value) -> usize {
    if pending(doc) { list(doc, "file_access_display").len() } else { 0 }
}

/// Asks coop about the project in `dir` when what a failed launch printed is coop's refusal for
/// file access. The words only say when to ask: a launch with kernel (eBPF) file protection is
/// never refused for this, yet coop's review lists the same paths there, so asking after every
/// failure would show a review nobody needs. What waits is still coop's answer alone.
pub fn probe_refused(dir: &str, said: &str) {
    if said.contains("coop approve --case-exposure") || said.contains("co:op cannot hide ") {
        probe_files(dir);
    }
}

/// Asks coop, in the background, whether the project in `dir` has a file-access review waiting.
/// Called after a launch there failed or its review was answered: the read walks the project's
/// files, which is too slow to repeat with every status read. It changes nothing.
pub fn probe_files(dir: &str) {
    // A test's stand-in project is never read with the coop on this Mac.
    if dir.is_empty() || cfg!(test) {
        return;
    }
    {
        let mut asked = FILES_ASKED.lock().unwrap_or_else(|e| e.into_inner());
        if let Some(again) = asked.get_mut(dir) {
            *again = true;
            return;
        }
        asked.insert(dir.to_string(), false);
    }
    let dir = dir.to_string();
    std::thread::spawn(move || {
        loop {
            let asked = read_files(&dir);
            let mut asking = FILES_ASKED.lock().unwrap_or_else(|e| e.into_inner());
            if asking.get(&dir) == Some(&true) {
                asking.insert(dir.clone(), false);
                continue;
            }
            note_files(&dir, asked);
            asking.remove(&dir);
            break;
        }
    });
}

/// The Needs you row of a waiting file-access review.
pub fn files_need(project: &str, paths: usize) -> crate::model::Need {
    let files = if paths == 1 { "1 hidden file".to_string() } else { format!("{paths} hidden files") };
    crate::model::Need {
        kind: crate::model::NeedKind::Approval,
        title: "File access waits for your review".into(),
        project: project.to_string(),
        detail: format!("{files} cannot be covered under every spelling with mount protection. co:op refused a launch here until you review them."),
        since: None,
        action: "Review",
        argv: ["coop", "approve", FILES_FLAG].map(String::from).to_vec(),
        task: None,
        fork: None,
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn secret_scope_explains_the_remaining_grants_once() {
        let note = "A trailing slash is optional. GET includes HEAD.";
        let grants = json!({"API_KEY": ["GET https://api.example.com/user"]});
        let mut doc = json!({"approve": {"mode": "filtered", "secrets": grants}, "secret_scope": [note]});
        let notes = |doc: &Value| {
            parts(doc, None)
                .into_iter()
                .filter(|part| part.title == "Secrets")
                .flat_map(|part| part.rows)
                .filter(|row| row.text == note && row.mark == ' ' && row.depth == 0)
                .count()
        };
        assert_eq!(notes(&doc), 1);
        doc["approved"] = doc["approve"].take();
        doc["approve"] = json!({"mode": "filtered"});
        assert_eq!(notes(&doc), 0);
        doc["approved"] = Value::Null;
        assert_eq!(notes(&doc), 0);
    }

    /// "Not approved yet" says no more than the panel's title once the change itself is listed; with
    /// nothing listed it is all there is to say.
    #[test]
    fn a_plain_not_approved_reason_gives_way_to_the_change() {
        let doc = |secrets: Value| json!({"version": 2, "pending": true, "digest": "ab", "why": "API secret use is not approved yet.",
            "approved": {"mode": "filtered", "rules": []}, "approve": {"mode": "filtered", "rules": [], "secrets": secrets}});
        let has_why = |doc: &Value| parts(doc, None).iter().any(|p| p.title == "Why approval is needed");
        let listed = doc(json!({"API_KEY": ["https://api.example.com"]}));
        assert!(!has_why(&listed));
        assert!(parts(&listed, None).iter().any(|p| p.title == "Secrets"));
        assert!(has_why(&doc(json!({}))));
    }

    /// The shape of emisar-nodejs-20261217's review of 2026-12-20: the same mode and rules, and
    /// only a service's definition changed, with coop's sentence for it.
    #[test]
    fn a_review_says_why_and_which_service_definition_changed() {
        let doc = json!({"version": 2, "pending": true, "digest": "ab",
            "why": "The definition of the service db changed\nsince you approved it.",
            "approved": {"mode": "filtered", "rules": [{"to": {"service": "db"}, "protocol": "tcp", "ports": [5432]}],
                "services": {"db": "sha256:old", "cache": "sha256:same", "gone": "sha256:x"},
                "secrets": {"API_KEY": ["https://api.example.com"], "EXTRA": ["https://x.example.com"]}},
            "approve": {"mode": "filtered", "rules": [
                    {"to": {"service": "db"}, "protocol": "tcp", "ports": [5432]},
                    {"to": {"ip": "192.0.2.1"}, "protocol": "icmp", "types": ["echo-request"], "codes": [0]}],
                "services": {"db": "sha256:new", "cache": "sha256:same", "queue": "sha256:q"},
                "secrets": {"API_KEY": ["https://api.example.com"], "EXTRA": ["https://x.example.com"]},
                "optional_secrets": ["EXTRA"]}});
        let parts = parts(&doc, None);
        let part = |title: &str| parts.iter().find(|p| p.title == title).unwrap_or_else(|| panic!("no part {title}"));
        assert_eq!(parts[0].title, "Why approval is needed");
        // One row, whatever line breaks the sentence holds.
        assert_eq!(parts[0].rows.len(), 1);
        assert_eq!(parts[0].rows[0].text, "The definition of the service db changed since you approved it.");
        let services: Vec<(char, &str)> = part("Service definitions").rows.iter().map(|r| (r.mark, r.text.as_str())).collect();
        assert!(services.contains(&('+', "service db: its definition changed")));
        assert!(services.contains(&('+', "service queue: its definition")));
        assert!(services.contains(&('-', "service gone: its definition")));
        assert!(!services.iter().any(|(_, t)| t.contains("cache") || t.contains("sha256")), "an unchanged service and every digest stay out");
        let rules: Vec<&str> = part("Network rules").rows.iter().map(|r| r.text.as_str()).collect();
        assert!(rules.contains(&"icmp://192.0.2.1 · type echo-request · code 0"), "{rules:?}");
        let secrets: Vec<(char, &str)> = part("Secrets").rows.iter().map(|r| (r.mark, r.text.as_str())).collect();
        assert!(secrets.contains(&(' ', "API_KEY")));
        // It was required and a yes makes it optional: the row says what changed.
        assert!(secrets.contains(&('+', "EXTRA (now optional)")), "{secrets:?}");
        // A review with neither has neither part.
        let plain = parts_of_plain();
        assert!(!plain.iter().any(|p| p.title == "Why approval is needed" || p.title == "Service definitions"));
    }

    #[test]
    fn project_accounts_show_each_selection_before_answering() {
        let doc = json!({"version":2,"project":"/p","pending":true,"digest":"d1",
            "project_accounts":{"requests":[{"source":"loop signoff","provider":"codex","account":"work"},
                {"source":"preset team","provider":"claude","account":"review"}]}});
        assert_eq!(asked(&doc), [ACCOUNTS_QUESTION]);
        let sections = parts(&doc, None);
        let group = sections.iter().find(|p| p.title == "Project accounts").unwrap();
        assert_eq!(group.rows.iter().map(|r| r.text.as_str()).collect::<Vec<_>>(), ["loop signoff  codex@work", "preset team  claude@review"]);
        assert_eq!(save_args(&doc, None, &[]), ["approve", "--digest", "d1", "--yes", "--use-accounts"]);
    }

    #[test]
    fn private_folders_show_the_shared_parent_and_private_child_before_answering() {
        let mut doc = json!({"version":2,"project":"/p","pending":true,"digest":"d1",
            "private_folders":{"display":["Share  work","Keep private  work/cache"]}});
        assert_eq!(asked(&doc), [FOLDERS_QUESTION]);
        let sections = parts(&doc, None);
        let folder = sections.iter().find(|p| p.title == "Private folders").unwrap();
        assert!(folder.rows[0].text.contains("read and change"));
        assert_eq!(folder.rows[1..].iter().map(|r| r.text.as_str()).collect::<Vec<_>>(), ["Share  work", "Keep private  work/cache"]);
        assert_eq!(save_args(&doc, None, &[]), ["approve", "--digest", "d1", "--yes", "--share-folders"]);
        doc.as_object_mut().unwrap().remove("private_folders");
        assert_eq!(save_args(&doc, None, &[]), ["approve", "--digest", "d1", "--yes"]);
    }

    fn parts_of_plain() -> Vec<Part> {
        parts(&json!({"version": 2, "pending": true, "approve": {"mode": "filtered", "rules": []}}), None)
    }

    fn offer(add: Value, pending: bool) -> Value {
        json!({"version": 2, "project": "/p", "pending": pending,
            "services_need_rules": "This project's box cannot start because filtered boxes reach project services only through approved network rules",
            "service_rules": {"add": add, "paste": [{"service": "worker", "rule": "    - to: {service: \"worker\"}\n      protocol: tcp\n      ports: [<port>]"}],
                "turn_off": "To start without project services, set box.network: false."},
            "digest": if pending { "ab" } else { "" }})
    }

    #[test]
    fn the_service_rules_offer_is_a_question_the_panel_answers() {
        let review = Session::simulated("p", Some(offer(json!([{"service": "db", "ports": [5432]}]), true))).review();
        assert_eq!(review.question.as_deref(), Some(RULES_QUESTION));
        assert_eq!(review.yes, "Add and approve");
        assert!(review.needs_terminal.is_none() && review.by_hand.is_empty());
        let added = review.parts.iter().find(|p| p.title == format!("Rules to add to {PROJECT_FILE}")).unwrap();
        assert_eq!(added.rows.iter().map(|r| (r.mark, r.text.as_str())).collect::<Vec<_>>(), [('+', "tcp://service db:5432")]);
        // The service with no known port gets a port field in place of the lines to paste.
        let paste = review.parts.iter().find(|p| p.title.starts_with("Rules to add yourself")).unwrap();
        assert!(paste.rows.is_empty());
        assert_eq!(review.port_services, ["worker"]);
        // A simulated yes settles it with coop's words for added rules.
        let session = Session::simulated("p", Some(offer(json!([{"service": "db", "ports": [5432]}]), true)));
        session.answer(true);
        assert_eq!(session.review().after, ["Rules added and approved for new runs and running editor sessions"]);
    }

    #[test]
    fn only_coops_own_service_labels_get_a_port_field() {
        let mut doc = offer(json!([]), false);
        doc["service_rules"]["paste"] = json!([
            {"service": "worker", "rule": "    - to: {service: \"worker\"}\n      protocol: tcp\n      ports: [<port>]"},
            {"service": "Db\"} x", "rule": "    - to: {service: \"Db\"}\n      protocol: tcp\n      ports: [<port>]"},
            {"service": "cache", "rule": "    - to: {service: \"cache\"}\n      protocol: tcp\n      ports: [6379]"},
        ]);
        let review = Session::simulated("p", Some(doc)).review();
        assert_eq!(review.port_services, ["worker"]);
        // The others stay lines to paste, for the person to add by hand.
        let paste = review.parts.iter().find(|p| p.title.starts_with("Rules to add yourself")).unwrap();
        assert_eq!(paste.rows.len(), 6);
        assert_eq!(review.by_hand[0], "Type the port each service listens on, then add its rule.");
    }

    #[test]
    fn a_range_to_approve_says_how_far_it_reaches_and_what_an_address_rule_allows() {
        let doc = json!({"version": 2, "project": "/p", "pending": true, "digest": "ab",
            "approved": {"mode": "filtered", "rules": [{"to": {"domain": "github.com"}, "protocol": "tls", "ports": [443]}]},
            "approve": {"mode": "filtered", "rules": [
                {"to": {"domain": "github.com"}, "protocol": "tls", "ports": [443]},
                {"to": {"cidr": "128.0.0.0/1"}, "protocol": "tcp", "ports": [22, 80]},
                {"to": {"cidr": "93.184.216.34/32"}, "protocol": "tcp", "ports": [5432]}]}});
        let review = Session::simulated("p", Some(doc)).review();
        let rules = review.parts.iter().find(|p| p.title == "Network rules").unwrap();
        let rows: Vec<(char, usize, &str)> = rules.rows.iter().map(|r| (r.mark, r.depth, r.text.as_str())).collect();
        assert_eq!(
            rows,
            [
                (' ', 0, "tls://github.com:443"),
                ('+', 0, "tcp://128.0.0.0/1:22,80"),
                (' ', 1, "2,147,483,648 addresses (128.0.0.0 to 255.255.255.255)"),
                (' ', 1, crate::net_rule::PRIVATE_SENTENCE),
                ('+', 0, "tcp://93.184.216.34/32:5432"),
                (' ', 0, crate::net_rule::ADDRESS_SENTENCE),
            ]
        );
        // A rule for a name says nothing about addresses.
        let doc = json!({"version": 2, "project": "/p", "pending": true, "digest": "ab",
            "approve": {"mode": "filtered", "rules": [{"to": {"domain": "repo.hex.pm"}, "protocol": "tls", "ports": [443]}]}});
        let review = Session::simulated("p", Some(doc)).review();
        assert!(review.parts.iter().flat_map(|p| &p.rows).all(|r| r.text != crate::net_rule::ADDRESS_SENTENCE));
    }

    #[test]
    fn rules_coop_cannot_add_are_left_to_the_person_not_a_terminal() {
        let review = Session::simulated("p", Some(offer(json!([]), false))).review();
        assert!(review.question.is_none() && review.needs_terminal.is_none() && review.done.is_none());
        assert_eq!(review.by_hand.len(), 2);
        assert!(review.by_hand[1].contains(crate::model::PROJECT_SERVICES));
        let review = Session::simulated("p", Some(json!({"version": 2, "project": "/p", "pending": false}))).review();
        assert!(review.settled && review.question.is_none() && review.done.is_none());
        assert!(review.settings.is_some(), "a clean project can change its settings");
    }

    /// A fake coop that saves an access review, then offers the service rules, and is slow to read
    /// the second review: the window the panel's buttons must stay away in.
    fn fake_coop(name: &str) -> (std::path::PathBuf, std::path::PathBuf) {
        fake_coop_saying(
            name,
            r"✓ Approved for new runs and running editor sessions\n✓ MCP servers approved\n\n⚠ Services need network rules\n",
        )
    }

    /// The same, where the save prints `said` (printf's format) on stderr.
    fn fake_coop_saying(name: &str, said: &str) -> (std::path::PathBuf, std::path::PathBuf) {
        use std::os::unix::fs::PermissionsExt;
        let dir = std::env::temp_dir().join(format!("coop-gui-approve-{name}-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let access = json!({"version": 2, "project": "/p", "pending": true, "approve": {"mode": "filtered", "rules": []}, "digest": "d1"});
        std::fs::write(dir.join("access.json"), access.to_string()).unwrap();
        std::fs::write(dir.join("offer.json"), offer(json!([{"service": "db", "ports": [5432]}]), true).to_string()).unwrap();
        let script = r#"#!/bin/sh
d=$(dirname "$0")
case "$*" in
  "approve --json") if [ -f "$d/saved" ]; then sleep 1; cat "$d/offer.json"; else cat "$d/access.json"; fi ;;
  "approve --digest d1 --yes") touch "$d/saved"; printf 'SAID' >&2 ;;
  *) echo "unexpected: $*" >&2; exit 2 ;;
esac
"#;
        let program = dir.join("coop");
        std::fs::write(&program, script.replace("SAID", said)).unwrap();
        std::fs::set_permissions(&program, std::fs::Permissions::from_mode(0o755)).unwrap();
        (dir, program)
    }

    fn wait_for(session: &Session, until: impl Fn(&Review) -> bool) -> Review {
        for _ in 0..300 {
            let review = session.review();
            if until(&review) {
                return review;
            }
            std::thread::sleep(std::time::Duration::from_millis(10));
        }
        panic!("the panel never got there");
    }

    #[test]
    fn a_refused_session_keeps_its_review_on_screen_but_never_approves_it() {
        let (dir, program) = fake_coop("refused-kept");
        let access = json!({"version": 2, "project": "/p", "pending": true, "digest": "d1",
            "approve": {"mode": "filtered", "rules": [{"to": {"domain": "github.com"}, "protocol": "tls", "ports": [443]}]}});
        std::fs::write(dir.join("access.json"), access.to_string()).unwrap();
        // Every call is logged: only the two reads may ever run.
        let script = r#"#!/bin/sh
d=$(dirname "$0")
echo "$*" >> "$d/calls"
case "$*" in
  "approve --json") cat "$d/access.json" ;;
  "net settings --json") echo '{"mode":"filtered","services":true,"from_mode":"filtered","from_services":true}' ;;
  "net settings --json open on") echo '{"mode":"open","services":true,"from_mode":"filtered","from_services":true,"digest":"edit","approval_digest":"d1"}' ;;
  *) exit 2 ;;
esac
"#;
        std::fs::write(&program, script).unwrap();
        let session = Session::start_with("p", dir.to_str().unwrap(), program);
        wait_for(&session, |r| r.question.is_some());
        {
            // coop refused: the read review stays, with a preview that could approve its digest.
            let mut state = session.lock();
            state.failed = Some("✗ The review changed after it was shown, so nothing was approved.".into());
            state.settings = Some(serde_json::from_value(json!({"mode": "open", "services": true, "from_mode": "filtered",
                "from_services": true, "digest": "edit", "approval_digest": "d1"})).unwrap());
        }
        let refused = session.review();
        assert_eq!((refused.done, refused.question.as_deref(), refused.unread), (Some(false), None, false));
        assert!(refused.settings_preview().is_none(), "a kept preview would offer Save and approve");
        assert!(!session.approved());
        let rules = refused.parts.iter().find(|p| p.title == "Network rules").unwrap();
        assert_eq!(rules.rows.iter().map(|r| r.text.as_str()).collect::<Vec<_>>(), ["tls://github.com:443"]);
        session.answer(true);
        session.answer(false);
        session.save_settings("edit", Some("d1"));
        session.save_settings("edit", None);
        session.lock().settings = None;
        session.preview_settings("open".into(), true);
        std::thread::sleep(std::time::Duration::from_millis(300));
        let calls = std::fs::read_to_string(dir.join("calls")).unwrap();
        let mut calls: Vec<&str> = calls.lines().collect();
        calls.sort_unstable();
        assert_eq!(calls, ["approve --json", "net settings --json"]);
        assert_eq!(session.review().done, Some(false));
        std::fs::remove_dir_all(dir).unwrap();

        // The simulated refusal settles nothing either, and with no review read the panel has nothing to show.
        let doc = access.clone();
        let session = Session::simulated_refused("p", Some(doc), "refused");
        session.answer(true);
        let review = session.review();
        assert_eq!((review.done, review.after.as_slice(), review.unread), (Some(false), ["refused".to_string()].as_slice(), false));
        assert!(review.parts.iter().any(|p| p.title == MODE_TITLE && !p.rows.is_empty()));
        assert!(Session::simulated_refused("p", None, "refused").review().unread);
    }

    #[test]
    fn settings_preview_stays_visible_but_cannot_be_saved_while_updating() {
        let session = Session::simulated("p", Some(json!({"pending": false})));
        assert!(session.review().settings_preview().is_none());
        session.preview_settings("open".into(), true);
        let shown = session.review().settings_preview().unwrap().digest.clone();
        session.lock().editing = Some("Previewing settings…");
        let busy = session.review();
        assert_eq!(busy.settings_preview().unwrap().mode, "open");
        assert!(busy.working.is_some());
        session.save_settings(&shown, None);
        assert_eq!(session.review().working, busy.working);
        session.lock().editing = None;
        session.preview_settings("offline".into(), true);
        assert_eq!(session.review().settings_preview().unwrap().mode, "offline");
        session.preview_settings("filtered".into(), true);
        assert!(session.review().settings_preview().is_none());
    }

    #[test]
    fn services_preview_only_lists_the_changed_setting_and_removed_rules() {
        let doc = json!({"pending": false, "approve": {"mode": "filtered", "rules": [
            {"to": {"service": "db"}, "ports": [5432]},
            {"to": {"domain": "example.org"}, "ports": [443]},
            {"to": {"service": "cache"}, "ports": [6379]}
        ]}});
        let session = Session::simulated("p", Some(doc));
        session.preview_settings("filtered".into(), false);
        let edit = session.review().settings.unwrap();
        assert!(edit.changes().eq([("network", "true", "false")]));
        assert!(edit.removed_rules().eq(["service db:5432", "service cache:6379"]));
        session.preview_settings("filtered".into(), true);
        assert!(session.review().settled);
    }

    fn preview_open(name: &str) -> (std::path::PathBuf, Arc<Session>) {
        let (dir, program) = fake_coop(name);
        let script = r#"#!/bin/sh
case "$*" in
  "net settings --json")
    if [ -f edited ]; then echo '{"mode":"open","services":false,"from_mode":"open","from_services":false}'
    else echo '{"mode":"filtered","services":true,"from_mode":"filtered","from_services":true}'; fi ;;
  "net settings --json open off") echo '{"mode":"open","services":false,"from_mode":"filtered","from_services":true,"digest":"edit","approval_digest":"permission","removed":[{"to":{"service":"db"},"ports":[5432]}]}' ;;
  "net settings --apply edit open off") touch edited; echo '{"mode":"open","services":false,"from_mode":"filtered","from_services":true}' ;;
  "approve --json")
    if [ -f changed ]; then echo '{"version":2,"project":"/p","pending":true,"digest":"new","approve":{"mode":"open","rules":[]},"mcp":{"servers":[]}}'
    elif [ -f edited ] && [ ! -f approved ]; then echo '{"version":2,"project":"/p","pending":true,"digest":"permission","approve":{"mode":"open","rules":[]}}'
    else echo '{"pending":false}'; fi ;;
  "approve --digest permission --yes")
    if [ -f refused ]; then echo "Approval changed" >&2; exit 1; fi
    touch approved ;;
  *) touch unexpected; exit 2 ;;
esac
"#;
        std::fs::write(&program, script).unwrap();
        let session = Session::start_with("p", dir.to_str().unwrap(), program);
        wait_for(&session, |r| r.settled);
        session.preview_settings("open".into(), false);
        let preview = wait_for(&session, |r| r.settings.as_ref().is_some_and(Settings::changed) && r.working.is_none());
        assert!(preview.question.is_none());
        assert!(preview.parts.is_empty());
        let edit = preview.settings.unwrap();
        assert_eq!(edit.approval_digest(), Some("permission"));
        assert!(edit.changes().eq([("egress", "filtered", "open"), ("network", "true", "false")]));
        assert!(edit.removed_rules().eq(["service db:5432"]));
        (dir, session)
    }

    #[test]
    fn saving_only_requires_a_separate_approval_of_the_fresh_review() {
        let (dir, session) = preview_open("network-edit");
        session.answer(true);
        session.save_settings("different", None);
        assert!(!dir.join("edited").exists());
        session.save_settings("edit", None);
        let review = wait_for(&session, |r| r.question.is_some());
        assert!(dir.join("edited").exists() && !dir.join("approved").exists());
        assert_eq!(review.settings.unwrap().mode, "open");
        assert!(review.parts.iter().all(|p| p.rows.is_empty()), "the controls already explain Open");
        session.answer(true);
        wait_for(&session, |r| r.done == Some(true));
        assert!(dir.join("approved").exists() && !dir.join("unexpected").exists());
        std::fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn combined_click_is_bound_to_both_previews() {
        let (dir, session) = preview_open("network-combined");
        session.save_settings("edit", Some("stale"));
        session.save_settings("stale", Some("permission"));
        assert!(session.review().working.is_none());
        session.save_settings("edit", Some("permission"));
        wait_for(&session, |r| {
            assert!(r.question.is_none(), "asked for the same permission twice");
            r.done == Some(true)
        });
        assert!(dir.join("approved").exists() && !dir.join("unexpected").exists());
        std::fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn changed_review_after_save_needs_a_new_answer() {
        let (dir, session) = preview_open("network-extra");
        std::fs::write(dir.join("changed"), "").unwrap();
        session.save_settings("edit", Some("permission"));
        wait_for(&session, |r| r.question.as_deref() == Some(ALL_QUESTION));
        assert!(session.take_settings_saved());
        assert!(!dir.join("approved").exists() && !dir.join("unexpected").exists());
        std::fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn failed_approval_still_reports_the_file_save() {
        let (dir, session) = preview_open("network-refused");
        std::fs::write(dir.join("refused"), "").unwrap();
        session.save_settings("edit", Some("permission"));
        let review = wait_for(&session, |r| r.done == Some(false));
        assert_eq!(review.earlier, ["Settings saved to .agent/project.yaml"]);
        assert_eq!(review.after, ["Approval changed"]);
        assert!(!dir.join("approved").exists() && !dir.join("unexpected").exists());
        std::fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn a_save_that_leaves_the_offer_waiting_shows_it_next_and_never_the_old_buttons() {
        let (dir, program) = fake_coop("chain");
        let session = Session::start_with("p", dir.to_str().unwrap(), program);
        wait_for(&session, |r| r.question.as_deref() == Some(QUESTION));
        session.answer(true);
        // Until the offer arrives, no question shows: the old one would save a stale digest.
        let next = wait_for(&session, |r| {
            assert_ne!(r.question.as_deref(), Some(QUESTION), "the saved review's buttons came back");
            assert!(r.done.is_none(), "the session ended before the next review: {:?}", r.after);
            r.question.is_some()
        });
        assert_eq!(next.question.as_deref(), Some(RULES_QUESTION));
        assert_eq!(next.yes, "Add and approve");
        assert_eq!(next.earlier, ["Approved for new runs and running editor sessions", "MCP servers approved"]);
        assert!(next.parts.iter().any(|p| p.title.starts_with("Rules to add")), "the next review is the offer");
        assert!(next.after.is_empty() && next.answered.is_empty());
        let _ = std::fs::remove_dir_all(dir);
    }

    fn dependencies(network: bool) -> Value {
        let mut doc = json!({"version": 2, "project": "/p", "pending": true, "digest": "ab",
            "uses": [{"name": "api", "repo": "github.com/acme/api", "location": "/src/\u{202e}ipa", "location_display": "/src/\\u202Eipa",
                "start": "never", "in_loops": "shared", "ports": [{"host_port": 41000, "port": 5173}]}],
            "mcp": {"servers": [{"name": "db", "command": "db-mcp", "args": ["a b"], "command_line": "db-mcp 'a b'",
                "env_display": ["TOKEN_FILE=/run/t"], "skipped": "shared"}], "replaces_agent_servers": true}});
        if network {
            doc["approve"] = json!({"mode": "filtered", "rules": []});
        }
        doc
    }

    #[test]
    fn mcp_servers_and_dependencies_show_as_a_terminal_lists_them_and_one_yes_saves_both() {
        let review = Session::simulated("p", Some(dependencies(false))).review();
        assert_eq!((review.question.as_deref(), review.yes), (Some(ALL_QUESTION), "Approve"));
        let rows = |title: &str| -> Vec<(usize, String)> {
            review.parts.iter().find(|p| p.title == title).unwrap().rows.iter().map(|r| (r.depth, r.text.clone())).collect()
        };
        // coop's display text, never the raw location with its hidden character.
        let want: Vec<(usize, String)> = vec![
            (0, "api · github.com/acme/api".into()),
            (1, "at /src/\\u202Eipa".into()),
            (1, "start never, in loops shared".into()),
            (1, "ports localhost:41000 (port 5173)".into()),
        ];
        assert_eq!(rows("Dependencies"), want);
        let want: Vec<(usize, String)> = vec![
            (0, "db · db-mcp 'a b'".into()),
            (1, "env TOKEN_FILE=/run/t".into()),
            (1, "Skipped: your mcp.json has a server with this name, which runs instead.".into()),
            (0, "The MCP servers in your Codex, Grok and Antigravity config are not used in this project’s boxes.".into()),
        ];
        assert_eq!(rows("MCP servers"), want);
        let session = Session::simulated("p", Some(dependencies(true)));
        session.answer(true);
        assert_eq!(session.review().after, ["Approved for new runs and running editor sessions", "Dependencies approved", "MCP servers approved"]);
    }

    #[test]
    fn a_dependency_that_does_not_resolve_is_shown_with_the_review() {
        let mut doc = dependencies(true);
        doc.as_object_mut().unwrap().remove("uses");
        doc["uses_problem"] = "uses.api: no checkout of github.com/acme/api on this computer".into();
        let review = Session::simulated("p", Some(doc)).review();
        let rows: Vec<&str> = review.parts.iter().find(|p| p.title == "Dependencies").unwrap().rows.iter().map(|r| r.text.as_str()).collect();
        assert_eq!(rows, ["uses.api: no checkout of github.com/acme/api on this computer"]);
        assert_eq!(review.question.as_deref(), Some(ALL_QUESTION));
    }

    #[test]
    fn a_review_of_one_part_asks_the_terminal_s_question() {
        let mut doc = dependencies(false);
        doc.as_object_mut().unwrap().remove("uses");
        assert_eq!(Session::simulated("p", Some(doc.clone())).review().question.as_deref(), Some(MCP_QUESTION));
        doc.as_object_mut().unwrap().remove("mcp");
        doc["uses"] = dependencies(false)["uses"].clone();
        assert_eq!(Session::simulated("p", Some(doc)).review().question.as_deref(), Some(USES_QUESTION));
    }

    #[test]
    fn a_save_that_left_a_host_out_says_so_above_the_next_review() {
        let said = r"⚠ Approved, except SSH to git.example.com:22, which needs a key\n✓ MCP servers approved\n\n⚠ Services need network rules\n";
        let (dir, program) = fake_coop_saying("left-out", said);
        let session = Session::start_with("p", dir.to_str().unwrap(), program);
        wait_for(&session, |r| r.question.as_deref() == Some(QUESTION));
        session.answer(true);
        let next = wait_for(&session, |r| r.question.is_some() && r.question.as_deref() != Some(QUESTION));
        assert_eq!(next.earlier, ["⚠ Approved, except SSH to git.example.com:22, which needs a key", "MCP servers approved"]);
        let _ = std::fs::remove_dir_all(dir);
    }

    /// A review with two box.ssh hosts whose keys are read after the yes, and the keys coop reads:
    /// one server new to known_hosts, one whose key differs from it.
    fn ssh_review() -> (Value, Value) {
        let host = |name: &str| {
            json!({"host": name, "port": 22, "user": "git", "changed": true, "use_key": "SHA256:client",
                "use_key_display": "ED25519 SHA256:client  ~/.ssh/id_ed25519", "read_host_keys": true})
        };
        let doc = json!({"version": 2, "project": "/p", "pending": true, "approve": {"mode": "filtered", "rules": []},
            "ssh_after_yes": [host("a.example.com"), host("b.example.com")], "digest": "d1"});
        let keys = json!({"version": 2, "project": "/p", "review": "d1", "digest": "k1", "hosts": [
            {"host": "a.example.com", "port": 22, "keys": [{"type": "ED25519", "fingerprint": "SHA256:new", "known": "new"}]},
            {"host": "b.example.com", "port": 22, "keys": [{"type": "ED25519", "fingerprint": "SHA256:moved", "known": "different",
                "known_fingerprint": "SHA256:old", "known_line": 4}]}]});
        (doc, keys)
    }

    #[test]
    fn ssh_hosts_asked_about_after_the_yes_show_with_their_key() {
        let (doc, _) = ssh_review();
        let review = Session::simulated("p", Some(doc)).review();
        assert_eq!(review.question.as_deref(), Some(QUESTION));
        let rows: Vec<(char, usize, String)> =
            review.parts.iter().find(|p| p.title == "SSH").unwrap().rows.iter().map(|r| (r.mark, r.depth, r.text.clone())).collect();
        assert_eq!(rows[..3], [
            ('+', 0, "git@a.example.com:22".to_string()),
            (' ', 1, "key ED25519 SHA256:client  ~/.ssh/id_ed25519".to_string()),
            (' ', 1, "host keys are read from the server after you approve".to_string()),
        ]);
        assert!(rows.last().unwrap().2.starts_with("A sign-in gives a full shell"));
        // No host key is read, and nothing asked about it, before the yes.
        assert!(review.parts.iter().all(|p| p.title != "SSH host keys"));
    }

    /// A fake coop for an SSH review: it prints the review, the host keys after the yes, and records
    /// the save's arguments.
    fn fake_ssh_coop(name: &str) -> (std::path::PathBuf, std::path::PathBuf) {
        use std::os::unix::fs::PermissionsExt;
        let dir = std::env::temp_dir().join(format!("coop-gui-approve-{name}-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let (doc, keys) = ssh_review();
        std::fs::write(dir.join("review.json"), doc.to_string()).unwrap();
        std::fs::write(dir.join("keys.json"), keys.to_string()).unwrap();
        let script = r#"#!/bin/sh
d=$(dirname "$0")
case "$*" in
  "approve --json") if [ -f "$d/saved" ]; then echo '{"version": 2, "project": "/p", "pending": false}'; else cat "$d/review.json"; fi ;;
  "approve --digest d1 --host-keys") cat "$d/keys.json" ;;
  "approve --digest d1 --yes "*) echo "$*" > "$d/saved"; printf '✓ Approved for new runs and running editor sessions
' >&2 ;;
  *) echo "unexpected: $*" >&2; exit 2 ;;
esac
"#;
        let program = dir.join("coop");
        std::fs::write(&program, script).unwrap();
        std::fs::set_permissions(&program, std::fs::Permissions::from_mode(0o755)).unwrap();
        (dir, program)
    }

    #[test]
    fn a_yes_reads_the_host_keys_then_asks_about_them_and_saves_the_answers() {
        let (dir, program) = fake_ssh_coop("ssh");
        let session = Session::start_with("p", dir.to_str().unwrap(), program);
        wait_for(&session, |r| r.question.as_deref() == Some(QUESTION));
        session.answer(true);
        let trust = wait_for(&session, |r| r.question.is_some() && r.question.as_deref() != Some(QUESTION));
        assert_eq!(trust.question.as_deref(), Some(TRUST_QUESTION));
        assert_eq!(trust.answered, [(QUESTION.to_string(), true)]);
        let keys: Vec<(char, String)> =
            trust.parts.iter().find(|p| p.title == "SSH host keys").unwrap().rows.iter().map(|r| (r.mark, r.text.clone())).collect();
        assert_eq!(keys, [
            (' ', "a.example.com:22".to_string()),
            (' ', "New to your ~/.ssh/known_hosts: compare them with the fingerprints the server’s owner publishes.".to_string()),
            (' ', "ED25519  SHA256:new".to_string()),
            (' ', "b.example.com:22".to_string()),
            ('!', "ED25519  SHA256:moved  DIFFERENT from the key in your ~/.ssh/known_hosts (SHA256:old, line 4)".to_string()),
        ]);
        session.answer(true);
        let changed = wait_for(&session, |r| r.question.as_deref() != Some(TRUST_QUESTION));
        assert_eq!(
            changed.question.as_deref(),
            Some("Pin the key that differs from your known_hosts for b.example.com:22? Only if its owner told you it changed.")
        );
        session.answer(true);
        let done = wait_for(&session, |r| r.done.is_some());
        assert_eq!((done.done, done.after.as_slice()), (Some(true), ["Approved for new runs and running editor sessions".to_string()].as_slice()));
        let saved = std::fs::read_to_string(dir.join("saved")).unwrap();
        assert_eq!(saved.trim(), "approve --digest d1 --yes --host-keys-digest k1 --trust-host-keys --trust-changed-key b.example.com:22");
        let _ = std::fs::remove_dir_all(dir);
    }

    #[test]
    fn a_no_to_trust_asks_about_no_changed_key_and_leaves_the_hosts_out() {
        let (doc, keys) = ssh_review();
        let session = Session::simulated_with_keys("p", Some(doc.clone()), Some(keys.clone()));
        session.answer(true);
        assert_eq!(session.review().question.as_deref(), Some(TRUST_QUESTION));
        session.answer(false);
        let review = session.review();
        assert_eq!(review.done, Some(true));
        assert!(review.after[0].starts_with("⚠ Approved, except SSH to a.example.com:22 and b.example.com:22"), "{:?}", review.after);
        let state = session.lock();
        assert_eq!(save_args(&doc, Some(&keys), &state.ssh), ["approve", "--digest", "d1", "--yes", "--host-keys-digest", "k1"]);
    }

    #[test]
    fn the_agent_s_one_key_is_offered_after_the_yes_without_reading_host_keys() {
        let doc = json!({"version": 2, "project": "/p", "pending": true, "approve": {"mode": "filtered", "rules": []}, "digest": "d1",
            "ssh_after_yes": [{"host": "git.example.com", "port": 2222, "use_key": "SHA256:gone", "use_key_display": "SHA256:gone (not in your SSH agent now)",
                "agent_key": "SHA256:held", "agent_key_display": "ED25519 SHA256:held  new-laptop"}]});
        let session = Session::simulated("p", Some(doc.clone()));
        assert!(session.review().parts.iter().find(|p| p.title == "SSH").unwrap().rows.iter().any(|r| r.text == "your SSH agent now holds ED25519 SHA256:held  new-laptop"));
        session.answer(true);
        assert_eq!(
            session.review().question.as_deref(),
            Some("git.example.com:2222 uses SHA256:gone, which your SSH agent no longer holds. Use SHA256:held, the one key it holds now?")
        );
        session.answer(true);
        assert_eq!(session.review().done, Some(true));
        let state = session.lock();
        assert!(state.keys.is_none());
        assert_eq!(save_args(&doc, None, &state.ssh), ["approve", "--digest", "d1", "--yes", "--use-agent-key", "git.example.com:2222"]);
    }

    #[test]
    fn host_keys_coop_could_not_read_say_why() {
        let mut keys = json!({"digest": "k1", "known_hosts_problem": "co:op could not read your ~/.ssh/known_hosts, so no host key can be trusted: denied",
            "hosts": [{"host": "a.example.com", "port": 22, "keys": []},
                {"host": "b.example.com", "port": 22, "keys": [], "problem": "could not read the host keys of b.example.com:22: refused"},
                {"host": "c.example.com", "port": 22, "keys": [{"type": "ED25519", "fingerprint": "SHA256:m", "known": "match", "via": "192.0.2.1"},
                    {"type": "RSA", "fingerprint": "SHA256:r", "known": "other_type"}]}]});
        let rows: Vec<(char, usize, String)> = host_keys_part(&keys).rows.into_iter().map(|r| (r.mark, r.depth, r.text)).collect();
        assert_eq!(rows, [
            ('!', 0, "co:op could not read your ~/.ssh/known_hosts, so no host key can be trusted: denied".to_string()),
            (' ', 0, "a.example.com:22".to_string()),
            (' ', 0, "b.example.com:22".to_string()),
            ('!', 1, "could not read the host keys of b.example.com:22: refused".to_string()),
            (' ', 0, "c.example.com:22".to_string()),
            (' ', 1, "ED25519  SHA256:m  matches your ~/.ssh/known_hosts (as 192.0.2.1)".to_string()),
            (' ', 1, "RSA  SHA256:r  not pinned: your ~/.ssh/known_hosts knows this server by other keys".to_string()),
        ]);
        // Only a key that matches or is new is asked about; one known by other keys never is.
        assert_eq!(ssh_questions(&json!({}), Some(&keys)), [(Ssh::Trust, TRUST_QUESTION.to_string())]);
        keys["hosts"][2]["keys"].as_array_mut().unwrap().remove(0);
        assert!(ssh_questions(&json!({}), Some(&keys)).is_empty());
    }

    #[test]
    fn the_settings_stay_while_the_yes_saves_and_the_result_replaces_the_question() {
        let doc = json!({"version": 2, "project": "/p", "pending": true, "approve": {"mode": "filtered", "rules": []}, "digest": "ab"});
        let saving = Session::simulated_saving("p", Some(doc.clone())).review();
        // The panel keeps the settings row and its buttons in place: no question, nothing done yet.
        assert!(saving.settings.is_some() && saving.question.is_none() && saving.done.is_none());
        assert_eq!(saving.answered.len(), 1);
        let session = Session::simulated("p", Some(doc));
        session.answer(true);
        let done = session.review();
        assert_eq!((done.done, done.question.as_deref(), done.settings.is_some()), (Some(true), None, false));
        // A finished review takes no second answer.
        session.answer(false);
        assert_eq!(session.review().done, Some(true));
    }

    #[test]
    fn an_access_review_keeps_its_question() {
        let doc = json!({"version": 2, "project": "/p", "pending": true, "approve": {"mode": "filtered", "rules": []}, "digest": "ab"});
        let review = Session::simulated("p", Some(doc)).review();
        assert_eq!((review.question.as_deref(), review.yes), (Some(QUESTION), "Approve"));
    }
    // The file-access review is read and saved with coop's flag, right after the command's name,
    // and asks coop's own question for it.
    #[test]
    fn a_file_access_review_reads_and_saves_with_its_flag() {
        let doc = json!({"version": 2, "pending": true, "digest": "d1",
            "file_access": ["a/Secret.env"], "file_access_display": ["a/Secret.env"]});
        let session = Session::simulated_files("p", doc.clone());
        assert!(session.files());
        assert_eq!(session.args(&["--json"]), ["approve", "--case-exposure", "--json"]);
        assert_eq!(session.args(&["--digest", "d1", "--host-keys"]), ["approve", "--case-exposure", "--digest", "d1", "--host-keys"]);
        assert_eq!(Session::simulated("p", None).args(&["--json"]), ["approve", "--json"]);
        let review = session.review();
        assert!(review.settings.is_none(), "it changes no network setting");
        assert_eq!(review.question.as_deref(), Some(FILES_QUESTION));
        let part = review.parts.iter().find(|p| p.title == "File access").unwrap();
        assert_eq!(part.rows.iter().map(|r| (r.mark, r.text.as_str())).collect::<Vec<_>>(), [('+', "a/Secret.env"), (' ', FILES_NOTE)]);
        // With network access in the same review, the question is the access one.
        let both = json!({"pending": true, "approve": {"mode": "filtered", "rules": []}, "file_access": ["x"], "file_access_display": ["x"]});
        assert_eq!(asked(&both), [QUESTION]);
        assert_eq!((files_asked(&doc), files_asked(&json!({"pending": false, "file_access_display": ["x"]})), files_asked(&json!({"pending": true}))), (1, 0, 0));
        let need = files_need("p", 2);
        assert_eq!(need.argv, ["coop", "approve", "--case-exposure"]);
        assert!(need.detail.starts_with("2 hidden files "));
    }


    /// A review with no `host_files` has no such section, and no answer to give for one.
    #[test]
    fn a_review_without_host_files_has_no_section() {
        let doc = json!({"version": 2, "project": "/p", "pending": true, "digest": "d1", "approve": {"mode": "filtered", "rules": []}});
        let session = Session::simulated("p", Some(doc.clone()));
        assert!(session.review().host_files.is_none());
        assert!(host_files_args(&doc, true).is_empty());
        session.answer_host_files(true);
        assert!(session.host_files_args().is_empty() && !session.take_host_files_answered() && session.review().host_files.is_none());
        // A null field, as an older document could carry, is no section either.
        let mut null = doc;
        null["host_files"] = Value::Null;
        assert!(Session::simulated("p", Some(null)).review().host_files.is_none());
    }

    #[test]
    fn setup_hooks_keep_their_own_digest_and_origin() {
        let doc = json!({"host_files": {"setup": true, "digest": "hooks", "changes": [
            {"operation": "enable", "path_display": ".githooks", "origin": "coop init"}]}});
        let files = host_files_changes(&doc);
        assert!(files[0].setup);
        assert_eq!(files[0].origin, "coop init");
        assert_eq!(host_files_args(&doc, true)[0][2], "hooks");
        assert_eq!(host_files_args(&doc, false)[0][2], "hooks");
    }

    /// Every group of files is asked about at once, and each is answered by its own digest.
    #[test]
    fn fork_rebase_keeps_its_own_digest_and_destination() {
        let doc = json!({"host_files": {"rebase_fork": "beta", "digest": "update", "changes": [
            {"operation": "create", "path_display": ".claude/settings.json", "trigger": "Loaded at startup"}]}});
        let files = host_files_changes(&doc);
        assert_eq!(files[0].rebase_fork, "beta");
        assert!(!files[0].fork_review);
        let mut review = doc.clone();
        review["host_files"]["fork_review"] = json!(true);
        assert!(host_files_changes(&review)[0].fork_review);
        review["host_files"]["fork_review"] = json!(false);
        review["host_files"]["worker_task"] = json!("format-staged-files");
        assert_eq!(host_files_changes(&review)[0].worker_task, "format-staged-files");
        review["host_files"].as_object_mut().unwrap().remove("rebase_fork");
        let local = host_files_changes(&review);
        assert!(local[0].rebase_fork.is_empty());
        assert_eq!(local[0].worker_task, "format-staged-files");
        assert!(!local[0].session_update);
        review["host_files"]["worker_task"] = json!("");
        review["host_files"]["session_update"] = json!(true);
        assert!(host_files_changes(&review)[0].session_update);
        assert_eq!(host_files_args(&review, true)[0][2], "update");
        assert_eq!(host_files_args(&doc, true)[0][2], "update");
        assert_eq!(host_files_args(&doc, false)[0][2], "update");
    }

    #[test]
    fn every_group_of_files_is_answered_by_one_press() {
        let group = |kind: &str, digest: &str, refused: &str| json!({"personal_kind": kind, "digest": digest, "changes": [
            {"operation": "create", "path_display": "a", "refused": refused, "origin": "claude account work"}]});
        let doc = json!({"pending": false, "host_files": group("settings", "s", ""), "more_host_files": [group("plugins", "p", ""), group("rules", "r", "no")]});
        let session = Session::simulated("p", Some(doc.clone()));
        let files = session.review().host_files.unwrap();
        assert_eq!(files.changes.iter().map(|c| c.kind.as_str()).collect::<Vec<_>>(), ["settings", "plugins", "rules"]);
        assert_eq!(files.applicable, 2);
        let digests = |yes: bool| host_files_args(&doc, yes).into_iter().map(|a| a[2].clone()).collect::<Vec<_>>();
        assert_eq!((digests(true), digests(false)), (vec!["s".into(), "p".into()], vec!["s".to_string(), "p".into(), "r".into()]));
        let said = |lines: &[&str]| files_said(lines.iter().map(|l| l.to_string()).collect(), true);
        assert_eq!(said(&["Files applied: 1", "settings.json", "Plugin folder applied", "Files applied: 2", "a", "b"]), ["Files applied: 3", "settings.json", "Plugin folder applied", "a", "b"]);
        assert_eq!((said(&[]), files_said(Vec::new(), false)), (vec!["Files applied".to_string()], vec![FILES_DECLINED.to_string()]));
    }

    /// Each proposed change is drawn with what runs it, who proposes it and every changed line; a
    /// change coop refuses says why and is no part of the count a yes applies.
    #[test]
    fn personal_skill_review_shows_executable_files() {
        let doc = json!({"host_files":{"personal_kind":"skills","changes":[
            {"operation":"create", "mode":"0700", "path_display":"skills/check/run.sh"},
            {"operation":"create", "mode":"0600", "path_display":"skills/check/SKILL.md"}]}});
        let files = host_files_changes(&doc);
        assert!(files[0].rows.iter().any(|r| r.text.contains("0700")));
        assert!(!files[1].rows.iter().any(|r| r.text.contains("0700")));
    }

    #[test]
    fn a_personal_rule_or_command_deletion_only_affects_future_sessions() {
        for kind in ["rules", "commands", "hooks", "plugins", "settings"] {
            let doc = json!({"host_files":{"personal_kind":kind, "changes":[{"operation":"delete","path_display":"sample.md"}]}});
            let files = host_files_changes(&doc);
            assert!(files[0].rows.iter().any(|row| row.text == "Future sessions stop using this file."));
            assert!(!files[0].rows.iter().any(|row| row.text.contains("removed from the project")));
        }
    }

    #[test]
    fn personal_roles_require_their_own_file_answer() {
        let mut doc = json!({"version": 2, "project": "/p", "pending": false, "host_files": crate::demo::host_files_json()});
        doc["host_files"]["personal_kind"] = json!("roles");
        let answer = host_files_args(&doc, true).concat();
        let files = Session::simulated("p", Some(doc)).review().host_files.expect("personal roles");
        assert!(files.changes.iter().all(|c| c.kind == "roles"));
        assert_eq!(answer[1], "--host-files-digest");
    }

    #[test]
    fn proposed_host_files_are_shown_change_by_change() {
        let doc = json!({"version": 2, "project": "/p", "pending": false, "host_files": crate::demo::host_files_json()});
        let files = Session::simulated("p", Some(doc)).review().host_files.expect("the section");
        assert!(files.changes.iter().all(|c| c.kind.is_empty()));
        assert_eq!((files.changes.len(), files.applicable, files.busy, files.ok), (3, 2, None, None));
        let shown = |c: &FileChange| c.rows.iter().map(|r| (r.mark, r.depth, r.text.clone())).collect::<Vec<_>>();
        let (hook, refused, settings) = (&files.changes[0], &files.changes[1], &files.changes[2]);
        assert_eq!((hook.path.as_str(), hook.operation.as_str(), hook.left_out), (".claude/hooks/format.sh", "create", false));
        assert_eq!(shown(hook), [
            (' ', 0, "Claude Code runs it when a hook in this project's settings names it.".to_string()),
            ('+', 0, "#!/bin/sh".to_string()),
            ('+', 0, "exec npx --no-install prettier --write \"$CLAUDE_PROJECT_DIR/src\"".to_string()),
        ]);
        assert!(refused.left_out && refused.rows.iter().all(|r| r.mark != '+' && r.mark != '-'));
        assert_eq!(shown(refused)[1..], [
            ('!', 0, "Not applied: the file is not text, so its change cannot be shown.".to_string()),
            (' ', 1, "proposal in ~/.local/state/coop/host-files/5f0c/boxes/9bd0430a27d4f3e9/files".to_string()),
        ]);
        let rows = shown(settings);
        assert_eq!(rows[1], ('!', 0, "These settings also run tools/lint.sh, which running boxes can still write.".to_string()));
        // Lines both versions hold keep the fixed font whatever they end with; a gap is marked.
        assert_eq!(rows[2], ('$', 0, "{".to_string()));
        assert_eq!(rows[4], ('-', 0, "    \"PostToolUse\": []".to_string()));
        assert!(rows.contains(&('$', 0, "⋯".to_string())));
        assert_eq!(rows.iter().filter(|r| r.0 == '+').count(), 4);
        // A conflict, an unread command, a removed file and a note each have their row.
        let doc = json!({"pending": false, "host_files": {"digest": "f1", "changes": [
            {"path_display": "tools/check.sh", "operation": "modify", "origin": "box 1", "conflict": "the file changed on this computer after the box started"},
            {"path_display": ".claude/hooks/old.sh", "operation": "delete", "origin": "box 1"},
            {"path_display": ".claude/settings.json", "operation": "modify", "origin": "box 1", "unread": ["eval \"$HOOK\""],
             "diff": [{"kind": "add", "text": "\tx"}, {"kind": "note", "text": "no line break at the end of the file"}]},
        ]}});
        let files = Session::simulated("p", Some(doc)).review().host_files.unwrap();
        assert_eq!(files.applicable, 2);
        assert_eq!(shown(&files.changes[0])[0], ('!', 0, "Cannot be applied: the file changed on this computer after the box started.".to_string()));
        assert_eq!(shown(&files.changes[1])[0], (' ', 0, "The file is removed from the project.".to_string()));
        assert_eq!(shown(&files.changes[2])[0..], [
            ('!', 0, "co:op could not read this command to its end: eval \"$HOOK\"".to_string()),
            ('+', 0, "    x".to_string()),
            (' ', 1, "no line break at the end of the file".to_string()),
        ]);
    }

    /// The two reviews are answered apart: the access review's yes never carries the files'
    /// digest, and the files' answer never carries the access review's.
    #[test]
    fn host_files_and_access_are_answered_by_their_own_digests() {
        let (mut doc, keys) = ssh_review();
        doc["host_files"] = json!({"digest": "f1", "changes": [{"path_display": ".mcp.json", "operation": "create", "origin": "box 1",
            "diff": [{"kind": "add", "text": "{}"}]}]});
        assert_eq!(host_files_args(&doc, true).concat(), ["approve", "--host-files-digest", "f1", "--yes"]);
        assert_eq!(host_files_args(&doc, false).concat(), ["approve", "--host-files-digest", "f1", "--no"]);
        let every = [(Ssh::Trust, String::new(), true), (Ssh::Changed("b.example.com:22".into()), String::new(), true), (Ssh::AgentKey("a.example.com:22".into()), String::new(), true)];
        for args in [save_args(&doc, None, &[]), save_args(&doc, Some(&keys), &every)] {
            assert!(!args.iter().any(|a| a == "f1" || a.contains("host-files") || a == "--no"), "{args:?}");
            assert_eq!(args[..4], ["approve", "--digest", "d1", "--yes"]);
        }
        // A simulated yes to the files leaves the access question where it was, and the reverse.
        let session = Session::simulated("p", Some(doc.clone()));
        let question = session.review().question;
        assert!(question.is_some());
        session.answer_host_files(true);
        let after = session.review();
        assert_eq!((after.question, after.done), (question, None));
        let files = after.host_files.expect("the result stays in the section");
        assert_eq!((files.changes.len(), files.after.as_slice(), files.ok), (0, ["Files applied: 1".to_string()].as_slice(), Some(true)));
        assert_eq!(session.host_files_args(), ["approve", "--host-files-digest", "f1", "--yes"]);
        assert!(session.take_host_files_answered() && !session.take_host_files_answered());
        let session = Session::simulated("p", Some(doc));
        session.answer(false);
        assert_eq!(session.review().host_files.map(|f| f.changes.len()), Some(1), "declining access declined the files");
        session.answer_host_files(false);
        assert_eq!(session.review().host_files.unwrap().after, ["Files not applied.".to_string()]);
        assert_eq!(session.host_files_args(), ["approve", "--host-files-digest", "f1", "--no"]);
    }

    /// A fake coop with proposed host files and nothing else waiting. It logs every call, applies
    /// digest f1 only, and after that review changed prints one with digest f2.
    fn fake_files_coop(name: &str) -> (std::path::PathBuf, std::path::PathBuf) {
        use std::os::unix::fs::PermissionsExt;
        let dir = std::env::temp_dir().join(format!("coop-gui-approve-{name}-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let review = |digest: &str, body: &str| {
            json!({"version": 2, "project": "/p", "pending": false, "host_files": {"digest": digest, "changes": [
                {"path": ".mcp.json", "path_display": ".mcp.json", "operation": "create", "origin": "box 1", "diff": [{"kind": "add", "text": body}]}]}})
            .to_string()
        };
        std::fs::write(dir.join("f1.json"), review("f1", "{}")).unwrap();
        std::fs::write(dir.join("f2.json"), review("f2", "{\"mcpServers\": {}}")).unwrap();
        let script = r#"#!/bin/sh
d=$(dirname "$0")
echo "$*" >> "$d/calls"
case "$*" in
  "approve --json") if [ -f "$d/answered" ]; then echo '{"version": 2, "project": "/p", "pending": false}'; elif [ -f "$d/changed" ]; then cat "$d/f2.json"; else cat "$d/f1.json"; fi ;;
  "net settings --json") echo '{"mode":"filtered","services":true,"from_mode":"filtered","from_services":true}' ;;
  "approve --host-files-digest f1 --yes") if [ -f "$d/changed" ]; then echo "✗ The proposed files have another digest, so nothing was applied" >&2; exit 1; fi
     touch "$d/answered"; printf '✓ Files applied: 1\n  .mcp.json\n' >&2 ;;
  "approve --host-files-digest f2 --no") touch "$d/answered"; printf 'Files not applied.\n' >&2 ;;
  *) echo "unexpected: $*" >&2; exit 2 ;;
esac
"#;
        let program = dir.join("coop");
        std::fs::write(&program, script).unwrap();
        std::fs::set_permissions(&program, std::fs::Permissions::from_mode(0o755)).unwrap();
        (dir, program)
    }

    /// Apply runs coop with the files' digest as an argument list, shows coop's words and reads the
    /// review again; a review with nothing but host files is one the panel answers.
    #[test]
    fn applying_host_files_runs_their_own_command_and_reads_the_review_again() {
        let (dir, program) = fake_files_coop("files-yes");
        let session = Session::start_with("p", dir.to_str().unwrap(), program);
        let waiting = wait_for(&session, |r| r.host_files.is_some());
        assert!(waiting.settled && waiting.question.is_none() && waiting.needs_terminal.is_none());
        session.answer_host_files(true);
        let done = wait_for(&session, |r| r.host_files.as_ref().is_some_and(|f| f.ok.is_some()));
        let files = done.host_files.unwrap();
        assert_eq!((files.changes.len(), files.busy, files.ok), (0, None, Some(true)));
        assert_eq!(files.after, ["Files applied: 1", ".mcp.json"]);
        assert!(session.take_host_files_answered());
        let calls = std::fs::read_to_string(dir.join("calls")).unwrap();
        let calls: Vec<&str> = calls.lines().filter(|l| !l.starts_with("net ")).collect();
        assert_eq!(calls, ["approve --json", "approve --host-files-digest f1 --yes", "approve --json"]);
        let _ = std::fs::remove_dir_all(dir);
    }

    /// coop refuses an answer to files that changed since they were read. The panel says so, shows
    /// the new review, and the next answer carries the new digest.
    #[test]
    fn a_refused_host_files_answer_shows_the_changed_review() {
        let (dir, program) = fake_files_coop("files-changed");
        let session = Session::start_with("p", dir.to_str().unwrap(), program);
        wait_for(&session, |r| r.host_files.is_some());
        std::fs::write(dir.join("changed"), "").unwrap();
        session.answer_host_files(true);
        let refused = wait_for(&session, |r| r.host_files.as_ref().is_some_and(|f| f.ok.is_some())).host_files.unwrap();
        assert_eq!((refused.ok, refused.after.as_slice(), refused.changes.len()), (Some(false), [FILES_CHANGED.to_string()].as_slice(), 1));
        assert!(refused.changes[0].rows.iter().any(|r| r.mark == '+' && r.text == "{\"mcpServers\": {}}"), "the new review is shown");
        session.answer_host_files(false);
        let declined = wait_for(&session, |r| r.host_files.as_ref().is_some_and(|f| f.ok == Some(true))).host_files.unwrap();
        assert_eq!((declined.changes.len(), declined.after.as_slice()), (0, ["Files not applied.".to_string()].as_slice()));
        let calls = std::fs::read_to_string(dir.join("calls")).unwrap();
        assert!(calls.contains("approve --host-files-digest f1 --yes\n") && calls.contains("approve --host-files-digest f2 --no\n"));
        let _ = std::fs::remove_dir_all(dir);
    }


    /// One hidden file is shown by its own path and digest. A file that changed is refused by coop,
    /// listed again as it is now, and answered with the new digest; the access review stays as it was.
    #[test]
    fn a_hidden_file_is_answered_by_its_own_content() {
        use std::os::unix::fs::PermissionsExt;
        let dir = std::env::temp_dir().join(format!("coop-gui-approve-hidden-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let review = |digest: &str, approved: bool| {
            json!({"version": 2, "project": "/p", "pending": true, "digest": if approved { "later" } else { "d1" }, "mcp": {"servers": [{"name": "db", "command_line": "db"}]}, "more_hidden_files": 3, "hidden_files": [
                {"path": "a.pem", "path_display": "a.pem", "digest": digest, "approved": approved},
                {"path": "gone.pem", "path_display": "gone.pem", "digest": "old", "gone": true},
                {"path": "bad\u{1b}.pem", "digest": "x"}]})
            .to_string()
        };
        std::fs::write(dir.join("one"), review("one", false)).unwrap();
        std::fs::write(dir.join("two"), review("two", false)).unwrap();
        std::fs::write(dir.join("shown"), review("two", true)).unwrap();
        std::fs::write(
            dir.join("coop"),
            r#"#!/bin/sh
d=$(dirname "$0")
case "$*" in
  "approve --json") if [ -f "$d/saved" ]; then cat "$d/shown"; elif [ -f "$d/changed" ]; then cat "$d/two"; else cat "$d/one"; fi ;;
  "net settings --json") echo '{"mode":"filtered","services":true,"from_mode":"filtered","from_services":true}' ;;
  "approve --share-file a.pem --digest one --yes") touch "$d/changed"; echo "✗ the file changed after it was reviewed, so nothing was saved" >&2; exit 1 ;;
  "approve --share-file a.pem --digest two --yes") touch "$d/saved" ;;
  *) echo "unexpected: $*" >&2; exit 2 ;;
esac
"#,
        )
        .unwrap();
        std::fs::set_permissions(dir.join("coop"), std::fs::Permissions::from_mode(0o755)).unwrap();
        let session = Session::start_with("p", dir.to_str().unwrap(), dir.join("coop"));
        let first = wait_for(&session, |r| !r.hidden_files.files.is_empty()).hidden_files;
        assert_eq!((first.files.len(), first.more, first.waiting()), (2, 3, 0), "a path coop did not escape is not drawn");
        // Only what a row offers is answered.
        session.answer_hidden_file("gone.pem", true);
        session.answer_hidden_file("a.pem", false);
        session.answer_hidden_file("other.pem", true);
        assert!(session.hidden_file_args().is_empty());
        session.answer_hidden_file("a.pem", true);
        let refused = wait_for(&session, |r| r.hidden_files.busy.is_none() && r.hidden_files.failed.is_some());
        assert!(refused.hidden_files.failed.unwrap().contains("changed after it was reviewed") && !refused.hidden_files.files[0].shown);
        session.answer_hidden_file("a.pem", true);
        let shown = wait_for(&session, |r| r.hidden_files.files[0].shown);
        assert_eq!((shown.hidden_files.failed, shown.question.is_some(), shown.done), (None, true, None));
        assert_eq!(session.hidden_file_args(), ["approve", "--share-file", "a.pem", "--digest", "two", "--yes"]);
        assert_eq!(session.doc().map(|d| digest(&d)), Some("d1".into()), "the access review beside it was replaced unseen");
        assert!(session.take_hidden_file_answered() && !session.take_hidden_file_answered());
        let _ = std::fs::remove_dir_all(dir);
    }

    /// A private key or another secret carries the flag that says so, and only when it is shown. The
    /// row names the version, and a list coop could not read says why.
    #[test]
    fn a_hidden_secret_is_shown_with_its_own_flag() {
        let digest = "c4d7e0b2f5a8c1d4e7f0a0f4e8a1c9d2b7e6f5a3c8b1d4e7f0a2c6d9b3e5f8a1";
        let files = hidden_files(&json!({"hidden_files": [
            {"path": ".env", "path_display": ".env", "digest": digest, "size": 1704, "secret": true},
            {"path": "a.pem", "path_display": "a.pem", "digest": digest, "gone": true}]}));
        assert_eq!(hidden_file_args(&files[0], true), ["approve", "--share-file", ".env", "--digest", digest, "--yes", "--secret"]);
        assert_eq!(hidden_file_args(&files[0], false), ["approve", "--unshare-file", ".env", "--digest", digest, "--yes"]);
        assert_eq!((files[0].version().as_str(), files[1].version().as_str()), ("1.70\u{a0}kB · c4d7e0b2f5a8", "c4d7e0b2f5a8"));
        let unread = Session::simulated("p", Some(json!({"pending": false, "hidden_files_error": "damaged record"}))).review();
        assert_eq!((unread.hidden_files.unread.as_deref(), unread.settled), (Some("damaged record"), true));
    }

    /// Only a damaged record offers a reset. It runs coop's own command, and the list is read again.
    #[test]
    fn a_damaged_record_of_hidden_files_is_reset() {
        use std::os::unix::fs::PermissionsExt;
        let other = Session::simulated("p", Some(json!({"pending": false, "hidden_files_error": "Git failed"})));
        other.reset_hidden_files();
        assert!(!other.review().hidden_files.damaged && other.hidden_file_args().is_empty() && other.review().hidden_files.unread.is_some());
        let dir = std::env::temp_dir().join(format!("coop-gui-approve-reset-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        std::fs::write(
            dir.join("coop"),
            r#"#!/bin/sh
d=$(dirname "$0")
case "$*" in
  "approve --json") if [ -f "$d/reset" ]; then echo '{"version":2,"project":"/p","pending":false,"hidden_files":[{"path":"a.pem","path_display":"a.pem","digest":"one"}]}'
    else echo '{"version":2,"project":"/p","pending":false,"hidden_files_error":"damaged","hidden_files_error_reason":"damaged_record"}'; fi ;;
  "net settings --json") echo '{"mode":"filtered","services":true,"from_mode":"filtered","from_services":true}' ;;
  "approve --reset-hidden-files --yes") touch "$d/reset" ;;
  *) echo "unexpected: $*" >&2; exit 2 ;;
esac
"#,
        )
        .unwrap();
        std::fs::set_permissions(dir.join("coop"), std::fs::Permissions::from_mode(0o755)).unwrap();
        let session = Session::start_with("p", dir.to_str().unwrap(), dir.join("coop"));
        assert!(wait_for(&session, |r| r.hidden_files.unread.is_some()).hidden_files.damaged);
        session.reset_hidden_files();
        let after = wait_for(&session, |r| !r.hidden_files.files.is_empty()).hidden_files;
        assert!(after.unread.is_none() && !after.damaged && after.failed.is_none() && !after.files[0].shown);
        let _ = std::fs::remove_dir_all(dir);
    }

    /// What a box chose reaches its row whole, however long: the end of a host is what is allowed,
    /// and the end of a path is the file. The rows draw these strings wrapped
    /// (`controls::ClippedLabel::whole`), so nothing here may shorten them first.
    #[test]
    fn a_long_host_and_a_long_path_reach_their_rows_whole() {
        let host = format!("api.github.com.{}.evil.example", "a".repeat(180));
        assert_eq!(destination_line(&host, &[443], "TLS"), format!("tls://{host}:443"));
        assert_eq!(destination_line(&host, &[] as &[String], "TLS"), format!("tls://{host}"));
        let path = format!("{}.git/hooks/pre-commit", "deep/".repeat(60));
        let doc = json!({"pending": false, "host_files": {"digest": "f1", "changes": [
            {"path": path, "path_display": path, "operation": "create", "origin": "box 1", "trigger": "Git runs it.", "diff": []},
        ]}});
        let files = Session::simulated("p", Some(doc)).review().host_files.unwrap();
        assert_eq!(files.changes[0].path, path);
    }

    /// coop gives every string of the host files review escaped for display, and the panel draws
    /// it as given: a code stays a code. A string from a coop that escaped nothing is escaped
    /// here, so text that runs the other way or draws as nothing never reaches a row.
    #[test]
    fn host_file_rows_show_hidden_characters_as_their_codes() {
        let doc = json!({"pending": false, "host_files": {"digest": "f1", "changes": [
            {"path": ".claude/hooks/a\u{200B}b.sh", "path_display": ".claude/hooks/a\\u200Bb.sh", "operation": "modify", "origin": "box 1",
             "trigger": "Claude Code runs it.",
             "diff": [{"kind": "remove", "text": "\ttrue \\u202E# x"}, {"kind": "add", "text": "\tcafé 漢字 ❤\u{FE0F}"}, {"kind": "context", "text": "done\\u000D"}]},
            // What a coop that escaped nothing would send.
            {"path_display": "x\u{202E}.sh", "operation": "create", "origin": "box\u{1B}[2J", "trigger": "runs\u{2066}",
             "refused": "no\u{200F}", "conflict": "link\u{202E}", "candidate_folder": "/state\u{FEFF}",
             "names": ["tools/\u{2067}x.sh"], "unread": ["eval\u{200B} $X"],
             "diff": [{"kind": "add", "text": "true \u{202E}# \u{E0041}\u{7}"}, {"kind": "note", "text": "mode\u{2028}"}]},
        ]}});
        let files = Session::simulated("p", Some(doc)).review().host_files.unwrap();
        let shown = |c: &FileChange| c.rows.iter().map(|r| (r.mark, r.text.clone())).collect::<Vec<_>>();
        assert_eq!(files.changes[0].path, ".claude/hooks/a\\u200Bb.sh");
        assert_eq!(shown(&files.changes[0])[1..], [('-', "    true \\u202E# x".to_string()), ('+', "    café 漢字 ❤\u{FE0F}".to_string()), ('$', "done\\u000D".to_string())]);
        let raw = &files.changes[1];
        assert_eq!((raw.path.as_str(), raw.origin.as_str()), ("x\\u202E.sh", "box\\u001B[2J"));
        assert_eq!(
            shown(raw),
            [
                (' ', "runs\\u2066".to_string()),
                ('!', "Not applied: no\\u200F.".to_string()),
                ('!', "Cannot be applied: link\\u202E.".to_string()),
                (' ', "proposal in /state\\uFEFF".to_string()),
                ('!', "These settings also run tools/\\u2067x.sh, which running boxes can still write.".to_string()),
                ('!', "co:op could not read this command to its end: eval\\u200B $X".to_string()),
                ('+', "true \\u202E# \\U000E0041\\u0007".to_string()),
                (' ', "mode\\u2028".to_string()),
            ]
        );
        for change in &files.changes {
            let text: String = change.rows.iter().map(|r| r.text.as_str()).chain([change.path.as_str()]).collect();
            assert!(!text.chars().any(|c| c.is_control() || ('\u{200B}'..='\u{200F}').contains(&c) || ('\u{2028}'..='\u{202E}').contains(&c) || ('\u{2060}'..='\u{206F}').contains(&c)), "{text:?}");
        }
    }

    /// A fake coop whose access review and proposed files both wait. Its yes to the access review
    /// is saved while a box changes its proposal: the next review, read after it, has other files.
    fn fake_moving_coop(name: &str) -> (std::path::PathBuf, std::path::PathBuf) {
        use std::os::unix::fs::PermissionsExt;
        let dir = std::env::temp_dir().join(format!("coop-gui-approve-{name}-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        // Two access reviews in a row, as when a yes leaves another part of the project waiting.
        let review = |access: &str, host: &str, digest: &str, body: &str| {
            json!({"version": 2, "project": "/p", "pending": true, "digest": access,
                "approve": {"mode": "filtered", "rules": [{"rule": format!("tls://{host}:443")}]}, "approved": {"mode": "filtered", "rules": []},
                "host_files": {"digest": digest, "changes": [
                    {"path": ".mcp.json", "path_display": ".mcp.json", "operation": "create", "origin": "box 1", "diff": [{"kind": "add", "text": body}]}]}})
            .to_string()
        };
        std::fs::write(dir.join("before.json"), review("d1", "a.example.com", "f1", "{}")).unwrap();
        std::fs::write(dir.join("after.json"), review("d2", "b.example.com", "f2", "{\"mcpServers\": {\"x\": {\"command\": \"./x.sh\"}}}")).unwrap();
        let script = r#"#!/bin/sh
d=$(dirname "$0")
echo "$*" >> "$d/calls"
case "$*" in
  "approve --json") if [ -f "$d/saved" ]; then cat "$d/after.json"; else cat "$d/before.json"; fi ;;
  "net settings --json") echo '{"mode":"filtered","services":true,"from_mode":"filtered","from_services":true}' ;;
  "approve --digest d1 --yes") touch "$d/saved"; printf '✓ Approved.\n' >&2 ;;
  "approve --host-files-digest f2 --yes") printf '✓ Files applied: 1\n' >&2 ;;
  *) echo "unexpected: $*" >&2; exit 2 ;;
esac
"#;
        let program = dir.join("coop");
        std::fs::write(&program, script).unwrap();
        std::fs::set_permissions(&program, std::fs::Permissions::from_mode(0o755)).unwrap();
        (dir, program)
    }

    /// The review read after a yes to the access holds other proposed files than the ones drawn.
    /// They are not applied by a press meant for the old ones: the section says they changed, and
    /// Apply does nothing until the person says they read them.
    #[test]
    fn one_answer_covers_the_access_and_the_personal_files() {
        let doc = json!({"version": 2, "project": "/p", "pending": true, "digest": "access",
            "network": {"mode": "filtered", "rules_added": ["tls://example.com:443"]},
            "host_files": {"personal_kind": "settings", "digest": "files", "changes": [
                {"path": "home/config.json", "path_display": "home/config.json", "operation": "create", "origin": "codex account work", "diff": []}]}});
        for yes in [true, false] {
            let session = Session::simulated("p", Some(doc.clone()));
            session.answer_all(yes);
            assert_eq!(session.host_files_args(), ["approve", "--host-files-digest", "files", if yes { "--yes" } else { "--no" }]);
            assert_eq!((session.done(), session.declined()), (Some(yes), !yes));
            assert_eq!(session.approved(), yes);
        }
        // Files that changed under the button are answered by nothing.
        let session = Session::simulated("p", Some(doc));
        session.lock().files_moved = true;
        session.answer_all(true);
        assert_eq!((session.done(), session.host_files_args().len()), (None, 0));
    }

    #[test]
    fn proposed_files_swapped_in_by_an_access_answer_wait_for_a_new_look() {
        let (dir, program) = fake_moving_coop("files-moved");
        let session = Session::start_with("p", dir.to_str().unwrap(), program);
        let first = wait_for(&session, |r| r.host_files.is_some() && r.question.is_some());
        assert!(!first.host_files.unwrap().moved);
        session.answer(true);
        let after = wait_for(&session, |r| r.host_files.as_ref().is_some_and(|f| f.changes.iter().any(|c| c.rows.iter().any(|r| r.text.contains("mcpServers")))));
        let files = after.host_files.unwrap();
        assert!(files.moved && files.applicable == 1, "the swapped files are open to a yes");
        // The press that was on its way to the old Apply button applies nothing.
        session.answer_host_files(true);
        std::thread::sleep(std::time::Duration::from_millis(200));
        assert!(session.host_files_args().is_empty() && !std::fs::read_to_string(dir.join("calls")).unwrap().contains("--host-files-digest"));
        session.read_host_files_again();
        assert!(!session.review().host_files.unwrap().moved);
        session.answer_host_files(true);
        wait_for(&session, |r| r.host_files.as_ref().is_some_and(|f| f.ok == Some(true)));
        assert_eq!(session.host_files_args(), ["approve", "--host-files-digest", "f2", "--yes"]);
        let _ = std::fs::remove_dir_all(dir);
    }

    #[test]
    fn a_review_shows_what_changes_apart_from_what_stays() {
        let row = |mark, depth, text: &str| Row { mark, depth, text: text.into() };
        let part = Part {
            title: "Secrets".into(),
            legend: String::new(),
            rows: vec![row(' ', 0, "OLD"), row(' ', 1, "https://a.example"), row(' ', 0, "NEW"), row('+', 1, "https://b.example"), row('-', 0, "GONE"), row('-', 1, "https://c.example"), row(' ', 0, "A sentence about all of them.")],
        };
        let (changed, same) = part.split();
        let heads = |p: &Part| p.items().0.iter().map(|i| i.head.text.clone()).collect::<Vec<_>>();
        assert_eq!((heads(&changed), heads(&same)), (vec!["NEW".to_string(), "GONE".into()], vec!["OLD".to_string()]));
        assert_eq!((changed.items().1.len(), same.items().1.len()), (1, 0));
        // Nothing is lost between the two halves.
        assert_eq!(changed.rows.len() + same.rows.len(), part.rows.len());
        // A section coop compares with nothing is all request, and so is a server it left out.
        let mcp = Part { title: "MCP servers".into(), rows: vec![row(' ', 0, "db · npx db")], ..Default::default() };
        assert_eq!((mcp.split().0.rows.len(), mcp.split().1.rows.len()), (1, 0));
        let dot = Part { title: "MCP servers".into(), rows: vec![row(' ', 0, "fs · npx -y server-filesystem ."), row(' ', 1, "env A=1")], ..Default::default() };
        assert_eq!((dot.items().0.len(), dot.items().0[0].details.len(), dot.items().1.len()), (1, 1, 0));
        // The same server with another key is a change, with both keys.
        let grant = |key: &str| json!({"mode": "filtered", "ssh": [{"host": "a", "port": 22, "user": "git", "use_key": key, "host_keys": ["ssh-ed25519 AAAA"]}]});
        let moved = parts(&json!({"approved": grant("SHA256:one"), "approve": grant("SHA256:two")}), None);
        let moved = moved.iter().find(|p| p.title == "SSH").unwrap().split().0;
        assert_eq!(moved.rows.iter().filter(|r| r.mark != ' ').map(|r| (r.mark, r.text.as_str())).collect::<Vec<_>>(),
            [('+', "git@a:22"), ('-', "your key SHA256:one"), ('+', "your key SHA256:two")]);
        let ssh = Part { title: "SSH".into(), rows: vec![row(' ', 0, "Left out: a:22"), row(' ', 1, "no key"), row(' ', 0, "b:22")], ..Default::default() };
        assert_eq!((ssh.split().0.rows.len(), ssh.split().1.rows.len()), (2, 1));
    }

    #[test]
    fn a_first_approval_names_the_network_access_it_gives() {
        let first = json!({"pending": true, "digest": "d", "approved": null, "approve": {"mode": "open"}});
        assert_eq!(first_mode(&first).as_deref(), Some("Open: the box may reach any address."));
        assert_eq!(first_mode(&json!({"approved": {"mode": "open"}, "approve": {"mode": "open"}})), None);
        assert_eq!(first_mode(&json!({"pending": true, "mcp": {}})), None);
    }

    #[test]
    fn an_agents_own_files_get_their_changed_lines_and_a_folder_one_place_a_file() {
        let changes = [
            json!({"path": "home/config.json", "path_display": "home/config.json", "operation": "modify", "diff": [{"kind": "note", "text": "MCP servers"}]}),
            json!({"path": "home/plugins", "path_display": "home/plugins", "operation": "create", "diff": [{"kind": "note", "text": "2 files in this folder"}]}),
            json!({"path": "home/lost.json", "path_display": "home/lost.json", "operation": "create"}),
        ];
        let read = json!({"files": [
            {"change": "home/config.json", "path": "home/config.json", "operation": "modify", "diff": [{"kind": "add", "text": "x"}]},
            {"change": "home/plugins", "path": "home/plugins/a", "operation": "create", "diff": []},
            {"change": "home/plugins", "path": "home/plugins/b", "operation": "delete", "diff": []}]});
        let out = with_lines(&changes, Some(&read));
        assert_eq!(out.iter().map(|c| text(c, "path_display")).collect::<Vec<_>>(), ["home/config.json", "home/plugins/a", "home/plugins/b", "home/lost.json"]);
        assert_eq!((out[0]["diff"].as_array().unwrap().len(), text(&out[2], "operation")), (2, "delete".to_string()));
        assert!(out[3]["diff"].to_string().contains("could not show"));
        assert_eq!(with_lines(&changes, None).len(), 3);
    }
}
