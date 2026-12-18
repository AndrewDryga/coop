//! Start services: `coop up --json`'s review, answered in the app's panel. The yes hands the
//! console `coop up --digest <digest> --yes`, which asks nothing and shows the start's output. The
//! headless `--start-probe` runs that start itself and keeps its output here.

use std::collections::VecDeque;
use std::io::{BufRead, BufReader, Read};
use std::path::PathBuf;
use std::process::{Command, Stdio};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};

use serde_json::Value;

use crate::approve::{Part, Review, Row};
use crate::live;

pub struct Session {
    pub project: String,
    /// The project's folder; empty for the simulated data, which runs no command.
    dir: String,
    program: PathBuf,
    state: Mutex<State>,
    /// The person closed the panel: a start that has not begun never runs.
    cancelled: AtomicBool,
    /// The window runs the approved start in its console (`take_start`) instead of here.
    to_console: bool,
}

#[derive(Default)]
struct State {
    /// `coop up --json`, once it has printed.
    doc: Option<Value>,
    /// Why it printed no review.
    failed: Option<Vec<String>>,
    /// The answer to each question asked, in order.
    answers: Vec<bool>,
    /// `coop up --digest <digest> --yes` is running.
    starting: bool,
    /// The approved start's arguments, for the console to run.
    ready: Option<Vec<String>>,
    /// The start's output so far: its last `OUTPUT_LINES` lines, and how many came before them.
    output: VecDeque<String>,
    earlier: usize,
    /// What coop said after the start, and whether the services started.
    after: Vec<String>,
    done: Option<bool>,
}

/// coop up's questions at a terminal, in its words.
pub const VOLUMES_QUESTION: &str = "Allow these volumes?";
pub const FILES_QUESTION: &str = "Allow services to read these files?";
pub const READING: &str = "Reading what the services need…";
const STARTING: &str = "Starting services…";
/// The title of the start's output in the panel.
pub const OUTPUT: &str = "coop up";
/// How many of the start's last output lines the panel keeps.
const OUTPUT_LINES: usize = 200;

impl Session {
    /// Reads the project's start review with `coop up --json` in `dir`, in the background.
    pub fn start(project: &str, dir: &str) -> Arc<Session> {
        Session::start_with(project, dir, live::find("coop"), false)
    }

    /// The same, for the window: the approved start is the console's to run (`take_start`).
    pub fn for_console(project: &str, dir: &str) -> Arc<Session> {
        Session::start_with(project, dir, live::find("coop"), true)
    }

    fn start_with(project: &str, dir: &str, program: PathBuf, to_console: bool) -> Arc<Session> {
        let session = Arc::new(Session {
            project: project.to_string(),
            dir: dir.to_string(),
            program,
            state: Mutex::new(State::default()),
            cancelled: AtomicBool::new(false),
            to_console,
        });
        let shared = session.clone();
        std::thread::spawn(move || {
            let read = match shared.coop(&["up", "--json"]) {
                Ok((true, stdout, _)) => {
                    serde_json::from_str::<Value>(&stdout).map_err(|_| vec!["coop up --json printed no review.".into()])
                }
                Ok((false, stdout, stderr)) => {
                    let lines = failure(&stdout, &stderr);
                    Err(if lines.is_empty() { vec!["coop could not review the services.".into()] } else { lines })
                }
                Err(err) => Err(vec![format!("Could not run coop: {err}")]),
            };
            {
                let mut state = shared.lock();
                match read {
                    Ok(doc) => state.doc = Some(doc),
                    Err(why) => {
                        state.failed = Some(why);
                        state.done = Some(false);
                    }
                }
            }
            shared.start_when_answered();
        });
        session
    }

    /// A session that runs no command, on a review the simulated data made.
    pub fn simulated(project: &str, doc: Value) -> Arc<Session> {
        let session = Arc::new(Session {
            project: project.to_string(),
            dir: String::new(),
            program: PathBuf::new(),
            state: Mutex::new(State { doc: Some(doc), ..Default::default() }),
            cancelled: AtomicBool::new(false),
            to_console: true,
        });
        session.start_when_answered();
        session
    }

