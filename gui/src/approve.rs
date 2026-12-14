//! A `coop approve` review for the side panel of the Network page.
//!
//! coop prints the review a terminal would show as JSON with `coop approve --json`, with a digest
//! of everything a yes saves, and saves it with `coop approve --digest <digest> --yes` only while
//! the review still has that digest. So the panel shows exactly what a yes saves, and a request
//! that changed after it was shown is refused instead of approved. Nothing here answers on its
//! own: the second command runs only when the person presses Approve.
//!
//! A project whose services have no network rules gets coop's offer to add them (`service_rules`):
//! a yes writes them to `.agent/project.yaml` and approves them. A save can leave another review
//! waiting, as a terminal asks the access first and the rules after, so the session reads the next one.
//!
//! A review coop can answer only at a terminal (`needs_terminal`: SSH host keys read after the
//! yes, a new client key, a path JSON cannot carry) goes to `coop approve` in the window's console.

use std::path::PathBuf;
use std::process::{Command, Stdio};
use std::sync::atomic::AtomicBool;
use std::sync::{Arc, Mutex};

use serde_json::Value;

use crate::live;

pub struct Session {
    pub project: String,
    /// The project's folder; empty for the simulated data, which runs no command.
    dir: String,
    /// The coop it runs.
    program: PathBuf,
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
    /// What coop said after each review saved before the one shown, in order.
    earlier: Vec<String>,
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
    /// What only a person can do, in the project's file, when coop has no rule to offer.
    pub by_hand: Vec<String>,
    /// The yes button's words.
    pub yes: &'static str,
    /// What coop said after each review this session saved before this one.
    pub earlier: Vec<String>,
    /// What coop said after the answer: its result, or its reason for refusing.
    pub after: Vec<String>,
    pub done: Option<bool>,
}

/// The questions the two buttons answer. coop asks them in these words at a terminal, one for each
/// part of the review; the panel asks once when several wait.
const QUESTION: &str = "Approve this access for new runs and running editor sessions?";
const RULES_QUESTION: &str = "Add these rules and approve them for new runs and running editor sessions?";
const USES_QUESTION: &str = "Approve these dependencies for coop up and new runs?";
const MCP_QUESTION: &str = "Run these MCP servers in this project's boxes?";
const ALL_QUESTION: &str = "Approve all of the above for this project?";

impl Session {
    /// Reads the project's review with `coop approve --json` in `dir`, in the background.
    pub fn start(project: &str, dir: &str) -> Arc<Session> {
        Session::start_with(project, dir, live::find("coop"))
    }

    fn start_with(project: &str, dir: &str, program: PathBuf) -> Arc<Session> {
        let session = Arc::new(Session {
            project: project.to_string(),
            dir: dir.to_string(),
            program,
            state: Mutex::new(State::default()),
            told: AtomicBool::new(false),
        });
        let shared = session.clone();
        std::thread::spawn(move || {
            let read = shared.read_review();
            let mut state = shared.lock();
            match read {
                Ok(doc) => state.doc = Some(doc),
                Err(why) => {
                    state.failed = Some(why);
                    state.done = Some(false);
                }
            }
        });
        session
    }

