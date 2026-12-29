//! Start services and the dev server: `coop up [--serve [--watch]] --json`'s review, answered in
//! the app's panel. The yes hands the console `coop up [--serve [--watch]] --digest <digest> --yes`
//! with the answer flags, which asks nothing and shows the start's output. The headless
//! `--start-probe` runs that start itself and keeps its output here.

use std::collections::VecDeque;
use std::io::{BufRead, BufReader, Read};
use std::path::PathBuf;
use std::process::{Command, Stdio};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};

use serde_json::Value;

use crate::approve::{Part, Review, Row};
use crate::live::{self, flag, list, text};

pub struct Session {
    pub project: String,
    /// The fork whose folder `dir` is, for a fork's preview; None for the project's own checkout.
    pub fork: Option<String>,
    /// The project's folder; empty for the simulated data, which runs no command.
    dir: String,
    program: PathBuf,
    state: Mutex<State>,
    /// The person closed the panel: a start that has not begun never runs.
    cancelled: AtomicBool,
    /// This start goes on from the person's Approve of its network access: a refusal for that
    /// access now shows co:op's reason here instead of opening the approval again.
    after_approval: AtomicBool,
    /// The window runs the approved start in its console (`take_start`) instead of here.
    to_console: bool,
    /// `coop up --serve`, with `--watch` when true; None for the services alone.
    serve: Option<bool>,
}

#[derive(Default)]
struct State {
    /// `coop up --json`, once it has printed.
    doc: Option<Value>,
    /// Why it printed no review.
    failed: Option<Vec<String>>,
    /// The service image coop said it downloads while the review is read, as plain text.
    downloading: Option<String>,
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
    /// coop refused the review because the network access waits for approval. The window opens
    /// that approval instead, and the start goes on after a yes there.
    needs_access: bool,
    /// coop's lines of that refusal, shown only for a start that went on from an Approve.
    access_refusal: Vec<String>,
}

/// coop up's questions at a terminal, in its words.
pub const VOLUMES_QUESTION: &str = "Allow these volumes?";
pub const FILES_QUESTION: &str = "Allow services to read these files?";
/// The heading of coop's refusal of a reviewed start (`upAnswerable` in internal/cli/up_review_json.go).
const REFUSED: &str = "Services were not started";
/// What the panel says after that refusal, in the app's words. The console that ran the start also
/// carries the dev server's output, which the project controls, so no line of it is shown here.
pub const NOT_STARTED: &str = "Not started";
/// A dev server that went on from an Approve and still ended refused, said from the console.
pub const ACCESS_STILL_WAITS: &str = "co:op did not start it because its network access is still waiting for approval. co:op’s message is in the console.";
pub const REFUSED_DETAIL: &str = "What would start changed after you answered, so co:op did not start it. Review it again. co:op’s message is in the console.";
/// The heading of coop's refusal of `coop up --serve --watch --json` while the network rules wait
/// for approval (`prepareServe` in internal/cli/up_serve.go). Its next lines name a terminal command:
/// none of them is shown; the window opens the approval panel instead.
const ACCESS_REFUSED: &str = "The network rules are waiting for approval";
pub const READING: &str = "Reading what the services need…";
const STARTING: &str = "Starting services…";
/// How coop begins the stderr line it prints while a review downloads a service's image:
/// `Downloading <image> for service <name>…` (reviewServiceImages, internal/box/serviceimages.go).
/// Any other stderr line is not the panel's.
pub const DOWNLOAD_PREFIX: &str = "Downloading ";
const DOWNLOAD_SERVICE: &str = " for service ";
/// How much of a value from coop's output a row of the panel keeps.
const VALUE_CHARS: usize = 200;
/// The title of the start's output in the panel.
pub const OUTPUT: &str = "coop up";
/// How many of the start's last output lines the panel keeps.
const OUTPUT_LINES: usize = 200;

/// A dev server's start that waits for its checkout's network access, kept while the approval
/// panel is open for that checkout. A yes there starts it again from its review; see `on_answer`.
#[derive(Clone, Debug, PartialEq)]
pub struct AfterAccess {
    pub project: String,
    pub fork: Option<String>,
    /// The project's or fork's folder, where the start review is read.
    pub dir: String,
    pub serve: Option<bool>,
}

/// What a start that waits for access does with the approval panel's state.
#[derive(Clone, Copy, Debug, PartialEq)]
pub enum AccessAnswer {
    /// Nothing is settled yet, or co:op refused the approval and Review again may still approve it.
    Wait,
    /// The checkout's access was approved: read the start's review, which asks its own questions.
    Continue,
    /// Declined, or the panel shows another checkout: the start is dropped and starts nothing.
    Drop,
}

impl AfterAccess {
    /// The answer of the approval panel open for `project` (and `fork`), as `done` and `declined`.
    pub fn on_answer(&self, project: &str, fork: Option<&str>, done: Option<bool>, declined: bool) -> AccessAnswer {
        if project != self.project || fork != self.fork.as_deref() {
            return AccessAnswer::Drop;
        }
        match done {
            Some(true) => AccessAnswer::Continue,
            Some(false) if declined => AccessAnswer::Drop,
            _ => AccessAnswer::Wait,
        }
    }
}

/// A dev server's start the console ran ended, and the window's data says its network access waits:
/// the approval opens only for a start that failed on its own (`exit` above zero, so not a stop,
/// which ends it by a signal) before its preview ever served. A server that came up and exits
/// later, whenever its code chooses, opens nothing.
pub fn console_refused_for_access(exit: Option<i32>, served: bool, waits: bool) -> bool {
    exit.is_some_and(|code| code > 0) && !served && waits
}

/// The console tab of a project's start, or of a fork's preview.
pub fn console_label(project: &str, fork: Option<&str>) -> String {
    match fork {
        Some(fork) => format!("Preview · {project} · fork {fork}"),
        None => format!("Services · {project}"),
    }
}

impl Session {
    /// Reads the project's start review with `coop up --json` in `dir`, in the background.
    pub fn start(project: &str, dir: &str) -> Arc<Session> {
        Session::start_with(project, dir, live::find("coop"), false, None)
    }

    /// The same, for the window: the approved start is the console's to run (`take_start`).
    /// `serve` is Some(watch) for the dev server.
    pub fn for_console(project: &str, dir: &str, serve: Option<bool>) -> Arc<Session> {
        Session::start_with(project, dir, live::find("coop"), true, serve)
    }

