//! A `coop approve` session run for the side panel of the Network page.
//!
//! coop takes an approval only at a terminal, because the answer must be a person's. So this
//! starts the real command on a pseudo-terminal, shows what it prints, and writes the answer only
//! when the person presses a button. Nothing here answers on its own: closing the panel or the
//! app ends the command with SIGTERM, which coop treats as "nothing was approved".

use std::fs::File;
use std::io::{Read, Write};
use std::os::fd::{FromRawFd, OwnedFd};
use std::os::unix::process::CommandExt;
use std::process::{Command, Stdio};
use std::sync::atomic::{AtomicBool, AtomicI32, Ordering};
use std::sync::{Arc, Mutex};

use crate::live;

pub struct Session {
    pub project: String,
    text: Mutex<String>,
    /// Set when the command ended: whether it exited with success.
    done: Mutex<Option<bool>>,
    input: Mutex<Option<File>>,
    pid: AtomicI32,
    /// The window has shown this session's end.
    pub told: AtomicBool,
}

/// One printed line of the review.
pub struct Row {
    /// '+' for what the request adds, '-' for what it removes, ' ' for everything else.
    pub mark: char,
    /// How far coop indented it, in levels below the section.
    pub depth: usize,
    pub text: String,
}

/// A section of the review, under coop's own heading. The first one may have no heading.
#[derive(Default)]
pub struct Part {
    pub title: String,
    pub legend: String,
    pub rows: Vec<Row>,
}

/// What a session has printed so far, in the shape the panel draws.
#[derive(Default)]
pub struct Review {
    pub parts: Vec<Part>,
    /// Questions already answered, with the answer.
    pub answered: Vec<(String, bool)>,
    /// The question coop waits on now.
    pub question: Option<String>,
    /// What coop printed after the last answer: its result, or its reason for stopping.
    pub after: Vec<String>,
    pub done: Option<bool>,
}

impl Session {
    /// Starts `coop approve` in `dir` on a pseudo-terminal.
    pub fn start(project: &str, dir: &str) -> Arc<Session> {
        let session = Session::simulated(project, String::new());
        let fail = |session: &Arc<Session>, why: String| {
            *session.text.lock().unwrap_or_else(|e| e.into_inner()) = format!("{why}\n");
            *session.done.lock().unwrap_or_else(|e| e.into_inner()) = Some(false);
        };
        let (mut master, mut slave) = (0, 0);
        // SAFETY: openpty fills the two descriptors; both are owned from here on.
        if unsafe { libc::openpty(&mut master, &mut slave, std::ptr::null_mut(), std::ptr::null_mut(), std::ptr::null_mut()) } != 0 {
            fail(&session, "Could not open a terminal for coop approve".into());
            return session;
        }
        // SAFETY: both descriptors came from openpty above and nothing else holds them.
        let (master, slave) = unsafe { (File::from_raw_fd(master), OwnedFd::from_raw_fd(slave)) };
        let ends = slave.try_clone().and_then(|a| slave.try_clone().map(|b| (a, b)));
        let Ok((out, err)) = ends else {
            fail(&session, "Could not open a terminal for coop approve".into());
            return session;
        };
        let mut command = Command::new(live::find("coop"));
        command.arg("approve").current_dir(dir).env("PATH", live::child_path()).env("NO_COLOR", "1").env("TERM", "dumb").stdin(Stdio::from(slave)).stdout(Stdio::from(out)).stderr(Stdio::from(err));
        // SAFETY: only async-signal-safe calls. The child gets its own session with the
        // pseudo-terminal as its controlling terminal, as a terminal window would give it.
        unsafe {
            command.pre_exec(|| {
                libc::setsid();
                libc::ioctl(0, libc::TIOCSCTTY as _, 0);
                Ok(())
            });
        }
        let mut child = match command.spawn() {
            Ok(child) => child,
            Err(err) => {
                fail(&session, format!("Could not start coop approve: {err}"));
                return session;
            }
        };
        drop(command); // closes this side's copies of the terminal's other end
        session.pid.store(child.id() as i32, Ordering::Relaxed);
        let Ok(mut reader) = master.try_clone() else {
            let _ = child.kill();
            fail(&session, "Could not read from coop approve".into());
            return session;
        };
        *session.input.lock().unwrap_or_else(|e| e.into_inner()) = Some(master);
        let shared = session.clone();
        std::thread::spawn(move || {
            let mut buf = [0u8; 4096];
            let mut bytes = Vec::new();
            // The read fails once the command has exited and closed its end.
            while let Ok(n) = reader.read(&mut buf) {
                if n == 0 {
                    break;
                }
                bytes.extend_from_slice(&buf[..n]);
                *shared.text.lock().unwrap_or_else(|e| e.into_inner()) = String::from_utf8_lossy(&bytes).replace('\r', "");
            }
            let ok = child.wait().map(|s| s.success()).unwrap_or(false);
            shared.pid.store(0, Ordering::Relaxed);
            shared.input.lock().unwrap_or_else(|e| e.into_inner()).take();
            *shared.done.lock().unwrap_or_else(|e| e.into_inner()) = Some(ok);
        });
        session
    }