    /// A session that runs no command, on a review the simulated data made.
    pub fn simulated(project: &str, doc: Option<Value>) -> Arc<Session> {
        Arc::new(Session {
            project: project.to_string(),
            dir: String::new(),
            program: PathBuf::new(),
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
                let doc = state.doc.clone().unwrap_or_default();
                state.after = if offers_rules(&doc) {
                    vec!["Rules added and approved for new runs and running editor sessions".into()]
                } else {
                    asked(&doc)
                        .iter()
                        .map(|part| match *part {
                            USES_QUESTION => "Dependencies approved",
                            MCP_QUESTION => "MCP servers approved",
                            _ => "Approved for new runs and running editor sessions",
                        })
                        .map(String::from)
                        .collect()
                };
                state.done = Some(true);
                return;
            }
            state.saving = true;
            digest
        };
        let shared = self.clone();
        std::thread::spawn(move || {
            let out = shared.coop(&["approve", "--digest", &digest, "--yes"]);
            // A terminal would ask its next question now, such as the rules after the access. It is
            // read while the panel still shows the save, so the buttons of the review just saved
            // never come back in between.
            let next = match &out {
                Ok((true, _, _)) => shared.read_review().ok().filter(pending),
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
            let mut state = shared.lock();
            state.saving = false;
            match out {
                Ok((ok, stdout, stderr)) => {
                    let mut after = if ok { lines(&format!("{stdout}\n{stderr}")) } else { lines(&stderr) };
                    if after.is_empty() {
                        after = vec![if ok { "Approved".into() } else { "coop saved nothing.".into() }];
                    }
                    match next {
                        Some(doc) => {
                            let done = saved(&stderr);
                            if done.is_empty() {
                                state.earlier.push(after.swap_remove(0));
                            }
                            state.earlier.extend(done);
                            state.doc = Some(doc);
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

    pub fn done(&self) -> Option<bool> {
        self.lock().done
    }

    pub fn review(&self) -> Review {
        let state = self.lock();
        let mut review =
            Review { done: state.done, after: state.after.clone(), earlier: state.earlier.clone(), yes: "Approve", ..Default::default() };
        if let Some(why) = &state.failed {
            review.after = vec![why.clone()];
            return review;
        }
        let Some(doc) = &state.doc else { return review };
        review.parts = parts(doc);
        let terminal = doc.get("needs_terminal").and_then(Value::as_str).unwrap_or("").trim().to_string();
        if !pending(doc) {
            match doc.get("service_rules").filter(|o| o.is_object()) {
                // Rules coop cannot write: the person adds them, or starts without the services.
                Some(offer) if state.done.is_none() => {
                    let paste = offer.get("paste").and_then(Value::as_array).cloned().unwrap_or_default();
                    let rule = |r: &Value| r.get("rule").and_then(Value::as_str).unwrap_or("").to_string();
                    if paste.iter().any(|r| rule(r).contains("<port>")) {
                        review.by_hand.push(format!("Add these rules to {PROJECT_FILE} yourself, with the port each service listens on."));
                    } else if !paste.is_empty() {
                        review.by_hand.push(format!("Add these rules to {PROJECT_FILE} yourself."));
                    }
                    review.by_hand.extend(offer.get("turn_off").and_then(Value::as_str).map(str::to_string));
                }
                Some(_) => {}
                None => {
                    review.after = vec!["Nothing waits for approval any more.".into()];
                    review.done = Some(false);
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
        if state.saving || state.done.is_some() {
            review.answered.push((question.into(), !state.declined));
        } else {
            review.question = Some(question.into());
        }
        review
    }
}

/// Where coop writes the rules it adds, relative to the project.
pub const PROJECT_FILE: &str = ".agent/project.yaml";

/// Whether a yes on this review saves anything.
fn pending(doc: &Value) -> bool {
    doc.get("pending").and_then(Value::as_bool).unwrap_or(false)
}

/// The terminal's question for each part of the review a yes saves, in the order coop saves them.
fn asked(doc: &Value) -> Vec<&'static str> {
    let has = |k: &str| doc.get(k).is_some_and(|v| !v.is_null() && v.as_array().is_none_or(|a| !a.is_empty()));
    let mut parts = Vec::new();
    if has("approve") || has("file_access") {
        parts.push(QUESTION);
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
        match self.coop(&["approve", "--json"]) {
            Ok((true, stdout, _)) => {
                serde_json::from_str::<Value>(&stdout).map_err(|_| "coop approve --json printed no review.".to_string())
            }
            Ok((false, stdout, stderr)) => Err(crate::model::command_failure(stdout.as_bytes(), stderr.as_bytes())
                .unwrap_or_else(|| "coop approve --json failed.".into())),
            Err(err) => Err(format!("Could not run coop: {err}")),
        }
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
            text: "The MCP servers in your Codex, Grok and Antigravity config are not used in this project's boxes.".into(),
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
                text: format!("service {}:{} · tcp", r.get("service").and_then(Value::as_str).unwrap_or(""), ports(r).join(",")),
            })
            .collect();
        parts.push(Part { title: format!("Rules to add to {PROJECT_FILE}"), legend: "+ new".into(), rows });
        // A rule only a person can finish, as the lines to paste under box.egress_rules.
        let rows = list(offer, "paste")
            .iter()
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

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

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
        assert_eq!(added.rows.iter().map(|r| (r.mark, r.text.as_str())).collect::<Vec<_>>(), [('+', "service db:5432 · tcp")]);
        let paste = review.parts.iter().find(|p| p.title.starts_with("Rules to add yourself")).unwrap();
        assert_eq!(paste.rows.iter().map(|r| r.text.as_str()).collect::<Vec<_>>(), ["- to: {service: \"worker\"}", "  protocol: tcp", "  ports: [<port>]"]);
        // A simulated yes settles it with coop's words for added rules.
        let session = Session::simulated("p", Some(offer(json!([{"service": "db", "ports": [5432]}]), true)));
        session.answer(true);
        assert_eq!(session.review().after, ["Rules added and approved for new runs and running editor sessions"]);
    }

    #[test]
    fn rules_coop_cannot_add_are_left_to_the_person_not_a_terminal() {
        let review = Session::simulated("p", Some(offer(json!([]), false))).review();
        assert!(review.question.is_none() && review.needs_terminal.is_none() && review.done.is_none());
        assert_eq!(review.by_hand.len(), 2);
        assert!(review.by_hand[1].contains("box.network: false"));
        let review = Session::simulated("p", Some(json!({"version": 2, "project": "/p", "pending": false}))).review();
        assert_eq!((review.done, review.after.as_slice()), (Some(false), ["Nothing waits for approval any more.".to_string()].as_slice()));
    }

    /// A fake coop that saves an access review, then offers the service rules, and is slow to read
    /// the second review: the window the panel's buttons must stay away in.
    fn fake_coop(name: &str) -> (std::path::PathBuf, std::path::PathBuf) {
        fake_coop_saying(name, r"✓ Approved for new runs and running editor sessions\n✓ MCP servers approved\n\n⚠ Services need network rules\n")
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
            (0, "The MCP servers in your Codex, Grok and Antigravity config are not used in this project's boxes.".into()),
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

    #[test]
    fn an_access_review_keeps_its_question() {
        let doc = json!({"version": 2, "project": "/p", "pending": true, "approve": {"mode": "filtered", "rules": []}, "digest": "ab"});
        let review = Session::simulated("p", Some(doc)).review();
        assert_eq!((review.question.as_deref(), review.yes), (Some(QUESTION), "Approve"));
    }
}