    fn lock(&self) -> std::sync::MutexGuard<'_, State> {
        self.state.lock().unwrap_or_else(|e| e.into_inner())
    }

    /// Ends the session when the person closes its panel. A start already running finishes.
    pub fn cancel(&self) {
        self.cancelled.store(true, Ordering::Relaxed);
    }

    /// The review is being read or the services are starting.
    #[cfg(test)]
    pub fn busy(&self) -> bool {
        let state = self.lock();
        state.done.is_none() && (state.doc.is_none() || state.starting)
    }

    /// The person's answer to the question shown. A no to the volumes starts nothing, as at a
    /// terminal; a no to the secret files starts the services with the files hidden, unless a service
    /// image changed since they were approved (`renewal`): then coop starts nothing either.
    pub fn answer(self: &Arc<Session>, yes: bool) {
        {
            let mut state = self.lock();
            let Some(doc) = state.doc.clone() else { return };
            let asked = questions(&doc);
            if state.done.is_some() || state.starting || state.answers.len() >= asked.len() {
                return;
            }
            let question = asked[state.answers.len()];
            state.answers.push(yes);
            if question == VOLUMES_QUESTION && !yes {
                state.after = vec!["Services were not started: the volumes were not approved.".into()];
                state.done = Some(false);
                return;
            }
            if question == FILES_QUESTION && !yes && doc.get("renewal").and_then(Value::as_bool) == Some(true) {
                state.after = vec!["Services were not started: the new service image was not approved for secret-file access.".into()];
                state.done = Some(false);
                return;
            }
        }
        self.start_when_answered();
    }

    /// Starts the services by the review's digest once every question is answered.
    fn start_when_answered(self: &Arc<Session>) {
        let args = {
            let mut state = self.lock();
            let Some(doc) = state.doc.clone() else { return };
            let asked = questions(&doc);
            if self.cancelled.load(Ordering::Relaxed)
                || state.done.is_some()
                || state.starting
                || state.answers.len() < asked.len()
                || !text(&doc, "needs_terminal").is_empty()
            {
                return;
            }
            let files = asked.iter().zip(&state.answers).any(|(q, yes)| *q == FILES_QUESTION && *yes);
            // Exactly the review shown: its digest, the yes to its volumes, and the files only on a yes.
            let mut args: Vec<String> = ["up", "--digest", &text(&doc, "digest"), "--yes"].map(String::from).to_vec();
            if files {
                args.push("--allow-secret-files".into());
            }
            if self.dir.is_empty() {
                state.after = simulated_after(&doc, files);
                state.done = Some(state.after.first().is_some_and(|l| l.starts_with("Services ready")));
                state.ready = Some(args);
                return;
            }
            if self.to_console {
                state.ready = Some(args);
                return;
            }
            state.starting = true;
            args
        };
        let shared = self.clone();
        std::thread::spawn(move || {
            let args: Vec<&str> = args.iter().map(String::as_str).collect();
            let out = shared.coop_following(&args);
            let mut state = shared.lock();
            state.starting = false;
            match out {
                Ok((true, stdout, stderr)) => {
                    state.after = started(&format!("{stdout}\n{stderr}"));
                    state.done = Some(true);
                }
                Ok((false, stdout, stderr)) => {
                    state.after = failure(&stdout, &stderr);
                    if state.after.is_empty() {
                        state.after = vec!["The services did not start, and coop said nothing.".into()];
                    }
                    state.done = Some(false);
                }
                Err(err) => {
                    state.after = vec![format!("Could not run coop: {err}")];
                    state.done = Some(false);
                }
            }
        });
    }

    pub fn done(&self) -> Option<bool> {
        self.lock().done
    }

    /// The approved start's `coop` arguments, once, for the console to run. A closed panel has none.
    pub fn take_start(&self) -> Option<Vec<String>> {
        if self.cancelled.load(Ordering::Relaxed) {
            return None;
        }
        self.lock().ready.take()
    }

    /// The folder the start runs in.
    pub fn dir(&self) -> &str {
        &self.dir
    }

    pub fn review(&self) -> Review {
        let state = self.lock();
        let mut review = Review { done: state.done, after: state.after.clone(), yes: "Yes", asks: true, ..Default::default() };
        if let Some(why) = &state.failed {
            review.after = why.clone();
            return review;
        }
        let Some(doc) = &state.doc else {
            review.working = Some(READING);
            return review;
        };
        review.parts = parts(doc);
        if !state.output.is_empty() {
            let row = |text: String| Row { mark: ' ', depth: 0, text };
            let earlier = (state.earlier > 0).then(|| row(format!("{} earlier lines not kept", state.earlier)));
            let rows = earlier.into_iter().chain(state.output.iter().cloned().map(row)).collect();
            review.parts.push(Part { title: OUTPUT.into(), legend: String::new(), rows });
        }
        let terminal = text(doc, "needs_terminal");
        if !terminal.is_empty() {
            review.needs_terminal = Some(terminal);
            return review;
        }
        let asked = questions(doc);
        review.answered = asked.iter().zip(&state.answers).map(|(q, yes)| (q.to_string(), *yes)).collect();
        if state.done.is_none() {
            review.question = (!state.starting).then(|| asked.get(state.answers.len()).map(|q| q.to_string())).flatten();
            review.working = review.question.is_none().then_some(STARTING);
        }
        review
    }

    fn command(&self, args: &[&str]) -> Command {
        let mut command = Command::new(&self.program);
        command.args(args).current_dir(&self.dir).env("PATH", live::child_path()).env("NO_COLOR", "1").stdin(Stdio::null());
        command
    }

    fn coop(&self, args: &[&str]) -> std::io::Result<(bool, String, String)> {
        let out = self.command(args).output()?;
        Ok((out.status.success(), String::from_utf8_lossy(&out.stdout).into_owned(), String::from_utf8_lossy(&out.stderr).into_owned()))
    }

    /// `coop` with each line it prints added to the session's output as it comes.
    fn coop_following(&self, args: &[&str]) -> std::io::Result<(bool, String, String)> {
        let mut child = self.command(args).stdout(Stdio::piped()).stderr(Stdio::piped()).spawn()?;
        let (stdout, stderr) = (child.stdout.take(), child.stderr.take());
        let (stdout, stderr) = std::thread::scope(|s| {
            let out = s.spawn(|| self.follow(stdout));
            let err = self.follow(stderr);
            (out.join().unwrap_or_default(), err)
        });
        Ok((child.wait()?.success(), stdout, stderr))
    }

    /// Everything a pipe carried, each line added to the output as it arrives.
    fn follow(&self, pipe: Option<impl Read>) -> String {
        let Some(pipe) = pipe else { return String::new() };
        let mut all = String::new();
        for line in BufReader::new(pipe).split(b'\n').map_while(Result::ok) {
            let line = String::from_utf8_lossy(&line);
            let shown = crate::model::plain_line(&line).trim().to_string();
            if !shown.is_empty() {
                let mut state = self.lock();
                if state.output.len() == OUTPUT_LINES {
                    state.output.pop_front();
                    state.earlier += 1;
                }
                state.output.push_back(shown);
            }
            all.push_str(&line);
            all.push('\n');
        }
        all
    }
}

