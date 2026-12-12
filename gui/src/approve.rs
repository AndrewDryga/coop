//! A `coop approve` review for the side panel of the Network page.
//!
//! coop prints the review a terminal would show as JSON with `coop approve --json`, with a digest
//! of everything a yes saves, and saves it with `coop approve --digest <digest> --yes` only while
//! the review still has that digest. So the panel shows exactly what a yes saves, and a request
//! that changed after it was shown is refused instead of approved. Nothing here answers on its
//! own: the second command runs only when the person presses Approve.
//!
//! A review coop can answer only at a terminal (`needs_terminal`: SSH host keys read after the
//! yes, a new client key, a path JSON cannot carry) goes to `coop approve` in the window's console.

use std::process::{Command, Stdio};
use std::sync::atomic::AtomicBool;
use std::sync::{Arc, Mutex};

use serde_json::Value;

use crate::live;

pub struct Session {
    pub project: String,
    /// The project's folder; empty for the simulated data, which runs no command.
    dir: String,
    state: Mutex<State>,
    /// The window has shown this session's end.
    pub told: AtomicBool,
}

#[derive(Default)]
struct State {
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
}

/// One line of the review.
pub struct Row {
    /// '+' for what a yes adds, '-' for what it removes, ' ' for everything else.
    pub mark: char,
    /// How far in it sits, in levels below the section.
    pub depth: usize,
    pub text: String,
}

/// A section of the review.
#[derive(Default)]
pub struct Part {
    pub title: String,
    pub legend: String,
    pub rows: Vec<Row>,
}

/// What the panel draws.
#[derive(Default)]
pub struct Review {
    pub parts: Vec<Part>,
    /// Questions already answered, with the answer.
    pub answered: Vec<(String, bool)>,
    /// The question that waits for the person's answer.
    pub question: Option<String>,
    /// Why only `coop approve` at a terminal can answer this review.
    pub needs_terminal: Option<String>,
    /// What coop said after the answer: its result, or its reason for refusing.
    pub after: Vec<String>,
    pub done: Option<bool>,
}

/// The question the two buttons answer. coop asks it in these words at a terminal.
const QUESTION: &str = "Approve this access for new runs and running editor sessions?";

impl Session {
    /// Reads the project's review with `coop approve --json` in `dir`, in the background.
    pub fn start(project: &str, dir: &str) -> Arc<Session> {
        let session = Arc::new(Session {
            project: project.to_string(),
            dir: dir.to_string(),
            state: Mutex::new(State::default()),
            told: AtomicBool::new(false),
        });
        let shared = session.clone();
        std::thread::spawn(move || {
            let out = coop(&shared.dir, &["approve", "--json"]);
            let mut state = shared.lock();
            match out {
                Ok((true, stdout, _)) => match serde_json::from_str::<Value>(&stdout) {
                    Ok(doc) => state.doc = Some(doc),
                    Err(_) => state.failed = Some("coop approve --json printed no review.".into()),
                },
                Ok((false, stdout, stderr)) => {
                    state.failed = Some(
                        crate::model::command_failure(stdout.as_bytes(), stderr.as_bytes())
                            .unwrap_or_else(|| "coop approve --json failed.".into()),
                    )
                }
                Err(err) => state.failed = Some(format!("Could not run coop: {err}")),
            }
            if state.failed.is_some() {
                state.done = Some(false);
            }
        });
        session
    }

    /// A session that runs no command, on a review the simulated data made.
    pub fn simulated(project: &str, doc: Option<Value>) -> Arc<Session> {
        Arc::new(Session {
            project: project.to_string(),
            dir: String::new(),
            state: Mutex::new(State { doc, ..Default::default() }),
            told: AtomicBool::new(false),
        })
    }