    /// A fork's dev server, for the window. The review is read in the fork's own folder, so its
    /// digest and answers are the fork's, never the project's.
    pub fn for_fork(project: &str, fork: &str, dir: &str, watch: bool) -> Arc<Session> {
        Session::read(Session { fork: Some(fork.to_string()), ..Session::new(project, dir, live::find("coop"), true, Some(watch)) })
    }

    fn new(project: &str, dir: &str, program: PathBuf, to_console: bool, serve: Option<bool>) -> Session {
        Session {
            project: project.to_string(),
            fork: None,
            dir: dir.to_string(),
            program,
            state: Mutex::new(State::default()),
            cancelled: AtomicBool::new(false),
            after_approval: AtomicBool::new(false),
            to_console,
            serve,
        }
    }

    fn start_with(project: &str, dir: &str, program: PathBuf, to_console: bool, serve: Option<bool>) -> Arc<Session> {
        Session::read(Session::new(project, dir, program, to_console, serve))
    }

    /// Reads the review in the session's folder, in the background.
    fn read(session: Session) -> Arc<Session> {
        let session = Arc::new(session);
        let shared = session.clone();
        std::thread::spawn(move || {
            let mut review = shared.base();
            review.push("--json".into());
            let review: Vec<&str> = review.iter().map(String::as_str).collect();
            let read = match shared.coop_reading(&review) {
                Ok((true, stdout, _)) => {
                    serde_json::from_str::<Value>(&stdout).map_err(|_| vec!["coop up --json printed no review.".into()])
                }
                Ok((false, stdout, stderr)) => {
                    let lines = failure(&stdout, &stderr);
                    if lines.first().map(String::as_str) == Some(ACCESS_REFUSED) {
                        shared.refuse_for_access(lines);
                        return;
                    }
                    Err(if lines.is_empty() { vec!["co:op could not review the services.".into()] } else { lines })
                }
                Err(err) => Err(vec![format!("Could not run coop: {err}")]),
            };
            {
                let mut state = shared.lock();
                match read {
                    Ok(doc) => state.doc = Some(doc),
                    Err(why) => {
                        crate::approve::probe_refused(&shared.dir, &why.join("\n"));
                        state.failed = Some(why);
                        state.done = Some(false);
                    }
                }
            }
            shared.start_when_answered();
        });
        session
    }

    /// The start was refused until the network access is approved: nothing starts from this session.
    /// coop's lines are kept, unshown, for a start that already went on from an Approve.
    fn refuse_for_access(&self, said: Vec<String>) {
        let mut state = self.lock();
        state.needs_access = true;
        state.ready = None;
        state.failed = None;
        state.after = Vec::new();
        state.access_refusal = said;
        state.done = Some(false);
    }

    /// Marks the start that goes on from the person's Approve of its network access.
    pub fn mark_after_approval(&self) {
        self.after_approval.store(true, Ordering::Relaxed);
    }

    pub fn after_approval(&self) -> bool {
        self.after_approval.load(Ordering::Relaxed)
    }

    /// A start that went on from an Approve and was refused for its access all the same: the panel
    /// says so with co:op's reason, from its review (no dev server ran yet), or `why` in the app's
    /// words when the refusal came from the console, which also carries the dev server's output.
    /// Review again reads a new review through the window's usual check.
    pub fn refuse_after_approval(&self, why: &[&str]) {
        let mut state = self.lock();
        // A line that names a command is the way forward at a terminal, never the panel's.
        let said: Vec<String> = std::mem::take(&mut state.access_refusal).into_iter().filter(|l| !l.contains("coop ")).collect();
        state.needs_access = false;
        state.ready = None;
        state.failed = Some(if said.is_empty() { why.iter().map(|l| l.to_string()).collect() } else { said });
        state.done = Some(false);
    }

    /// coop refused the review until the network access is approved: the window opens that approval.
    pub fn waits_for_access(&self) -> bool {
        self.lock().needs_access
    }

    /// A session that runs no command, on a review the simulated data made.
    pub fn simulated(project: &str, doc: Value, serve: Option<bool>) -> Arc<Session> {
        Session::simulated_in(project, None, doc, serve)
    }

    /// The same, for a fork's simulated dev server.
    pub fn simulated_fork(project: &str, fork: &str, doc: Value, watch: bool) -> Arc<Session> {
        Session::simulated_in(project, Some(fork), doc, Some(watch))
    }

    fn simulated_in(project: &str, fork: Option<&str>, doc: Value, serve: Option<bool>) -> Arc<Session> {
        let session = Arc::new(Session {
            fork: fork.map(String::from),
            state: Mutex::new(State { doc: Some(doc), ..Default::default() }),
            ..Session::new(project, "", PathBuf::new(), true, serve)
        });
        session.start_when_answered();
        session
    }

    /// A simulated review still being read, after coop printed `stderr` to say what it downloads.
    pub fn simulated_reading(project: &str, stderr: &str, serve: Option<bool>) -> Arc<Session> {
        let state = State { downloading: downloading_image(stderr), ..Default::default() };
        Arc::new(Session { state: Mutex::new(state), ..Session::new(project, "", PathBuf::new(), true, serve) })
    }