/// `--start-probe <dir> <answers>`: the panel's session against a real coop in a scratch project,
/// with no window. "y,n" answers each question in turn; it prints the review after each step.
pub fn probe(dir: &str, answers: &str) -> i32 {
    let session = Session::start("probe", dir);
    let wait = |until: &dyn Fn(&Review) -> bool| {
        for _ in 0..1800 {
            if until(&session.review()) {
                return true;
            }
            std::thread::sleep(std::time::Duration::from_millis(100));
        }
        false
    };
    let settled = |r: &Review| r.question.is_some() || r.needs_terminal.is_some() || r.done.is_some();
    let show = |r: &Review| {
        for part in &r.parts {
            println!("[{}]", part.title);
            for row in &part.rows {
                println!("  {}{}{}", row.mark, "  ".repeat(row.depth), row.text);
            }
        }
        println!("answered: {:?}", r.answered);
        println!("question: {:?}", r.question);
        println!("working: {:?}", r.working);
        println!("needs terminal: {:?}", r.needs_terminal);
        println!("after: {:?}", r.after);
        println!("done: {:?}", r.done);
    };
    if !wait(&settled) {
        println!("nothing settled within 3 minutes");
        return 1;
    }
    show(&session.review());
    for answer in answers.split(',').filter(|a| !a.is_empty()) {
        let Some(asked) = session.review().question else { break };
        session.answer(answer == "y");
        wait(&|r| r.done.is_some() || r.question.as_ref().is_some_and(|q| *q != asked));
        println!("---");
        show(&session.review());
    }
    if session.done() == Some(true) { 0 } else { 1 }
}