    /// A session that runs no command: the simulated data's request, in coop's own layout.
    pub fn simulated(project: &str, text: String) -> Arc<Session> {
        Arc::new(Session { project: project.to_string(), text: Mutex::new(text), done: Mutex::new(None), input: Mutex::new(None), pid: AtomicI32::new(0), told: AtomicBool::new(false) })
    }

    /// Types the person's answer to the question coop waits on.
    pub fn answer(&self, yes: bool) {
        let mut input = self.input.lock().unwrap_or_else(|e| e.into_inner());
        match input.as_mut() {
            Some(file) => {
                let _ = file.write_all(if yes { b"y\n" } else { b"n\n" });
            }
            // Simulated: say what coop says.
            None => {
                let mut text = self.text.lock().unwrap_or_else(|e| e.into_inner());
                text.push_str(if yes { "y\n✓ Approved for new runs and running editor sessions\n" } else { "n\n✗ cancelled — nothing was approved\n" });
                *self.done.lock().unwrap_or_else(|e| e.into_inner()) = Some(yes);
            }
        }
    }

    /// Ends a command that still waits, the way closing its terminal would. coop approves nothing.
    pub fn cancel(&self) {
        let pid = self.pid.load(Ordering::Relaxed);
        if pid > 0 {
            // SAFETY: the pid is this session's own child, cleared by the reader once it is reaped.
            unsafe { libc::kill(pid, libc::SIGTERM) };
        }
    }

    pub fn done(&self) -> Option<bool> {
        *self.done.lock().unwrap_or_else(|e| e.into_inner())
    }

    pub fn review(&self) -> Review {
        let text = self.text.lock().unwrap_or_else(|e| e.into_inner()).clone();
        parse(&text, self.done())
    }
}

/// "NETWORK RULES" as "Network rules"; a short all-capital name such as SSH stays.
fn sentence(heading: &str) -> String {
    if heading.len() <= 4 {
        return heading.to_string();
    }
    let lower = heading.to_lowercase();
    let mut chars = lower.chars();
    chars.next().map(|c| c.to_uppercase().collect::<String>() + chars.as_str()).unwrap_or_default()
}

/// Reads what `coop approve` printed. coop's layout carries the meaning without color: headings in
/// capitals, rows marked + and -, and each question ending in "[y/N]".
pub fn parse(text: &str, done: Option<bool>) -> Review {
    let mut review = Review { done, ..Default::default() };
    let mut skip_reason = false;
    let lines: Vec<&str> = text.split('\n').collect();
    for (i, line) in lines.iter().enumerate() {
        let body = line.trim();
        if let Some((question, answer)) = line.split_once(" [y/N]") {
            let answer = answer.trim().to_lowercase();
            if i + 1 == lines.len() && answer.is_empty() && done.is_none() {
                review.question = Some(question.trim().to_string());
            } else {
                review.answered.push((question.trim().to_string(), answer == "y" || answer == "yes"));
                review.after.clear();
            }
            continue;
        }
        if body.is_empty() || body == "Review the requested project access." {
            continue;
        }
        if body == "Why approval is needed:" {
            skip_reason = true; // the panel's header already carries coop's reason
            continue;
        }
        if std::mem::take(&mut skip_reason) {
            continue;
        }
        if !review.answered.is_empty() {
            review.after.push(body.to_string());
            continue;
        }
        let indent = line.len() - line.trim_start().len();
        let name = body.split(" (").next().unwrap_or(body);
        if indent == 0 && name.chars().any(|c| c.is_ascii_uppercase()) && name.chars().all(|c| c.is_ascii_uppercase() || c == ' ') {
            let legend = body.strip_prefix(name).unwrap_or("").trim().trim_matches(|c| c == '(' || c == ')').to_string();
            review.parts.push(Part { title: sentence(name), legend, rows: Vec::new() });
            continue;
        }
        let (mark, text, at) = match (body.strip_prefix("+ "), body.strip_prefix("- ")) {
            (Some(rest), _) => ('+', rest, indent),
            (_, Some(rest)) => ('-', rest, indent),
            // A row with no marker sits two columns further in than a marked one.
            _ => (' ', body, indent.saturating_sub(2)),
        };
        if review.parts.is_empty() {
            review.parts.push(Part::default());
        }
        if let Some(part) = review.parts.last_mut() {
            part.rows.push(Row { mark, depth: at.saturating_sub(2) / 2, text: text.to_string() });
        }
    }
    review
}

/// `--approve-probe <dir> <y|n|close>`: runs one session with no window and prints what the panel
/// would read. For checking the pseudo-terminal against a real coop in a scratch project.
pub fn probe(dir: &str, answer: &str) -> i32 {
    let yes = answer == "y";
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
    if !wait(&|r| r.question.is_some() || r.done.is_some()) {
        println!("no question within 30 s");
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
        println!("after: {:?}", r.after);
        println!("done: {:?}", r.done);
    };
    show(&session.review());
    if answer == "close" {
        session.cancel(); // what closing the panel does
    }
    while answer != "close" && session.review().question.is_some() {
        let before = session.review().answered.len();
        session.answer(yes);
        wait(&|r| r.answered.len() > before && (r.question.is_some() || r.done.is_some()));
    }
    wait(&|r| r.done.is_some());
    println!("---");
    show(&session.review());
    if session.done() == Some(true) { 0 } else { 1 }
}
