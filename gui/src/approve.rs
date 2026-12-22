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
//! A review coop can answer only at a terminal (`needs_terminal`: a path JSON cannot carry) goes to
//! `coop approve` in the window's console.

use std::path::PathBuf;
use std::process::{Command, Stdio};
use std::sync::atomic::AtomicBool;
use std::sync::{Arc, Mutex};

use serde_json::Value;

use crate::live::{self, list, text};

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

/// What the panel draws.
#[derive(Clone, Default)]
pub struct Review {
    pub settings: Option<Settings>,
    pub settled: bool,
    pub loaded: bool,
    /// coop refused or failed before it printed any review: there is nothing to show.
    pub unread: bool,
    pub service_rules: bool,
    pub parts: Vec<Part>,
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
const FILES_NOTE: &str = "This applies only where co:op hides files with mount protection, such as on Apple Container. It cannot cover every spelling of these names there, so a box could read them under another letter case. With eBPF protection they stay hidden. Approving accepts this for new runs and service starts.";
/// The flag of coop's file-access review.
pub const FILES_FLAG: &str = "--case-exposure";
const USES_QUESTION: &str = "Approve these dependencies for coop up and new runs?";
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
                Ok(doc) => state.doc = Some(doc),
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
                            state.doc = Some(doc);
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

    /// The person pressed Decline: nothing was approved, by their choice.
    pub fn declined(&self) -> bool {
        self.lock().declined
    }

    pub fn review(&self) -> Review {
        let state = self.lock();
        let mut review =
            Review { done: state.done, after: state.after.clone(), earlier: state.earlier.clone(), yes: "Approve", ..Default::default() };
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

/// Where coop writes the rules it adds, relative to the project.
pub const PROJECT_FILE: &str = ".agent/project.yaml";

fn digest(doc: &Value) -> String {
    doc.get("digest").and_then(Value::as_str).unwrap_or("").to_string()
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
                Ok(doc)
            }
            Ok((false, stdout, stderr)) => Err(crate::model::command_failure(stdout.as_bytes(), stderr.as_bytes())
                .unwrap_or_else(|| "coop approve --json failed.".into())),
            Err(err) => Err(format!("Could not run coop: {err}")),
        }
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
    if !why.is_empty() {
        parts.push(Part { title: "Why approval is needed".into(), legend: String::new(), rows: vec![Row { mark: ' ', depth: 0, text: why }] });
    }
    if !after.is_null() {
        let mode = |v: &Value| v.get("mode").and_then(Value::as_str).unwrap_or("").to_string();
        let said = |m: &str| match m {
            "filtered" => "Filtered: only approved network traffic is allowed.".to_string(),
            "open" => "Open: the box may reach any address.".to_string(),
            "none" | "offline" => "Offline: the box has no network.".to_string(),
            other => other.to_string(),
        };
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
                rows.push(Row { mark: '-', depth: 0, text: format!("{name} will no longer be used for:") });
                rows.extend(old.iter().map(|l| Row { mark: '-', depth: 1, text: l.clone() }));
                continue;
            }
            let said = match (moved, now_optional.contains(name)) {
                (true, true) => format!("{name} (now optional) may be used for:"),
                (true, false) => format!("{name} (now required) may be used for:"),
                (false, true) => format!("{name} (optional) may be used for:"),
                (false, false) => format!("{name} may be used for:"),
            };
            rows.push(Row { mark: if moved { '+' } else { ' ' }, depth: 0, text: said });
            rows.extend(new.iter().map(|l| Row { mark: if old.contains(l) { ' ' } else { '+' }, depth: 1, text: l.clone() }));
            rows.extend(old.iter().filter(|l| !new.contains(l)).map(|l| Row { mark: '-', depth: 1, text: l.clone() }));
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
        let listed = |v: &Value| list(v, "ssh").into_iter().filter(|g| !asked.contains(&address(g))).map(|g| host(&g)).collect::<Vec<_>>();
        let (was, now) = (listed(before), listed(after));
        let mut rows: Vec<Row> =
            now.iter().map(|h| Row { mark: if was.contains(h) { ' ' } else { '+' }, depth: 0, text: h.clone() }).collect();
        rows.extend(was.iter().filter(|h| !now.contains(h)).map(|h| Row { mark: '-', depth: 0, text: h.clone() }));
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
                text: "A sign-in opens a whole session: a shell on the server and its network reach (ssh -D, -L, -W, ProxyJump). Every server with the same host key is covered too.".into(),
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
            "agent" => "Skipped: your Codex, Grok or Antigravity config has a server with this name, which runs instead.",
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
        assert!(secrets.contains(&(' ', "API_KEY may be used for:")));
        // It was required and a yes makes it optional: the row says what changed.
        assert!(secrets.contains(&('+', "EXTRA (now optional) may be used for:")), "{secrets:?}");
        // A review with neither has neither part.
        let plain = parts_of_plain();
        assert!(!plain.iter().any(|p| p.title == "Why approval is needed" || p.title == "Service definitions"));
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
        assert!(rows.last().unwrap().2.starts_with("A sign-in opens a whole session"));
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

}