fn text(v: &Value, k: &str) -> String {
    v.get(k).and_then(Value::as_str).unwrap_or("").to_string()
}

fn list(v: &Value, k: &str) -> Vec<Value> {
    v.get(k).and_then(Value::as_array).cloned().unwrap_or_default()
}

fn flag(v: &Value, k: &str) -> bool {
    v.get(k).and_then(Value::as_bool).unwrap_or(false)
}

/// The questions this review asks, in coop's order: the volumes, then the secret files.
fn questions(doc: &Value) -> Vec<&'static str> {
    let mut asked = Vec::new();
    if flag(doc, "ask_volumes") {
        asked.push(VOLUMES_QUESTION);
    }
    if !list(doc, "secret_files").is_empty() {
        asked.push(FILES_QUESTION);
    }
    asked
}

/// The review as the terminal shows it, a part for each question.
fn parts(doc: &Value) -> Vec<Part> {
    let row = |mark: char, depth: usize, text: String| Row { mark, depth, text };
    let mut parts = Vec::new();
    if flag(doc, "ask_volumes") {
        let mut rows = Vec::new();
        for volume in list(doc, "volumes") {
            let access = if flag(&volume, "writable") { "read/write" } else { "read-only" };
            rows.push(row('+', 0, format!("{} · {access}", text(&volume, "name"))));
            for used in list(&volume, "used_by").iter().filter_map(Value::as_str) {
                rows.push(row(' ', 1, format!("used by {used}")));
            }
            if flag(&volume, "new") {
                rows.push(row(' ', 1, "A new plain local volume will be created after approval.".into()));
            } else if !text(&volume, "mountpoint").is_empty() {
                rows.push(row(' ', 1, format!("Existing volume: {}", text(&volume, "mountpoint"))));
            }
        }
        if let Some(daemon) = doc.get("daemon").filter(|d| d.is_object()) {
            let (id, endpoint) = (text(daemon, "id"), text(daemon, "endpoint"));
            let runtime = if endpoint.is_empty() { format!("Apple Container: {id}") } else { format!("Docker daemon: {id} ({endpoint})") };
            rows.push(row(' ', 0, runtime));
        }
        rows.push(row('!', 0, "These services can read or change data outside this project; read/write access can delete it.".into()));
        parts.push(Part { title: "Volumes outside this project".into(), legend: String::new(), rows });
    }
    let files = list(doc, "secret_files");
    if !files.is_empty() {
        let mut rows = Vec::new();
        for file in &files {
            rows.push(row('+', 0, text(file, "path")));
            let listed =
                if flag(file, "requested") { "Requested in .agent/project.yaml." } else { "Not requested in .agent/project.yaml." };
            rows.push(row(' ', 1, listed.into()));
            if flag(file, "new") {
                rows.push(row(' ', 1, "Added since your last approval.".into()));
            }
        }
        rows.push(row(' ', 0, "These files stay hidden unless you approve access.".into()));
        parts.push(Part { title: "Secret files".into(), legend: String::new(), rows });
    }
    let images = list(doc, "images");
    if !parts.is_empty() && !images.is_empty() {
        let mut rows: Vec<Row> = images
            .iter()
            .map(|image| {
                let previous = text(image, "previous");
                let id = if previous.is_empty() { text(image, "id") } else { format!("{previous} → {}", text(image, "id")) };
                row(' ', 0, format!("{} ({}): {id}", text(image, "service"), text(image, "image")))
            })
            .collect();
        rows.push(row(' ', 0, "Approval is for this Compose file and these image IDs; a change asks again.".into()));
        parts.push(Part { title: "Exact local service images".into(), legend: String::new(), rows });
    }
    let hidden = list(doc, "hidden");
    if !hidden.is_empty() {
        let rows = hidden.iter().map(|f| row(' ', 0, format!("{}: {}", text(f, "path"), text(f, "reason")))).collect();
        parts.push(Part { title: "Files that stay hidden".into(), legend: String::new(), rows });
    }
    parts
}