    fn lock(&self) -> std::sync::MutexGuard<'_, State> {
        self.state.lock().unwrap_or_else(|e| e.into_inner())
    }

    /// The person's answer. A yes saves the review shown, by its digest; a no saves nothing.
    pub fn answer(self: &Arc<Session>, yes: bool) {
        let digest = {
            let mut state = self.lock();
            if state.done.is_some() || state.saving {
                return;
            }
            if !yes {
                state.declined = true;
                state.after = vec!["Nothing was approved.".into()];
                state.done = Some(false);
                return;
            }
            let digest = state.doc.as_ref().and_then(|d| d.get("digest")).and_then(Value::as_str).unwrap_or("").to_string();
            if self.dir.is_empty() {
                state.after = vec!["Approved for new runs and running editor sessions".into()];
                state.done = Some(true);
                return;
            }
            state.saving = true;
            digest
        };
        let shared = self.clone();
        std::thread::spawn(move || {
            let out = coop(&shared.dir, &["approve", "--digest", &digest, "--yes"]);
            let mut state = shared.lock();
            state.saving = false;
            let lines = |text: &str| {
                text.lines()
                    .map(|l| crate::model::plain_line(l).trim().trim_start_matches(['✓', '✗']).trim().to_string())
                    .filter(|l| !l.is_empty())
                    .collect::<Vec<_>>()
            };
            match out {
                Ok((ok, stdout, stderr)) => {
                    state.after = if ok { lines(&format!("{stdout}\n{stderr}")) } else { lines(&stderr) };
                    if state.after.is_empty() {
                        state.after = vec![if ok { "Approved".into() } else { "coop saved nothing.".into() }];
                    }
                    state.done = Some(ok);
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

    pub fn done(&self) -> Option<bool> {
        self.lock().done
    }

    pub fn review(&self) -> Review {
        let state = self.lock();
        let mut review = Review { done: state.done, after: state.after.clone(), ..Default::default() };
        if let Some(why) = &state.failed {
            review.after = vec![why.clone()];
            return review;
        }
        let Some(doc) = &state.doc else { return review };
        review.parts = parts(doc);
        let pending = doc.get("pending").and_then(Value::as_bool).unwrap_or(false);
        let terminal = doc.get("needs_terminal").and_then(Value::as_str).unwrap_or("").trim().to_string();
        if !pending {
            let services = doc.get("services_need_rules").and_then(Value::as_str).unwrap_or("").to_string();
            if services.is_empty() {
                review.after = vec!["Nothing waits for approval any more.".into()];
                review.done = Some(false);
            } else {
                review.needs_terminal = Some(services);
            }
            return review;
        }
        if !terminal.is_empty() {
            review.needs_terminal = Some(terminal);
            return review;
        }
        if state.saving || state.done.is_some() {
            review.answered.push((QUESTION.into(), !state.declined));
        } else {
            review.question = Some(QUESTION.into());
        }
        review
    }
}

/// Runs coop in `dir` with no terminal: (success, stdout, stderr).
fn coop(dir: &str, args: &[&str]) -> std::io::Result<(bool, String, String)> {
    let out = Command::new(live::find("coop"))
        .args(args)
        .current_dir(dir)
        .env("PATH", live::child_path())
        .env("NO_COLOR", "1")
        .stdin(Stdio::null())
        .output()?;
    Ok((out.status.success(), String::from_utf8_lossy(&out.stdout).into_owned(), String::from_utf8_lossy(&out.stderr).into_owned()))
}

/// A rule as one line: its destination, ports and protocol, "api.stripe.com:443 · tcp".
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
    let ports: Vec<String> = rule
        .get("ports")
        .and_then(Value::as_array)
        .map(|p| p.iter().filter_map(Value::as_i64).map(|p| p.to_string()).collect())
        .unwrap_or_default();
    let proto = rule.get("protocol").and_then(Value::as_str).unwrap_or("");
    let mut line = if ports.is_empty() { place } else { format!("{place}:{}", ports.join(",")) };
    if !proto.is_empty() {
        line.push_str(&format!(" · {proto}"));
    }
    line
}

/// The review's sections from `coop approve --json`: what a yes saves (`approve`) against what it
/// replaces (`approved`), then the file access it approves, as coop prints it for display.
fn parts(doc: &Value) -> Vec<Part> {
    let empty = Value::Null;
    let before = doc.get("approved").unwrap_or(&empty);
    let after = doc.get("approve").unwrap_or(&empty);
    let list = |v: &Value, k: &str| v.get(k).and_then(Value::as_array).cloned().unwrap_or_default();
    let mut parts = Vec::new();
    if !after.is_null() {
        let mode = |v: &Value| v.get("mode").and_then(Value::as_str).unwrap_or("").to_string();
        let said = |m: &str| match m {
            "filtered" => "Filtered: only approved network traffic is allowed.".to_string(),
            "open" => "Open: the box may reach any address.".to_string(),
            "none" => "None: the box has no network.".to_string(),
            other => other.to_string(),
        };
        let mut rows = Vec::new();
        if !before.is_null() && mode(before) != mode(after) {
            rows.push(Row { mark: '-', depth: 0, text: said(&mode(before)) });
            rows.push(Row { mark: '+', depth: 0, text: said(&mode(after)) });
        } else {
            rows.push(Row { mark: ' ', depth: 0, text: said(&mode(after)) });
        }
        parts.push(Part { title: "Network access".into(), legend: String::new(), rows });

        let (was, now) = (list(before, "rules"), list(after, "rules"));
        let mut rows: Vec<Row> =
            now.iter().map(|r| Row { mark: if was.contains(r) { ' ' } else { '+' }, depth: 0, text: rule_line(r) }).collect();
        rows.extend(was.iter().filter(|r| !now.contains(r)).map(|r| Row { mark: '-', depth: 0, text: rule_line(r) }));
        parts.push(Part { title: "Network rules".into(), legend: "+ new, - removed".into(), rows });

        let secrets = |v: &Value| v.get("secrets").and_then(Value::as_object).cloned().unwrap_or_default();
        let (was, now) = (secrets(before), secrets(after));
        let mut rows = Vec::new();
        let names: std::collections::BTreeSet<&String> = was.keys().chain(now.keys()).collect();
        for name in names {
            let lines = |m: &serde_json::Map<String, Value>| {
                m.get(name)
                    .and_then(Value::as_array)
                    .map(|l| l.iter().filter_map(Value::as_str).map(str::to_string).collect::<Vec<_>>())
                    .unwrap_or_default()
            };
            let (old, new) = (lines(&was), lines(&now));
            rows.push(Row { mark: ' ', depth: 0, text: format!("{name} may be used for:") });
            rows.extend(new.iter().map(|l| Row { mark: if old.contains(l) { ' ' } else { '+' }, depth: 1, text: l.clone() }));
            rows.extend(old.iter().filter(|l| !new.contains(l)).map(|l| Row { mark: '-', depth: 1, text: l.clone() }));
        }
        parts.push(Part { title: "Secrets".into(), legend: "+ new, - removed".into(), rows });

        let host = |g: &Value| {
            let s = |k: &str| g.get(k).and_then(Value::as_str).unwrap_or("").to_string();
            let user = s("user");
            let port = g.get("port").and_then(Value::as_i64).unwrap_or(22);
            if user.is_empty() { format!("{}:{port}", s("host")) } else { format!("{user}@{}:{port}", s("host")) }
        };
        let (was, now): (Vec<String>, Vec<String>) =
            (list(before, "ssh").iter().map(host).collect(), list(after, "ssh").iter().map(host).collect());
        let mut rows: Vec<Row> =
            now.iter().map(|h| Row { mark: if was.contains(h) { ' ' } else { '+' }, depth: 0, text: h.clone() }).collect();
        rows.extend(was.iter().filter(|h| !now.contains(h)).map(|h| Row { mark: '-', depth: 0, text: h.clone() }));
        for left in list(doc, "ssh_not_approved") {
            rows.push(Row { mark: ' ', depth: 0, text: format!("Left out: {}", host(&left)) });
            rows.push(Row { mark: ' ', depth: 1, text: left.get("reason").and_then(Value::as_str).unwrap_or("").to_string() });
        }
        parts.push(Part { title: "SSH".into(), legend: "+ new, - removed".into(), rows });
    }
    // The paths as coop prints them for a person, hidden characters written as codes. The raw
    // paths stay unread: they are what coop saves, not what a person should be shown.
    let files: Vec<Row> = list(doc, "file_access_display")
        .iter()
        .filter_map(Value::as_str)
        .map(|p| Row { mark: '+', depth: 0, text: p.to_string() })
        .collect();
    parts.push(Part { title: "File access".into(), legend: "+ new".into(), rows: files });
    parts
}

/// `--approve-probe <dir> <y|n|wait-y|wait-n>`: reads one review with no window, prints what the panel would
/// show, then answers it. For checking against a real coop in a scratch project.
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
    if !wait(&|r| r.question.is_some() || r.needs_terminal.is_some() || r.done.is_some()) {
        println!("no review within 30 s");
        return 1;
    }
    let show = |r: &Review| {
        for part in &r.parts {
            println!("[{}] ({})", part.title, part.legend);
            for row in &part.rows {
                println!("  {}{}{}", row.mark, "  ".repeat(row.depth), row.text);
            }
        }
        println!("answered: {:?}", r.answered);
        println!("question: {:?}", r.question);
        println!("needs terminal: {:?}", r.needs_terminal);
        println!("after: {:?}", r.after);
        println!("done: {:?}", r.done);
    };
    show(&session.review());
    if session.review().question.is_some() {
        // "wait-y": answers after 8 s, time to change the project and see the refusal.
        let answer = match answer.strip_prefix("wait-") {
            Some(rest) => {
                println!("answering in 8 s");
                std::thread::sleep(std::time::Duration::from_secs(8));
                rest
            }
            None => answer,
        };
        session.answer(answer == "y");
        wait(&|r| r.done.is_some());
        println!("---");
        show(&session.review());
    }
    if session.done() == Some(true) { 0 } else { 1 }
}