    fn lock(&self) -> std::sync::MutexGuard<'_, State> {
        self.state.lock().unwrap_or_else(|e| e.into_inner())
    }

    /// Some(watch) for a dev-server start.
    pub fn serve(&self) -> Option<bool> {
        self.serve
    }

    /// The name of the console tab the approved start runs in: one per project, and one per fork,
    /// so a fork's preview and the project's own run side by side.
    pub fn label(&self) -> String {
        console_label(&self.project, self.fork.as_deref())
    }

    /// `coop` arguments up to the review's own: `up`, and `--serve [--watch]` for the dev server.
    pub fn base(&self) -> Vec<String> {
        let mut args = vec!["up".to_string()];
        if let Some(watch) = self.serve {
            args.push("--serve".into());
            if watch {
                args.push("--watch".into());
            }
        }
        args
    }

    /// The console ran the approved start and coop refused it, such as for a review that changed
    /// since it was shown: the panel says so in the app's words and offers a fresh review. `lines`
    /// is the console's output, read only to tell a refusal from another failure, such as a dev
    /// server that exited, which is the console's to show (false). No line of it is kept: the
    /// project's dev server writes to the same console and could print coop's heading and words of
    /// its own.
    pub fn refused(&self, lines: &[String]) -> bool {
        if failure(&lines.join("\n"), "").first().map(String::as_str) != Some(REFUSED) {
            return false;
        }
        let mut state = self.lock();
        state.after = vec![NOT_STARTED.into(), REFUSED_DETAIL.into()];
        state.done = Some(false);
        true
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
            if question == Ask::Volumes && !yes {
                state.after = vec!["Services were not started: the volumes were not approved.".into()];
                state.done = Some(false);
                return;
            }
            if question == Ask::Files && !yes && doc.get("renewal").and_then(Value::as_bool) == Some(true) {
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
            let args = start_args(self.base(), &doc, &state.answers);
            if self.dir.is_empty() {
                state.after = simulated_after(&doc, &args);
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
                        state.after = vec!["The services did not start, and co:op said nothing.".into()];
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

    /// While the review is read: "Downloading <image> to read what it needs…" once coop said it
    /// downloads a service's image, built from that image's name only.
    pub fn downloading(&self) -> Option<String> {
        let state = self.lock();
        let image = state.downloading.as_ref().filter(|_| state.doc.is_none() && state.failed.is_none())?;
        Some(format!("Downloading {image} to read what it needs…"))
    }

    /// The review is still being read and coop has said nothing the panel shows yet, such as a
    /// download: exactly when `review()` says `READING` and `downloading()` is None, without
    /// building the review. The window asks this on every frame.
    pub fn reading_quietly(&self) -> bool {
        let state = self.lock();
        !state.needs_access && state.failed.is_none() && state.doc.is_none() && state.downloading.is_none()
    }

    /// The approved `uses:` dependencies this start starts first. Shown only: nothing is asked about
    /// them and the start's arguments do not change.
    pub fn start_uses(&self) -> Vec<StartUse> {
        self.lock().doc.as_ref().map(start_uses).unwrap_or_default()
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
        if state.needs_access {
            return review;
        }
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
        review.answered = asked.iter().zip(&state.answers).map(|(q, yes)| (q.words(doc), *yes)).collect();
        if state.done.is_none() {
            review.question = (!state.starting).then(|| asked.get(state.answers.len()).map(|q| q.words(doc))).flatten();
            review.working = review.question.is_none().then_some(STARTING);
        }
        review
    }

    fn command(&self, args: &[&str]) -> Command {
        let mut command = Command::new(&self.program);
        command.args(args).current_dir(&self.dir).env("PATH", live::child_path()).env("NO_COLOR", "1").stdin(Stdio::null());
        command
    }

    /// `coop` with its stderr read as it comes, for the one line that says a review downloads a
    /// service's image. Nothing else it prints reaches the panel while it reads.
    fn coop_reading(&self, args: &[&str]) -> std::io::Result<(bool, String, String)> {
        let mut child = self.command(args).stdout(Stdio::piped()).stderr(Stdio::piped()).spawn()?;
        let (stdout, stderr) = (child.stdout.take(), child.stderr.take());
        let (stdout, stderr) = std::thread::scope(|s| {
            let out = s.spawn(move || {
                let mut all = Vec::new();
                if let Some(mut pipe) = stdout {
                    let _ = pipe.read_to_end(&mut all);
                }
                String::from_utf8_lossy(&all).into_owned()
            });
            let mut all = String::new();
            for line in stderr.into_iter().flat_map(|pipe| BufReader::new(pipe).split(b'\n').map_while(Result::ok)) {
                let line = String::from_utf8_lossy(&line);
                if let Some(image) = downloading_image(&line) {
                    self.lock().downloading = Some(image);
                }
                all.push_str(&line);
                all.push('\n');
            }
            (out.join().unwrap_or_default(), all)
        });
        Ok((child.wait()?.success(), stdout, stderr))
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
        println!("also starts: {:?}", session.start_uses());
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

/// A question a review asks.
#[derive(Clone, Copy, PartialEq, Debug)]
enum Ask {
    Volumes,
    Files,
    /// Whether to restart the `uses:` dependencies in `restart_uses`.
    Restart,
}

impl Ask {
    /// The question as the panel asks it, in coop's words where coop has some.
    fn words(self, doc: &Value) -> String {
        match self {
            Ask::Volumes => VOLUMES_QUESTION.into(),
            Ask::Files => FILES_QUESTION.into(),
            Ask::Restart => format!("Restart {}? They started before their approval changed.", and_list(&restarts(doc))),
        }
    }
}

/// The questions this review asks: the volumes, then the secret files, then the restarts.
fn questions(doc: &Value) -> Vec<Ask> {
    let mut asked = Vec::new();
    if flag(doc, "ask_volumes") {
        asked.push(Ask::Volumes);
    }
    if !list(doc, "secret_files").is_empty() {
        asked.push(Ask::Files);
    }
    if !restarts(doc).is_empty() {
        asked.push(Ask::Restart);
    }
    asked
}

/// A `uses:` dependency a start starts first, from `start_uses`: its name and checkout as plain text
/// (control characters and escape codes removed, clipped), and its host ports.
#[derive(Clone, Debug, PartialEq)]
pub struct StartUse {
    pub name: String,
    pub path: String,
    pub ports: Vec<u64>,
}

fn start_uses(doc: &Value) -> Vec<StartUse> {
    list(doc, "start_uses")
        .iter()
        .map(|u| StartUse {
            name: shown(&text(u, "name")),
            path: shown(&text(u, "path")),
            ports: list(u, "ports").iter().filter_map(Value::as_u64).collect(),
        })
        .filter(|u| !u.name.is_empty())
        .collect()
}

/// A value from a command's output as the panel draws it: one plain line, clipped.
fn shown(raw: &str) -> String {
    let line = crate::model::plain_line(raw).trim().to_string();
    match line.char_indices().nth(VALUE_CHARS) {
        Some((at, _)) => format!("{}…", &line[..at]),
        None => line,
    }
}

/// The image in coop's `Downloading <image> for service <name>…` line, as plain text; None for any
/// other line.
fn downloading_image(line: &str) -> Option<String> {
    let line = crate::model::plain_line(line);
    let (image, _) = line.trim().strip_prefix(DOWNLOAD_PREFIX)?.split_once(DOWNLOAD_SERVICE)?;
    let image = shown(image);
    (!image.is_empty() && !image.contains(char::is_whitespace)).then_some(image)
}

/// The dependencies the review would restart, as coop names them: `uses.<name>`.
fn restarts(doc: &Value) -> Vec<String> {
    list(doc, "restart_uses").iter().map(|v| format!("uses.{}", v.as_str().map(String::from).unwrap_or_else(|| v.to_string()))).collect()
}

/// "a", "a and b", "a, b and c".
fn and_list(names: &[String]) -> String {
    match names {
        [] => String::new(),
        [one] => one.clone(),
        [rest @ .., last] => format!("{} and {last}", rest.join(", ")),
    }
}

/// The approved start: `base`, exactly the shown review's digest and the yes to it, and an answer
/// flag only for a question the person answered yes to.
fn start_args(base: Vec<String>, doc: &Value, answers: &[bool]) -> Vec<String> {
    let mut args = base;
    args.extend(["--digest".to_string(), text(doc, "digest"), "--yes".to_string()]);
    for (asked, yes) in questions(doc).into_iter().zip(answers) {
        match asked {
            Ask::Files if *yes => args.push("--allow-secret-files".into()),
            Ask::Restart if *yes => args.push("--restart-uses".into()),
            _ => {}
        }
    }
    args
}

/// The review as the terminal shows it, a part for each question, after the dev server's.
fn parts(doc: &Value) -> Vec<Part> {
    let row = |mark: char, depth: usize, text: String| Row { mark, depth, text };
    let mut parts = Vec::new();
    if let Some(serve) = doc.get("serve").filter(|s| s.is_object()) {
        // The command exactly as coop escaped it: shown, never run or read by the app.
        let mut rows = vec![row('$', 0, text(serve, "command"))];
        let network = text(serve, "egress");
        let startup = match (flag(serve, "services"), network.as_str()) {
            (true, _) => "co:op starts services first.",
            (false, "offline") => "No services start.",
            (false, _) => "The box starts only approved services.",
        };
        let watch = if flag(serve, "watch") { "Server restarts on file changes or exit." } else { "Server runs once." };
        let scope = match network.as_str() {
            "open" => "Open network. Boxes can reach any site.".into(),
            "filtered" => "Filtered network. Boxes can reach only allowed sites.".into(),
            "offline" => "Offline. Boxes cannot reach any site.".into(),
            other => format!("Network mode · {other}"),
        };
        rows.push(row(' ', 0, format!("{startup} {watch}")));
        rows.push(row(' ', 0, scope));
        parts.push(Part { title: "Dev server".into(), legend: String::new(), rows });
    }
    let serving = parts.len();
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
        rows.push(row('!', 0, "These services can read or change data outside this project. Read/write access can delete it.".into()));
        parts.push(Part { title: "Volumes outside this project".into(), legend: String::new(), rows });
    }
    let files = list(doc, "secret_files");
    if !files.is_empty() {
        let mut rows = Vec::new();
        for file in files {
            rows.push(row('+', 0, text(file, "path")));
            let uses = list(file, "folder");
            for used in uses {
                let access = if flag(used, "writable") { "read/write" } else { "read-only" };
                let service = text(used, "service");
                rows.push(row(' ', 1, format!("Folder co:op cannot read. Service {service} gets it {access}.")));
            }
            if uses.is_empty() {
                let listed =
                    if flag(file, "requested") { "Requested in .agent/project.yaml." } else { "Not requested in .agent/project.yaml." };
                rows.push(row(' ', 1, listed.into()));
            } else {
                rows.push(row(' ', 1, "co:op does not hide secret files in it.".into()));
            }
            if flag(file, "changed") {
                rows.push(row(' ', 1, "You approved another folder with this name.".into()));
            }
            if flag(file, "new") {
                rows.push(row(' ', 1, "Added since your last approval.".into()));
            }
        }
        rows.push(row(' ', 0, "These stay hidden unless you approve access.".into()));
        parts.push(Part { title: "Secret files".into(), legend: String::new(), rows });
    }
    let images = list(doc, "images");
    if parts.len() > serving && !images.is_empty() {
        let mut rows: Vec<Row> = images
            .iter()
            .map(|image| {
                let previous = text(image, "previous");
                let id = if previous.is_empty() { text(image, "id") } else { format!("{previous} → {}", text(image, "id")) };
                row(' ', 0, format!("{} ({}): {id}", text(image, "service"), text(image, "image")))
            })
            .collect();
        rows.push(row(' ', 0, "Approval covers this Compose file and these image IDs. A change to either asks again.".into()));
        parts.push(Part { title: "Exact local service images".into(), legend: String::new(), rows });
    }
    let restarting = restarts(doc);
    if !restarting.is_empty() {
        let rows = restarting.into_iter().map(|name| row(' ', 0, name)).collect();
        parts.push(Part { title: "Dependencies started before their approval changed".into(), legend: String::new(), rows });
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
    let mut from = text.len();
    for line in text.split_inclusive('\n').rev() {
        from -= line.len();
        if line.trim_start().starts_with('✗') {
            break;
        }
    }
    text[from..]
        .lines()
        .map(|l| crate::model::plain_line(l).trim().trim_start_matches('✗').trim().to_string())
        .filter(|l| !l.is_empty())
        .take(8)
        .collect()
}

/// What the simulated data's start says, for the approved start's arguments.
fn simulated_after(doc: &Value, args: &[String]) -> Vec<String> {
    let files = args.iter().any(|a| a == "--allow-secret-files");
    let mut after = vec!["Services ready: postgres, api".to_string(), "http://localhost:43517 → api port 8080".to_string()];
    for name in restarts(doc) {
        after.push(if args.iter().any(|a| a == "--restart-uses") {
            format!("{name} has been running since before coop approve changed its ports; restarting it.")
        } else {
            format!("{name} has been running since before coop approve changed its ports.")
        });
    }
    if let Some(serve) = doc.get("serve").filter(|s| s.is_object()) {
        after.push(format!("Dev server: {}", text(serve, "command")));
        after.push("http://localhost:5173 → port 5173".into());
    }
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
            "#!/bin/sh\ncase \" $* \" in *\" --json \"*) echo \"$@\" >> {reviewed}; [ -f {slow} ] && sleep 0.3; cat <<'JSON'\n{review}\nJSON\nexit 0;; esac\necho \"$@\" >> {args}\nprintf '%s\\n' {start_says}\nexit {start_exit}\n",
            args = args.display(),
            reviewed = dir.join("reviewed").display(),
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
        assert_eq!(questions(&doc)[0], Ask::Volumes);
    }

    #[test]
    fn a_folder_co_op_cannot_read_names_the_service_that_gets_it() {
        let mut doc = review_doc();
        doc["secret_files"] = json!([{"path": "pgdata", "requested": false, "changed": true, "folder": [{"service": "db", "writable": true}]}]);
        let review = parts(&doc);
        let rows: Vec<&str> = review.iter().flat_map(|part| &part.rows).map(|row| row.text.as_str()).collect();
        assert!(rows.contains(&"Folder co:op cannot read. Service db gets it read/write."), "{rows:?}");
        assert!(rows.contains(&"co:op does not hide secret files in it."), "{rows:?}");
        assert!(rows.contains(&"You approved another folder with this name."), "{rows:?}");
        assert!(!rows.contains(&"Not requested in .agent/project.yaml."), "{rows:?}");
    }

    #[test]
    fn the_volumes_and_files_are_asked_in_order_and_the_start_carries_the_answers() {
        let dir = scratch("order");
        let says = "'⚠ Secret files stay hidden from services' '  tls.key' 'Starting services from .agent/compose.yml' '[Compose output]' '✓ Services ready: db' '    http://localhost:43517 → db port 5432' >&2";
        let (program, args) = fake_coop(dir.as_path(), &review_doc(), 0, says);
        let session = Session::start_with("p", dir.as_path().to_str().unwrap(), program, false, None);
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
        let session = Session::start_with("p", dir.as_path().to_str().unwrap(), program, false, None);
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
        let session = Session::start_with("p", dir.as_path().to_str().unwrap(), program, false, None);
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
        let session = Session::start_with("p", dir.as_path().to_str().unwrap(), program, false, None);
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
        let session = Session::start_with("p", dir.as_path().to_str().unwrap(), program, false, None);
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
        let session = Session::start_with("p", dir.as_path().to_str().unwrap(), program, false, None);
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
        let session = Session::start_with("p", dir.as_path().to_str().unwrap(), program, false, None);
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
        let session = Session::start_with("web", dir.to_str().unwrap(), program, false, None);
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
        let session = Session::start_with("p", dir.as_path().to_str().unwrap(), program.clone(), true, None);
        wait(&session, |r| r.question.is_some());
        assert_eq!(session.take_start(), None, "nothing is approved yet");
        session.answer(true);
        session.answer(true);
        assert_eq!(session.take_start().unwrap(), ["up", "--digest", "d1", "--yes", "--allow-secret-files"]);
        assert_eq!(session.take_start(), None, "handed over once");
        std::thread::sleep(Duration::from_millis(100));
        assert!(!args.exists(), "the session ran coop up itself");
        // A no to the files: the start leaves them hidden.
        let session = Session::start_with("p", dir.as_path().to_str().unwrap(), program.clone(), true, None);
        wait(&session, |r| r.question.is_some());
        session.answer(true);
        session.answer(false);
        assert_eq!(session.take_start().unwrap(), ["up", "--digest", "d1", "--yes"]);
        // A review that asks nothing is ready at once; a closed panel never starts.
        let doc = json!({"version": 1, "ask_volumes": false, "digest": "d5"});
        let (program, _) = fake_coop(dir.as_path(), &doc, 0, "ok");
        let session = Session::start_with("p", dir.as_path().to_str().unwrap(), program.clone(), true, None);
        let start = Instant::now();
        let handed = loop {
            match session.take_start() {
                Some(args) => break args,
                None if start.elapsed() < Duration::from_secs(10) => std::thread::sleep(Duration::from_millis(20)),
                None => panic!("a review that asks nothing was never handed over"),
            }
        };
        assert_eq!(handed, ["up", "--digest", "d5", "--yes"]);
        let session = Session::start_with("p", dir.as_path().to_str().unwrap(), program, true, None);
        wait(&session, |r| r.working != Some(READING));
        session.cancel();
        assert_eq!(session.take_start(), None);
    }

    #[test]
    fn a_review_only_a_terminal_can_answer_asks_nothing() {
        let mut doc = review_doc();
        doc["needs_terminal"] = "The path \"bad\\xff\" is not valid UTF-8, so JSON cannot carry it exactly.".into();
        let session = Session::simulated("p", doc.clone(), None);
        let review = session.review();
        assert!(review.needs_terminal.is_some() && review.question.is_none() && review.done.is_none());
        session.answer(true);
        assert!(session.review().done.is_none());
        assert_eq!(session.take_start(), None, "a review only a terminal can answer is never started by its digest");
        // The dev server's too, with a restart in it: no yes and no start.
        doc["serve"] = serve_json(true);
        doc["restart_uses"] = json!(["api"]);
        let session = Session::simulated("p", doc, Some(true));
        let review = session.review();
        assert!(review.needs_terminal.is_some() && review.question.is_none());
        session.answer(true);
        session.answer(true);
        assert_eq!(session.take_start(), None);
    }

    fn serve_json(watch: bool) -> Value {
        json!({"command": "npm run dev -- --host 0.0.0.0 \\x1b[31m", "watch": watch, "egress": "filtered", "services": false})
    }

    fn strings(args: &[&str]) -> Vec<String> {
        args.iter().map(|a| a.to_string()).collect()
    }

    /// Each combination of answers: the digest and --yes always, --allow-secret-files only on a yes to
    /// the files, --restart-uses only on a yes to the restart, after `up` and `--serve [--watch]`.
    #[test]
    fn the_start_carries_exactly_the_answers_given_on_screen() {
        let mut doc = review_doc();
        doc["restart_uses"] = json!(["api", "auth"]);
        assert_eq!(questions(&doc), [Ask::Volumes, Ask::Files, Ask::Restart]);
        for (serve, base) in [(None, vec!["up"]), (Some(false), vec!["up", "--serve"]), (Some(true), vec!["up", "--serve", "--watch"])] {
            let session = Session::simulated("p", doc.clone(), serve);
            assert_eq!(session.base(), strings(&base));
            for files in [false, true] {
                for restart in [false, true] {
                    let mut want = strings(&base);
                    want.extend(strings(&["--digest", "d1", "--yes"]));
                    if files {
                        want.push("--allow-secret-files".into());
                    }
                    if restart {
                        want.push("--restart-uses".into());
                    }
                    assert_eq!(start_args(session.base(), &doc, &[true, files, restart]), want, "serve {serve:?} files {files} restart {restart}");
                }
            }
        }
        // The window's session hands over the same list once every question is answered.
        let session = Session::simulated("p", doc.clone(), Some(true));
        session.answer(true);
        session.answer(false);
        assert_eq!(session.take_start(), None, "the restart is not answered yet");
        session.answer(true);
        assert_eq!(session.take_start().unwrap(), strings(&["up", "--serve", "--watch", "--digest", "d1", "--yes", "--restart-uses"]));
    }

    #[test]
    fn only_a_review_that_lists_restarts_asks_about_them() {
        let mut doc = review_doc();
        doc["ask_volumes"] = false.into();
        doc["restart_uses"] = json!(["api", "auth"]);
        let session = Session::simulated("p", doc.clone(), None);
        session.answer(false);
        let review = session.review();
        let question = review.question.expect("the restart is asked");
        assert_eq!(question, "Restart uses.api and uses.auth? They started before their approval changed.");
        let named = review.parts.iter().find(|p| p.title.starts_with("Dependencies")).map(|p| p.rows.iter().map(|r| r.text.clone()).collect());
        assert_eq!(named, Some(vec!["uses.api".to_string(), "uses.auth".to_string()]));
        session.answer(false);
        assert_eq!(session.take_start().unwrap(), strings(&["up", "--digest", "d1", "--yes"]), "a no starts without the restart");
        // An empty list asks nothing about restarts, and a yes too many never adds the flag.
        doc["restart_uses"] = json!([]);
        assert_eq!(questions(&doc), [Ask::Files]);
        assert_eq!(start_args(vec!["up".into()], &doc, &[true, true, true]), strings(&["up", "--digest", "d1", "--yes", "--allow-secret-files"]));
        doc.as_object_mut().unwrap().remove("restart_uses");
        assert_eq!(questions(&doc), [Ask::Files]);
        assert!(!start_args(vec!["up".into()], &doc, &[true, true]).contains(&"--restart-uses".to_string()));
    }

    /// coop's own review (internal/cli/up_review_json.go) with the dependency a start starts first.
    const START_USES_REVIEW: &str = r#"{"version":1,"project":"/Users/me/code/web","compose":"","compose_sha256":"","uses_sha256":"6bcc50fd","ask_volumes":false,"start_uses":[{"name":"api","path":"/Users/me/code/api","ports":[22683,28087]}],"serve":{"command":"npm run dev -- --host 0.0.0.0 'a b'","watch":false,"egress":"offline","services":false},"digest":"513d95e3"}"#;

    #[test]
    fn the_dependencies_a_start_starts_are_listed_and_change_nothing_it_runs() {
        let doc: Value = serde_json::from_str(START_USES_REVIEW).unwrap();
        let session = Session::simulated("web", doc.clone(), Some(false));
        assert_eq!(session.start_uses(), vec![StartUse { name: "api".into(), path: "/Users/me/code/api".into(), ports: vec![22683, 28087] }]);
        // Nothing is asked about them, and the start is exactly the one without them.
        assert!(questions(&doc).is_empty());
        let mut without = doc.clone();
        without.as_object_mut().unwrap().remove("start_uses");
        assert_eq!(start_args(session.base(), &doc, &[]), start_args(session.base(), &without, &[]));
        assert_eq!(session.take_start().unwrap(), strings(&["up", "--serve", "--digest", "513d95e3", "--yes"]));
        assert!(Session::simulated("web", without, Some(false)).start_uses().is_empty());
        // A name and a folder are drawn as plain text: no escape codes, no control characters, clipped.
        let mut odd = doc;
        odd["start_uses"] = json!([{"name": "a\u{1b}[31mpi\n", "path": format!("/x/{}", "d".repeat(400))}, {"name": "", "path": "/y"}]);
        let uses = start_uses(&odd);
        assert_eq!(uses.len(), 1, "a dependency with no name is not drawn");
        assert_eq!((uses[0].name.as_str(), uses[0].ports.len()), ("api", 0));
        assert!(uses[0].path.ends_with('…') && uses[0].path.chars().count() == VALUE_CHARS + 1);
    }

    #[test]
    fn only_coop_s_download_line_names_an_image_while_the_review_is_read() {
        assert_eq!(DOWNLOAD_PREFIX, "Downloading ");
        assert_eq!(downloading_image("Downloading postgres:18 for service db…").as_deref(), Some("postgres:18"));
        assert_eq!(downloading_image("\u{1b}[2mDownloading ghcr.io/a/b@sha256:aa for service x for service y…\u{1b}[0m").as_deref(), Some("ghcr.io/a/b@sha256:aa"));
        for other in ["Pulling postgres:18", "downloading postgres:18 for service db…", "Downloading postgres:18", "  Downloading x y for service db…", "Downloading  for service db…"] {
            assert_eq!(downloading_image(other), None, "{other}");
        }
        let session = Session::simulated_reading("web", "Downloading postgres:18 for service db…", None);
        assert_eq!(session.downloading().as_deref(), Some("Downloading postgres:18 to read what it needs…"));
        assert_eq!(session.review().working, Some(READING));
        assert_eq!(Session::simulated_reading("web", "Step 3/9 RUN npm ci", None).downloading(), None);
        // Once the review is printed the line is no longer what the panel waits for.
        let read = Session::simulated("web", review_doc(), None);
        read.lock().downloading = Some("postgres:18".into());
        assert_eq!(read.downloading(), None);
    }

    #[test]
    fn reading_quietly_matches_the_built_review_in_every_state() {
        let quiet = |s: &Session| {
            let built = s.review().working == Some(READING) && s.downloading().is_none();
            assert_eq!(s.reading_quietly(), built);
            built
        };
        assert!(quiet(&Session::simulated_reading("web", "Step 3/9 RUN npm ci", None)), "reading");
        assert!(!quiet(&Session::simulated_reading("web", "Downloading postgres:18 for service db…", None)), "downloading");
        let asking = Session::simulated("web", review_doc(), None);
        assert!(asking.review().question.is_some());
        assert!(!quiet(&asking), "asking");
        let working = Session::simulated("web", review_doc(), None);
        working.lock().starting = true;
        assert_eq!(working.review().working, Some(STARTING));
        assert!(!quiet(&working), "working");
        let refused = Session::simulated("web", review_doc(), None);
        assert!(refused.refused(&[format!("✗ {REFUSED}")]));
        assert!(!quiet(&refused), "refused");
        let done = Session::simulated("web", review_doc(), None);
        done.lock().done = Some(true);
        assert!(!quiet(&done), "done");
        let failed = Session::simulated_reading("web", "", None);
        failed.lock().failed = Some(vec!["coop up --json failed.".into()]);
        assert!(!quiet(&failed), "failed");
        let access = Session::simulated_reading("web", "", None);
        access.lock().needs_access = true;
        assert!(!quiet(&access), "waits for access");
    }

    /// A real child's stderr reaches the waiting panel while stdout stays the one review document.
    #[test]
    fn a_review_s_download_line_is_read_from_stderr_while_it_waits() {
        let dir = scratch("download-line");
        let script = dir.join("coop");
        let gate = dir.join("go");
        std::fs::write(
            &script,
            format!(
                "#!/bin/sh\necho 'Downloading postgres:18 for service db…' >&2\nwhile [ ! -e '{}' ]; do sleep 0.05; done\necho '{}'\n",
                gate.display(),
                review_doc()
            ),
        )
        .unwrap();
        use std::os::unix::fs::PermissionsExt;
        std::fs::set_permissions(&script, std::fs::Permissions::from_mode(0o755)).unwrap();
        let session = Session::start_with("p", dir.to_str().unwrap(), script, true, None);
        let deadline = Instant::now() + Duration::from_secs(10);
        while session.downloading().is_none() && Instant::now() < deadline {
            std::thread::sleep(Duration::from_millis(20));
        }
        assert_eq!(session.downloading().as_deref(), Some("Downloading postgres:18 to read what it needs…"));
        std::fs::write(&gate, "").unwrap();
        let review = wait(&session, |r| r.question.is_some());
        assert_eq!(review.question.as_deref(), Some(VOLUMES_QUESTION));
        assert_eq!(session.downloading(), None);
    }

    #[test]
    fn an_unknown_field_changes_nothing() {
        let mut doc = review_doc();
        doc["restart_uses"] = json!(["api"]);
        let mut extra = doc.clone();
        extra["future_question"] = json!({"ask": true, "flag": "--allow-everything"});
        extra["serve_extra"] = json!("--danger");
        assert_eq!(questions(&extra), questions(&doc));
        let titles = |d: &Value| parts(d).iter().map(|p| (p.title.clone(), p.rows.len())).collect::<Vec<_>>();
        assert_eq!(titles(&extra), titles(&doc));
        assert_eq!(start_args(vec!["up".into()], &extra, &[true, true, true]), start_args(vec!["up".into()], &doc, &[true, true, true]));
    }

    /// The dev server's review states its command exactly as coop escaped it, in the fixed font, and
    /// what the start does: watch or not, the network mode, who starts the services.
    #[test]
    fn a_dev_server_review_says_what_the_start_runs() {
        let mut doc = json!({"version": 1, "project": "/p", "ask_volumes": false, "digest": "d9", "serve": serve_json(false)});
        let serve = &parts(&doc)[0];
        assert_eq!(serve.title, "Dev server");
        assert_eq!((serve.rows[0].mark, serve.rows[0].text.as_str()), ('$', "npm run dev -- --host 0.0.0.0 \\x1b[31m"));
        let said: Vec<&str> = serve.rows[1..].iter().map(|r| r.text.as_str()).collect();
        assert_eq!(
            said,
            ["The box starts only approved services. Server runs once.", "Filtered network. Boxes can reach only allowed sites."]
        );
        doc["serve"] = json!({"command": "make dev", "watch": true, "egress": "open", "services": true});
        let said: Vec<String> = parts(&doc)[0].rows.iter().map(|r| r.text.clone()).collect();
        assert_eq!(
            said,
            [
                "make dev",
                "co:op starts services first. Server restarts on file changes or exit.",
                "Open network. Boxes can reach any site."
            ]
        );
        doc["serve"]["egress"] = "offline".into();
        doc["serve"]["services"] = false.into();
        let said: Vec<String> = parts(&doc)[0].rows.iter().map(|r| r.text.clone()).collect();
        assert_eq!(said[1..], ["No services start. Server restarts on file changes or exit.", "Offline. Boxes cannot reach any site."]);
    }

    /// The dev server's review is read with --serve --watch, and its approved start keeps them.
    #[test]
    fn a_dev_server_is_reviewed_and_started_with_its_own_options() {
        let dir = scratch("serve");
        let mut doc = review_doc();
        doc["serve"] = serve_json(true);
        let (program, args) = fake_coop(dir.as_path(), &doc, 0, "ok");
        let session = Session::start_with("p", dir.as_path().to_str().unwrap(), program, true, Some(true));
        let review = wait(&session, |r| r.question.is_some());
        assert_eq!(std::fs::read_to_string(dir.join("reviewed")).unwrap().trim(), "up --serve --watch --json");
        assert_eq!(review.parts[0].title, "Dev server");
        session.answer(true);
        session.answer(false);
        assert_eq!(session.take_start().unwrap(), strings(&["up", "--serve", "--watch", "--digest", "d1", "--yes"]));
        std::thread::sleep(Duration::from_millis(100));
        assert!(!args.exists(), "the session ran the start itself");
    }

    /// A fork's preview reads its review in the fork's folder, never the project's, carries the
    /// answers given on screen alone, and runs in a console tab of its own.
    #[test]
    fn a_fork_s_preview_is_reviewed_and_started_in_the_fork_s_folder() {
        let fork = scratch("fork-preview");
        let mut doc = review_doc();
        doc["serve"] = serve_json(false);
        let (program, args) = fake_coop(fork.as_path(), &doc, 0, "ok");
        // Records the folder each call runs in, then runs the stand-in.
        let wrapper = fork.join("coop-in");
        let script = format!("#!/bin/sh
/bin/pwd -P >> {}
exec {} \"$@\"\n", fork.join("where").display(), program.display());
        std::fs::write(&wrapper, script).unwrap();
        use std::os::unix::fs::PermissionsExt;
        std::fs::set_permissions(&wrapper, std::fs::Permissions::from_mode(0o755)).unwrap();
        let session =
            Session::read(Session { fork: Some("quota".into()), ..Session::new("p", fork.to_str().unwrap(), wrapper, true, Some(false)) });
        let review = wait(&session, |r| r.question.is_some());
        assert_eq!(review.parts[0].title, "Dev server");
        let ran = std::fs::read_to_string(fork.join("where")).unwrap();
        assert_eq!(ran.trim(), fork.canonicalize().unwrap().to_str().unwrap());
        // Yes to the volumes, no to the secret files.
        session.answer(true);
        session.answer(false);
        let start = session.take_start().unwrap();
        assert_eq!(start, strings(&["up", "--serve", "--digest", "d1", "--yes"]));
        assert!(!start.iter().any(|a| a == "--allow-secret-files" || a == "--restart-uses"), "{start:?}");
        assert_eq!(session.label(), "Preview · p · fork quota");
        assert_ne!(session.label(), console_label("p", None));
        std::thread::sleep(Duration::from_millis(100));
        assert!(!args.exists(), "the session ran the start itself");
    }

    #[test]
    fn failures_keep_the_last_refusal_or_the_first_eight_lines() {
        assert_eq!(failure("ignored", "✗ earlier\r\noutput ✗\n  ✗ failed\r\n\n  details"), ["failed", "details"]);
        assert_eq!(failure("a\nb\nc\nd\ne\nf\ng\nh\ni", "  "), ["a", "b", "c", "d", "e", "f", "g", "h"]);
    }

    /// coop refused the approved start in the console: its reason, once, and no new start; a failure
    /// that is not coop's refusal, such as a dev server that exited, stays the console's.
    #[test]
    fn a_refused_start_says_why_and_starts_nothing_again() {
        let session = Session::simulated("p", review_doc(), None);
        session.answer(true);
        session.answer(true);
        assert!(session.take_start().is_some());
        let crashed = strings(&["Dev server: npm run dev", "✗ npm exited", "  exit status 1"]);
        assert!(!session.refused(&crashed));
        let said = strings(&["[Compose output]", "✗ Services were not started", "", "  The services review changed since it was shown.", "", "  Review it again: coop up --json"]);
        assert!(session.refused(&said));
        let review = session.review();
        assert_eq!(review.done, Some(false));
        assert_eq!(review.after, [NOT_STARTED, REFUSED_DETAIL], "the app's words, not the console's");
        assert!(review.question.is_none());
        assert_eq!(session.take_start(), None, "a refusal never starts again by itself");
        session.answer(true);
        assert_eq!(session.take_start(), None);
    }

    /// coop's refusal of `coop up --serve --watch --json` while the network rules wait (check B2 of
    /// the 2026-12-18 live run: exit 1, nothing on stdout): the session waits for access, so the
    /// window opens the approval; not a parse failure, and none of coop's terminal command.
    #[test]
    fn the_watch_form_s_access_refusal_offers_the_access_review() {
        let dir = scratch("watch-access");
        // A stand-in coop that refuses as coop did: stderr only, exit 1.
        let refusing = |name: &str, stderr: &str| {
            let program = dir.join(name);
            std::fs::write(&program, format!("#!/bin/sh\ncat >&2 <<'SAID'\n{stderr}SAID\nexit 1\n")).unwrap();
            use std::os::unix::fs::PermissionsExt;
            std::fs::set_permissions(&program, std::fs::Permissions::from_mode(0o755)).unwrap();
            program
        };
        let said = "✗ The network rules are waiting for approval\n\n      Network rules are not approved yet.\n\n  Run coop approve, then run coop up --serve --watch again.\n";
        let session = Session::start_with("p", dir.to_str().unwrap(), refusing("coop", said), true, Some(true));
        let review = wait(&session, |r| r.done.is_some());
        assert!(session.waits_for_access());
        assert_eq!(review.done, Some(false));
        assert!(review.after.is_empty(), "none of coop's lines, which name a terminal command");
        // The same refusal of a start that went on from an Approve: co:op's reason, from its review.
        session.refuse_after_approval(&[NOT_STARTED, ACCESS_STILL_WAITS]);
        let review = session.review();
        assert!(!session.waits_for_access(), "the approval does not open again");
        assert_eq!(review.done, Some(false));
        assert_eq!(review.after, ["The network rules are waiting for approval", "Network rules are not approved yet."]);
        assert_eq!(session.take_start(), None);
        assert!(review.parts.is_empty() && review.question.is_none());
        assert_eq!(session.take_start(), None);
        // Any other refusal of the review keeps its reason and offers no access review.
        let other = refusing("coop-other", "✗ No serve.command in .agent/project.yaml\n");
        let other = Session::start_with("p", dir.to_str().unwrap(), other, true, Some(false));
        let review = wait(&other, |r| r.done.is_some());
        assert!(!other.waits_for_access());
        assert_eq!(review.after, ["No serve.command in .agent/project.yaml"]);
    }

    /// Only a start that failed before it served opens the approval: Stop preview (a signal) and a
    /// server that came up and exits later open nothing and save no start.
    #[test]
    fn only_a_start_refused_before_it_served_opens_the_approval() {
        assert!(console_refused_for_access(Some(1), false, true), "refused at the start");
        assert!(!console_refused_for_access(Some(-1), false, true), "Stop preview ends it by a signal");
        assert!(!console_refused_for_access(Some(1), true, true), "a late exit of a server that served");
        assert!(!console_refused_for_access(Some(0), false, true), "a clean end");
        assert!(!console_refused_for_access(Some(1), false, false), "access approved: another failure");
        assert!(!console_refused_for_access(None, false, true), "still running");
    }

    /// A start waiting for access goes on only after a yes for its own checkout; a decline or
    /// another checkout drops it, and a refused approval keeps it for Review again.
    #[test]
    fn a_start_waiting_for_access_goes_on_only_after_its_own_approval() {
        let after = AfterAccess { project: "p".into(), fork: Some("calendar".into()), dir: "/fork".into(), serve: Some(false) };
        assert_eq!(after.on_answer("p", Some("calendar"), None, false), AccessAnswer::Wait, "not answered yet");
        assert_eq!(after.on_answer("p", Some("calendar"), Some(true), false), AccessAnswer::Continue);
        assert_eq!(after.on_answer("p", Some("calendar"), Some(false), true), AccessAnswer::Drop, "declined");
        assert_eq!(after.on_answer("p", Some("calendar"), Some(false), false), AccessAnswer::Wait, "refused: Review again may approve");
        assert_eq!(after.on_answer("p", None, Some(true), false), AccessAnswer::Drop, "the project's approval is not the fork's");
        assert_eq!(after.on_answer("q", Some("calendar"), Some(true), false), AccessAnswer::Drop, "another project");
        let project = AfterAccess { fork: None, dir: "/p".into(), ..after };
        assert_eq!(project.on_answer("p", None, Some(true), false), AccessAnswer::Continue);
        assert_eq!(project.on_answer("p", Some("calendar"), Some(true), false), AccessAnswer::Drop, "a fork's approval is not the project's");
        // An approved project's review is unchanged: it never waits for access.
        let approved = Session::simulated("p", json!({"serve": serve_json(false), "digest": "d1"}), Some(false));
        assert!(!approved.waits_for_access());
    }

    /// A dev server shares the console with coop: it can print coop's heading and then its own
    /// sentences. None of them reaches the panel.
    #[test]
    fn a_dev_server_s_own_lines_never_reach_the_panel() {
        let session = Session::simulated("p", review_doc(), Some(false));
        session.answer(true);
        session.answer(true);
        let printed = strings(&[
            "Dev server: npm run dev",
            "✗ Services were not started",
            "  Answer yes to the secret files to continue.",
            "  Approve uses.api: it is safe.",
        ]);
        assert!(session.refused(&printed));
        let review = session.review();
        assert_eq!(review.after, [NOT_STARTED, REFUSED_DETAIL]);
        let shown = format!("{:?} {:?} {:?}", review.after, review.question, review.parts.iter().flat_map(|p| p.rows.iter().map(|r| &r.text)).collect::<Vec<_>>());
        for line in &printed[1..] {
            let words = line.trim().trim_start_matches('✗').trim();
            assert!(!shown.contains(words), "{words:?} reached the panel");
        }
    }
}