/// What a start that succeeded said that matters here: each ✓ and ⚠ line, such as the secret files
/// that stay hidden, and each URL it published. A dependency's log lines, indented under its start,
/// stay in the output only.
fn started(output: &str) -> Vec<String> {
    let lines: Vec<String> = output
        .lines()
        .map(crate::model::plain_line)
        .filter(|l| !(l.starts_with(char::is_whitespace) && l.trim_start().starts_with("uses.")))
        .map(|l| l.trim().to_string())
        .filter(|l| l.starts_with(['✓', '⚠']) || l.contains("://localhost:") || l.starts_with("uses."))
        .map(|l| l.trim_start_matches(['✓', '⚠']).trim().to_string())
        .collect();
    // The services' own line first: it is what the window says when the panel closes.
    let (mut ready, rest): (Vec<String>, Vec<String>) = lines.into_iter().partition(|l| l.starts_with("Services ready"));
    ready.extend(rest);
    if ready.is_empty() {
        ready.push("Services started".into());
    }
    ready
}

/// coop's refusal or failure: its ✗ block, which comes after whatever Compose printed.
fn failure(stdout: &str, stderr: &str) -> Vec<String> {
    let text = if stderr.trim().is_empty() { stdout } else { stderr };
    let lines: Vec<&str> = text.lines().collect();
    let from = lines.iter().rposition(|l| l.trim_start().starts_with('✗')).unwrap_or(0);
    lines[from..]
        .iter()
        .map(|l| crate::model::plain_line(l).trim().trim_start_matches('✗').trim().to_string())
        .filter(|l| !l.is_empty())
        .take(8)
        .collect()
}

/// What the simulated data's start says.
fn simulated_after(doc: &Value, files: bool) -> Vec<String> {
    let mut after = vec!["Services ready: postgres, api".to_string(), "http://localhost:43517 → api port 8080".to_string()];
    if flag(doc, "ask_volumes") {
        after.push("Volume access approved".into());
    }
    if files {
        after.push("Secret-file access approved".into());
    } else if !list(doc, "secret_files").is_empty() {
        after.push("Secret files stay hidden from services".into());
    }
    after
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;
    use std::time::{Duration, Instant};

    fn review_doc() -> Value {
        json!({"version": 1, "project": "/p", "compose": ".agent/compose.yml", "ask_volumes": true,
            "daemon": {"id": "fixture-daemon", "endpoint": "unix:///var/run/docker.sock"},
            "volumes": [{"name": "customer-data", "writable": true, "used_by": ["db → /data"], "mountpoint": "/var/lib/docker/volumes/customer-data/_data"}],
            "images": [{"service": "db", "image": "postgres:18", "id": "sha256:aa"}],
            "secret_files": [{"path": "tls.key", "requested": true}], "digest": "d1"})
    }

    fn scratch(name: &str) -> PathBuf {
        let dir = std::env::temp_dir().join(format!("coop-gui-start-{name}-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        dir
    }

    fn wait(session: &Arc<Session>, until: impl Fn(&Review) -> bool) -> Review {
        let start = Instant::now();
        loop {
            let review = session.review();
            if until(&review) || start.elapsed() > Duration::from_secs(10) {
                return review;
            }
            std::thread::sleep(Duration::from_millis(20));
        }
    }

    /// A stand-in coop that prints `review` for --json and records the start's arguments.
    fn fake_coop(dir: &std::path::Path, review: &Value, start_exit: i32, start_says: &str) -> (PathBuf, PathBuf) {
        let args = dir.join("args");
        let program = dir.join("coop");
        let script = format!(
            "#!/bin/sh\nif [ \"$2\" = --json ]; then [ -f {slow} ] && sleep 0.3; cat <<'JSON'\n{review}\nJSON\nexit 0; fi\necho \"$@\" >> {args}\nprintf '%s\\n' {start_says}\nexit {start_exit}\n",
            args = args.display(),
            slow = dir.join("slow").display(),
        );
        std::fs::write(&program, script).unwrap();
        use std::os::unix::fs::PermissionsExt;
        std::fs::set_permissions(&program, std::fs::Permissions::from_mode(0o755)).unwrap();
        (program, args)
    }

    #[test]
    fn an_apple_volume_review_names_the_runtime_without_a_docker_endpoint() {
        let mut doc = review_doc();
        doc["daemon"]["endpoint"] = json!("");
        let review = parts(&doc);
        assert!(review[0].rows.iter().any(|row| row.text == "Apple Container: fixture-daemon"));
        assert!(!review[0].title.contains("Docker"));
        assert_eq!(questions(&doc)[0], VOLUMES_QUESTION);
    }

    #[test]
    fn the_volumes_and_files_are_asked_in_order_and_the_start_carries_the_answers() {
        let dir = scratch("order");
        let says = "'⚠ Secret files stay hidden from services' '  tls.key' 'Starting services from .agent/compose.yml' '[Compose output]' '✓ Services ready: db' '    http://localhost:43517 → db port 5432' >&2";
        let (program, args) = fake_coop(dir.as_path(), &review_doc(), 0, says);
        let session = Session::start_with("p", dir.as_path().to_str().unwrap(), program, false);
        let review = wait(&session, |r| r.question.is_some());
        assert_eq!(review.question.as_deref(), Some(VOLUMES_QUESTION));
        assert!(review.asks, "the panel shows each question, the first too");
        let titles: Vec<&str> = review.parts.iter().map(|p| p.title.as_str()).collect();
        assert_eq!(titles, ["Volumes outside this project", "Secret files", "Exact local service images"]);
        assert!(review.parts[0].rows.iter().any(|r| r.text == "used by db → /data"));
        session.answer(true);
        assert_eq!(session.review().question.as_deref(), Some(FILES_QUESTION));
        session.answer(false);
        let review = wait(&session, |r| r.done.is_some());
        assert_eq!(review.done, Some(true));
        assert_eq!(review.after.first().map(String::as_str), Some("Services ready: db"));
        assert!(review.after.iter().any(|l| l.contains("http://localhost:43517")));
        assert!(review.after.iter().any(|l| l == "Secret files stay hidden from services"), "{:?}", review.after);
        // A no to the files starts without them: no --allow-secret-files.
        assert_eq!(std::fs::read_to_string(args).unwrap().trim(), "up --digest d1 --yes");
    }

    #[test]
    fn a_no_to_the_volumes_starts_nothing() {
        let dir = scratch("no-volumes");
        let (program, args) = fake_coop(dir.as_path(), &review_doc(), 0, "ok");
        let session = Session::start_with("p", dir.as_path().to_str().unwrap(), program, false);
        wait(&session, |r| r.question.is_some());
        session.answer(false);
        let review = session.review();
        assert_eq!(review.done, Some(false));
        assert!(review.after[0].contains("not started"));
        std::thread::sleep(Duration::from_millis(100));
        assert!(!args.exists(), "a no ran coop up");
    }

    #[test]
    fn a_no_to_the_files_on_a_new_image_starts_nothing() {
        let dir = scratch("no-renewal");
        let mut doc = review_doc();
        doc["ask_volumes"] = false.into();
        doc["renewal"] = true.into();
        let (program, args) = fake_coop(dir.as_path(), &doc, 0, "ok");
        let session = Session::start_with("p", dir.as_path().to_str().unwrap(), program, false);
        let review = wait(&session, |r| r.question.is_some());
        assert_eq!(review.question.as_deref(), Some(FILES_QUESTION));
        session.answer(false);
        let review = session.review();
        assert_eq!(review.done, Some(false));
        assert!(review.after[0].contains("not approved for secret-file access"), "{:?}", review.after);
        std::thread::sleep(Duration::from_millis(100));
        assert!(!args.exists(), "a no to a new image's files ran coop up");
    }

    #[test]
    fn a_closed_panel_never_starts_the_services() {
        let dir = scratch("closed");
        std::fs::write(dir.join("slow"), "").unwrap();
        let doc = json!({"version": 1, "ask_volumes": false, "digest": "d3"});
        let (program, args) = fake_coop(dir.as_path(), &doc, 0, "ok");
        let session = Session::start_with("p", dir.as_path().to_str().unwrap(), program, false);
        assert!(session.busy(), "reading the review");
        session.cancel();
        wait(&session, |r| r.working != Some(READING));
        std::thread::sleep(Duration::from_millis(200));
        assert!(!args.exists(), "a start nobody waits for ran coop up");
        assert!(session.done().is_none());
    }

    #[test]
    fn a_start_that_asks_nothing_begins_at_once_and_says_why_it_failed() {
        let dir = scratch("at-once");
        let doc = json!({"version": 1, "ask_volumes": false, "digest": "d2"});
        let says = "'[Compose output]' '✗ Services were not started' '' 'The services review changed since it was shown.' '' 'Review it again: coop up --json' >&2";
        let (program, args) = fake_coop(dir.as_path(), &doc, 1, says);
        let session = Session::start_with("p", dir.as_path().to_str().unwrap(), program, false);
        let review = wait(&session, |r| r.done.is_some());
        assert_eq!(review.done, Some(false));
        assert_eq!(review.after[0], "Services were not started");
        assert!(review.after.iter().any(|l| l.contains("changed since it was shown")));
        assert!(!review.after.iter().any(|l| l.contains("[Compose output]")), "Compose's progress is not coop's reason");
        assert_eq!(std::fs::read_to_string(args).unwrap().trim(), "up --digest d2 --yes");
        // The output stays in the panel with the reason.
        let output = review.parts.iter().find(|p| p.title == OUTPUT).map(|p| p.rows.len());
        assert_eq!(output, Some(4), "{:?}", review.parts.iter().map(|p| &p.title).collect::<Vec<_>>());
    }

    /// The owner's immersive-web: coop up started a dependency for minutes, and the panel said only
    /// "Starting services…". Each line coop prints shows while it runs.
    #[test]
    fn a_running_start_shows_what_coop_prints_as_it_prints_it() {
        let dir = scratch("following");
        let doc = json!({"version": 1, "ask_volumes": false, "digest": "d3"});
        let says = "'Starting uses.api in /x/api…' '  uses.api: \u{1b}[1mPulling images\u{1b}[0m' >&2; \
            while [ ! -f go ]; do sleep 0.02; done; \
            printf '%s\\n' '  uses.api: Listening on http://localhost:5173' '✓ uses.api is ready' '✓ Services ready: db' >&2";
        let (program, _) = fake_coop(dir.as_path(), &doc, 0, says);
        let session = Session::start_with("p", dir.as_path().to_str().unwrap(), program, false);
        let review = wait(&session, |r| r.parts.iter().any(|p| p.rows.len() == 2));
        assert_eq!(review.done, None);
        assert_eq!(review.working, Some(STARTING));
        let output = review.parts.iter().filter(|p| p.title == OUTPUT);
        let rows: Vec<&str> = output.flat_map(|p| p.rows.iter().map(|r| r.text.as_str())).collect();
        assert_eq!(rows, ["Starting uses.api in /x/api…", "uses.api: Pulling images"]);
        assert!(review.after.is_empty(), "progress is shown once");
        std::fs::write(dir.join("go"), "").unwrap();
        let review = wait(&session, |r| r.done.is_some());
        assert_eq!(review.done, Some(true));
        // The dependency's log lines are output, not the start's result.
        assert_eq!(review.after, ["Services ready: db", "uses.api is ready"]);
        assert_eq!(review.parts.iter().find(|p| p.title == OUTPUT).map(|p| p.rows.len()), Some(5));
    }

    #[test]
    fn the_output_keeps_its_last_lines_and_counts_the_rest() {
        let dir = scratch("long-output");
        let doc = json!({"version": 1, "ask_volumes": false, "digest": "d4"});
        let (program, _) = fake_coop(dir.as_path(), &doc, 0, "'x' >&2; seq 1 250 >&2; printf '%s\\n' '✓ Services ready: db' >&2");
        let session = Session::start_with("p", dir.as_path().to_str().unwrap(), program, false);
        let review = wait(&session, |r| r.done.is_some());
        let rows = &review.parts.iter().find(|p| p.title == OUTPUT).unwrap().rows;
        assert_eq!(rows.len(), OUTPUT_LINES + 1);
        assert_eq!(rows[0].text, "52 earlier lines not kept");
        assert_eq!(rows.last().unwrap().text, "✓ Services ready: db");
    }

    #[test]
    fn a_missing_dependency_keeps_the_recovery_command_and_starts_nothing() {
        let dir = scratch("missing-dependency");
        let (program, args) = fake_coop(&dir, &review_doc(), 0, "");
        std::fs::write(&program, "#!/bin/sh\necho '✗ Missing producer' >&2\necho 'Run coop uses set api <folder>' >&2\nexit 1\n").unwrap();
        let session = Session::start_with("web", dir.to_str().unwrap(), program, false);
        let review = wait(&session, |r| r.done.is_some());
        assert_eq!(review.done, Some(false));
        assert_eq!(review.after, ["Missing producer", "Run coop uses set api <folder>"]);
        assert!(!args.exists());
    }

    /// The window's start: the yes hands the console exactly the reviewed command, once, and runs
    /// nothing itself; a closed panel hands over nothing.
    #[test]
    fn the_approved_start_is_the_console_s_to_run_by_its_digest() {
        let dir = scratch("console");
        let (program, args) = fake_coop(dir.as_path(), &review_doc(), 0, "ok");
        let session = Session::start_with("p", dir.as_path().to_str().unwrap(), program.clone(), true);
        wait(&session, |r| r.question.is_some());
        assert_eq!(session.take_start(), None, "nothing is approved yet");
        session.answer(true);
        session.answer(true);
        assert_eq!(session.take_start().unwrap(), ["up", "--digest", "d1", "--yes", "--allow-secret-files"]);
        assert_eq!(session.take_start(), None, "handed over once");
        std::thread::sleep(Duration::from_millis(100));
        assert!(!args.exists(), "the session ran coop up itself");
        // A no to the files: the start leaves them hidden.
        let session = Session::start_with("p", dir.as_path().to_str().unwrap(), program.clone(), true);
        wait(&session, |r| r.question.is_some());
        session.answer(true);
        session.answer(false);
        assert_eq!(session.take_start().unwrap(), ["up", "--digest", "d1", "--yes"]);
        // A review that asks nothing is ready at once; a closed panel never starts.
        let doc = json!({"version": 1, "ask_volumes": false, "digest": "d5"});
        let (program, _) = fake_coop(dir.as_path(), &doc, 0, "ok");
        let session = Session::start_with("p", dir.as_path().to_str().unwrap(), program.clone(), true);
        let start = Instant::now();
        let handed = loop {
            match session.take_start() {
                Some(args) => break args,
                None if start.elapsed() < Duration::from_secs(10) => std::thread::sleep(Duration::from_millis(20)),
                None => panic!("a review that asks nothing was never handed over"),
            }
        };
        assert_eq!(handed, ["up", "--digest", "d5", "--yes"]);
        let session = Session::start_with("p", dir.as_path().to_str().unwrap(), program, true);
        wait(&session, |r| r.working != Some(READING));
        session.cancel();
        assert_eq!(session.take_start(), None);
    }

    #[test]
    fn a_review_only_a_terminal_can_answer_asks_nothing() {
        let mut doc = review_doc();
        doc["needs_terminal"] = "The path \"bad\\xff\" is not valid UTF-8, so JSON cannot carry it exactly.".into();
        let session = Session::simulated("p", doc);
        let review = session.review();
        assert!(review.needs_terminal.is_some() && review.question.is_none() && review.done.is_none());
        session.answer(true);
        assert!(session.review().done.is_none());
    }
}
