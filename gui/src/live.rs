//! The real machine. Everything here comes from running `coop` (and `git` and
//! the selected container engine) and reading what they print.
//! Project status comes from coop's watchers. Slower sources refresh separately.

use std::collections::{BTreeMap, HashMap, HashSet, VecDeque};
use std::io::{BufRead, BufReader};
use std::path::{Path, PathBuf};
use std::process::{Child, Command, Stdio};
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use serde_json::Value;

use crate::model::*;

/// How many projects get a git reader of their own, which runs git now and then. coop lists every
/// folder it ever ran in, so the rest are listed with their coop status only, and the one a person
/// opens gets a reader while it is open.
const MAX_PROJECTS: usize = 40;

const STATUS: &str = "__desktop-status";

// ---- running commands ----

/// Finds a program the way a shell would, plus the places a window started
/// from the Dock does not have on its PATH.
pub fn find(program: &str) -> PathBuf {
    // The app ships its own coop and history reader beside its binary. They are the ones it
    // runs, whatever coop is on the PATH, so the window and its coop are always one version.
    if matches!(program, "coop" | "coop-network-history")
        && let Some(own) = bundled(program)
    {
        return own;
    }
    let home = std::env::var("HOME").unwrap_or_default();
    let mut dirs: Vec<PathBuf> =
        std::env::var("PATH").unwrap_or_default().split(':').filter(|d| !d.is_empty()).map(PathBuf::from).collect();
    dirs.extend(extra_dirs(&home).into_iter().map(PathBuf::from));
    dirs.push("/usr/bin".into());
    dirs.into_iter().map(|d| d.join(program)).find(|p| p.is_file()).unwrap_or_else(|| PathBuf::from(program))
}

/// The folder of the app's own programs, when it runs from an app bundle.
pub fn bundle_dir() -> Option<PathBuf> {
    let exe = std::env::current_exe().ok()?;
    let dir = exe.parent()?;
    (dir.ends_with("Contents/MacOS") && dir.parent()?.parent()?.extension()? == "app").then(|| dir.to_path_buf())
}

/// A program the app ships, by its place beside the app's binary. A released app always has it:
/// there the path is returned even when the file is gone, so a damaged app fails and says so
/// (`damaged`) and never runs a same-named program from somewhere else. The app `gui/run` builds
/// for development has no coop of its own and uses the one on the PATH.
fn bundled(program: &str) -> Option<PathBuf> {
    let own = bundle_dir()?.join(program);
    (own.is_file() || RELEASE).then_some(own)
}

/// A build made for release, which has no screenshot mode.
pub const RELEASE: bool = !cfg!(feature = "shots");

/// What is missing from a released app, in words for a notice, or `None` when it is whole.
pub fn damaged() -> Option<String> {
    if !RELEASE {
        return None;
    }
    let dir = bundle_dir()?;
    let missing: Vec<&str> = ["coop", "coop-network-history"].into_iter().filter(|p| !dir.join(p).is_file()).collect();
    (!missing.is_empty())
        .then(|| format!("This copy of the app is missing {}. Download the app again and replace this copy.", missing.join(" and ")))
}

/// Where Homebrew, OrbStack, Docker Desktop and coop install programs. A window opened from the
/// Dock inherits none of them.
fn extra_dirs(home: &str) -> Vec<String> {
    vec![
        format!("{home}/.local/bin"),
        "/opt/homebrew/bin".into(),
        "/usr/local/bin".into(),
        format!("{home}/.orbstack/bin"),
        format!("{home}/.docker/bin"),
        "/Applications/Docker.app/Contents/Resources/bin".into(),
    ]
}

/// The PATH given to every command: the app's own programs first, then the inherited one, then
/// the places Homebrew, OrbStack, Docker Desktop and coop install to. coop itself needs to find
/// docker and git, and a command typed in a terminal the app opens gets the app's coop.
pub fn child_path() -> String {
    let home = std::env::var("HOME").unwrap_or_default();
    let mut path = std::env::var("PATH").unwrap_or_default();
    if let Some(own) = bundle_dir().filter(|d| d.join("coop").is_file()) {
        path = format!("{}:{path}", own.display());
    }
    for extra in extra_dirs(&home) {
        if !path.split(':').any(|p| p == extra) {
            path = format!("{path}:{extra}");
        }
    }
    path
}

// Keep the stdout buffer for ordinary UTF-8, including large Git logs.
pub(crate) fn output_text(bytes: Vec<u8>) -> String {
    String::from_utf8(bytes).unwrap_or_else(|e| String::from_utf8_lossy(e.as_bytes()).into_owned())
}

/// The lines a command prints, as they come. A byte that is not UTF-8, such as one in a package
/// installer's output, is replaced: ending there would close the pipe, and the command dies of its
/// next line.
pub(crate) fn printed_lines(pipe: impl std::io::Read) -> impl Iterator<Item = String> {
    BufReader::new(pipe).split(b'\n').map_while(Result::ok).map(output_text)
}

/// How long a status read or a container listing may take, and any other background read, which
/// can wait on a provider or go through years of records. Each reader is one loop: a command that
/// never ended (a container runtime that hung as the Mac woke) stopped its page's updates until
/// the app was opened again, with nothing on the page to say so.
const SHORT_READ: Duration = Duration::from_secs(if cfg!(test) { 3 } else { 30 });
const LONG_READ: Duration = Duration::from_secs(180);

/// The longest a command a person started may take, by what it does: a quick change of the queue
/// or of a form; one that reads a whole fork or its files, or asks a server; and one that merges,
/// removes or builds. A command stopped too early is worse than one waited for too long.
fn press_limit(args: &[impl AsRef<str>]) -> Duration {
    let word = |at: usize| args.get(at).map_or("", |a| a.as_ref());
    let minutes = match (word(0), word(1)) {
        ("fork", "review") | ("approve" | "init", _) | ("__desktop-skills" | "__desktop-saved-changes" | "__desktop-approval-files", _) => 10,
        ("tasks" | "backlog" | "presets" | "models" | "status", _) => 3,
        (command, _) if command.starts_with("__desktop-") => 3,
        _ => 60,
    };
    Duration::from_secs(minutes * if cfg!(test) { 2 } else { 60 })
}

/// The exit status of a command `pressed` stopped, as `timeout` gives it.
pub(crate) const TIMED_OUT: i32 = 124;

/// Runs a coop command a person started, `args` being its own arguments, with `input` on its
/// standard input. Blocking. One that never ends is stopped at `press_limit`, and then fails like
/// any other: the reason is on its stderr and, for the forms, in the JSON it would have printed.
/// The command gets a session of its own, so it has no terminal and its children stop with it.
pub(crate) fn pressed(cmd: Command, args: &[impl AsRef<str>], input: Option<&[u8]>) -> std::io::Result<std::process::Output> {
    let out = pressed_within(own_session(cmd), input, press_limit(args), "co:op", true)?;
    Ok(if out.status.code() == Some(TIMED_OUT) {
        std::process::Output { stdout: serde_json::json!({ "error": output_text(out.stderr.clone()) }).to_string().into_bytes(), ..out }
    } else {
        out
    })
}

/// How long a git command a person started may take: one that moves data or files, such as a push
/// of a large branch, and one that works on what is already here.
const LONG_GIT: Duration = Duration::from_secs(if cfg!(test) { 10 } else { 60 * 60 });
pub(crate) const LOCAL_GIT: Duration = Duration::from_secs(if cfg!(test) { 20 } else { 10 * 60 });

/// Runs a git command a person started, as `pressed` runs coop: one that never ends is stopped
/// with what it started, such as ssh, and fails with the reason on its stderr.
pub(crate) fn pressed_git(cmd: Command) -> std::io::Result<std::process::Output> {
    pressed_within(own_session(cmd), None, LONG_GIT, "Git", true)
}

/// One step of a commit, a discard or an undo, stopped after `LOCAL_GIT`. It stays in the app's
/// session, where a signing program may ask for a passphrase.
pub(crate) fn local_git(cmd: Command, input: Option<&[u8]>) -> std::io::Result<std::process::Output> {
    pressed_within(cmd, input, LOCAL_GIT, "Git", false)
}

fn own_session(mut cmd: Command) -> Command {
    use std::os::unix::process::CommandExt;
    // SAFETY: only setsid runs between fork and exec, and it is async-signal-safe.
    unsafe {
        cmd.pre_exec(|| {
            libc::setsid();
            Ok(())
        });
    }
    cmd
}

/// `group` says the command leads a session of its own, so what it started is stopped with it.
fn pressed_within(mut cmd: Command, input: Option<&[u8]>, limit: Duration, name: &str, group: bool) -> std::io::Result<std::process::Output> {
    use std::io::{Read, Write};
    use std::os::unix::process::ExitStatusExt;
    cmd.env("PATH", child_path())
        .env("NO_COLOR", "1")
        .stdin(if input.is_some() { Stdio::piped() } else { Stdio::null() })
        .stdout(Stdio::piped())
        .stderr(Stdio::piped());
    let mut child = cmd.spawn()?;
    let started = Instant::now();
    // Each pipe on a thread of its own: a full one would stop the command. They are not joined,
    // since a process the command left behind can hold a pipe open.
    fn read_all(mut pipe: impl Read + Send + 'static) -> std::sync::mpsc::Receiver<Vec<u8>> {
        let (send, recv) = std::sync::mpsc::channel();
        std::thread::spawn(move || {
            let mut all = Vec::new();
            let _ = pipe.read_to_end(&mut all);
            let _ = send.send(all);
        });
        recv
    }
    let stdout = read_all(child.stdout.take().expect("piped stdout"));
    let stderr = read_all(child.stderr.take().expect("piped stderr"));
    let pipe = child.stdin.take();
    std::thread::scope(|scope| {
        let wrote = scope.spawn(move || match (pipe, input) {
            (Some(mut pipe), Some(input)) => pipe.write_all(input).is_ok(),
            _ => true,
        });
        let left = || limit.saturating_sub(started.elapsed());
        if let (Ok(stdout), Ok(stderr)) = (stdout.recv_timeout(left()), stderr.recv_timeout(left())) {
            loop {
                if let Some(status) = child.try_wait()? {
                    // A form the command did not take whole was not saved as typed.
                    let whole = wrote.join().unwrap_or(false);
                    let status = if whole || !status.success() { status } else { std::process::ExitStatus::from_raw(1 << 8) };
                    return Ok(std::process::Output { status, stdout, stderr });
                }
                if left().is_zero() {
                    break;
                }
                std::thread::sleep(Duration::from_millis(1));
            }
        }
        // Asked first, so coop removes what it made for this, and git its lock files.
        let pid = child.id() as libc::pid_t;
        let target = if group { -pid } else { pid };
        // SAFETY: kill only sends a signal, to a child not waited for yet or the group it leads.
        unsafe { libc::kill(target, libc::SIGTERM) };
        let asked = Instant::now();
        while asked.elapsed() < Duration::from_secs(3) && matches!(child.try_wait(), Ok(None)) {
            std::thread::sleep(Duration::from_millis(20));
        }
        if group || matches!(child.try_wait(), Ok(None)) {
            // SAFETY: as above. A group outlives its leader while a child of it runs.
            unsafe { libc::kill(target, libc::SIGKILL) };
        }
        let _ = child.wait();
        let why = format!("{name} did not finish in {} minutes, so the app stopped it. Check the current state, then try again.", limit.as_secs().div_ceil(60));
        Ok(std::process::Output {
            status: std::process::ExitStatus::from_raw(TIMED_OUT << 8),
            stdout: Vec::new(),
            stderr: why.into_bytes(),
        })
    })
}

fn run(program: &Path, args: &[&str], cwd: Option<&str>) -> Option<String> {
    run_within(program, args, cwd, if args.first() == Some(&STATUS) { SHORT_READ } else { LONG_READ })
}

fn run_within(program: &Path, args: &[&str], cwd: Option<&str>, limit: Duration) -> Option<String> {
    let mut cmd = Command::new(program);
    cmd.args(args).stdin(Stdio::null()).stderr(Stdio::null()).env("NO_COLOR", "1").env("PATH", child_path());
    if let Some(dir) = cwd {
        cmd.current_dir(dir);
    }
    let out = crate::git::output_within(cmd, limit).ok()?;
    // Usage still prints the per-account errors when no quota could be read.
    let usage_error = args == ["usage", "--json"] && out.status.code() == Some(1);
    (out.status.success() || usage_error).then(|| output_text(out.stdout))
}

/// The line added to a pull's output when its rebase stopped and was undone.
pub const REBASE_UNDONE: &str = "The rebase stopped and was undone";

/// A person's uncommitted changes that no longer applied after an update: the commit git kept
/// them as, and the files that now hold conflict marks.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct Overlap {
    pub kept: String,
    pub files: Vec<String>,
}

/// Runs `git pull --rebase --autostash` in a checkout: uncommitted changes are set aside for the
/// rebase and put back after it, or when it is undone. When they no longer apply on top of the
/// new commits the update still stands, and what overlaps is returned.
pub fn pull_rebase(dir: &str) -> Result<Option<Overlap>, (String, String)> {
    let all = remote_git_within(dir, &["pull", "--rebase", "--autostash"], REMOTE_LIMIT)?;
    refresh_worktree(dir);
    // The update worked, and Git refuses one in a checkout that already holds unmerged files. So
    // files unmerged now are the changes it set aside and could not put back.
    Ok(crate::model::autostash_commit(&all).and_then(|kept| {
        let files = crate::git::read(dir, &["diff", "--name-only", "--diff-filter=U", "-z"]).unwrap_or_default();
        let files: Vec<String> = files.split('\0').filter(|f| !f.is_empty()).map(str::to_string).collect();
        (!files.is_empty()).then_some(Overlap { kept, files })
    }))
}

/// The push menu's Fetch, or its Pull, which only fast-forwards: what the toast says when it
/// worked, else the toast's one line and all that git printed.
pub fn fetch_or_pull(dir: &str, project: &str, pull: bool) -> Result<String, (String, String)> {
    let (args, verb, done): (&[&str], _, _) =
        if pull { (&["pull", "--ff-only", "--no-rebase"], "get the latest for", "Got the latest.") } else { (&["fetch"], "check the remote for", "Checked the remote.") };
    remote_git(dir, args)
        .map(|()| done.to_string())
        .map_err(|(why, all)| (format!("Could not {verb} {project}: {}.", why.trim_end_matches('.')), all))
}

/// Whether another file now stands where this process's program was when it started.
pub fn replaced_on_disk() -> bool {
    use std::os::unix::fs::MetadataExt;
    static STARTED: std::sync::OnceLock<Option<(PathBuf, u64, u64)>> = std::sync::OnceLock::new();
    let file = |path: &Path| std::fs::metadata(path).map(|m| (m.dev(), m.ino())).ok();
    let started = STARTED.get_or_init(|| {
        let path = std::env::current_exe().ok()?;
        let (dev, ino) = file(&path)?;
        Some((path, dev, ino))
    });
    started.as_ref().is_some_and(|(path, dev, ino)| file(path) != Some((*dev, *ino)))
}

/// How far each running update's rebase is, by checkout: the commit it replays and how many.
static PULL_PROGRESS: Mutex<BTreeMap<String, (usize, usize)>> = Mutex::new(BTreeMap::new());

/// The rebase step of the update running in `dir`, once git reported one.
pub fn pull_progress(dir: &str) -> Option<(usize, usize)> {
    PULL_PROGRESS.lock().unwrap_or_else(|e| e.into_inner()).get(dir).copied()
}

/// The newest "Rebasing (n/m)" in what git printed.
fn rebase_step(text: &str) -> Option<(usize, usize)> {
    let (at, of) = text.rsplit("Rebasing (").next().filter(|_| text.contains("Rebasing ("))?.split_once(')')?.0.split_once('/')?;
    Some((at.parse().ok()?, of.parse().ok()?))
}

/// How long a fetch or pull may stay silent before it is stopped, whatever it waits for.
const REMOTE_LIMIT: Duration = Duration::from_secs(300);
/// How long one may run in all, however much it prints: a server that keeps talking cannot hold
/// a branch's buttons for ever.
const REMOTE_TOTAL: Duration = Duration::from_secs(3600);
/// How much of what git printed is kept: the end, where the reason for a failure is.
const REMOTE_KEPT: usize = 1 << 20;

/// The remote addresses a checkout's Git config names, as one digest: every remote's url and
/// pushurl and every url rewrite. A box can write the repository's config, so the address a
/// fetch would contact is whatever an agent left there.
fn remotes_digest(dir: &str) -> Option<String> {
    use sha2::{Digest, Sha256};
    let listed = crate::git::read(dir, &["config", "--get-regexp", r"^(remote\..*\.(url|pushurl)|url\..*\.(insteadof|pushinsteadof))$"])?;
    let mut lines: Vec<&str> = listed.lines().collect();
    lines.sort_unstable();
    Some(Sha256::digest(lines.join("\n").as_bytes()).iter().map(|b| format!("{b:02x}")).collect())
}

fn fetched_file() -> PathBuf {
    // A test's scratch checkouts are not this Mac's projects.
    #[cfg(test)]
    return std::env::temp_dir().join(format!("coop-gui-test-{}", std::process::id())).join("fetched-remotes.json");
    #[cfg(not(test))]
    state_dir().join("fetched-remotes.json")
}

/// The remote addresses of each checkout that a fetch or an update a person pressed has reached.
fn fetched_remotes() -> BTreeMap<String, String> {
    std::fs::read(fetched_file()).ok().and_then(|data| serde_json::from_slice(&data).ok()).unwrap_or_default()
}

/// Records that a person's own fetch or update reached the addresses `dir` named when it began.
fn remember_remotes(dir: &str, digest: Option<String>) {
    let Some(digest) = digest else { return };
    // Two checkouts are fetched at once. One writer at a time reads the file and puts a whole
    // new one in its place, so neither loses the other's entry and no reader sees half a file:
    // a lost entry stops the app's own fetch of that checkout until the next press.
    static WRITING: Mutex<()> = Mutex::new(());
    let _one = WRITING.lock().unwrap_or_else(|e| e.into_inner());
    let mut known = fetched_remotes();
    if known.get(dir) == Some(&digest) {
        return;
    }
    known.insert(dir.to_string(), digest);
    let file = fetched_file();
    if let (Some(folder), Ok(data)) = (file.parent(), serde_json::to_vec(&known)) {
        let _ = std::fs::create_dir_all(folder);
        let fresh = file.with_extension(format!("json.{}", std::process::id()));
        if std::fs::write(&fresh, data).is_ok() && std::fs::rename(&fresh, &file).is_err() {
            let _ = std::fs::remove_file(&fresh);
        }
    }
}

/// The fetch the app starts on its own. It runs only when the checkout's remote addresses are
/// the ones a fetch or an update the person pressed has reached before: an address an agent
/// wrote since then is contacted only after a press.
pub fn fetch_unasked(dir: &str, project: &str) {
    let now = remotes_digest(dir);
    if now.is_some() && fetched_remotes().get(dir) == now.as_ref() {
        let _ = fetch_or_pull(dir, project, false);
    }
}

/// One remote command at a time in a checkout: the app's own fetch and a pressed update would
/// fail on each other's locks.
static REMOTE_RUNS: Mutex<BTreeMap<String, Arc<Mutex<()>>>> = Mutex::new(BTreeMap::new());

/// Runs a git command that talks to the remote in a checkout. A failure gives git's reason in
/// one line, and all that git printed. Nothing here can answer a question, so git and ssh may
/// not ask one: they would wait for ever.
fn remote_git(dir: &str, args: &[&str]) -> Result<(), (String, String)> {
    remote_git_within(dir, args, REMOTE_LIMIT).map(|_| refresh_worktree(dir))
}

fn remote_git_within(dir: &str, args: &[&str], limit: Duration) -> Result<String, (String, String)> {
    use std::io::Read;
    use std::os::unix::process::CommandExt;
    // A repository and its worktrees share their remote branches, so they share the turn.
    let shared = crate::git::read(dir, &["rev-parse", "--path-format=absolute", "--git-common-dir"]).map_or(dir.to_string(), |d| d.trim().to_string());
    let turn = REMOTE_RUNS.lock().unwrap_or_else(|e| e.into_inner()).entry(shared).or_default().clone();
    let _turn = turn.lock().unwrap_or_else(|e| e.into_inner());
    let reached = remotes_digest(dir);
    let started = Instant::now();
    // The person's own settings apply, the repository's programs do not: see git.rs.
    // An https transfer that stalls gives up.
    let args = [&["-c", "http.lowSpeedLimit=1000", "-c", "http.lowSpeedTime=30"][..], args].concat();
    let mut run = crate::git::op(dir, &args).map_err(|err| (format!("could not run git: {err}"), String::new()))?;
    // ssh that stalls gives up, and never asks. A command the person set for ssh is theirs, so
    // it is left alone; the time limit still holds.
    let own_ssh = ["GIT_SSH_COMMAND", "GIT_SSH"].iter().any(|k| std::env::var_os(k).is_some_and(|v| !v.is_empty()))
        || run.config("core.sshCommand").is_some();
    let command = &mut run.command;
    command
        // git's messages are read for the reason, so they are in English.
        .env("LC_ALL", "C")
        .env("GIT_TERMINAL_PROMPT", "0")
        // An empty GIT_ASKPASS stops git from running any password program, core.askPass too.
        .env("GIT_ASKPASS", "")
        .env_remove("SSH_ASKPASS")
        .env("SSH_ASKPASS_REQUIRE", "never")
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped());
    if !own_ssh {
        let ssh = "ssh -o ConnectTimeout=20 -o ServerAliveInterval=15 -o ServerAliveCountMax=4 -o BatchMode=yes";
        command.env("GIT_SSH_COMMAND", ssh);
    }
    // SAFETY: only setsid runs between fork and exec, and it is async-signal-safe. A session of
    // its own has no terminal, so ssh fails at once instead of asking for a passphrase on the
    // terminal the window was started from, and the time limit stops git and ssh together.
    unsafe {
        command.pre_exec(|| {
            libc::setsid();
            Ok(())
        });
    }
    let mut child = command.spawn().map_err(|err| (format!("could not run git: {err}"), String::new()))?;
    // What git prints is read as it comes: each piece moves the time limit on, so the limit is on
    // silence and a long rebase that keeps reporting is not stopped, and the newest
    // "Rebasing (n/m)" is kept for the button that started it.
    let heard = Arc::new(Mutex::new(Instant::now()));
    let read = |mut pipe: Option<Box<dyn Read + Send>>| {
        let (heard, dir) = (heard.clone(), dir.to_string());
        std::thread::spawn(move || {
            let mut text = Vec::new();
            let mut piece = [0u8; 4096];
            while let Some(n) = pipe.as_mut().and_then(|p| p.read(&mut piece).ok()).filter(|n| *n > 0) {
                text.extend_from_slice(&piece[..n]);
                if text.len() > 2 * REMOTE_KEPT {
                    text.drain(..text.len() - REMOTE_KEPT);
                }
                *heard.lock().unwrap_or_else(|e| e.into_inner()) = Instant::now();
                let tail = String::from_utf8_lossy(&text[text.len().saturating_sub(200)..]).into_owned();
                if let Some(step) = rebase_step(&tail) {
                    PULL_PROGRESS.lock().unwrap_or_else(|e| e.into_inner()).insert(dir.clone(), step);
                }
            }
            String::from_utf8_lossy(&text).into_owned()
        })
    };
    let out = read(child.stdout.take().map(|p| Box::new(p) as Box<dyn Read + Send>));
    let err = read(child.stderr.take().map(|p| Box::new(p) as Box<dyn Read + Send>));
    let status = loop {
        match child.try_wait() {
            Ok(Some(status)) => break Some(status),
            Ok(None) if heard.lock().unwrap_or_else(|e| e.into_inner()).elapsed() < limit && started.elapsed() < REMOTE_TOTAL => {
                std::thread::sleep(Duration::from_millis(100))
            }
            _ => {
                // git leads a session of its own: stop it and the ssh it started.
                // SAFETY: kill only sends a signal to that process group.
                unsafe { libc::kill(-(child.id() as i32), libc::SIGKILL) };
                let _ = child.wait();
                break None;
            }
        }
    };
    let mut all = format!("{}\n{}", out.join().unwrap_or_default(), err.join().unwrap_or_default());
    PULL_PROGRESS.lock().unwrap_or_else(|e| e.into_inner()).remove(dir);
    // A rebase that stopped on a conflict is undone, so the checkout is never left halfway: the
    // branch's row on Review then offers the project's agent to resolve it.
    if let Some(undone) = run.undo() {
        use crate::git::Undone;
        let how = match undone {
            Undone::Whole => "The rebase stopped and was undone: the branch and the files are as they were.",
            Undone::Unstaged => "The rebase stopped and was undone: the branch and the files are as they were. Changes you had staged may be unstaged.",
            Undone::Stashed => "The rebase stopped and was undone. Your uncommitted changes did not go back on. They are the newest entry in git stash list.",
            Undone::Unfinished => "The rebase stopped and Git could not undo it. Run git status in the checkout to see where it stands.",
        };
        all.push_str(&format!("\n{how}\n"));
    }
    let why = match status {
        Some(status) if status.success() => {
            remember_remotes(dir, reached);
            return Ok(all);
        }
        Some(_) => git_failure(&all),
        None => format!("git did not finish in {} seconds and was stopped", limit.as_secs()),
    };
    // A setting the person may have put in the repository on purpose is named, so they can move it.
    let dropped = run.dropped();
    // A local path or a remote helper was refused: the git message names only the transport.
    let why = if all.contains("transport '") && all.contains("' not allowed") {
        format!("{}. {}", why.trim_end_matches('.'), crate::git::LOCAL_REMOTE)
    } else {
        why
    };
    let why = match dropped {
        [] => why,
        keys => {
            let it = if keys.len() == 1 { "it" } else { "them" };
            let why = why.trim_end_matches('.');
            format!("{why}. co:op does not use {} from this repository's settings. Set {it} in your global Git config.", keys.join(", "))
        }
    };
    Err((why, all))
}

/// The folder a clone made, as it was when it was made: removed after a failed or stopped clone
/// only while it is still that folder, never a link or another folder put there meanwhile.
#[derive(Clone, Copy, Debug, PartialEq)]
pub struct Made {
    dev: u64,
    ino: u64,
}

impl Made {
    /// Makes `path`, an empty folder that was not there.
    pub fn folder(path: &Path) -> std::io::Result<Made> {
        use std::os::unix::fs::MetadataExt;
        std::fs::create_dir(path)?;
        let m = std::fs::symlink_metadata(path)?;
        Ok(Made { dev: m.dev(), ino: m.ino() })
    }

    /// Removes the folder with what the clone put in it, if it is still the one made.
    pub fn remove(self, path: &Path) {
        use std::os::unix::fs::MetadataExt;
        if std::fs::symlink_metadata(path).is_ok_and(|m| m.is_dir() && m.dev() == self.dev && m.ino() == self.ino) {
            let _ = std::fs::remove_dir_all(path);
        }
    }
}

/// Why a clone did not finish, in plain words: a title and what to do. `access` is set when the
/// server turned the request down or this Mac could not sign in, which Retry or another address solves.
#[derive(Clone, Debug, PartialEq)]
pub struct CloneFailure {
    pub title: &'static str,
    pub why: String,
    pub access: bool,
}

/// What a failed clone printed, read as one of the causes a person can act on. Git's own last line
/// follows a cause this does not know, after a plain sentence.
pub fn clone_failure(all: &str) -> CloneFailure {
    let has = |words: &[&str]| words.iter().any(|w| all.contains(w));
    let fail = |title, why: &str, access| CloneFailure { title, why: why.to_string(), access };
    if has(&["Could not resolve host", "Could not resolve hostname", "Network is unreachable", "Connection timed out", "Operation timed out", "Connection refused", "Failed to connect"]) {
        return fail("The server could not be reached", "Check this Mac’s network and the address, then try again.", false);
    }
    if has(&["Host key verification failed", "No RSA host key is known", "REMOTE HOST IDENTIFICATION HAS CHANGED"]) {
        return fail(
            "This Mac does not trust the server’s key",
            "This Mac has not connected to this server over ssh before, or its key changed. Use the https address instead.",
            true,
        );
    }
    if has(&["not found", "Authentication failed", "Permission denied", "could not read Username", "terminal prompts disabled", "access denied", "Access denied", "returned error: 40"]) {
        return fail(
            "The repository was not found, or this Mac has no access to it",
            "Check the address. A private repository needs this Mac to be signed in to the server: Git uses the sign-in this Mac already has.",
            true,
        );
    }
    if has(&["already exists and is not an empty directory"]) {
        return fail("The folder already exists", "Choose another name.", false);
    }
    if has(&["No space left on device"]) {
        return fail("The disk is full", "Free some space, then try again.", false);
    }
    let said = git_failure(all);
    CloneFailure { title: "The repository was not copied", why: format!("Git stopped before the copy was complete. It said: {said}"), access: false }
}

/// Clones `url` into `into`, an empty folder `made` by the app, and waits. `progress` holds git's
/// latest progress line; `stop` set ends git and the ssh it started. A clone that fails or stops
/// leaves nothing: the folder it made is removed. Nothing can answer a question here, so git and
/// ssh may not ask one.
pub fn clone_repo(url: &str, into: &Path, made: Made, progress: &Mutex<String>, stop: &AtomicBool) -> Result<(), CloneFailure> {
    use std::io::Read;
    use std::os::unix::process::CommandExt;
    let failed = |failure: CloneFailure| {
        made.remove(into);
        Err(failure)
    };
    let mut command = match crate::git::clone(url, into) {
        Ok(command) => command,
        Err(err) => return failed(CloneFailure { title: "The repository was not copied", why: format!("{err}."), access: false }),
    };
    let own_ssh = ["GIT_SSH_COMMAND", "GIT_SSH"].iter().any(|k| std::env::var_os(k).is_some_and(|v| !v.is_empty()))
        || crate::git::global("core.sshCommand").is_some();
    command
        .env("LC_ALL", "C")
        .env("GIT_TERMINAL_PROMPT", "0")
        .env("GIT_ASKPASS", "")
        .env_remove("SSH_ASKPASS")
        .env("SSH_ASKPASS_REQUIRE", "never")
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::piped());
    if !own_ssh {
        command.env("GIT_SSH_COMMAND", "ssh -o ConnectTimeout=20 -o ServerAliveInterval=15 -o ServerAliveCountMax=4 -o BatchMode=yes");
    }
    // SAFETY: only setsid runs between fork and exec, and it is async-signal-safe. A session of its
    // own has no terminal to ask on, and Stop ends git and ssh together.
    unsafe {
        command.pre_exec(|| {
            libc::setsid();
            Ok(())
        });
    }
    let mut child = match command.spawn() {
        Ok(child) => child,
        Err(err) => return failed(CloneFailure { title: "Git could not start", why: format!("{err}."), access: false }),
    };
    // git rewrites its progress line with a carriage return; each piece is the newest.
    let all = Arc::new(Mutex::new(String::new()));
    let reader = child.stderr.take().map(|mut pipe| {
        let all = all.clone();
        std::thread::spawn(move || {
            let mut buf = [0u8; 4096];
            while let Ok(n) = pipe.read(&mut buf) {
                if n == 0 {
                    break;
                }
                all.lock().unwrap_or_else(|e| e.into_inner()).push_str(&String::from_utf8_lossy(&buf[..n]));
            }
        })
    });
    let status = loop {
        if let Some(line) = all.lock().unwrap_or_else(|e| e.into_inner()).rsplit(['\r', '\n']).map(str::trim).find(|l| !l.is_empty()) {
            *progress.lock().unwrap_or_else(|e| e.into_inner()) = line.to_string();
        }
        match child.try_wait() {
            Ok(Some(status)) => break Some(status),
            Ok(None) if !stop.load(Ordering::Relaxed) => std::thread::sleep(Duration::from_millis(150)),
            _ => {
                // SAFETY: kill only sends a signal to the process group git leads.
                unsafe { libc::kill(-(child.id() as i32), libc::SIGKILL) };
                let _ = child.wait();
                break None;
            }
        }
    };
    if let Some(reader) = reader {
        let _ = reader.join();
    }
    let all = all.lock().unwrap_or_else(|e| e.into_inner()).replace('\r', "\n");
    match status {
        Some(status) if status.success() => Ok(()),
        Some(_) => failed(clone_failure(&all)),
        None => failed(CloneFailure { title: "You stopped the copy", why: "The partly cloned folder was removed.".into(), access: false }),
    }
}

pub(crate) fn text(v: &Value, key: &str) -> String {
    v.get(key).and_then(Value::as_str).unwrap_or("").to_string()
}

/// coop prints its counters as strings, so both forms are read.
fn number(v: &Value, key: &str) -> u64 {
    match v.get(key) {
        Some(Value::String(s)) => s.parse().unwrap_or(0),
        Some(Value::Number(n)) => n.as_u64().unwrap_or(0),
        _ => 0,
    }
}

pub(crate) fn flag(v: &Value, key: &str) -> bool {
    v.get(key).and_then(Value::as_bool).unwrap_or(false)
}

pub(crate) fn list<'a>(v: &'a Value, key: &str) -> &'a [Value] {
    v.get(key).and_then(Value::as_array).map(Vec::as_slice).unwrap_or(&[])
}

// ---- what the threads gather ----

#[derive(Clone)]
struct Commit {
    sha: String,
    at: SystemTime,
    subject: String,
    task: String,
    /// The other tasks it names, after the first.
    also: Vec<String>,
    files: u32,
    added: u32,
    removed: u32,
    authored: SystemTime,
    author: String,
    coauthors: Vec<String>,
    top: Vec<FileChange>,
    release: Option<Release>,
    landed: Option<Landed>,
    /// The fork it was written in: the one that holds it, or for a commit on main, the one its change came from.
    fork: Option<String>,
}

/// A box running now, as `coop status --json` lists it, with who works in it.
#[derive(Clone)]
struct Running {
    id: String,
    containers: Vec<String>,
    kind: String,
    fork: String,
    task: String,
    started: SystemTime,
    agent: String,
    target: String,
    stage: String,
    tokens: Option<u64>,
    cost: Option<f32>,
    roles: Vec<Peer>,
    /// What ties the boxes one editor session started together, and the name the session
    /// was given (`coop acp --label`). A dev server also supplies a label.
    session: String,
    label: String,
    /// A box an editor keeps ready for an agent nobody is talking to yet.
    warm: bool,
    /// The host addresses the run's containers publish, each with the box port it leads to.
    published: Vec<(String, u16)>,
}

struct ProjectPart {
    project: Project,
    /// The boxes running in it, from coop status.
    running: Vec<Running>,
    unsigned: bool,
    commits: Vec<Commit>,
    /// Task commits in its forks that neither main nor the checkout's branch has.
    unlanded: Vec<Commit>,
    history_stale: bool,
    /// The newest commits of the checkout's history, task commits or not, as far back as the
    /// Review list has asked for. Read from `log_head`.
    log: Vec<Commit>,
    log_head: String,
    /// The history goes back further than `log`.
    log_more: bool,
}

struct Conn {
    failed: bool,
    host: String,
    port: u16,
    proto: String,
    attributed: bool,
    sent: u64,
    recv: u64,
    at: Option<SystemTime>,
}

// Match the map's destination identity, including port and attribution.
type Endpoint = (String, u16, bool);

impl Conn {
    fn outcome(&self) -> String {
        if self.failed { "Could not connect to the site".into() } else { String::new() }
    }

    fn endpoint(&self) -> Endpoint {
        (self.host.clone(), self.port, self.attributed)
    }
}

#[derive(Default)]
struct Record {
    id: String,
    project: String,
    session: String,
    started: Option<SystemTime>,
    live: bool,
    mode: String,
    conns: Vec<Conn>,
    refusals: Refusals,
    sent: u64,
    recv: u64,
    totals: NetTotals,
    /// Bytes per host at the previous update, to turn totals into rates.
    prev: HashMap<Endpoint, u64>,
    prev_at: Option<Instant>,
    /// Observed rates for the map and connection sparklines.
    host_hist: HashMap<Endpoint, Series>,
    rate: (f32, f32),
    /// Byte totals at the last few one-second samples, and the chart lines made from them.
    window: VecDeque<(Instant, u64, u64)>,
    rx: Series,
    tx: Series,
}

#[derive(Default)]
struct Parts {
    runtime_cli: String,
    runtime_issue: Option<RuntimeIssue>,
    boxes_loaded: bool,
    inventory_at: Option<Instant>,
    runtime_switched: bool,
    /// Which box each network record belongs to: the record's id to the id `coop status` gives
    /// the box, both read from the labels coop puts on the box's container.
    net_box: HashMap<String, String>,
    version: String,
    fixed_paths: Vec<String>,
    /// The projects coop lists: every one it was run in on this Mac.
    known_paths: Vec<String>,
    projects: Vec<ProjectPart>,
    provider_rules: Vec<Rule>,
    provider_checked: Option<Instant>,
    providers: Vec<Provider>,
    total: Option<String>,
    total_why: String,
    usage_loaded: bool,
    runs: Arc<NetRuns>,
    records: HashMap<String, Record>,
    focus: Vec<String>,
    /// The runs of the last day, from coop's saved records.
    day: Arc<Vec<DayRun>>,
    /// The throughput samples saved before the app last quit.
    kept_traffic: Arc<Vec<KeptTraffic>>,
    // Keep a failed first read visible across automatic retries until a snapshot arrives.
    failed_watches: HashSet<String>,
    boxes: Vec<BoxStat>,
    notes: Vec<(&'static str, String)>,
    /// This Mac has no route to the network.
    offline: bool,
    /// The free bytes on the fullest disk that holds a project or the container runtime's data.
    free_disk: Option<u64>,
    checkout_storage: Option<CheckoutStorage>,
    loadout: Arc<crate::loadout::Loadout>,
    /// coop listed no project when the window opened.
    fresh: bool,
    /// The first answer to "which projects are there" has come.
    listed: bool,
    /// What the world was last built from the projects, until a project or its commits change.
    built: Option<Built>,
}

/// What `publish` builds from the projects alone: the world's projects with their forks'
/// tasks, what shipped, and what waits for a person in them. Network samples, container
/// figures and watch lines republish many times a second and change none of it.
struct Built {
    needs: Vec<Need>,
    /// When the first task that waits for a time may start, and the build goes out of date.
    until: Option<SystemTime>,
}

impl Parts {
    fn note(&mut self, key: &'static str, message: Option<String>) {
        self.notes.retain(|n| n.0 != key);
        if let Some(m) = message {
            self.notes.push((key, m));
        }
    }
}

/// A stopped runtime has its own notice with a way to start it. While this Mac is offline, the
/// reads that need the network say nothing of their own: the offline notice says it once.
fn plain_notes(notes: &[(&'static str, String)], offline: bool) -> (bool, Vec<String>) {
    let down = notes.iter().any(|(source, _)| *source == "docker");
    let quiet = |source: &str, text: &str| source == "docker" || offline && (matches!(source, "usage" | "credentials") || network_failure(text));
    (down, notes.iter().filter(|(source, text)| !quiet(source, text)).map(|n| n.1.clone()).collect())
}

/// Whether a read failed because the network could not be reached.
pub fn network_failure(text: &str) -> bool {
    let text = text.to_ascii_lowercase();
    ["could not resolve host", "network is unreachable", "no route to host", "unable to connect", "failed to connect", "connection timed out", "connection refused", "offline"]
        .iter()
        .any(|t| text.contains(t))
}

/// Whether `route -n get default` says this Mac has no way to the network: it fails, or it
/// names no interface for the default route.
pub fn route_says_offline(success: bool, stdout: &str) -> bool {
    !success || !stdout.lines().any(|l| l.trim_start().starts_with("interface:"))
}

/// Hears the system's own notices that a route, an address or an interface changed.
struct RouteChanges(Option<std::os::fd::OwnedFd>);

/// How often the route is looked at while its changes keep coming, or with no way to hear them.
const ROUTE_LOOK: Duration = Duration::from_secs(2);

impl RouteChanges {
    fn listen() -> RouteChanges {
        use std::os::fd::FromRawFd;
        // SAFETY: socket takes no memory, and the descriptor it returned is owned here alone.
        RouteChanges(unsafe {
            let fd = libc::socket(libc::PF_ROUTE, libc::SOCK_RAW, 0);
            (fd >= 0 && libc::fcntl(fd, libc::F_SETFD, libc::FD_CLOEXEC) >= 0).then(|| std::os::fd::OwnedFd::from_raw_fd(fd))
        })
    }

    /// Waits until something changed, for `most` at the longest, and takes every notice so far.
    /// One change is a burst of notices, so it returns no sooner than `ROUTE_LOOK`.
    fn wait(&self, most: Duration) {
        use std::os::fd::AsRawFd;
        let started = Instant::now();
        let Some(fd) = self.0.as_ref().map(|fd| fd.as_raw_fd()) else { return std::thread::sleep(ROUTE_LOOK) };
        let mut notice = [0u8; 2048];
        while started.elapsed() < most {
            let left = most.saturating_sub(started.elapsed()).as_millis() as i32 + 1;
            let mut ready = libc::pollfd { fd, events: libc::POLLIN, revents: 0 };
            // SAFETY: poll reads and writes the one pollfd given to it.
            unsafe { libc::poll(&mut ready, 1, left) };
            let mut moved = false;
            loop {
                // SAFETY: recv writes at most the buffer's length.
                let n = unsafe { libc::recv(fd, notice.as_mut_ptr().cast(), notice.len(), libc::MSG_DONTWAIT) };
                if n <= 0 {
                    break;
                }
                moved |= route_moved(&notice[..n as usize]);
            }
            if moved {
                break;
            }
            // A socket that only reports an error must not spin.
            if ready.revents & !libc::POLLIN != 0 {
                std::thread::sleep(ROUTE_LOOK);
            }
        }
        std::thread::sleep(ROUTE_LOOK.saturating_sub(started.elapsed()));
    }
}

/// Whether a routing notice is about a change. Every listener also hears the answer to each
/// question about a route, and `offline_loop` asks one after every notice.
fn route_moved(notice: &[u8]) -> bool {
    notice.get(3).is_some_and(|kind| i32::from(*kind) != libc::RTM_GET)
}

/// Watches whether this Mac can reach the network, from its routing table: no outside service is
/// asked. When the connection returns, everything is read again.
fn offline_loop(live: Arc<Live>) {
    let changes = RouteChanges::listen();
    let mut was = false;
    loop {
        let out = Command::new("/sbin/route").args(["-n", "get", "default"]).stdin(Stdio::null()).stderr(Stdio::null()).output();
        let offline = match out {
            Ok(out) => route_says_offline(out.status.success(), &String::from_utf8_lossy(&out.stdout)),
            // A Mac without the route tool cannot say: it is taken as online.
            Err(_) => false,
        };
        if offline != was {
            live.update_aux(|parts| parts.offline = offline);
            if !offline {
                live.shared.poke.store(true, Ordering::Relaxed);
                live.shared.relist.store(true, Ordering::Relaxed);
            }
            was = offline;
        }
        changes.wait(Duration::from_secs(60));
    }
}

/// The free bytes on the fullest of the disks that hold `paths`, from the file system itself. A
/// path that cannot be read is left out; with none read, None.
pub fn free_disk<P: AsRef<Path>>(paths: &[P]) -> Option<u64> {
    fullest(paths.iter().map(|p| rustix::fs::statvfs(p.as_ref()).ok().map(|v| v.f_bavail.saturating_mul(v.f_frsize))))
}

/// The least of the free figures read, leaving out the disks that were not read.
fn fullest(free: impl Iterator<Item = Option<u64>>) -> Option<u64> {
    free.flatten().min()
}

/// Watches the free space of the disks that hold the projects and the container runtime's data,
/// once a minute. Every runtime keeps its data in the home folder. Nothing is deleted or cleaned.
fn disk_loop(live: Arc<Live>) {
    let mut next_storage = Instant::now() + Duration::from_secs(10);
    loop {
        let mut paths = live.parts.lock().unwrap_or_else(|e| e.into_inner()).known_paths.clone();
        paths.extend(std::env::var("HOME").ok());
        let free = free_disk(&paths);
        if free != live.parts.lock().unwrap_or_else(|e| e.into_inner()).free_disk {
            live.update_aux(|parts| parts.free_disk = free);
        }
        // Walking older checkouts can cost much more than reading free space.
        if Instant::now() >= next_storage {
            let storage = live.coop(&[STATUS, "--storage"], None).and_then(|s| serde_json::from_str(&s).ok());
            next_storage = Instant::now() + Duration::from_secs(if storage.is_some() { 30 * 60 } else { 60 });
            if storage != live.parts.lock().unwrap_or_else(|e| e.into_inner()).checkout_storage {
                live.update_aux(|parts| parts.checkout_storage = storage);
            }
        }
        std::thread::sleep(next_storage.saturating_duration_since(Instant::now()).min(Duration::from_secs(60)));
    }
}

/// A single engine listing serves every project. Never repeat a raw command or
/// a socket error under each project name, including while the runtime starts.
pub fn push_status_problem(notes: &mut Vec<String>, project: &str, problem: &str, runtime_down: bool) {
    if let Some(why) = problem.strip_prefix("containers:") {
        if runtime_down {
            return;
        }
        let message = if why.contains("permission denied") {
            "co:op cannot access the container runtime. Check its permissions."
        } else if why.contains("deadline exceeded") {
            "The container runtime is slow to respond. Retrying…"
        } else {
            "Container status is unavailable. Retrying…"
        };
        if !notes.iter().any(|line| line == message) {
            notes.push(message.into());
        }
    } else {
        notes.push(plain_problem(project, problem));
    }
}

/// One of coop's status problems as a sentence. coop names the part it could not read and
/// gives the error as it got it, such as `containers: context deadline exceeded`.
pub fn plain_problem(project: &str, problem: &str) -> String {
    // A problem with no words says nothing: no notice. A missing project leaves no dangling dot.
    let problem = problem.trim();
    if problem.is_empty() {
        return String::new();
    }
    if project.is_empty() {
        return problem.to_string();
    }
    match problem.split_once(": ") {
        // A box names its task, and the queue did not hold that task exactly once. coop reads twice
        // before it says so, so this is not a task caught mid-move. The ID is kept for a diagnosis.
        Some((execution, why)) if execution.starts_with("execution ") => {
            let id = execution.trim_start_matches("execution ");
            if let Some(task) = why.strip_prefix("no task in the queue matches ") {
                format!(
                    "{project} · A box is working on task {task}, and the queue does not hold that task. It was moved or removed while the box ran. No task was changed. (execution {id})"
                )
            } else if let Some((n, task)) = why.split_once(" tasks in the queue match ") {
                format!(
                    "{project} · A box is working on task {task}, and the queue holds it {n} times. Keep one folder of it under \
                     .agent/tasks. No task was changed. (execution {id})"
                )
            } else {
                format!("{project} · {problem}")
            }
        }
        _ => format!("{project} · {problem}"),
    }
}

// One-shot requests after UI edits share a small budget across projects.
// Keep at most one follow-up for an edit that arrives during a read.
#[derive(Default)]
struct StatusReads {
    active: HashSet<String>,
    waiting: VecDeque<String>,
}

impl StatusReads {
    fn request(&mut self, path: String, priority: bool) {
        if priority {
            self.waiting.retain(|p| *p != path);
            self.waiting.push_front(path);
        } else if !self.waiting.contains(&path) {
            self.waiting.push_back(path);
        }
    }

    fn take(&mut self) -> Option<String> {
        if self.active.len() >= 3 {
            return None;
        }
        let index = self.waiting.iter().position(|path| !self.active.contains(path))?;
        let path = self.waiting.remove(index)?;
        self.active.insert(path.clone());
        Some(path)
    }
}

struct Live {
    shared: Arc<Shared>,
    parts: Mutex<Parts>,
    coop: PathBuf,
    watching: Mutex<HashSet<String>>,
    reads: Mutex<StatusReads>,
    // The watch can publish before discovery and then be replayed from disk.
    // Keep whether the latest timestamp was actually observed on this launch.
    snapshots: Mutex<HashMap<String, (SystemTime, bool)>>,
}

enum Change {
    Projects,
    Status,
    Auxiliary,
}

impl Live {
    fn refresh(self: &Arc<Self>, projects: impl IntoIterator<Item = (String, bool)>) {
        let mut reads = self.reads.lock().unwrap_or_else(|e| e.into_inner());
        for (path, priority) in projects {
            reads.request(path, priority);
        }
        while let Some(mut path) = reads.take() {
            let live = self.clone();
            std::thread::spawn(move || {
                loop {
                    read_once(&live, &path);
                    let mut reads = live.reads.lock().unwrap_or_else(|e| e.into_inner());
                    reads.active.remove(&path);
                    let Some(next) = reads.take() else { break };
                    path = next;
                }
            });
        }
    }

    /// Changes the gathered parts, then rebuilds the world the window shows.
    fn update(&self, f: impl FnOnce(&mut Parts)) {
        self.update_parts(Change::Projects, f);
    }

    /// Like `update`, for a change that leaves the projects and their commits alone: network
    /// records, containers, notes. What the world builds from the projects is kept.
    fn update_aux(&self, f: impl FnOnce(&mut Parts)) {
        self.update_parts(Change::Auxiliary, f);
    }

    fn update_parts(&self, change: Change, f: impl FnOnce(&mut Parts)) {
        let mut parts = self.parts.lock().unwrap_or_else(|e| e.into_inner());
        f(&mut parts);
        self.shared.update(|w| publish(&mut parts, w, change));
    }

    fn coop(&self, args: &[&str], cwd: Option<&str>) -> Option<String> {
        run(&self.coop, args, cwd)
    }
}

// ---- building the world ----

/// Why a host is allowed, as the policy says: an agent's provider access, a
/// rule this project approved, or neither that the window knows of.
fn basis(parts: &Parts, project: &str, host: &str, port: u16) -> &'static str {
    if parts.provider_rules.iter().any(|r| r.matches(host, port)) {
        "Model provider"
    } else if parts
        .projects
        .iter()
        .any(|p| p.project.name == project && p.project.policy.as_ref().is_some_and(|pol| pol.rules.iter().any(|r| r.matches(host, port))))
    {
        "Project rules"
    } else {
        "Other"
    }
}

/// The hosts the networking guide lists for each agent's provider access.
/// Each one is shown only after `coop net check` confirms it.
const PROVIDER_HOSTS: &[(&str, &str)] = &[
    ("claude", "api.anthropic.com"),
    ("claude", "mcp-proxy.anthropic.com"),
    ("claude", "downloads.claude.ai"),
    ("codex", "chatgpt.com"),
    ("codex", "api.openai.com"),
    ("antigravity", "daily-cloudcode-pa.googleapis.com"),
    ("antigravity", "www.googleapis.com"),
    ("antigravity", "generativelanguage.googleapis.com"),
    ("grok", "cli-chat-proxy.grok.com"),
    ("grok", "code.grok.com"),
];

/// Why a connection was blocked, when that is not the usual cause. A host that is simply not
/// allowed gets no words: "Blocked" already says it.
fn plain_reason(reason: &str) -> String {
    // The usual refusal needs no note: the row already says Blocked.
    if reason == "unapproved_name" { String::new() } else { reason_label(reason) }
}

static REASONS: Mutex<Option<HashMap<String, String>>> = Mutex::new(None);

fn keep_reasons(data: &Value) {
    let Some(said) = data["reasons"].as_object() else { return };
    let mut known = REASONS.lock().unwrap_or_else(|e| e.into_inner());
    let known = known.get_or_insert_with(HashMap::new);
    for (code, sentence) in said {
        if let Some(sentence) = sentence.as_str() {
            known.insert(code.clone(), sentence.to_string());
        }
    }
}

/// What a refusal's reason code means, in coop's own sentence, once the history reader gave it.
pub fn reason_sentence(code: &str) -> Option<String> {
    REASONS.lock().unwrap_or_else(|e| e.into_inner()).as_ref()?.get(code).cloned()
}

/// Builds the world's projects, what shipped and what waits for a person in them. It runs when a
/// project or its commits changed, not for every network sample.
fn build_projects(parts: &mut Parts, w: &mut World, now: SystemTime, history: bool) -> Built {
    let mut until: Option<SystemTime> = None;
    for p in &mut parts.projects {
        // A task whose time has come waits no more. It is cleared here, once, and not in a copy
        // of the task list made again at every publish.
        let due = |t: &Task| t.more.not_before.is_some_and(|at| at <= now);
        if p.project.tasks.iter().any(due) {
            let titles: HashMap<String, String> = p.project.tasks.iter().map(|t| (t.id.clone(), t.title.clone())).collect();
            for t in p.project.tasks.iter_mut().filter(|t| due(t)) {
                t.more.not_before = None;
                t.waits = t.more.waits_on.as_ref().map(|on| format!("for {}", titles.get(on).unwrap_or(on)));
            }
        }
        until = p.project.tasks.iter().filter_map(|t| t.more.not_before).chain(until).min();
    }
    w.projects = parts
        .projects
        .iter()
        .map(|p| {
            let mut project = p.project.clone();
            // The queue badges count work available now. Keep future cards on the
            // board and the source totals intact for the publish at their due time.
            project.scheduled = project.tasks.iter().filter(|t| t.more.not_before.is_some()).count() as u32;
            // A fork's tasks are the project tasks that name it.
            for fork in &mut project.forks {
                fork.tasks = project
                    .tasks
                    .iter()
                    .filter(|t| t.fork.as_deref() == Some(fork.name.as_str()))
                    .map(|t| ForkTask {
                        id: t.id.clone(),
                        title: t.title.clone(),
                        state: t.state,
                        phase: t.phase.clone(),
                        subtasks: t.subtasks.clone(),
                    })
                    .collect();
            }
            project
        })
        .collect();
    let needs = project_needs(parts);

    // What shipped: commits that name the task they close.
    let shipped = |p: &ProjectPart, c: &Commit| Shipped {
        sha: c.sha.clone(),
        project: p.project.name.clone(),
        at: c.at,
        subject: c.subject.clone(),
        task: c.task.clone(),
        also: c.also.clone(),
        files: c.files,
        added: c.added,
        removed: c.removed,
        authored: c.authored,
        author: c.author.clone(),
        coauthors: c.coauthors.clone(),
        top: c.top.clone(),
        release: c.release.clone(),
        landed: c.landed.clone(),
        fork: c.fork.clone(),
    };
    // Status documents change tasks and fork state, but never the Git logs.
    if history {
        w.shipped = parts.projects.iter().flat_map(|p| p.commits.iter().map(move |c| shipped(p, c))).collect();
        w.shipped.sort_by_key(|item| std::cmp::Reverse(item.at));
        // The history can hold thousands of commits, and a project's tasks change far more often: it
        // is built again only when a project's log changed.
        use std::hash::{Hash, Hasher};
        let mut key = std::hash::DefaultHasher::new();
        for p in &parts.projects {
            (&p.project.name, &p.log_head, p.log.len(), p.log_more).hash(&mut key);
        }
        let key = key.finish();
        if key != w.history_key {
            w.history = parts.projects.iter().flat_map(|p| p.log.iter().map(move |c| shipped(p, c))).collect();
            w.history_more = parts.projects.iter().filter(|p| p.log_more).map(|p| p.project.name.clone()).collect();
            w.history_key = key;
        }
    }
    // What waits in forks, with what each fork waits for as its card says it.
    w.unlanded = parts
        .projects
        .iter()
        .flat_map(|p| {
            p.unlanded.iter().map(move |c| {
                let fork = p.project.forks.iter().find(|f| Some(&f.name) == c.fork.as_ref());
                let state = fork.map(Fork::standing).filter(|s| *s != "No changes").unwrap_or_default();
                Shipped { landed: Some(Landed::Fork(state.into())), ..shipped(p, c) }
            })
        })
        .collect();
    Built { needs, until }
}

/// Since when a blocked task waits for its answer: the start of its open blocked period, else its
/// standing's, else when the task last changed.
fn asked_since(t: &Task) -> Option<SystemTime> {
    let open = t.more.blocked_periods.iter().rev().find(|b| b.until.is_none()).map(|b| b.since);
    open.or(t.more.standing.as_ref().and_then(|s| s.since)).or(t.more.changed)
}

/// What waits for a person in the projects: hand-offs, open questions, forks to review,
/// approvals and signatures.
fn project_needs(parts: &Parts) -> Vec<Need> {
    let mut needs = Vec::new();
    for p in &parts.projects {
        for t in p.project.tasks.iter() {
            // A question waits since the task was blocked. Its `updated:` header is older: a task
            // made in July and blocked in December was listed as waiting since July.
            let asked = asked_since(t);
            if let Some(reason) = &t.more.needs_host {
                needs.push(Need {
                    kind: NeedKind::Host,
                    title: t.title.clone(),
                    project: p.project.name.clone(),
                    detail: reason.clone(),
                    since: t.more.changed,
                    action: "Open task",
                    argv: Vec::new(),
                    task: Some(t.id.clone()),
                    fork: None,
                });
                continue;
            }
            if t.state != TaskState::Blocked {
                continue;
            }
            let decision = t.more.decision.as_ref();
            // A task that asks several things has a row for each one still open, after the first.
            for q in decision.into_iter().flat_map(|d| d.all.iter().filter(|q| !q.answered).skip(1).map(move |q| (d, q))) {
                needs.push(Need {
                    kind: NeedKind::Decision,
                    title: q.1.question.clone(),
                    project: p.project.name.clone(),
                    detail: format!("Question {} · {} of {} answered · {}", q.1.number, q.0.answered, q.0.total, if q.1.why.is_empty() { format!("Blocks: {}", t.title) } else { q.1.why.clone() }),
                    since: asked,
                    action: "Answer",
                    argv: vec!["coop".into(), "tasks".into(), "unblock".into(), t.id.clone(), "--question".into(), q.1.number.to_string(), "<your answer>".into()],
                    task: Some(t.id.clone()),
                    fork: None,
                });
            }
            let question = decision.map(|d| d.question.clone()).filter(|q| !q.is_empty()).unwrap_or_else(|| t.title.clone());
            // The reason it is blocked says what the question is about. A recommendation alone
            // would be an answer to a question the row has not explained.
            let detail = match decision.map(|d| d.why.as_str()).filter(|r| !r.is_empty()) {
                Some(why) => why.to_string(),
                None => format!("Blocks: {}", t.title),
            };
            needs.push(Need {
                kind: NeedKind::Decision,
                title: question,
                project: p.project.name.clone(),
                detail: match decision.filter(|d| d.total > 1) {
                    Some(d) => format!("{} · {detail}", d.label()),
                    None => detail,
                },
                since: asked,
                action: "Answer",
                argv: task_answer_command(&t.id, "<your answer>"),
                task: Some(t.id.clone()),
                fork: None,
            });
        }
        needs.extend(p.project.forks.iter().filter_map(|fork| fork.review_need(&p.project.name)));
        if let Some(build) = &p.project.box_build {
            needs.push(Need {
                kind: NeedKind::Build,
                title: if build.refused { "Box build needs a fix" } else { "Project box needs a build" }.into(),
                project: p.project.name.clone(),
                detail: build.reason.clone(),
                since: None,
                action: if build.refused {
                    "Show the folder"
                } else if build.automatic() {
                    "Build"
                } else {
                    "Review changes"
                },
                argv: if build.refused { Vec::new() } else { build.command.clone() },
                task: None,
                fork: None,
            });
        }
        let asked = p.project.network_ask();
        needs.extend(p.project.host_files_need(asked.as_ref().map(|(ask, _)| ask.headline.as_str())));
        if let Some((ask, network)) = asked {
            let attention = p.project.policy.as_ref().filter(|_| network).map(|pol| pol.attention.as_str()).unwrap_or_default();
            let (title, detail) = if !attention.is_empty() {
                attention.split_once(". ").unwrap_or((attention, &ask.reason))
            } else {
                (&*ask.headline, ask.reason.strip_prefix(&format!("{}. ", ask.headline)).unwrap_or(&ask.reason))
            };
            needs.push(Need {
                kind: NeedKind::Approval,
                title: title.to_string(),
                project: p.project.name.clone(),
                detail: detail.to_string(),
                since: None,
                action: if network && p.project.policy.as_ref().is_some_and(|pol| pol.pending.is_none() && pol.services_need_rules) {
                    "Add rules"
                } else {
                    "Review"
                },
                argv: words("coop approve"),
                task: None,
                fork: None,
            });
        }
        needs.extend(p.project.policy.iter().flat_map(|policy| missing_file_needs(&p.project.name, policy)));
        needs.extend(p.project.secrets.iter().flat_map(|secrets| secret_needs(&p.project.name, secrets)));
        if p.unsigned {
            needs.push(Need {
                kind: NeedKind::Unsigned,
                title: "Commits wait for your signature".into(),
                project: p.project.name.clone(),
                // co:op does not record where a commit was made, so this claims no origin.
                detail: "Commits made in a box arrive unsigned".into(),
                since: None,
                action: "Sign",
                argv: words("coop sign"),
                task: None,
                fork: None,
            });
        }
    }
    tell_apart(&mut needs, |need| {
        let id = need.task.as_deref()?;
        parts.projects.iter().find(|p| p.project.name == need.project)?.project.find_task(id).map(|t| t.title.clone())
    });
    needs
}

/// Two tasks can ask the same question for the same reason. Their rows then name their tasks,
/// so the list never shows one row twice.
pub fn tell_apart(needs: &mut [Need], task_title: impl Fn(&Need) -> Option<String>) {
    let mut seen = HashMap::new();
    let mut twins = vec![false; needs.len()];
    for (i, n) in needs.iter().enumerate() {
        if n.kind == NeedKind::Decision {
            let key = (&n.project, &n.title, &n.detail);
            if let Some(other) = seen.insert(key, i) {
                twins[other] = true;
                twins[i] = true;
            }
        }
    }
    for (i, twin) in twins.into_iter().enumerate() {
        if !twin {
            continue;
        }
        if let Some(title) = task_title(&needs[i]).filter(|title| *title != needs[i].title) {
            needs[i].detail = format!("Blocks: {title}");
        }
    }
}

impl Running {
    // A command has no agent. Keep its name separate from the fields used to stop
    // an editor session, and never put raw arguments in the window.
    fn box_label(&self) -> &str {
        if !self.target.is_empty() {
            return &self.target;
        }
        if !self.agent.is_empty() {
            return &self.agent;
        }
        match self.kind.as_str() {
            "interactive" | "fork-interactive" if !self.label.is_empty() => &self.label,
            "interactive" | "fork-interactive" => "Command",
            "gate" | "review" => "Project checks",
            _ => "Box",
        }
    }
}

/// Only the service carries Compose's checkout labels. Resolve its files helper
/// before project filtering, without giving the helper a run or a stop action.
fn assign_service_files(boxes: &mut [BoxStat]) {
    let mut projects = HashMap::new();
    for b in boxes.iter().filter(|b| !b.internal) {
        let Some(id) = b.exec.as_deref().filter(|id| id.starts_with("fs:")) else { continue };
        let project = (id != "fs:" && b.is_service() && !b.dir.is_empty() && b.run.is_none()).then(|| b.group.clone());
        projects.entry(id.to_owned()).and_modify(|p| *p = None).or_insert(project);
    }
    for helper in boxes.iter_mut().filter(|b| b.internal && b.role == "files" && b.run.is_none()) {
        let Some(id) = helper.exec.as_deref().filter(|id| id.starts_with("fs:")) else { continue };
        match projects.get(id) {
            Some(Some(project)) if helper.group == "This Mac" || helper.group == *project => helper.group.clone_from(project),
            // All projects groups by execution ID alone. A shared key would count the helper twice.
            _ => helper.exec = None,
        }
    }
}

/// A filtered server's controller publishes its ports. Show them on the server that owns them.
/// A dev server's addresses are published by co:op's helpers in a filtered project, so they move
/// from the helper to the server's own row. The project's dev server takes the project's stable
/// addresses. A fork's dev server has host ports of its own: it takes the addresses its run
/// publishes (`by_run`) for the box ports the project serves.
fn assign_server_ports(boxes: &mut [BoxStat], projects: &[Project], by_run: &HashMap<String, Vec<(String, u16)>>) {
    for index in 0..boxes.len() {
        let server = &boxes[index];
        let of_fork = server.label == "Dev server" && server.role.starts_with("fork ");
        if !server.is_dev_server() && !of_fork {
            continue;
        }
        let Some(exec) = server.exec.clone() else { continue };
        let Some(project) = projects.iter().find(|p| p.name == server.group) else { continue };
        // Where an address stands among the project's dev server ports, or None when it is not one.
        let place = |address: &str| match of_fork {
            false => project.serve_ports.iter().position(|p| p.address == address),
            true => {
                let (_, port) = by_run.get(&exec)?.iter().find(|(a, _)| a == address)?;
                project.serve_ports.iter().position(|p| p.port == *port)
            }
        };
        let mut published = std::mem::take(&mut boxes[index].ports);
        for helper in boxes.iter_mut().filter(|b| b.internal && b.exec.as_ref() == Some(&exec)) {
            helper.ports.retain(|address| {
                if place(address).is_none() {
                    return true;
                }
                if !published.contains(address) {
                    published.push(address.clone());
                }
                false
            });
        }
        published.sort_by_key(|address| place(address).unwrap_or(usize::MAX));
        boxes[index].ports = published;
    }
}

fn publish(parts: &mut Parts, w: &mut World, change: Change) {
    let now = SystemTime::now();
    // A passed not_before reaches the window only through docker_loop's publish, every two seconds.
    if !matches!(change, Change::Auxiliary) || parts.built.as_ref().is_none_or(|b| b.until.is_some_and(|at| at <= now)) {
        let history = parts.built.is_none() || !matches!(change, Change::Status);
        parts.built = Some(build_projects(parts, w, now, history));
        name_forks(&parts.projects);
    }
    let parts = &*parts;
    w.demo = false;
    w.version = parts.version.clone();
    let today = local_day(now);
    w.days = (0..14).map(|i| day_label(today - 13 + i)).collect();
    w.providers = parts.providers.clone();
    w.provider_rules = parts.provider_rules.clone();
    w.total_estimate = parts.total.clone();
    w.estimate_why = parts.total_why.clone();
    w.usage_loaded = parts.usage_loaded;
    w.boxes = parts.boxes.clone();
    w.runtime_cli.clone_from(&parts.runtime_cli);
    w.runtime_issue = parts.runtime_issue;
    w.boxes_loaded = parts.boxes_loaded;
    w.inventory_at = parts.inventory_at;
    w.runtime_switched = parts.runtime_switched;
    // A container that is or serves an agent's box goes under that box's project, and the box
    // itself is named for who works in it.
    for b in w.boxes.iter_mut() {
        let runs = || parts.projects.iter().flat_map(|p| p.running.iter().map(move |r| (&p.project, r)));
        let owner = b
            .exec
            .as_ref()
            .and_then(|id| runs().find(|(_, r)| r.id == *id))
            .or_else(|| runs().find(|(_, r)| r.containers.contains(&b.container)));
        let Some((project, own)) = owner else {
            if !b.dir.is_empty()
                && let Some(p) = parts.projects.iter().find(|p| p.project.path == b.dir || p.project.forks.iter().any(|f| f.path == b.dir))
            {
                b.group = p.project.name.clone();
            }
            continue;
        };
        b.group = project.name.clone();
        b.run = Some(own.id.clone());
        b.exec = Some(own.id.clone());
        // A service belonging to just this execution cannot be stopped
        // through the project's persistent Compose stack.
        if b.is_service() {
            b.dir.clear();
        }
        if b.role == "box" {
            b.label = own.box_label().into();
            b.agent = own.agent.clone();
            b.role = match own.kind.as_str() {
                _ if own.warm => "standby".into(),
                "local-loop" => "loop".into(),
                "fork-loop" | "fork-interactive" | "fork-acp" => format!("fork {}", own.fork),
                "acp" => "in use".into(),
                "review" | "gate" => "checks".into(),
                _ => "session".into(),
            };
            // An editor session's boxes are one group. A coop that does not say which session a
            // box belongs to has one editor session per project, or per fork.
            if matches!(own.kind.as_str(), "acp" | "fork-acp") {
                b.session = Some(if !own.session.is_empty() { own.session.clone() } else { format!("editor:{}:{}", b.group, own.fork) });
                b.session_label = own.label.clone();
                if own.kind == "fork-acp" && !own.warm {
                    b.role = "in use".into();
                }
                b.session_fork = own.fork.clone();
            }
        }
    }
    assign_service_files(&mut w.boxes);
    let published: HashMap<String, Vec<(String, u16)>> =
        parts.projects.iter().flat_map(|p| &p.running).filter(|r| !r.published.is_empty()).map(|r| (r.id.clone(), r.published.clone())).collect();
    assign_server_ports(&mut w.boxes, &w.projects, &published);
    w.boxes.sort_by(|a, b| {
        (a.group == "This Mac")
            .cmp(&(b.group == "This Mac"))
            .then(a.group.cmp(&b.group))
            .then(a.is_service().cmp(&b.is_service()))
            .then((a.role == "standby").cmp(&(b.role == "standby")))
            .then(a.label.cmp(&b.label))
    });
    w.offline = parts.offline;
    w.free_disk = parts.free_disk;
    w.checkout_storage = parts.checkout_storage;
    w.loadout = parts.loadout.clone();
    (w.runtime_down, w.notes) = plain_notes(&parts.notes, parts.offline);
    w.projects_interrupted = parts.notes.iter().any(|(source, _)| *source == "projects");
    w.fresh = parts.fresh && parts.fixed_paths.is_empty();
    w.listed = parts.listed;
    for p in &parts.projects {
        for problem in p.project.status_problems.iter().filter(|problem| !(w.offline && network_failure(problem))) {
            push_status_problem(&mut w.notes, &p.project.name, problem, w.runtime_down);
        }
        if p.history_stale {
            w.notes.push(format!("{} · Git history unavailable. Showing the last successful read.", p.project.name));
        }
    }

    // What waits for a person: in the projects, as last built, then accounts and blocked hosts.
    let mut needs = parts.built.as_ref().map(|b| b.needs.clone()).unwrap_or_default();
    // A file-access review coop said waits, after a launch failed there.
    needs.extend(parts.projects.iter().filter_map(|p| {
        crate::approve::files_waiting(&p.project.path).map(|paths| crate::approve::files_need(&p.project.name, paths))
    }));
    // A full disk stops every agent, so its item clears itself once there is room again.
    needs.extend(low_disk_need(parts.free_disk));
    // With no account at all nothing can run, and no account row exists to say so.
    if parts.usage_loaded && !parts.providers.iter().any(|p| p.accounts.iter().any(|a| a.ok)) {
        needs.push(Need {
            kind: NeedKind::SignIn,
            title: "No AI account is signed in".into(),
            project: "This Mac".into(),
            detail: "Agents cannot start until one is".into(),
            since: None,
            action: "Sign in",
            argv: Vec::new(),
            task: None,
            fork: None,
        });
    }
    for provider in &parts.providers {
        for a in provider.accounts.iter().filter(|a| !a.ok) {
            let target = format!("{}@{}", provider.name.to_lowercase(), a.name);
            needs.push(Need {
                kind: NeedKind::SignIn,
                title: format!("{target} is {}", SIGNED_OUT.to_lowercase()),
                project: "This Mac".into(),
                detail: "Agents skip this account until then".into(),
                since: None,
                action: "Sign in",
                argv: a.command.as_deref().map(words).unwrap_or_else(|| vec!["coop".into(), "login".into(), target.clone()]),
                task: None,
                fork: None,
            });
        }
    }
    w.needs = needs;

    // What is running: live boxes, running forks and claimed tasks.
    let old: HashMap<String, Series> = w.runs.drain(..).map(|r| (r.id, r.load)).collect();
    let mut runs = Vec::new();
    // The boxes coop status lists come first: they say who works in each. A box's traffic is
    // the network record its container names. When no container says, a project with one box
    // and one record pairs them; with more, a guess would show one agent's traffic as another's.
    let mut lent: HashSet<String> = HashSet::new();
    for p in &parts.projects {
        let records: Vec<&Record> = parts.records.values().filter(|r| r.live && r.project == p.project.name).collect();
        for b in &p.running {
            // The record a box's container names is its own under whatever project the record
            // was filed: a fork's is filed under the fork's folder, not its parent's.
            let named = parts.records.values().find(|r| r.live && parts.net_box.get(&r.id) == Some(&b.id));
            let record = named.or_else(|| {
                records.first().copied().filter(|r| records.len() == 1 && p.running.len() == 1 && !parts.net_box.contains_key(&r.id))
            });
            if let Some(r) = record {
                lent.insert(r.id.clone());
            }
            // An editor keeps a box ready for each agent it offers. Only the one in use is a
            // session; the others still show on the Network and Boxes pages.
            if b.warm {
                continue;
            }
            let (kind, name) = match b.kind.as_str() {
                "local-loop" => (RunKind::Loop, "loop".to_string()),
                "fork-loop" => (RunKind::Fork, format!("fork {}", b.fork)),
                "acp" | "fork-acp" => (RunKind::Editor, if b.label.is_empty() { "editor".to_string() } else { b.label.clone() }),
                "fork-interactive" => (RunKind::Run, format!("fork {}", b.fork)),
                "review" | "gate" => (RunKind::Task, "checks".to_string()),
                _ => (RunKind::Run, b.box_label().to_string()),
            };
            // A project has one loop. While its box for one attempt ends and the next starts, coop
            // lists both: the newer one is the loop.
            if kind == RunKind::Loop
                && let Some(at) = runs.iter().position(|r: &Run| r.project == p.project.name && r.kind == RunKind::Loop)
            {
                if runs[at].started >= Some(b.started) {
                    continue;
                }
                runs.remove(at);
            }
            // A fork's loop is two boxes: the one that supervises it, and the one an attempt works
            // in, which knows the task, the step and the model. One row stands for the fork: the
            // one that knows more, or the newer.
            if kind == RunKind::Fork
                && let Some(at) = runs.iter().position(|r: &Run| r.project == p.project.name && r.kind == RunKind::Fork && r.name == name)
            {
                let (has, had) = (!b.target.is_empty() || !b.task.is_empty(), !runs[at].target.is_empty() || !runs[at].task.is_empty());
                if had && !has || (had == has && runs[at].started >= Some(b.started)) {
                    continue;
                }
                runs.remove(at);
            }
            // A session is known by its box, which stays the same when its network record arrives.
            let id = b.id.clone();
            let task = if b.task.is_empty() { None } else { p.project.tasks.iter().find(|t| t.id == b.task) };
            // Figures that have not come within half a minute are not coming: the row says so
            // by showing none, never by loading for ever.
            let loading = record.is_none() && elapsed(b.started) < 30 && parts.net_box.values().any(|owner| *owner == b.id);
            runs.push(Run {
                id: id.clone(),
                project: p.project.name.clone(),
                kind,
                name,
                agent: b.agent.clone(),
                title: match (task, kind) {
                    (Some(t), _) => t.title.clone(),
                    (None, RunKind::Editor) if !b.label.is_empty() => b.label.clone(),
                    (None, RunKind::Editor) => "Editor session".into(),
                    (None, RunKind::Task) => "Project checks".into(),
                    (None, _) if !b.fork.is_empty() => format!("Fork {}", b.fork),
                    (None, _) if b.agent.is_empty() && b.kind == "interactive" => b.box_label().into(),
                    _ => "Agent session".into(),
                },
                step: b.stage.clone(),
                target: b.target.clone(),
                started: Some(b.started),
                tokens: b.tokens,
                cost: b.cost,
                last: {
                    // An editor session also keeps a box ready for each other agent it offers.
                    let ready = if kind == RunKind::Editor && !b.session.is_empty() {
                        p.running.iter().filter(|x| x.warm && x.session == b.session).count()
                    } else {
                        0
                    };
                    let kept = match ready {
                        0 => String::new(),
                        1 => "1 agent ready".to_string(),
                        n => format!("{n} agents ready"),
                    };
                    let traffic = record.map(|r| r.traffic()).unwrap_or_default();
                    match (traffic.is_empty(), kept.is_empty()) {
                        (_, true) => traffic,
                        (true, false) => kept,
                        (false, false) => format!("{kept} · {traffic}"),
                    }
                },
                progress: task.filter(|t| t.total > 0).map(|t| (t.done, t.total)),
                egress: record.filter(|r| r.totals.bytes.is_some()).map(|r| fmt_rate((r.rate.0 + r.rate.1) as f64)).unwrap_or_default(),
                peers: b.roles.clone(),
                task: b.task.clone(),
                load: old.get(&id).cloned().unwrap_or_default(),
                loading,
            });
        }
    }
    for r in parts.records.values().filter(|r| r.live && !lent.contains(&r.id)) {
        // A record whose container names its box is that box's, even before coop status lists
        // the box. One that just started may still be claimed: it would show and then go.
        if parts.net_box.contains_key(&r.id) || r.started.is_none_or(|at| elapsed(at) < 20) {
            continue;
        }
        let editor = r.session.starts_with("acp-");
        // A box cannot say which task it works on. When its project has
        // exactly one claimed task, that is the one.
        let claimed: Vec<&Task> = parts
            .projects
            .iter()
            .filter(|p| p.project.name == r.project)
            .flat_map(|p| p.project.tasks.iter())
            .filter(|t| t.state == TaskState::InProgress)
            .collect();
        let task = if claimed.len() == 1 { Some(claimed[0]) } else { None };
        let traffic = r.traffic();
        runs.push(Run {
            id: r.id.clone(),
            project: r.project.clone(),
            kind: if editor { RunKind::Editor } else { RunKind::Run },
            name: if editor { "editor".into() } else { "box".into() },
            agent: String::new(),
            title: match task {
                Some(t) => t.title.clone(),
                None if editor => "Editor session".into(),
                None => "Session with filtered access".into(),
            },
            step: r.mode.clone(),
            target: String::new(),
            started: r.started.or_else(|| parts.runs.find(&r.id).map(|x| x.started)),
            tokens: None,
            cost: None,
            last: traffic,
            progress: task.filter(|t| t.total > 0).map(|t| (t.done, t.total)),
            egress: if r.totals.bytes.is_some() { fmt_rate((r.rate.0 + r.rate.1) as f64) } else { String::new() },
            peers: Vec::new(),
            task: String::new(),
            load: old.get(&r.id).cloned().unwrap_or_default(),
            loading: false,
        });
    }
    for p in &parts.projects {
        // A running fork coop status already listed is not listed again.
        for f in p.project.forks.iter().filter(|f| f.running && !p.running.iter().any(|b| b.fork == f.name)) {
            let (done, total) = f.progress();
            runs.push(Run {
                id: format!("fork:{}:{}", p.project.name, f.name),
                project: p.project.name.clone(),
                kind: RunKind::Fork,
                name: format!("fork {}", f.name),
                agent: agent_of(&f.agent),
                title: format!("Fork {}", f.name),
                step: f.standing().into(),
                target: f.agent.clone(),
                started: None,
                tokens: None,
                cost: None,
                last: if !f.launch_wait.is_empty() {
                    f.launch_wait.clone()
                } else if total > 0 {
                    format!(
                        "{} todo · {} in progress · {} in review · {} blocked · {done} done",
                        f.todo, f.in_progress, f.reviewing, f.blocked
                    )
                } else {
                    String::new()
                },
                // The summary above describes tasks. Run progress is for subtasks.
                progress: None,
                egress: String::new(),
                peers: Vec::new(),
                task: String::new(),
                load: Series::default(),
                loading: false,
            });
        }
    }
    runs.sort_by_key(|a| a.started);
    w.runs = runs;

    // The network: every live run, or the newest record when none is live.
    // Each record is one box, and every figure is kept per box and destination.
    let mut focus: Vec<&Record> = parts.focus.iter().filter_map(|id| parts.records.get(id)).collect();
    let primary = focus.len();
    let pin = pinned();
    if let Some(record) = pin.as_ref().filter(|id| !parts.focus.contains(id)).and_then(|id| parts.records.get(id)) {
        focus.push(record);
    }
    let live = focus[..primary].iter().filter(|r| r.live).count();
    let mut net = Net {
        runs: parts.runs.clone(),
        lag: 2.4,
        ..Default::default()
    };
    // A fork's record is filed under its own folder, but the box and its traffic
    // belong to the parent project, even before the first snapshot arrives.
    let record_owner = |record: &str| {
        let id = parts.net_box.get(record)?;
        parts.projects.iter().find_map(|p| p.running.iter().find(|b| b.id == *id).map(|b| (&p.project.name, b)))
    };
    for id in parts.focus.iter().filter(|id| !parts.records.contains_key(*id)) {
        // A container can name a run before it appears in the network index.
        let (home, owner) = record_owner(id).unzip();
        let listed = parts.runs.find(id);
        let Some(project) = home.or_else(|| listed.map(|r| &r.project)) else { continue };
        let watching = owner.is_some_and(|b| !b.warm) || listed.is_some_and(|r| r.live);
        net.unread.push(UnreadRecord {
            project: project.clone(),
            run: owner.map_or(id, |r| &r.id).clone(),
            // History is inspected synchronously before it is chosen. Live watches start asynchronously.
            failed: !watching || parts.failed_watches.contains(id),
        });
    }
    let mut events: Vec<NetEvent> = Vec::new();
    // The latest link to each destination. We finish one source before visiting
    // the next, so a repeated connection can reuse both indices in one lookup.
    let mut latest = HashMap::new();
    for (si, r) in focus.iter().enumerate() {
        let (home, owner) = record_owner(&r.id).unzip();
        let home = home.unwrap_or(&r.project).clone();
        let what = match owner {
            Some(b) if b.warm => "standby",
            Some(b) => match b.kind.as_str() {
                "local-loop" | "fork-loop" => "loop",
                "acp" | "fork-acp" => "editor session",
                "review" | "gate" => "checks",
                _ => "session",
            },
            None if r.session.starts_with("acp-") => "editor session",
            None => "session",
        };
        let name = owner
            .map(|b| if b.target.is_empty() { b.agent.clone() } else { b.target.clone() })
            .filter(|n| !n.is_empty())
            .unwrap_or_else(|| home.clone());
        // Traffic is scoped by the session it belongs to: the box when one owns the record.
        let rid = owner.map(|b| b.id.clone()).unwrap_or_else(|| r.id.clone());
        // A record a person opened from the list of runs is read beside the page, not in it.
        // The record the page itself shows stays on the page when a person opens it too.
        let aside = si >= primary;
        net.sources.push(NetSource {
            totals: r.totals,
            refusals: r.refusals.clone(),
            aside,
            record: r.id.clone(),
            name,
            detail: match owner.filter(|b| !b.fork.is_empty()) {
                // A fork's session is told from its project's own by the fork's name.
                Some(b) => format!("fork {} · {}", b.fork, if r.live { home.as_str() } else { "ended" }),
                None => format!("{what} · {}", if r.live { home.as_str() } else { "ended" }),
            },
            project: home.clone(),
            run: rid.clone(),
            agent: owner.map(|b| b.agent.clone()).unwrap_or_default(),
            live: r.live,
            // Each one with a time is an event below.
            events: r.conns.iter().filter(|c| c.at.is_some()).count() + r.refusals.events.iter().filter(|d| d.at.is_some()).count(),
            rx: r.rx.clone(),
            tx: r.tx.clone(),
        });
        let mut link_to = |net: &mut Net, host, port, proto: &str, verdict, reason: &str| {
            let link = latest.entry((host, port, verdict)).or_insert(net.links.len());
            let dst = if let Some(previous) = net.links.get(*link) {
                if previous.src == si {
                    return *link;
                }
                previous.dst
            } else {
                let group = match verdict {
                    Verdict::Allowed => basis(parts, &r.project, host, port),
                    Verdict::Unknown => "Not attributed",
                    Verdict::Blocked => "Blocked",
                };
                net.dests.push(Dest {
                    host: host.to_string(),
                    port,
                    proto: proto.to_uppercase(),
                    verdict,
                    group,
                    reason: reason.to_string(),
                });
                net.dests.len() - 1
            };
            *link = net.links.len();
            net.links.push(Link { src: si, dst, seen: f64::MIN, ..Default::default() });
            *link
        };
        for c in &r.conns {
            let verdict = if c.attributed { Verdict::Allowed } else { Verdict::Unknown };
            let i = link_to(&mut net, &c.host, c.port, &c.proto, verdict, "");
            let link = &mut net.links[i];
            link.conns += 1;
            link.sent += c.sent;
            link.recv += c.recv;
            link.seen = link.seen.max(c.at.map(app_time).unwrap_or(f64::MIN));
            if link.conns == 1
                && let Some(hist) = r.host_hist.get(&c.endpoint())
            {
                link.hist = hist.clone();
            }
            if let Some(at) = c.at {
                events.push(NetEvent {
                    aside,
                    record: r.id.clone(),
                    t: app_time(at),
                    at,
                    project: home.clone(),
                    run: rid.clone(),
                    source: home.clone(),
                    host: c.host.clone(),
                    port: c.port,
                    proto: c.proto.clone(),
                    verdict,
                    bytes: Some(c.sent + c.recv).filter(|b| *b > 0),
                    note: c.outcome(),
                    request: String::new(),
                    unnamed: false,
                });
            }
        }
        for d in &r.refusals.events {
            let reason = plain_reason(&d.reason);
            let proto = d.kind.as_str();
            let i = link_to(&mut net, &d.host, 0, proto, Verdict::Blocked, &reason);
            let link = &mut net.links[i];
            link.conns += 1;
            link.seen = link.seen.max(d.at.map(app_time).unwrap_or(f64::MIN));
            if let Some(at) = d.at {
                events.push(NetEvent {
                    aside,
                    record: r.id.clone(),
                    t: app_time(at),
                    at,
                    project: home.clone(),
                    run: rid.clone(),
                    source: home.clone(),
                    host: d.host.clone(),
                    port: d.port,
                    proto: proto.into(),
                    verdict: Verdict::Blocked,
                    bytes: None,
                    note: reason,
                    request: d.request.clone(),
                    unnamed: d.unnamed,
                });
            }
        }
    }
    // The other runs of the last day. A record shown above is read live and is not counted twice.
    let since = SystemTime::now() - NETWORK_WINDOW;
    for run in parts.day.iter().filter(|run| !run.setup && !focus.iter().any(|r| r.id == run.record)) {
        let project = parts
            .projects
            .iter()
            .find(|p| p.project.path == run.path || p.project.forks.iter().any(|f| f.path == run.path))
            .map(|p| p.project.name.clone())
            .or_else(|| parts.runs.find(&run.record).map(|r| r.project.clone()))
            .unwrap_or_else(|| owner_of(&run.path, ""));
        let event = |at, host: &str, port, proto: &str, verdict, bytes, note: String, request, unnamed| NetEvent {
            request,
            aside: false,
            record: run.record.clone(),
            t: app_time(at),
            at,
            project: project.clone(),
            run: run.record.clone(),
            source: project.clone(),
            host: host.to_string(),
            port,
            proto: proto.to_string(),
            verdict,
            bytes,
            note,
            unnamed,
        };
        let mut allowed = 0;
        for c in run.conns.iter().filter(|c| c.at.is_some_and(|at| at >= since)) {
            let verdict = if c.attributed { Verdict::Allowed } else { Verdict::Unknown };
            allowed += c.attributed as u64;
            events.push(event(c.at.unwrap_or(since), &c.host, c.port, &c.proto, verdict, Some(c.sent + c.recv).filter(|b| *b > 0), c.outcome(), String::new(), false));
        }
        let denials: Vec<Refused> = run.denials.iter().filter(|d| d.at.is_none_or(|at| at >= since)).cloned().collect();
        for d in &denials {
            if let Some(at) = d.at {
                events.push(event(at, &d.host, d.port, &d.kind, Verdict::Blocked, None, plain_reason(&d.reason), d.request.clone(), d.unnamed));
            }
        }
        if allowed == 0 && denials.is_empty() {
            continue;
        }
        net.past.push(NetSource {
            totals: NetTotals { connections: Some(allowed), incomplete: run.partial, ..Default::default() },
            refusals: Refusals { session: run.session.clone(), started: run.started, through: run.through, events: denials, ..Default::default() },
            record: run.record.clone(),
            name: project.clone(),
            detail: run.path.clone(),
            project,
            run: run.record.clone(),
            agent: run.agent.clone(),
            ..Default::default()
        });
    }
    net.kept = parts.kept_traffic.clone();
    events.sort_by_key(|item| std::cmp::Reverse(item.at));
    net.blocks = events.iter().filter(|e| !e.aside && e.verdict == Verdict::Blocked).take(400).cloned().collect();
    // Scope is chosen after publication. A global prefix can hide every
    // connection of a quieter project. Only the separate drawer pages in.
    let mut inspected = 0;
    let wanted = RECORD_ROWS.load(Ordering::Relaxed);
    events.retain(|event| {
        if !event.aside {
            return true;
        }
        inspected += 1;
        inspected <= wanted
    });
    if inspected > wanted {
        events.shrink_to_fit();
    }
    net.log = Arc::new(events.into());
    net.last_activity = match (live, focus[..primary].first()) {
        (0, Some(r)) => r.started.or_else(|| parts.runs.find(&r.id).map(|x| x.started)),
        _ => None,
    };
    w.net = net;
}

// ---- projects ----

pub fn has_tasks(path: &str) -> bool {
    let agent = Path::new(path).join(".agent");
    agent.join("tasks").is_dir() || agent.join("project.yaml").is_file()
}

fn is_project(path: &str) -> bool {
    lists(path) && has_tasks(path)
}

/// Skips the scratch repositories tests leave in coop's records, and fork
/// checkouts, which their parent project already lists.
fn lists(path: &str) -> bool {
    // The Mac's own temporary folders, not a person's `~/tmp/api` or `~/work/private/api`.
    let temp = ["/tmp/", "/private/", "/var/folders/"].iter().any(|t| path.starts_with(t))
        || ["/.cache/", "/.local/state/"].iter().any(|t| path.contains(t));
    let fork = Path::new(path).parent().and_then(|d| d.file_name()).is_some_and(|n| n.to_string_lossy().ends_with("-forks"));
    !temp && !fork
}

fn mtime(path: &Path) -> u128 {
    std::fs::metadata(path)
        .and_then(|m| m.modified())
        .ok()
        .and_then(|t| t.duration_since(SystemTime::UNIX_EPOCH).ok())
        .map(|d| d.as_millis())
        .unwrap_or(0)
}

fn open_decision(task: &Value) -> Option<OpenDecision> {
    let all = task["decisions"].as_array();
    let (number, d) = match all {
        Some(items) => {
            let (ix, d) = items.iter().enumerate().find(|(_, d)| !flag(d, "answered"))?;
            (Some(ix + 1), d)
        }
        None => (None, task.get("decision").filter(|d| d.is_object() && !flag(d, "answered"))?),
    };
    let options = |d: &Value| list(d, "options").iter().filter_map(Value::as_str).map(String::from).collect::<Vec<_>>();
    let mut open = OpenDecision {
        question_key: text(d, "question_key"),
        number,
        question: text(d, "question"),
        why: text(d, "why"),
        total: all.map_or(1, Vec::len),
        options: options(d),
        recommendation: text(d, "recommendation"),
        recommended: text(d, "recommended"),
        ..Default::default()
    };
    if let Some(items) = all.filter(|items| items.len() > 1) {
        open.all = items
            .iter()
            .enumerate()
            .map(|(ix, d)| Question {
                question_key: text(d, "question_key"),
                number: ix + 1,
                question: text(d, "question"),
                why: text(d, "why"),
                options: options(d),
                recommendation: text(d, "recommendation"),
                recommended: text(d, "recommended"),
                answered: flag(d, "answered"),
                answer: text(d, "answer"),
                answer_source: text(d, "answer_source"),
            })
            .collect();
        open.answered = items.iter().filter(|d| flag(d, "answered")).count();
    }
    if !open.all.is_empty() || !open.question_key.is_empty() {
        open.body = format!("# {}\n\n{}", open.question, open.why);
    }
    Some(open)
}

// Status can also report queues outside this checkout for assigned work. A queue coop says
// belongs to forks keeps their names, so the New task form names it by them, never by its path.
fn destinations(project: &str, queues: &[Value]) -> (Vec<(String, bool)>, BTreeMap<String, Vec<String>>) {
    let mut forks = BTreeMap::new();
    let listed = queues
        .iter()
        .filter_map(|q| {
            let label = q["label"].as_str()?;
            let path = Path::new(label);
            if label.is_empty()
                || !path.components().all(|p| matches!(p, std::path::Component::Normal(_)))
                || Path::new(project).join(path) != Path::new(q["root"].as_str()?)
            {
                return None;
            }
            let names: Vec<String> = list(q, "forks").iter().filter_map(|f| f.as_str().filter(|f| !f.is_empty()).map(str::to_owned)).collect();
            if !names.is_empty() {
                forks.insert(label.to_owned(), names);
            }
            Some((label.to_owned(), text(q, "error").is_empty() && q["counts"].is_object()))
        })
        .collect();
    (listed, forks)
}

/// The saved work that names this task. One whose session asked to finish it goes first. A
/// commit alone names no queue, so an id is enough there.
fn saved_for(saved: &[Value], task: &Task) -> Option<SavedWork> {
    let names = |finished: bool| {
        saved.iter().find(|row| {
            list(row, "tasks").iter().any(|t| {
                let queue = text(t, "queue");
                flag(t, "finished") == finished && text(t, "id") == task.id && (queue.is_empty() || Path::new(&task.path).starts_with(&queue))
            })
        })
    };
    let row = names(true).or_else(|| names(false))?;
    Some(SavedWork { checkout: text(row, "checkout"), reason: text(row, "reason"), approval: flag(row, "approval"), landed: flag(row, "landed") })
}

pub(crate) fn tasks_from(v: &Value) -> (Vec<Task>, [u32; 4]) {
    let mut counts = [0u32; 4];
    for q in list(v, "queues") {
        if text(q, "error").is_empty()
            && let Some(c) = q.get("counts")
        {
            counts[0] += number(c, "todo") as u32;
            counts[1] += number(c, "in_progress") as u32;
            counts[2] += number(c, "blocked") as u32;
            counts[3] += number(c, "done") as u32;
        }
    }
    // co:op resolves a dependency across queues only when exactly one task matches.
    // A waiting card names the task it waits for by that task's title.
    let tasks = list(v, "tasks");
    let archived = list(v, "loading_archive");
    let mut dependencies = HashMap::with_capacity(tasks.len() + archived.len());
    for id in archived.iter().filter_map(Value::as_str) {
        dependencies.entry(id).and_modify(|entry| *entry = (None, None)).or_insert((Some("done"), None));
    }
    for task in tasks {
        if let Some(id) = task["id"].as_str() {
            let entry = (task["state"].as_str(), task["title"].as_str().filter(|t| !t.is_empty()));
            dependencies.entry(id).and_modify(|entry| *entry = (None, None)).or_insert(entry);
        }
    }
    let saved = list(v, "saved_work");
    let mut cards = Vec::with_capacity(tasks.len());
    let task_state = |v: &Value| match v["state"].as_str()? {
        "todo" => Some(TaskState::Todo),
        "in_progress" => Some(TaskState::InProgress),
        "blocked" => Some(TaskState::Blocked),
        "done" => Some(TaskState::Done),
        _ => None,
    };
    for t in tasks {
        let Some(state) = task_state(t) else { continue };
        // A task a fork works on names that fork and the phase of its work.
        let fork = t.get("fork").map(|f| text(f, "name")).filter(|name| !name.is_empty());
        let subtasks: Vec<(bool, String)> =
            list(t, "subtasks").iter().map(|s| (flag(s, "done"), text(s, "text"))).filter(|s| !template_line(&s.1)).collect();
        let ticked = subtasks.iter().filter(|s| s.0).count() as u32;
        let mut task = Task {
            id: text(t, "id"),
            title: text(t, "title"),
            state,
            path: text(t, "path"),
            done: ticked,
            total: subtasks.len() as u32,
            waits: None,
            needs_answer: false,
            worker: None,
            docs: None,
            fork,
            phase: text(t, "phase"),
            subtasks,
            more: TaskMore::default(),
        };
        task.more.queue = text(t, "queue_label");
        task.more.priority = text(t, "priority");
        task.more.rank = t.get("rank").and_then(|v| v.as_u64()).unwrap_or(0) as u32;
        if matches!(state, TaskState::Todo | TaskState::InProgress) {
            task.more.needs_host = Some(text(t, "needs_host")).filter(|why| !why.trim().is_empty());
        }
        task.more.labels = list(t, "labels").iter().filter_map(|l| l.as_str().map(str::to_string)).collect();
        // Named inside the task's screenshots/ folder; ordered by the whole path, as the panel reads them.
        let shots = list(t, "screenshots");
        if !shots.is_empty() {
            let dir = Path::new(&task.path).join("screenshots");
            task.more.shots = shots
                .iter()
                .filter_map(Value::as_str)
                .map(|s| Shot { path: dir.join(s).to_string_lossy().into_owned(), key: None })
                .collect();
            task.more.shots.sort_by(|a, b| a.path.cmp(&b.path));
        }
        task.more.changed = time_of(t, "updated_at");
        if state == TaskState::Blocked {
            task.more.decision = open_decision(t).map(Arc::new);
            task.needs_answer = task.more.decision.is_some();
        }
        if let Some(s) = t.get("standing").filter(|s| s.is_object()) {
            let standing = Standing {
                section: text(s, "section"),
                reason: text(s, "reason"),
                agent: text(s, "agent"),
                since: time_of(s, "since"),
                failure: text(s, "failure"),
            };
            // Someone works on it now, in a loop, a fork or a session coop did not start.
            if state == TaskState::InProgress && standing.section == "now" && !standing.agent.is_empty() {
                task.worker = Some(standing.agent.clone());
            }
            task.more.standing = Some(standing);
        }
        if state == TaskState::InProgress {
            task.more.saved = saved_for(saved, &task);
        }
        task.more.state_periods = list(t, "state_periods")
            .iter()
            .filter_map(|p| {
                let period =
                    StatePeriod { state: task_state(p)?, since: time_of(p, "since")?, until: time_of(p, "until"), filed: flag(p, "filed") };
                period.until.map_or(period.state == state, |end| end >= period.since).then_some(period)
            })
            .collect();
        task.more.blocked_periods = list(t, "blocked_periods")
            .iter()
            .filter_map(|b| Some(BlockedPeriod { since: time_of(b, "since")?, until: time_of(b, "until") }))
            .collect();
        task.more.stopped = t.get("loop").is_some_and(|l| !text(l, "stopped_at").is_empty());
        if state == TaskState::Todo
            && let Some(on) = t["waits_on"].as_str().filter(|s| !s.is_empty())
        {
            let (status, title) = dependencies.get(on).copied().unwrap_or_default();
            if status != Some("done") {
                task.more.waits_on = Some(on.to_string());
                task.waits = Some(format!("for {}", title.unwrap_or(on)));
            }
        }
        if state == TaskState::Todo
            && let Some(at) = time_of(t, "not_before").filter(|at| *at > SystemTime::now())
        {
            task.more.not_before = Some(at);
            let same_day = local_day(at) == local_day(SystemTime::now());
            task.waits = Some(if same_day { format!("until {}", &clock(at)[..5]) } else { format!("until {}", crate::model::day_at(at)) });
        }
        cards.push(task);
    }
    // The board pages the cards. Keep the full list for search and the timeline.
    cards.sort_by(|a, b| {
        a.state.index().cmp(&b.state.index()).then_with(|| if a.state == TaskState::Done { b.id.cmp(&a.id) } else { a.id.cmp(&b.id) })
    });
    (cards, counts)
}

/// A backlog idea and a task can have the same folder name in two queues.
/// Keep the common, unambiguous ids usable in links and commit trailers.
fn qualify_collisions(tasks: &mut [Task], backlog: &mut [Task], archived: &[Value]) -> HashSet<String> {
    let mut seen = HashSet::with_capacity(tasks.len() + backlog.len() + archived.len());
    let mut collisions = HashSet::new();
    for id in archived.iter().filter_map(Value::as_str).chain(tasks.iter().chain(backlog.iter()).map(|t| task_target(&t.id).1)) {
        if !seen.insert(id) {
            collisions.insert(id.to_owned());
        }
    }
    if collisions.is_empty() {
        return collisions;
    }
    for t in tasks.iter_mut().chain(backlog.iter_mut()) {
        if collisions.contains(&t.id) && !t.more.queue.is_empty() {
            t.id = format!("{}/{}", t.more.queue, t.id);
        }
    }
    collisions
}

fn qualify_cards(tasks: &mut [Task], backlog: &mut [Task], status: &Value, runs: &mut [Running]) {
    let collisions = qualify_collisions(tasks, backlog, list(status, "loading_archive"));
    if collisions.is_empty() || runs.is_empty() {
        return;
    }
    // Runs carry the bare id. Only co:op's validated execution binding can say
    // which of the identically named cards is actually being worked on.
    for t in list(status, "tasks").iter().filter(|t| t["id"].as_str().is_some_and(|id| collisions.contains(id))) {
        for execution in list(t, "executions") {
            if let Some(id) = execution["Record"]["id"].as_str()
                && let Some(run) = runs.iter_mut().find(|r| r.id == id)
            {
                run.task = format!("{}/{}", text(t, "queue_label"), text(t, "id"));
            }
        }
    }
}

fn forks_from(workspaces: &[Value], approvals: &Value) -> Vec<Fork> {
    let mut forks = Vec::new();
    for ws in workspaces {
        let Some(status) = ws.get("status") else { continue };
        let tasks = &status["tasks"];
        // CLI task counts fold reviewing and ready into done. Its phase
        // breakdown distinguishes a pending review from a passed one.
        let phases = status.get("phases").filter(|v| v.is_object());
        let counts = phases.unwrap_or(tasks);
        let state = text(status, "state");
        let detached = flag(status, "detached_running");
        let changed = time_of(status, "updated_at");
        let path = text(ws, "path");
        let approval = approvals
            .get(path.as_str())
            .filter(|a| a.is_object())
            .map(|a| Box::new(Pending { reason: text(a, "reason"), refused: flag(a, "refused"), runs_on_approval: flag(a, "runs_on_approval"), ..Default::default() }));
        forks.push(Fork {
            name: text(ws, "name"),
            path,
            approval,
            running: detached || number(status, "active_sandboxes") > 0,
            detached,
            launch_wait: list(status, "launch_wait").iter().filter_map(Value::as_str).collect::<Vec<_>>().join("\n"),
            requested_changes: text(&status["requested_changes"], "state"),
            todo: number(tasks, "todo") as u32,
            in_progress: number(counts, "in_progress") as u32,
            reviewing: number(counts, "reviewing") as u32,
            done: number(counts, if phases.is_some() { "ready" } else { "done" }) as u32,
            blocked: number(counts, "blocked") as u32,
            candidate: flag(status, "candidate"),
            task_generation: text(status, "task_generation"),
            dev_server: ws.get("dev_server").and_then(Value::as_bool),
            error: if state == "idle" { text(status, "start_error") } else { text(status, "loop_error") },
            state,
            isolated: flag(status, "isolated"),
            drift: text(status, "drift"),
            drift_line: text(status, "drift_line"),
            agent: text(status, "agent"),
            branch: text(status, "branch"),
            added: number(status, "insertions") as u32,
            removed: number(status, "deletions") as u32,
            uncommitted: flag(status, "uncommitted"),
            updated_at: changed,
            last_checks: status.get("last_checks").and_then(LastChecks::from_json),
            ..Default::default()
        });
    }
    forks
}

/// The task commits of the last 15 days in `head`, which may be a range.
fn load_commits(path: &str, head: &str) -> Option<Vec<Commit>> {
    let mut commits = task_headers(path, head)?;
    count_changes(path, &mut commits, &mut Changed::new(), true).then_some(commits)
}

/// The task commits of the last 15 days in `head`, without what they changed.
fn task_headers(path: &str, head: &str) -> Option<Vec<Commit>> {
    read_log(path, &["--since=15 days ago", "--regexp-ignore-case", "--grep=^Coop-Task:"], head, true)
}

/// A commit's totals and the three paths shown on its card. Its sha fixes them, so a reader keeps
/// them across passes instead of diffing the same commits again.
#[derive(Default)]
struct Changes {
    files: u32,
    added: u32,
    removed: u32,
    list: Vec<FileChange>,
}

type Changed = HashMap<String, Changes>;

/// Fills in each commit's files and line counts from `known`, after one numstat read of the
/// commits it lacks, which it then keeps. False when that read failed.
fn count_changes(path: &str, commits: &mut [Commit], known: &mut Changed, include_top: bool) -> bool {
    let mut missing: Vec<&str> = commits.iter().map(|c| c.sha.as_str()).filter(|sha| !known.contains_key(*sha)).collect();
    if !missing.is_empty() {
        missing.sort_unstable();
        missing.dedup();
        // git log prints no diff for a merge by default. Against its first parent, a merge counts
        // the lines it brought onto the branch, as GitHub counts them.
        let mut args = vec!["log", "--no-walk=unsorted", "--numstat", "--diff-merges=first-parent", "--no-textconv", "--no-ext-diff"];
        args.push("--format=%x1e%H");
        args.extend(missing);
        args.push("--");
        let Some(out) = crate::git::read(path, &args) else { return false };
        let mut at: Option<&str> = None;
        for line in out.lines() {
            if let Some(sha) = line.strip_prefix('\x1e') {
                known.entry(sha.trim().to_string()).or_default();
                at = Some(sha.trim());
                continue;
            }
            let mut cols = line.splitn(3, '\t');
            let (Some(added), Some(removed), Some(file)) = (cols.next(), cols.next(), cols.next()) else { continue };
            let Some(c) = at.and_then(|sha| known.get_mut(sha)) else { continue };
            // A binary file has "-" for both counts.
            let counts = added.parse().ok().zip(removed.parse().ok());
            let (a, r) = counts.unwrap_or((0, 0));
            c.files += 1;
            c.added += a;
            c.removed += r;
            keep_busiest(&mut c.list, counts, || renamed_to(file));
        }
    }
    for c in commits.iter_mut() {
        let Some(k) = known.get(&c.sha) else { return false };
        (c.files, c.added, c.removed) = (k.files, k.added, k.removed);
        if include_top {
            c.top = k.list.clone();
        }
    }
    true
}

/// How many commits the Review list reads from a project's history at a time.
const LOG_PAGE: usize = 60;

/// Up to `count` commits of `head`'s history after its newest `skip`, task commits or not, with
/// what they changed taken from `known` where it has it.
fn load_log(path: &str, head: &str, skip: usize, count: usize, known: &mut Changed) -> Option<Vec<Commit>> {
    let (skip, count) = (format!("--skip={skip}"), format!("--max-count={count}"));
    let mut commits = read_log(path, &[&skip, &count], head, false)?;
    // The Review list shows totals only.
    count_changes(path, &mut commits, known, false).then_some(commits)
}

/// How many commits on top of `page`, the first page read after HEAD moved, are new, when the rest
/// of the page is how the list read before begins. A list scrolled far back then keeps its place
/// and costs one page to bring up to date. A rebase or a reset reads the list again from the top.
fn new_on_top(page: &[Commit], before: &[Commit]) -> Option<usize> {
    let at = page.iter().position(|c| Some(&c.sha) == before.first().map(|b| &b.sha))?;
    let rest = &page[at..];
    (rest.len() <= before.len() && rest.iter().zip(before).all(|(a, b)| a.sha == b.sha)).then_some(at)
}

/// One header a commit: what it is and who wrote it. `count_changes` reads what it changed.
fn read_log(path: &str, filter: &[&str], head: &str, tasks_only: bool) -> Option<Vec<Commit>> {
    let format = "--format=%H%x1f%ct%x1f%s%x1f%(trailers:key=Coop-Task,valueonly,separator=%x1d)%x1f%at%x1f%an\
                  %x1f%(trailers:key=Co-Authored-By,valueonly,separator=%x1d)";
    let mut args = vec!["log"];
    args.extend_from_slice(filter);
    args.extend([format, head, "--"]);
    let out = crate::git::read(path, &args)?;
    let mut commits: Vec<Commit> = Vec::new();
    for line in out.lines() {
        let f: Vec<&str> = line.split('\x1f').collect();
        if f.len() < 7 || (tasks_only && f[3].trim().is_empty()) {
            continue;
        }
        let (Ok(secs), Ok(written)) = (f[1].parse::<u64>(), f[4].parse::<u64>()) else { continue };
        // A trailer's value is a name and an address. The card shows the name.
        let name = |v: &str| v.split_once(" <").map_or(v, |(n, _)| n).trim().to_string();
        commits.push(Commit {
            sha: f[0].to_string(),
            at: SystemTime::UNIX_EPOCH + Duration::from_secs(secs),
            subject: f[2].to_string(),
            // A commit that names two tasks is listed under the first: joined, the two ids read
            // as one task that does not exist. It is the closing commit of the others too.
            task: f[3].split('\x1d').map(str::trim).find(|id| !id.is_empty()).unwrap_or("").to_string(),
            also: f[3].split('\x1d').map(str::trim).filter(|id| !id.is_empty()).skip(1).map(String::from).collect(),
            files: 0,
            added: 0,
            removed: 0,
            authored: SystemTime::UNIX_EPOCH + Duration::from_secs(written),
            author: f[5].to_string(),
            coauthors: f[6].split('\x1d').map(name).filter(|n| !n.is_empty()).collect(),
            top: Vec::new(),
            release: None,
            landed: None,
            fork: None,
        });
    }
    Some(commits)
}

/// The path after a rename, from numstat's "old => new" or "dir/{old => new}/file".
fn renamed_to(file: &str) -> String {
    // Git quotes a path with a tab, a quote or a byte outside ASCII: "caf\303\251".
    let file = crate::model::git_path(file);
    let file = file.as_str();
    if let (Some(open), Some(close)) = (file.find('{'), file.rfind('}'))
        && let Some((_, new)) = file.get(open + 1..close).and_then(|inner| inner.split_once(" => "))
    {
        // "{a => }/x" moves a file up a folder, which leaves a doubled slash.
        return format!("{}{new}{}", &file[..open], &file[close + 1..]).replace("//", "/");
    }
    file.split_once(" => ").map_or(file, |(_, new)| new).to_string()
}

/// Where each commit has gone: the earliest tag that holds it, else whether the branch's
/// upstream has it. Two calls for the whole list.
fn release_states(path: &str, head: &str, shas: &[String]) -> HashMap<String, Release> {
    let mut states = HashMap::new();
    if shas.is_empty() {
        return states;
    }
    // Only tags shaped like a release name one: a repository also tags its parts ("runner-v0.32.0"),
    // and the earliest tag that held a commit was often one of those.
    let mut args = vec!["name-rev", "--tags", "--refs=v[0-9]*.[0-9]*.[0-9]*", "--refs=[0-9]*.[0-9]*.[0-9]*", "--name-only"];
    args.extend(shas.iter().map(String::as_str));
    // One name a line, in the order asked: "v1.2.0~3", or "undefined" when no tag holds it.
    if let Some(names) = crate::git::read(path, &args) {
        for (sha, name) in shas.iter().zip(names.lines()) {
            let tag = name.trim().trim_start_matches("tags/").split(['~', '^']).next().unwrap_or("");
            if is_release(tag) {
                states.insert(sha.clone(), Release::In(tag.to_string()));
            }
        }
    }
    // A branch that follows no remote branch has pushed what any remote branch holds.
    let range = format!("@{{upstream}}..{head}");
    let ahead = crate::git::read(path, &["rev-list", &range, "--"]).or_else(|| {
        // With no remote branch at all there is nothing a commit could have been pushed to.
        crate::git::read(path, &["for-each-ref", "--count=1", "refs/remotes"]).filter(|refs| !refs.trim().is_empty())?;
        crate::git::read(path, &["rev-list", head, "--not", "--remotes", "--"])
    });
    if let Some(ahead) = ahead {
        let ahead: HashSet<&str> = ahead.lines().map(str::trim).collect();
        for sha in shas {
            let state = if ahead.contains(sha.as_str()) { Release::NotPushed } else { Release::Pushed };
            states.entry(sha.clone()).or_insert(state);
        }
    }
    states
}

/// How far back a release gets its commit and task counts: the timeline's widest zoom.
const RELEASES_COUNTED: Duration = Duration::from_secs(180 * 86_400);

/// A semantic version, with or without a leading "v": 17.1.0, v3.0.0-rc.1, 2.0.0+build.5.
fn is_release(name: &str) -> bool {
    let name = name.strip_prefix('v').unwrap_or(name);
    let (rest, build) = name.split_once('+').map_or((name, None), |(r, b)| (r, Some(b)));
    let (core, pre) = rest.split_once('-').map_or((rest, None), |(c, p)| (c, Some(p)));
    let ids = |s: &str| s.split('.').all(|id| !id.is_empty() && id.chars().all(|c| c.is_ascii_alphanumeric() || c == '-'));
    let parts: Vec<&str> = core.split('.').collect();
    parts.len() == 3
        && parts.iter().all(|p| !p.is_empty() && p.chars().all(|c| c.is_ascii_digit()))
        && pre.is_none_or(ids)
        && build.is_none_or(ids)
}

/// The release tags in `git for-each-ref refs/tags` output, oldest first: name, when it was cut
/// (an annotated tag's tagger date, else its commit's time) and the commit it names.
fn release_tags(out: &str) -> Vec<(String, SystemTime, String)> {
    let mut tags = Vec::new();
    for line in out.lines() {
        let f: Vec<&str> = line.split('\x1f').collect();
        let [refname, kind, tagged, peeled_at, committed, object, peeled_kind, peeled] = f[..] else { continue };
        let Some(name) = refname.strip_prefix("refs/tags/").filter(|n| is_release(n)) else { continue };
        // An annotated tag names its commit through the tag object.
        let (commit, at) = match kind {
            "commit" => (object, committed),
            "tag" if peeled_kind == "commit" => (peeled, if tagged.is_empty() { peeled_at } else { tagged }),
            _ => continue,
        };
        let Ok(secs) = at.trim().parse::<u64>() else { continue };
        tags.push((name.to_string(), SystemTime::UNIX_EPOCH + Duration::from_secs(secs), commit.to_string()));
    }
    // Tags cut in the same second are in version order: as text, v0.15.0 came before v0.9.0.
    tags.sort_by(|a, b| a.1.cmp(&b.1).then_with(|| version_order(&a.0).cmp(&version_order(&b.0))).then_with(|| a.0.cmp(&b.0)));
    tags
}

/// A release name's place among others: its three numbers, then a prerelease before the release.
fn version_order(name: &str) -> (Vec<u64>, bool) {
    let name = name.strip_prefix('v').unwrap_or(name);
    let rest = name.split_once('+').map_or(name, |(r, _)| r);
    let (core, pre) = rest.split_once('-').map_or((rest, None), |(c, p)| (c, Some(p)));
    (core.split('.').map(|n| n.parse().unwrap_or(0)).collect(), pre.is_none())
}

/// The commits in `from..to`, or all of `to` with no release before it, and the distinct
/// Coop-Task trailers they carry.
fn release_counts(path: &str, from: Option<&str>, to: &str) -> Option<(u32, TaskIds)> {
    let not = from.map(|f| format!("^{f}"));
    let mut args = vec!["rev-list", "--format=%x1e%(trailers:key=Coop-Task,valueonly,separator=%x1f)", to];
    args.extend(not.as_deref());
    args.push("--");
    let out = crate::git::read(path, &args)?;
    // Each commit is a "commit <sha>" line, then its trailers on a line of their own.
    let commits = out.lines().filter(|l| l.starts_with("commit ")).count() as u32;
    let tasks: HashSet<String> = out
        .lines()
        .filter_map(|l| l.strip_prefix('\x1e'))
        .flat_map(|v| v.split('\x1f'))
        .map(str::trim)
        .filter(|v| !v.is_empty())
        .map(String::from)
        .collect();
    Some((commits, Arc::new(tasks)))
}

/// A project's release tags, read again only when the tags or HEAD have changed, and what each
/// recent release holds, and HEAD since the newest one, kept by the pair of commits they were
/// counted between.
#[derive(Default)]
struct Releases {
    listed: Option<(String, Option<String>)>,
    counted: HashMap<(Option<String>, String), (u32, TaskIds)>,
}

impl Releases {
    /// One `for-each-ref`, and one `rev-list` for each recent release and for HEAD since the
    /// newest release, unless counted already. The tags, and the trailers on HEAD since the newest
    /// tag, when either changed since the last read.
    fn read(&mut self, path: &str, head: Option<&str>) -> Option<(Vec<Tag>, Option<TaskIds>)> {
        let format = "--format=%(refname)%1f%(objecttype)%1f%(taggerdate:unix)%1f%(*committerdate:unix)%1f%(committerdate:unix)\
                      %1f%(objectname)%1f%(*objecttype)%1f%(*objectname)";
        let out = crate::git::read(path, &["for-each-ref", format, "refs/tags"])?;
        let listed = (out, head.map(String::from));
        if self.listed.as_ref() == Some(&listed) {
            return None;
        }
        let found = release_tags(&listed.0);
        let recent = SystemTime::now() - RELEASES_COUNTED;
        let (mut counted, mut failed) = (HashMap::new(), false);
        let mut count = |key: (Option<String>, String)| {
            let c = self.counted.get(&key).cloned().or_else(|| release_counts(path, key.0.as_deref(), &key.1));
            match &c {
                Some(c) => _ = counted.insert(key, c.clone()),
                None => failed = true,
            }
            c
        };
        let mut tags = Vec::new();
        for (k, (name, at, commit)) in found.iter().enumerate() {
            let before = k.checked_sub(1).map(|b| found[b].2.clone());
            let counts = if *at < recent { None } else { count((before, commit.clone())) };
            tags.push(Tag { name: name.clone(), at: *at, counts });
        }
        // Unreleased: HEAD since the newest tag, read the same way. With no tag, nothing is
        // released yet: all of HEAD.
        let unreleased = head.and_then(|head| count((found.last().map(|last| last.2.clone()), head.to_string())));
        // A count that failed is asked for again on the next pass.
        (self.listed, self.counted) = ((!failed).then_some(listed), counted);
        Some((tags, unreleased.map(|(_, ids)| ids)))
    }
}

/// The main branch: the target of origin/HEAD, else the local main, else master.
fn main_branch(path: &str) -> Option<String> {
    let wanted = ["refs/remotes/origin/HEAD", "refs/heads/main", "refs/heads/master", "refs/remotes/origin/main", "refs/remotes/origin/master"];
    let out = crate::git::read(path, &[&["for-each-ref", "--format=%(refname) %(symref)"][..], &wanted].concat())?;
    main_of(&out, || cloned_from_folder(path))
}

/// Whether the repository at `path` was cloned from a folder on this Mac: its origin is a path,
/// or it borrows another repository's objects. Such a clone's origin can be pointed at the real
/// remote afterwards, and the borrowed objects still say where it came from.
fn cloned_from_folder(path: &str) -> bool {
    let url = crate::git::read(path, &["config", "--get", "remote.origin.url"]).unwrap_or_default();
    if is_folder_url(&url) {
        return true;
    }
    let Some(borrowed) = crate::git::read(path, &["rev-parse", "--git-path", "objects/info/alternates"]) else { return false };
    std::fs::metadata(Path::new(path).join(borrowed.trim())).is_ok_and(|m| m.len() > 0)
}

fn is_folder_url(url: &str) -> bool {
    let url = url.trim();
    url.starts_with('/') || url.starts_with("file://") || url.starts_with('.')
}

/// `main_branch` from its `for-each-ref` output. `from_folder` is asked only when it decides.
fn main_of(refs: &str, from_folder: impl FnOnce() -> bool) -> Option<String> {
    let refs: Vec<(&str, &str)> = refs.lines().map(|l| l.split_once(' ').unwrap_or((l, ""))).collect();
    let origin = refs.iter().find(|r| r.0 == "refs/remotes/origin/HEAD").and_then(|r| r.1.strip_prefix("refs/remotes/origin/"));
    let named = |prefix: &str| ["main", "master"].into_iter().find(|b| refs.iter().any(|r| r.0.strip_prefix(prefix) == Some(b)));
    // A clone made from a folder on this Mac takes that folder's checked-out branch as the
    // remote's HEAD, whatever branch it was. The remote's own main is the main branch there.
    if let (Some(head), Some(main)) = (origin, named("refs/remotes/origin/"))
        && head != "main"
        && head != "master"
        && from_folder()
    {
        return Some(main.to_string());
    }
    origin.or(named("refs/heads/")).map(String::from)
}

/// Each commit's patch id, from one `git log -p` piped into `git patch-id --stable`. A commit
/// with no diff, empty or a merge, has none.
fn patch_ids(path: &str, shas: &[&str]) -> HashMap<String, String> {
    let mut ids = HashMap::new();
    if shas.is_empty() {
        return ids;
    }
    let git_in = |args: &[&str]| crate::git::reader(path, args).map(|mut cmd| {
        cmd.stderr(Stdio::null());
        cmd
    });
    let Ok(mut log) = git_in(&["log", "-p", "--no-color", "--no-ext-diff", "--no-textconv", "--no-walk=unsorted"]) else { return ids };
    let Ok(mut log) = log.args(shas).arg("--").stdin(Stdio::null()).stdout(Stdio::piped()).spawn() else { return ids };
    let out = log.stdout.take().and_then(|from| git_in(&["patch-id", "--stable"]).ok()?.stdin(from).output().ok());
    let _ = log.wait();
    // One "<patch id> <commit>" a line.
    for line in out.map(|o| String::from_utf8_lossy(&o.stdout).into_owned()).unwrap_or_default().lines() {
        if let Some((id, sha)) = line.split_once(' ') {
            ids.insert(sha.to_string(), id.to_string());
        }
    }
    ids
}

/// When each change reached the main branch, walked from main's reflog. Git does not record
/// when a commit joined a branch, and one change reaches main under several shas (a re-sign,
/// a rebase, a cherry-pick), so a change is followed by its patch id.
#[derive(Default)]
struct Landings {
    /// Found once, and asked again only while there is none.
    main: Option<String>,
    /// The newest reflog line read. A reflog entry never changes, so a refresh reads only the
    /// moves after it.
    last: Option<String>,
    /// The patch id of each commit a move touched. A commit with no diff goes by its own sha.
    pids: HashMap<String, String>,
    /// When the current stay on main began, in Unix seconds, by patch id. A change main held
    /// before the first move read has no entry.
    since: HashMap<String, u64>,
}

/// How far back the history reader looks: the same 15 days `load_commits` reads.
const HISTORY_SECS: u64 = 15 * 86_400;

// Most passes see no moves. A missing cursor after a burst of commits or an
// expired reflog needs the full history so the landing window stays complete.
fn landing_log(path: &str, reflog: &str, last: Option<&str>) -> Option<String> {
    let read = |limit: &str| crate::git::read(path, &["log", "-g", "--date=unix", "--format=%H%x1f%gd%x1f%gs", limit, reflog, "--"]);
    if let Some(last) = last {
        const WINDOW: usize = 32;
        let recent = read(&format!("-{WINDOW}"))?;
        if recent.lines().count() < WINDOW || recent.lines().any(|line| line == last) {
            return Some(recent);
        }
    }
    read("--max-count=-1")
}

impl Landings {
    /// Reads the moves of main since the last read, in one reflog call. A move of one new commit
    /// needs nothing more; each other move needs a `rev-list`, and their commits' patch ids come
    /// in one batch. Says whether a move was read.
    fn read(&mut self, path: &str) -> bool {
        if self.main.is_none() {
            self.main = main_branch(path);
        }
        let Some(main) = &self.main else { return false };
        let reflog = format!("refs/heads/{main}");
        let Some(out) = landing_log(path, &reflog, self.last.as_deref()) else { return false };
        // The new commit, the move's time from "main@{<seconds>}", and its reason; oldest first.
        let moves: Vec<(&str, &str, u64, &str)> = out
            .lines()
            .rev()
            .filter_map(|line| {
                let mut f = line.splitn(3, '\x1f');
                let (sha, selector, reason) = (f.next()?, f.next()?, f.next()?);
                let at = selector.rsplit_once("@{")?.1.strip_suffix('}')?.parse().ok()?;
                Some((line, sha, at, reason))
            })
            .collect();
        let from = match self.last.as_deref().and_then(|last| moves.iter().rposition(|m| m.0 == last)) {
            Some(k) => k + 1,
            None => {
                // The first read, or the reflog was cut: walk the window again. The oldest entry
                // has no move before it to compare with, so what it holds has no landing time.
                self.since.clear();
                let cutoff = (unix(SystemTime::now()).max(0) as u64).saturating_sub(HISTORY_SECS);
                moves.iter().position(|m| m.2 >= cutoff).unwrap_or(moves.len()).max(1)
            }
        };
        let parents_out: String;
        let mut changes: Vec<(u64, Vec<String>, Vec<String>)> = Vec::new();
        // A move with one of these reasons adds one commit on the move before it, unless a tool
        // wrote the reason itself: a re-sign rewrites hundreds of commits under "commit:". So the
        // new commit's parents are read, in one call, and the reason is trusted only when the
        // move before is one of them.
        let one = ["commit:", "commit (initial):", "commit (cherry-pick):", "cherry-pick:"];
        let single: Vec<&str> = (from..moves.len()).filter(|k| one.iter().any(|r| moves[*k].3.starts_with(r))).map(|k| moves[k].1).collect();
        let parents: HashMap<&str, Vec<&str>> = if single.is_empty() {
            HashMap::new()
        } else {
            let mut args = vec!["rev-list", "--no-walk=unsorted", "--parents"];
            args.extend(&single);
            args.push("--");
            parents_out = crate::git::read(path, &args).unwrap_or_default();
            parents_out.lines().filter_map(|l| l.split_once(' ').or(Some((l, "")))).map(|(sha, rest)| (sha, rest.split(' ').collect())).collect()
        };
        for k in from..moves.len() {
            let ((_, before, ..), (_, sha, at, reason)) = (moves[k - 1], moves[k]);
            let (added, removed) = if reason.starts_with("commit (amend):") {
                (vec![sha.to_string()], vec![before.to_string()])
            } else if one.iter().any(|r| reason.starts_with(r)) && parents.get(sha).is_some_and(|p| p.contains(&before)) {
                (vec![sha.to_string()], Vec::new())
            } else if sha == before {
                continue;
            } else {
                // "<" marks what only the move before had, ">" what only this one has. Commits older
                // than the window are left out: none of them is on the timeline.
                let range = format!("{before}...{sha}");
                let Some(out) = crate::git::read(path, &["rev-list", "--left-right", "--since=15 days ago", &range, "--"]) else {
                    continue;
                };
                let side = |mark: char| out.lines().filter_map(|l| l.strip_prefix(mark)).map(String::from).collect::<Vec<_>>();
                (side('>'), side('<'))
            };
            changes.push((at, added, removed));
        }
        let mut unknown: Vec<&str> = changes.iter().flat_map(|c| c.1.iter().chain(&c.2)).map(String::as_str).collect();
        unknown.retain(|sha| !self.pids.contains_key(*sha));
        unknown.sort_unstable();
        unknown.dedup();
        let found = patch_ids(path, &unknown);
        self.pids.extend(found);
        for (at, added, removed) in &changes {
            let key = |sha: &String| self.pids.get(sha).unwrap_or(sha).clone();
            let (added, removed): (HashSet<String>, HashSet<String>) = (added.iter().map(key).collect(), removed.iter().map(key).collect());
            // A change both taken off and put back, as a rebase or a re-sign does, keeps its time.
            for gone in removed.difference(&added) {
                self.since.remove(gone);
            }
            for new in added.difference(&removed) {
                self.since.entry(new.clone()).or_insert(*at);
            }
        }
        self.last = moves.last().map(|m| m.0.to_string());
        from < moves.len()
    }

    /// The commit main is on, from the newest reflog line read.
    fn tip(&self) -> Option<&str> {
        self.last.as_deref().and_then(|line| line.split('\x1f').next())
    }

    /// Where each listed commit is. `branch` is HEAD's full ref name, or "HEAD" when detached.
    /// Off main, one `rev-list` finds the commits main does not have.
    fn place(&self, path: &str, branch: &str, listed: &[(String, SystemTime)]) -> HashMap<String, Landed> {
        let Some(main) = &self.main else { return HashMap::new() };
        let main = format!("refs/heads/{main}");
        let off: HashSet<String> = if branch == main {
            HashSet::new()
        } else {
            // On main when the local branch or the remote's has it: a local main that was not
            // pulled left merged pull requests reading "not on main". A clone can lack either ref.
            let remote = main.replacen("refs/heads/", "refs/remotes/origin/", 1);
            let args = ["rev-list", "--since=15 days ago", "--ignore-missing", "HEAD", "--not", &main, &remote, "--"];
            let Some(out) = crate::git::read(path, &args) else { return HashMap::new() };
            out.lines().map(|l| l.trim().to_string()).collect()
        };
        let name = branch.strip_prefix("refs/heads/").unwrap_or("");
        let place = |sha: &String, at: SystemTime| {
            if off.contains(sha) {
                return Landed::Off(name.to_string());
            }
            // A change whose stay began before the reflog reaches back has its commit time.
            let since = self.since.get(self.pids.get(sha).unwrap_or(sha));
            Landed::Main(since.map_or(at, |s| SystemTime::UNIX_EPOCH + Duration::from_secs(*s)))
        };
        listed.iter().map(|(sha, at)| (sha.clone(), place(sha, *at))).collect()
    }
}

type ForkLog = (String, Vec<(Commit, Option<String>)>);

/// The task commits each fork has that main does not. A fork's workspace is a repository of its
/// own, so its commits are matched to main's by `git patch-id --stable` here, with no fetch
/// between the two.
#[derive(Default)]
struct ForkCommits {
    /// By fork folder: its `rev-parse HEAD origin/HEAD` as last read, and the task commits of
    /// that range with their patch ids. origin/HEAD is the parent commit the fork stands on.
    forks: HashMap<String, ForkLog>,
    /// main's tip as last read, and the commit of each patch id in main's window.
    main: Option<(String, HashMap<String, String>)>,
    /// The patch id of each checkout commit off main, by sha.
    off: HashMap<String, String>,
    /// The fork each fork commit's patch id was seen in. A merge empties the fork's range, and
    /// main's copy still says where it came from.
    seen: HashMap<String, String>,
}

/// What a project's forks add to its commits.
#[derive(Default)]
struct ForkView {
    /// Fork commits whose change neither main nor the checkout's branch has.
    unlanded: Vec<Commit>,
    /// The fork each commit on main came from.
    from: HashMap<String, String>,
    /// For each checkout commit off main whose change main has, main's short sha.
    on_main: HashMap<String, String>,
}

impl ForkCommits {
    /// Reads what changed since the last pass: one `rev-parse` per fork, and only for a fork whose
    /// HEAD or base moved, one `load_commits` over its range and one patch-id listing. main's
    /// window is listed again only when main's tip moves, and its patch ids come from `known` (the
    /// landings' patch ids, by sha) where it has them. A fork whose workspace cannot be read is
    /// left out. Returns what the result depends on, to tell a change, with the result.
    fn read(
        &mut self,
        path: &str,
        main: Option<(&str, &str)>,
        forks: &[(String, String)],
        placed: &HashMap<String, Landed>,
        known: &HashMap<String, String>,
    ) -> (String, ForkView) {
        self.forks.retain(|dir, _| forks.iter().any(|f| &f.1 == dir));
        let mut key = String::new();
        for (name, dir) in forks {
            let Some(refs) = crate::git::read(dir, &["rev-parse", "HEAD", "origin/HEAD", "--"]) else {
                self.forks.remove(dir);
                continue;
            };
            key.push_str(&refs);
            if self.forks.get(dir).is_some_and(|f| f.0 == refs) {
                continue;
            }
            let mut lines = refs.lines().map(str::trim);
            let (Some(head), Some(base)) = (lines.next(), lines.next()) else { continue };
            let Some(commits) = load_commits(dir, &format!("{base}..{head}")) else { continue };
            let shas: Vec<&str> = commits.iter().map(|c| c.sha.as_str()).collect();
            let ids = patch_ids(dir, &shas);
            let commits = commits
                .into_iter()
                .map(|mut c| {
                    c.fork = Some(name.clone());
                    let id = ids.get(&c.sha).cloned();
                    (c, id)
                })
                .collect();
            self.forks.insert(dir.clone(), (refs, commits));
        }
        for (commit, id) in self.forks.values().flat_map(|f| &f.1) {
            if let (Some(id), Some(name)) = (id, &commit.fork) {
                self.seen.insert(id.clone(), name.clone());
            }
        }
        // The checkout's commits off main, with the patch ids not read before.
        let off: HashSet<&str> = placed.iter().filter(|p| matches!(p.1, Landed::Off(_))).map(|p| p.0.as_str()).collect();
        self.off.retain(|sha, _| off.contains(sha.as_str()));
        let unknown: Vec<&str> = off.iter().copied().filter(|sha| !self.off.contains_key(*sha)).collect();
        let found = patch_ids(path, &unknown);
        self.off.extend(found);
        // main's window is needed only to match a fork's or the branch's commits against it.
        if let Some((main, tip)) = main.filter(|_| !self.seen.is_empty() || !self.off.is_empty())
            && self.main.as_ref().is_none_or(|m| m.0 != tip)
        {
            // The task commits in the window load_commits reads, by patch id. The landings have
            // diffed most of them already: a patch id costs a diff, seconds for two weeks of commits.
            let args = ["log", "--format=%H", "--since=15 days ago", "--regexp-ignore-case", "--grep=^Coop-Task:", main, "--"];
            let listed = crate::git::read(path, &args).unwrap_or_default();
            let listed: Vec<&str> = listed.lines().map(str::trim).filter(|l| !l.is_empty()).collect();
            let found = patch_ids(path, &listed.iter().copied().filter(|sha| !known.contains_key(*sha)).collect::<Vec<_>>());
            let id_of = |sha: &str| known.get(sha).or_else(|| found.get(sha)).cloned();
            let window = listed.iter().filter_map(|sha| Some((id_of(sha)?, sha.to_string()))).collect();
            self.main = Some((tip.to_string(), window));
        }
        key.push_str(main.map_or("", |m| m.1));
        let window = self.main.as_ref().map(|m| &m.1);
        let mut view = ForkView::default();
        for (sha, id) in &self.off {
            if let Some(main) = window.and_then(|w| w.get(id)) {
                view.on_main.insert(sha.clone(), main.chars().take(7).collect());
            }
        }
        let on_branch: HashSet<&String> = self.off.values().collect();
        for (commit, id) in self.forks.values().flat_map(|f| &f.1) {
            // Drawn once: a change main or the checkout's branch already has is drawn as that commit.
            let elsewhere = id.as_ref().is_some_and(|id| on_branch.contains(id) || window.is_some_and(|w| w.contains_key(id)));
            if !elsewhere {
                view.unlanded.push(commit.clone());
            }
        }
        for (id, sha) in window.into_iter().flatten() {
            if let Some(name) = self.seen.get(id) {
                view.from.insert(sha.clone(), name.clone());
            }
        }
        (key, view)
    }
}

/// A git worktree's `.git` is a file that points into the main repository's
/// `.git/worktrees/`. This is that repository's folder.
fn worktree_of(path: &str) -> String {
    crate::git::worktree_project(Path::new(path)).and_then(|p| p.into_os_string().into_string().ok()).unwrap_or_default()
}

/// A clone that borrows another repository's objects names them in `objects/info/alternates`.
/// This is that repository's folder, when the objects are a checkout's own `.git/objects`.
fn copy_of(path: &str) -> String {
    let Ok(text) = std::fs::read_to_string(Path::new(path).join(".git/objects/info/alternates")) else { return String::new() };
    text.lines().next().and_then(|line| line.trim().strip_suffix("/.git/objects")).map(str::to_string).unwrap_or_default()
}

// Keep git cherry's patch equivalence, but read the row metadata in the
// same walk. Signature presence, like the branch list, needs no verifier.
fn worktree_changes(path: &str, main: &str) -> Option<Vec<Ahead>> {
    let range = format!("{main}...HEAD");
    let log = crate::git::read(path, &["log", "-z", "--cherry-pick", "--right-only", "--no-merges", "--pretty=raw", &range, "--"])?;
    log.split_terminator('\0').map(worktree_commit).collect()
}

fn worktree_commit(raw: &str) -> Option<Ahead> {
    let (headers, message) = raw.split_once("\n\n").unwrap_or((raw, ""));
    let sha = headers.lines().next()?.strip_prefix("commit ")?;
    if !matches!(sha.len(), 40 | 64) || !sha.bytes().all(|b| b.is_ascii_hexdigit()) {
        return None;
    }
    let committer = headers.lines().find_map(|line| line.strip_prefix("committer "))?;
    let seconds = committer.split_whitespace().rev().nth(1)?.parse().ok()?;
    let at = SystemTime::UNIX_EPOCH.checked_add(Duration::from_secs(seconds))?;
    let signed = headers.lines().any(|line| line.starts_with("gpgsig ") || line.starts_with("gpgsig-sha256 "));
    let subject = message.lines().map(str::trim).find(|s| !s.is_empty()).unwrap_or_default();
    Some(Ahead { sha: sha.to_owned(), subject: subject.to_owned(), signed, at })
}

/// The repository's remotes as (name, every push address one per line), in the order Git lists them. A name Git
/// lists but the app does not pass to Git stays, so the choice still sees it.
fn remotes(path: &str) -> Vec<(String, String)> {
    let names = crate::git::read(path, &["remote"]).unwrap_or_default();
    names
        .lines()
        .filter(|name| !name.is_empty())
        .map(|name| {
            let url = match crate::git::remote_name_ok(name) {
                true => crate::git::read(path, &["remote", "get-url", "--push", "--all", name]).unwrap_or_default().trim().to_string(),
                false => String::new(),
            };
            (name.to_string(), url)
        })
        .collect()
}

// Patch comparisons omit merge commits and equivalent changes. Resolve
// the upstream itself for Actions, even with local commits waiting to push.
fn worktree_upstream(path: &str) -> Option<(String, String)> {
    let live = crate::git::read(path, &["rev-parse", "--revs-only", "@{upstream}", "--symbolic-full-name", "@{upstream}", "--"]).and_then(|refs| {
        let (sha, name) = refs.trim_end().split_once('\n')?;
        Some((name.strip_prefix("refs/remotes/")?.to_owned(), sha.to_owned()))
    });
    live.or_else(|| {
        // The branch's upstream is set, but its remote branch is gone: deleted after a merge and
        // pruned. The pull request is then looked up by the branch the checkout was following.
        let head = crate::git::read(path, &["symbolic-ref", "--quiet", "HEAD"])?;
        let format = "--format=%(upstream:remotename)%0a%(upstream:remoteref)%0a%(objectname)";
        gone_upstream(&crate::git::read(path, &["for-each-ref", format, head.trim()])?)
    })
}

/// The commit of `origin/<this checkout's branch>`, when origin's branches are fetched under their
/// own names: with any other fetch rule that ref could be another remote's or another branch's.
fn worktree_own(path: &str) -> Option<String> {
    let rules = crate::git::read(path, &["config", "--get-regexp", r"^remote\..*\.fetch$"])?;
    if !crate::git::pull_request::origin_refs_are_origins(&rules) {
        return None;
    }
    let head = crate::git::read(path, &["symbolic-ref", "--quiet", "HEAD"])?;
    let branch = head.trim().strip_prefix("refs/heads/")?;
    let sha = crate::git::read(path, &["rev-parse", "--verify", "--quiet", &format!("refs/remotes/origin/{branch}^{{commit}}")])?;
    let sha = Some(sha.trim().to_owned()).filter(|sha| !sha.is_empty())?;
    // A branch of the same name with unrelated work is somebody else's: this checkout's commit
    // and the remote branch must lie on one line of history.
    let on_line = |a: &str, b: &str| crate::git::read(path, &["merge-base", "--is-ancestor", a, b]).is_some();
    (on_line(&sha, "HEAD") || on_line("HEAD", &sha)).then_some(sha)
}

/// The branch a checkout follows by its settings, and the checkout's own tip, from
/// `for-each-ref`'s remote name, remote ref and commit: only a branch of origin. The tip stands
/// for the remote branch's last commit, so a pull request is taken for this checkout's only when
/// GitHub says it ended at this very commit.
fn gone_upstream(out: &str) -> Option<(String, String)> {
    let mut lines = out.lines();
    let (remote, branch, tip) = (lines.next()?, lines.next()?.strip_prefix("refs/heads/")?, lines.next()?);
    // One branch only: a HEAD written by hand as a pattern would list several.
    if lines.next().is_some() {
        return None;
    }
    let sha = tip.len() == 40 && tip.bytes().all(|b| b.is_ascii_hexdigit());
    (remote == "origin" && !branch.is_empty() && sha).then(|| (format!("origin/{branch}"), tip.to_string()))
}

/// What the worktrees of a repository are compared with.
struct Base {
    /// The main branch by its own name.
    name: String,
    /// The commit is origin's copy of that branch, not the local one.
    on_origin: bool,
    /// None when the branch is neither here nor on origin.
    tip: Option<String>,
}

/// The main branch of `repo`, and which copy of it to compare a worktree with. The local branch
/// is where the person lands work, and it holds commits that are not pushed yet, so it wins.
/// Origin's copy stands in when there is no local branch, or when it has all the local one has
/// and more: a main that was fetched and not pulled.
fn worktree_base(repo: &str) -> Base {
    let name = main_branch(repo).unwrap_or_else(|| "main".into());
    let (local, origin) = (format!("refs/heads/{name}"), format!("refs/remotes/origin/{name}"));
    let refs = crate::git::read(repo, &["for-each-ref", "--format=%(refname) %(objectname)", &local, &origin]).unwrap_or_default();
    let tip = |of: &str| refs.lines().find_map(|line| line.strip_prefix(of)?.strip_prefix(' '));
    let (local, origin) = (tip(&local), tip(&origin));
    let on_origin = match (local, origin) {
        (Some(a), Some(b)) => a != b && crate::git::read(repo, &["merge-base", "--is-ancestor", a, b]).is_some(),
        (local, _) => local.is_none(),
    };
    Base { name, on_origin, tip: if on_origin { origin } else { local }.map(String::from) }
}

/// What a linked worktree has that its base branch lacks. None for a folder that is no worktree.
fn worktree_state(path: &str) -> Option<Worktree> {
    let repo = worktree_of(path);
    if repo.is_empty() {
        return None;
    }
    let base = worktree_base(&repo);
    let missing = base.tip.as_ref().and_then(|tip| worktree_changes(path, tip));
    let dirty = crate::git::read(path, &["status", "--porcelain"]).map(|s| !s.trim().is_empty());
    Some(Worktree {
        upstream: worktree_upstream(path),
        own: worktree_own(path),
        base: base.name,
        on_origin: base.on_origin,
        tip: base.tip.unwrap_or_default(),
        unknown: missing.is_none() || dirty.is_none(),
        missing: missing.unwrap_or_default(),
        dirty: dirty.unwrap_or(false),
    })
}

fn read_worktree(live: &Live, path: &str) {
    let Some(read) = worktree_state(path) else { return };
    // Read on every pass over the history and nearly always the same: only a change is published.
    let parts = live.parts.lock().unwrap_or_else(|e| e.into_inner());
    let same = parts.projects.iter().any(|p| p.project.path == path && p.project.worktree.as_ref() == Some(&read));
    drop(parts);
    if !same {
        live.update_parts(Change::Status, |parts| {
            if let Some(p) = parts.projects.iter_mut().find(|p| p.project.path == path) {
                p.project.worktree = Some(read);
            }
        });
    }
}

/// Brings the worktrees' comparisons up to date after HEAD, or the remote branch it follows, moved
/// in these checkouts, each its path and the repository it is a worktree of, if one. The base is read
/// once for a repository, and a worktree is compared again only when the base's commit is another
/// one: a move of main costs two or three git runs and one for each worktree.
/// A worktree that moved itself is read whole.
fn follow_moves(live: &Live, moved: Vec<(String, String)>) {
    // One at a time: a slower pass over an older main must not replace a newer one's result.
    static ONE: Mutex<()> = Mutex::new(());
    let _one = ONE.lock().unwrap_or_else(|e| e.into_inner());
    let mut repos = Vec::new();
    for (path, worktree_of) in moved {
        let repo = if worktree_of.is_empty() {
            path
        } else {
            read_worktree(live, &path);
            worktree_of
        };
        if !repos.contains(&repo) {
            repos.push(repo);
        }
    }
    for repo in repos {
        let base = worktree_base(&repo);
        let Some(tip) = &base.tip else { continue };
        let old: Vec<String> = {
            let parts = live.parts.lock().unwrap_or_else(|e| e.into_inner());
            let trees = parts.projects.iter().filter(|p| p.project.worktree_of == repo);
            // One with no comparison yet is its own reader's to read.
            trees.filter(|p| p.project.worktree.as_ref().is_some_and(|w| w.tip != *tip)).map(|p| p.project.path.clone()).collect()
        };
        let read: HashMap<String, Vec<Ahead>> =
            old.into_iter().filter_map(|path| worktree_changes(&path, tip).map(|missing| (path, missing))).collect();
        if read.is_empty() {
            continue;
        }
        live.update_parts(Change::Status, |parts| {
            for p in &mut parts.projects {
                if let (Some(tree), Some(missing)) = (&mut p.project.worktree, read.get(&p.project.path)) {
                    (tree.base, tree.on_origin, tree.tip) = (base.name.clone(), base.on_origin, tip.clone());
                    tree.missing = missing.clone();
                }
            }
        });
    }
}

/// An add can race the next snapshot, and another queue can own the same bare ID.
pub fn insert_created(p: &mut Project, task: Task) {
    let list = if task.more.backlog { &mut p.backlog } else { &mut p.tasks };
    if !list.iter().any(|t| t.path == task.path) {
        list.push(task);
        qualify_collisions(&mut p.tasks, &mut p.backlog, &[]);
    }
}

/// Shows a change the window has just asked coop for, without waiting for coop's next report,
/// which takes seconds. That report then confirms it, or puts back what coop refused.
pub fn expect(project: &str, change: impl FnOnce(&mut Project)) {
    if let Some(live) = LIVE.get() {
        live.update(|parts| {
            if let Some(p) = parts.projects.iter_mut().find(|p| p.project.name == project) {
                change(&mut p.project);
                p.project.recount();
            }
        });
    }
}

/// Refresh the comparison after syncing or before confirming removal.
pub fn refresh_worktree(path: &str) {
    if let Some(live) = LIVE.get() {
        let path = path.to_string();
        std::thread::spawn(move || read_worktree(live, &path));
    }
}

/// The projects whose older commits are being read, by path, so a list held at its end asks once.
static LOG_READING: Mutex<Vec<String>> = Mutex::new(Vec::new());

/// Older commits are being read for some project now.
pub fn reading_history() -> bool {
    !LOG_READING.lock().unwrap_or_else(|e| e.into_inner()).is_empty()
}

/// Reads the next page of a project's older commits for the Review list. The window calls it
/// while it draws, holding the world, so the parts are locked only in the thread: `Live::update`
/// takes them in the other order.
pub fn more_history(path: &str) {
    let Some(live) = LIVE.get() else { return };
    {
        let mut reading = LOG_READING.lock().unwrap_or_else(|e| e.into_inner());
        if reading.iter().any(|p| p == path) {
            return;
        }
        reading.push(path.to_string());
    }
    let path = path.to_string();
    std::thread::spawn(move || {
        // Released however the thread ends, or the project would never read further this session.
        struct Reading<'a>(&'a str);
        impl Drop for Reading<'_> {
            fn drop(&mut self) {
                LOG_READING.lock().unwrap_or_else(|e| e.into_inner()).retain(|p| p != self.0);
            }
        }
        let _reading = Reading(&path);
        let from = {
            let parts = live.parts.lock().unwrap_or_else(|e| e.into_inner());
            parts.projects.iter().find(|p| p.project.path == path && p.log_more).map(|p| (p.log_head.clone(), p.log.len()))
        };
        if let Some((head, have)) = from {
            match load_log(&path, &head, have, LOG_PAGE + 1, &mut Changed::new()) {
                Some(mut page) => live.update(|parts| {
                    // HEAD moved or the list changed meanwhile: the page is dropped, and asked for again.
                    if let Some(p) = parts.projects.iter_mut().find(|p| p.project.path == path && p.log_head == head && p.log.len() == have) {
                        p.log_more = page.len() > LOG_PAGE;
                        page.truncate(LOG_PAGE);
                        p.log.extend(page);
                    }
                }),
                // The list asks again while it is held at its end: not sooner than this.
                None => std::thread::sleep(Duration::from_secs(30)),
            }
        }
    });
}

fn bare_name(path: &str) -> String {
    Path::new(path).file_name().map(|n| n.to_string_lossy().into_owned()).unwrap_or_else(|| path.to_string())
}

/// The folders the window knows, each with the name of the project it belongs to: a listed
/// project's own folder (`names`) and its forks' folders (`forks`). A project's name is its
/// identity everywhere in the window, so two folders never share one.
#[derive(Default)]
struct Owners {
    names: HashMap<String, String>,
    forks: HashMap<String, String>,
    /// Every name given to a folder since the app started, by folder. A name stays with its
    /// folder while the app runs, and no other folder gets it, even after the first one left the
    /// list: conversations, drafts and open reviews are kept by project name, so a name that
    /// moved to another folder would send a message or a discard to the wrong project.
    given: HashMap<String, String>,
}

static OWNERS: Mutex<Option<Owners>> = Mutex::new(None);

/// The name the window gives a listed project's folder: its last part, or with a parent folder
/// in front when an earlier folder of the list has that name already.
fn project_name(path: &str) -> String {
    let owners = OWNERS.lock().unwrap_or_else(|e| e.into_inner());
    owners.as_ref().and_then(|o| o.names.get(path)).cloned().unwrap_or_else(|| bare_name(path))
}

/// One name for each folder, in the order given: the folder's last part, then with one parent in
/// front ("os/protectorate"), then two, then the whole path. The first folder keeps the short name.
#[cfg(test)]
fn unique_names(paths: &[String]) -> HashMap<String, String> {
    kept_names(paths, &mut HashMap::new())
}

/// `unique_names` that keeps every name in `given` with its folder and gives none of them to
/// another folder; the names it makes are added to `given`.
fn kept_names(paths: &[String], given: &mut HashMap<String, String>) -> HashMap<String, String> {
    let mut taken: HashSet<String> = given.values().cloned().collect();
    let mut names = HashMap::new();
    for path in paths {
        let name = given.get(path).cloned().unwrap_or_else(|| {
            let parts: Vec<&str> = path.split('/').filter(|p| !p.is_empty()).collect();
            (1..=3)
                .map(|n| parts[parts.len().saturating_sub(n)..].join("/"))
                .find(|n| !n.is_empty() && !taken.contains(n))
                .unwrap_or_else(|| path.clone())
        });
        taken.insert(name.clone());
        given.insert(path.clone(), name.clone());
        names.insert(path.clone(), name);
    }
    names
}

/// The project a recorded folder belongs to: the listed project with that folder, or the one
/// whose fork it is. Any other folder gets a label no listed project has, so a run of a temporary
/// checkout named like a project is never listed under that project.
fn owner_label(owners: &Owners, path: &str, recorded: &str) -> String {
    if let Some(name) = owners.names.get(path).or_else(|| owners.forks.get(path)) {
        return name.clone();
    }
    let said = if recorded.is_empty() { bare_name(path) } else { recorded.to_string() };
    if !owners.names.values().any(|n| *n == said) {
        return said;
    }
    if path.is_empty() {
        // A record with a listed project's name and no folder: it is not known to be that project's.
        return format!("{said} (unknown folder)");
    }
    let parts: Vec<&str> = path.split('/').filter(|p| !p.is_empty()).collect();
    let two = parts[parts.len().saturating_sub(2)..].join("/");
    if owners.names.values().any(|n| *n == two) { path.to_string() } else { two }
}

fn owner_of(path: &str, recorded: &str) -> String {
    let owners = OWNERS.lock().unwrap_or_else(|e| e.into_inner());
    match owners.as_ref() {
        Some(owners) => owner_label(owners, path, recorded),
        None if recorded.is_empty() => bare_name(path),
        None => recorded.to_string(),
    }
}

/// Set when the list of projects or of their forks changed: recorded runs are then listed again,
/// since each was given its project by folder.
static OWNERS_CHANGED: AtomicBool = AtomicBool::new(false);

/// Names the listed folders. The saved order decides which of two same-named folders gets the
/// short name when the app starts; a folder not in it yet comes after. Once given, a name stays
/// with its folder until the app quits (`Owners::given`), whatever is dragged, hidden or removed.
fn name_projects(wanted: &[String], order: &[String]) {
    let place: HashMap<&str, usize> = order.iter().enumerate().map(|(i, o)| (o.as_str(), i)).collect();
    let mut sorted: Vec<String> = wanted.to_vec();
    sorted.sort_by(|a, b| (place.get(a.as_str()).copied().unwrap_or(usize::MAX), a).cmp(&(place.get(b.as_str()).copied().unwrap_or(usize::MAX), b)));
    let mut owners = OWNERS.lock().unwrap_or_else(|e| e.into_inner());
    let owners = owners.get_or_insert_with(Owners::default);
    let names = kept_names(&sorted, &mut owners.given);
    if owners.names != names {
        owners.names = names;
        OWNERS_CHANGED.store(true, Ordering::Release);
    }
}

/// Keeps which project each fork's folder belongs to.
fn name_forks(projects: &[ProjectPart]) {
    let forks: HashMap<String, String> = projects
        .iter()
        .flat_map(|p| p.project.forks.iter().filter(|f| !f.path.is_empty()).map(|f| (f.path.clone(), p.project.name.clone())))
        .collect();
    let mut owners = OWNERS.lock().unwrap_or_else(|e| e.into_inner());
    let owners = owners.get_or_insert_with(Owners::default);
    if owners.forks != forks {
        owners.forks = forks;
        OWNERS_CHANGED.store(true, Ordering::Release);
    }
}

/// Every project the list shows, in the order it was dragged into, from the ones coop was run in
/// (the one used last first) and the ones added by hand, and the ones among them that get a git
/// reader: every project added by hand, every one with a box running and the folders `opened`,
/// then the rest by when coop last ran in them, up to `MAX_PROJECTS`. Two folders with one name
/// are both listed: `name_projects` gives the later one its parent folder in front.
fn pick_projects(
    known: &[String],
    added: &[String],
    running: &[String],
    hidden: &[String],
    order: &[String],
    opened: &[String],
    exists: impl Fn(&str) -> bool,
) -> (Vec<String>, HashSet<String>) {
    let place: HashMap<&str, usize> = order.iter().enumerate().map(|(i, o)| (o.as_str(), i)).collect();
    let mut candidates: Vec<&String> = known.iter().chain(added).collect();
    candidates.sort_by_key(|c| place.get(c.as_str()).copied().unwrap_or(usize::MAX));
    let mut seen = HashSet::new();
    let mut all: Vec<&String> = Vec::new();
    for path in candidates {
        if !hidden.contains(path) && exists(path) && seen.insert(path) {
            all.push(path);
        }
    }
    let used: HashMap<&str, usize> = known.iter().enumerate().map(|(i, k)| (k.as_str(), i)).collect();
    let always: HashSet<&str> = added.iter().chain(running).map(String::as_str).collect();
    all.sort_by_key(|p| (!always.contains(p.as_str()), used.get(p.as_str()).copied().unwrap_or(usize::MAX)));
    let n = MAX_PROJECTS.max(all.iter().filter(|p| always.contains(p.as_str())).count()).min(all.len());
    let mut read: HashSet<String> = all[..n].iter().map(|p| p.to_string()).collect();
    // The order the list was dragged into. A project it does not name and that gets a reader is
    // new, such as one coop just ran in, and goes first; one with no reader was never in the list
    // before and goes last. The order is then saved with them, so each stays where it first showed.
    let mut shown: Vec<String> = all.into_iter().cloned().collect();
    shown.sort_by_cached_key(|p| place.get(p.as_str()).map_or(if read.contains(p) { 0 } else { usize::MAX }, |i| i + 1));
    read.extend(shown.iter().filter(|p| opened.contains(p)).cloned());
    (shown, read)
}

/// The folders of the projects opened last, by name, and of their git worktrees: these are read
/// wherever they are in the list, so going back to one does not read it all again.
fn opened_paths(rows: &[ProjectPart], recent: &[String]) -> Vec<String> {
    let main: HashSet<&str> = rows.iter().filter(|p| recent.contains(&p.project.name)).map(|p| p.project.path.as_str()).collect();
    let opened = |p: &&ProjectPart| main.contains(p.project.path.as_str()) || main.contains(p.project.worktree_of.as_str());
    rows.iter().filter(opened).map(|p| p.project.path.clone()).collect()
}

fn projects_loop(live: Arc<Live>) {
    let mut provider_asked: Option<Instant> = None;
    let mut watching = HashMap::<String, Arc<AtomicBool>>::new();
    // The projects opened last, the newest first.
    let mut recent: Vec<String> = Vec::new();
    loop {
        if !live.shared.is_active() {
            std::thread::sleep(Duration::from_millis(300));
            continue;
        }
        live.shared.relist.store(false, Ordering::Relaxed);
        // A change the window makes shows through each project's watcher.
        if live.shared.poke.swap(false, std::sync::atomic::Ordering::Relaxed) {
            // coop's watch sees what moves a file in the project. An approval moves none,
            // so the project in view and the ones waiting for one are read now.
            let open = OPEN.lock().unwrap_or_else(|e| e.into_inner()).clone();
            let due: Vec<_> = live
                .parts
                .lock()
                .unwrap_or_else(|e| e.into_inner())
                .projects
                .iter()
                .filter_map(|p| {
                    let visible = open.as_deref() == Some(&p.project.name);
                    (visible || p.project.waits_for_approval()).then(|| (p.project.path.clone(), visible))
                })
                .collect();
            live.refresh(due);
        }
        // Agree on the project list: the paths given, or the ones coop ran in lately.
        if let Some(open) = OPEN.lock().unwrap_or_else(|e| e.into_inner()).clone() {
            recent.retain(|r| *r != open);
            recent.insert(0, open);
            recent.truncate(3);
        }
        let (wanted, read): (Vec<String>, HashSet<String>) = {
            let parts = live.parts.lock().unwrap_or_else(|e| e.into_inner());
            if parts.fixed_paths.is_empty() {
                // A folder that is gone, such as a worktree that was removed, is not listed.
                // A project with a box running is followed, so its box and what waits in it show.
                let mut running: Vec<String> = parts.runs.live().map(|r| r.path.clone()).collect();
                running.extend(parts.projects.iter().filter(|p| !p.running.is_empty()).map(|p| p.project.path.clone()));
                let opened = opened_paths(&parts.projects, &recent);
                let known = parts.known_paths.clone();
                drop(parts);
                let (added, hidden) = chosen();
                let order = order();
                let (wanted, read) = pick_projects(&known, &added, &running, &hidden, &order, &opened, |p| {
                    // The All Projects conversation runs coop in a folder of its own, which is no project.
                    Path::new(p).is_dir() && !crate::views::all_projects::is_workspace(p)
                });
                name_projects(&wanted, &order);
                let named: HashSet<&String> = order.iter().collect();
                if wanted.iter().any(|w| !named.contains(w)) {
                    let listed: HashSet<&String> = wanted.iter().collect();
                    let mut kept = wanted.clone();
                    kept.extend(order.iter().filter(|o| !listed.contains(o)).cloned());
                    save_order(kept);
                }
                (wanted, read)
            } else {
                name_projects(&parts.fixed_paths, &parts.fixed_paths);
                (parts.fixed_paths.clone(), parts.fixed_paths.iter().cloned().collect())
            }
        };
        // Nearly always the list shown already, which is then not rebuilt.
        let current: Vec<_> =
            live.parts.lock().unwrap_or_else(|e| e.into_inner()).projects.iter().map(|p| p.project.path.clone()).collect();
        if current != wanted {
            // Reading a linked checkout's .git file must not hold up every other reader.
            let current: HashSet<_> = current.into_iter().collect();
            let mut fresh: Vec<_> = wanted.iter().filter(|p| !current.contains(*p)).cloned().collect();
            let worktrees: Vec<_> = fresh.iter().map(|path| (worktree_of(path), copy_of(path))).collect();
            live.update(|parts| {
                let listed: HashSet<&String> = wanted.iter().collect();
                parts.projects.retain(|p| listed.contains(&p.project.path));
                // A folder keeps its name while it is listed, unless the folder that had the
                // short name left the list.
                for p in &mut parts.projects {
                    let name = project_name(&p.project.path);
                    if p.project.name != name {
                        p.project.name = name;
                    }
                }
                for (path, (worktree_of, copy_of)) in fresh.iter().zip(worktrees) {
                    parts.projects.push(ProjectPart {
                        project: Project {
                            name: project_name(path),
                            path: path.clone(),
                            worktree_of,
                            copy_of,
                            history_unread: true,
                            ..Default::default()
                        },
                        running: Vec::new(),
                        unsigned: false,
                        commits: Vec::new(),
                        unlanded: Vec::new(),
                        history_stale: false,
                        log: Vec::new(),
                        log_head: String::new(),
                        log_more: false,
                    });
                }
                let at: HashMap<&String, usize> = wanted.iter().enumerate().map(|(i, w)| (w, i)).collect();
                parts.projects.sort_by_key(|p| at.get(&p.project.path).copied());
            });
            // A project with no reader shows the last state coop gave for it: the first listing
            // came before its row was there.
            fresh.retain(|path| !read.contains(path));
            if !fresh.is_empty() {
                let live = live.clone();
                std::thread::spawn(move || restore_status(&live, &fresh));
            }
        }

        // Each project with a reader is read by a watcher of its own, side by side, and the last
        // state each one saw is shown at once on the next start.
        let mut stopped = Vec::new();
        watching.retain(|path, active| {
            let keep = read.contains(path);
            if !keep {
                active.store(false, Ordering::Release);
                stopped.push(path.clone());
            }
            keep
        });
        // What a reader read stops changing when it stops, so it goes rather than stay old.
        if !stopped.is_empty() {
            live.update(|parts| {
                for p in parts.projects.iter_mut().filter(|p| stopped.contains(&p.project.path)) {
                    forget_history(p);
                }
            });
        }
        for path in wanted.iter().filter(|w| read.contains(*w)) {
            watching.entry(path.clone()).or_insert_with(|| {
                let active = Arc::new(AtomicBool::new(true));
                let (live, path, keep) = (live.clone(), path.clone(), active.clone());
                std::thread::spawn(move || watch_project(live, path, keep));
                active
            });
        }
        // Account changes can change provider access during the session.
        if provider_asked.is_none_or(|t| t.elapsed() >= Duration::from_secs(60))
            && let Some(path) = wanted.first()
            && live.parts.lock().unwrap_or_else(|e| e.into_inner()).provider_checked.is_none_or(|t| t.elapsed() >= Duration::from_secs(600))
        {
            provider_asked = Some(Instant::now());
            let (live, path) = (live.clone(), path.clone());
            std::thread::spawn(move || {
                let mut args = vec!["__desktop-status", "--provider-hosts"];
                args.extend(PROVIDER_HOSTS.iter().map(|&(_, host)| host));
                let allowed = live.coop(&args, Some(&path)).and_then(|out| serde_json::from_str::<Vec<String>>(&out).ok());
                let mut rules = Vec::new();
                for &(agent, host) in PROVIDER_HOSTS {
                    let matches = match &allowed {
                        Some(hosts) => hosts.iter().any(|h| h == host),
                        None => return,
                    };
                    if matches {
                        rules.push(Rule { host: host.into(), ports: vec![443], proto: "TLS".into(), agent: agent.into(), pending: false });
                    }
                }
                if allowed.is_some() || !rules.is_empty() {
                    live.update_aux(|parts| {
                        parts.provider_rules = rules;
                        parts.provider_checked = Some(Instant::now());
                    });
                }
            });
        }
        live.shared.pause_until(Duration::from_secs(3), || live.shared.relist.load(Ordering::Relaxed));
    }
}

// ---- network ----

impl Record {
    fn traffic(&self) -> String {
        let data = self.totals.bytes_label();
        let blocked = crate::model::blocked_label(self.refusals.events.len(), self.refusals.packets);
        // Connections co:op could not tie to a rule are named apart, so the two counts add up.
        let apart = match self.conns.iter().filter(|c| !c.attributed).count() {
            0 => String::new(),
            n => format!(" ({} not attributed)", fmt_count(n as u64)),
        };
        format!("{} connections{apart} · {data} transferred · {blocked}", self.totals.connections_label())
    }
}

fn parse_record(v: &Value, project: &str) -> Option<Record> {
    let observed = v.get("observed")?;
    let receipt = &v["receipt"];
    let counters = observed.get("counters").cloned().unwrap_or(Value::Null);
    let id = text(observed, "run_id");
    if id.is_empty() {
        return None;
    }
    let coverage = &observed["coverage"];
    let count = |key: &str, metric: &str| {
        if coverage[metric]["status"] == "unavailable" {
            return None;
        }
        let value = &counters[key];
        value.as_u64().or_else(|| value.as_str()?.parse().ok())
    };
    let sent = count("sent_bytes", "proxy_bytes");
    let recv = count("received_bytes", "proxy_bytes");
    let loss = &observed["loss"];
    let totals = NetTotals {
        connections: count("connections", "connections"),
        bytes: sent.zip(recv).map(|(s, r)| s.saturating_add(r)),
        incomplete: flag(loss, "unknown")
            || flag(loss, "detail_truncated")
            || number(loss, "records") > 0
            || coverage["guard_denials"]["status"].as_str().is_some_and(|s| s != "exact")
            || coverage["connections"]["status"].as_str().is_some_and(|s| s != "exact")
            || counters.is_null(),
    };
    let mut r = Record {
        id,
        project: project.to_string(),
        refusals: Refusals {
            session: text(receipt, "session_id"),
            started: time_of(receipt, "started_at"),
            through: time_of(observed, "as_of"),
            dns: count("denied_dns_queries", "guard_denials"),
            tls: count("denied_tls_connections", "guard_denials"),
            packets: count("denied_packets", "kernel_packets"),
            guard_lower: coverage["guard_denials"]["status"] != "exact",
            packets_lower: coverage["kernel_packets"]["status"] != "exact",
            ..Default::default()
        },
        session: text(receipt, "session_id"),
        started: parse_time(&text(receipt, "started_at")),
        live: !flag(observed, "terminal") && text(receipt, "finality") != "final",
        mode: text(observed, "mode"),
        sent: sent.unwrap_or_default(),
        recv: recv.unwrap_or_default(),
        totals,
        ..Default::default()
    };
    for c in list(observed, "connections") {
        let peer = text(c, "peer");
        let (ip, port) = peer.rsplit_once(':').unwrap_or((peer.as_str(), "0"));
        let name = text(c, "name");
        // A connection with no name is the filter's own traffic, such as its
        // resolver, unless coop flags it as one the agent made unexpectedly.
        let unexpected = text(c, "reason") == "unexpected_agent_connection";
        if name.is_empty() && !unexpected {
            continue;
        }
        r.conns.push(Conn {
            host: if name.is_empty() { ip.to_string() } else { name },
            port: port.parse().unwrap_or(0),
            proto: text(c, "transport"),
            failed: text(c, "state") == "failed",
            attributed: !unexpected,
            sent: number(c, "sent_bytes"),
            recv: number(c, "received_bytes"),
            at: parse_time(&text(c, "started_at")).or_else(|| parse_time(&text(c, "observed_at"))),
        });
    }
    // The proxy's counter and the listed rows count different things (run f982422e: 0 above 94
    // rows). The record shows one figure: the larger, which is never less than what it lists.
    if !r.conns.is_empty() {
        r.totals.connections = Some(r.totals.connections.unwrap_or(0).max(r.conns.len() as u64));
    }
    r.refusals.events = list(observed, "denials").iter().map(parse_refusal).collect();
    Some(r)
}

fn parse_refusal(d: &Value) -> Refused {
    let reason = text(d, "reason");
    let kind = match text(d, "kind").as_str() {
        "dns_denied" => "DNS".into(),
        "tls_denied" => "TLS".into(),
        "ssh_denied" => "SSH".into(),
        "direct_tcp_attempt" => "TCP".into(),
        "admission_failed" => "Admission".into(),
        "" => "Unknown".into(),
        other => other.replace('_', " "),
    };
    let name = text(d, "name");
    let mut host = if name.is_empty() { text(d, "peer") } else { name.clone() };
    let mut port = u16::try_from(number(d, "port")).unwrap_or_default();
    if name.is_empty()
        && let Ok(addr) = host.parse::<std::net::SocketAddr>()
    {
        host = addr.ip().to_string();
        if port == 0 {
            port = addr.port();
        }
    }
    let unnamed = host.is_empty();
    if unnamed {
        let id = text(d, "destination_id");
        host = if !id.is_empty() {
            format!("Name withheld · {id}")
        } else if matches!(
            (kind.as_str(), reason.as_str()),
            ("TLS", "tls_direct_dial_refused" | "tls_proxy_request_invalid") | ("DNS", "dns_query_invalid") | ("SSH", "ssh_request_invalid")
        ) {
            "Local gateway".into()
        } else {
            "Unknown site".into()
        };
    }
    // NativeRequestClass carries only a redacted route and query names. Never
    // display a raw URL, query values or request content in its place.
    let request = d["request"].as_str().filter(|s| {
        !name.is_empty() && kind == "Admission" && !flag(d, "destination_withheld") && s.len() <= 160
            && s.chars().all(|c| c.is_ascii_alphanumeric() || " /-_.?&*…".contains(c))
    }).unwrap_or_default().to_string();
    // serveNative accepts this route only through its HTTPS origin on 443.
    if port == 0 && reason == "native_broker_request_refused" && !request.is_empty() {
        port = 443;
    }
    Refused { name, host, unnamed, kind, reason, port, request, at: time_of(d, "at") }
}

/// One run of the last day, as the bundled reader lists it.
struct DayRun {
    record: String,
    path: String,
    agent: String,
    session: String,
    setup: bool,
    partial: bool,
    started: Option<SystemTime>,
    through: Option<SystemTime>,
    denials: Vec<Refused>,
    conns: Vec<Conn>,
}

fn day_runs() -> Option<Vec<DayRun>> {
    let since = (SystemTime::now() - NETWORK_WINDOW).duration_since(UNIX_EPOCH).ok()?.as_secs().to_string();
    let data: Value = serde_json::from_str(&run(&desktop_reader()?, &["--since", &since], None)?).ok()?;
    keep_reasons(&data);
    let mut runs = Vec::new();
    for row in data["runs"].as_array()? {
        let conns = list(row, "connections")
            .iter()
            .map(|c| {
                let peer = text(c, "peer");
                let (ip, port) = peer.rsplit_once(':').unwrap_or((peer.as_str(), "0"));
                let name = text(c, "name");
                Conn {
                    host: if name.is_empty() { ip.to_string() } else { name },
                    port: port.parse().unwrap_or(0),
                    proto: text(c, "transport"),
                    failed: flag(c, "failed"),
                    attributed: !flag(c, "unexpected"),
                    sent: number(c, "bytes"),
                    recv: 0,
                    at: time_of(c, "at"),
                }
            })
            .collect();
        runs.push(DayRun {
            record: text(row, "id"),
            path: text(row, "project"),
            agent: text(row, "agent"),
            session: text(row, "session"),
            setup: flag(row, "setup"),
            partial: flag(row, "partial"),
            started: time_of(row, "started"),
            through: time_of(row, "through"),
            denials: list(row, "denials").iter().map(parse_refusal).collect(),
            conns,
        });
    }
    Some(runs)
}

/// What the last read of the day's runs saw of coop's list: a run that started or ended since
/// makes it old.
fn runs_seen(runs: &NetRuns) -> (usize, String) {
    let ids: Vec<&str> = runs.rows.first().into_iter().chain(runs.live()).map(|r| r.id.as_str()).collect();
    (runs.rows.len(), ids.join(" "))
}

/// Whether the last day's runs are read again, `age` after the last read. The reader looks at every
/// record coop keeps and opens the last day's, and only a live run, a start or an end adds to them;
/// the long wait is for what neither says.
fn day_due(age: Option<Duration>, moved: bool, live: bool, front: bool) -> bool {
    age.is_none_or(|age| {
        age > Duration::from_secs(match (moved, live, front) {
            (true, ..) | (_, true, true) => 60,
            (_, true, false) => 300,
            (_, false, _) => 1800,
        })
    })
}

/// Reads the last day's runs when the window opens and as they change, and keeps the
/// throughput chart's samples on disk so the chart is not empty after a restart.
fn day_loop(live: Arc<Live>) {
    let file = state_dir().join("throughput.json");
    let kept = kept_traffic(&file);
    if !kept.is_empty() {
        live.update_aux(|parts| parts.kept_traffic = Arc::new(kept));
    }
    let mut read: Option<(Instant, (usize, String))> = None;
    let mut saved = String::new();
    loop {
        if !live.shared.is_active() {
            std::thread::sleep(Duration::from_millis(300));
            continue;
        }
        let (seen, any_live) = {
            let parts = live.parts.lock().unwrap_or_else(|e| e.into_inner());
            (runs_seen(&parts.runs), parts.runs.live().next().is_some())
        };
        let moved = read.as_ref().is_some_and(|(_, before)| *before != seen);
        if day_due(read.as_ref().map(|(at, _)| at.elapsed()), moved, any_live, crate::charts::window_active()) {
            if let Some(runs) = day_runs() {
                live.update_aux(|parts| parts.day = Arc::new(runs));
            }
            read = Some((Instant::now(), seen));
        }
        // With no run there is nothing new to save, and this went to the disk every five seconds.
        let traffic = traffic_now(&live);
        if traffic != saved && std::fs::write(&file, &traffic).is_ok() {
            saved = traffic;
        }
        live.shared.pause(Duration::from_secs(5));
    }
}

/// How long a saved throughput sample can still be drawn: the chart's two minutes and its lag.
const TRAFFIC_KEPT: f64 = 130.;

/// The live runs' newest throughput samples, as the file holds them. Rates and project names only:
/// nothing a record does not already hold.
fn traffic_now(live: &Live) -> String {
    let unix = |t: f64| SystemTime::now().duration_since(UNIX_EPOCH).unwrap_or_default().as_secs_f64() - (now() - t);
    let rows: Vec<Value> = {
        let parts = live.parts.lock().unwrap_or_else(|e| e.into_inner());
        let from = now() - TRAFFIC_KEPT;
        let line = |s: &Series| s.pts.iter().filter(|p| p.0 >= from).map(|p| serde_json::json!([unix(p.0), p.1])).collect::<Vec<_>>();
        let live_now = parts.focus.iter().filter_map(|id| parts.records.get(id)).filter(|r| r.live).map(|r| {
            // A fork's record is filed under its own folder: its traffic belongs to the project.
            let home = parts
                .net_box
                .get(&r.id)
                .and_then(|id| parts.projects.iter().find(|p| p.running.iter().any(|b| b.id == *id)))
                .map_or(&r.project, |p| &p.project.name);
            (home.as_str(), &r.rx, &r.tx)
        });
        let before = parts.kept_traffic.iter().map(|k| (k.project.as_str(), &k.rx, &k.tx));
        live_now
            .chain(before)
            .map(|(project, rx, tx)| serde_json::json!({ "project": project, "rx": line(rx), "tx": line(tx) }))
            .filter(|row| row["rx"].as_array().is_some_and(|a| !a.is_empty()) || row["tx"].as_array().is_some_and(|a| !a.is_empty()))
            .collect()
    };
    Value::Array(rows).to_string()
}

fn kept_traffic(file: &Path) -> Vec<KeptTraffic> {
    let Some(rows) = std::fs::read_to_string(file).ok().and_then(|text| serde_json::from_str::<Value>(&text).ok()) else { return Vec::new() };
    let clock = SystemTime::now().duration_since(UNIX_EPOCH).unwrap_or_default().as_secs_f64();
    let line = |v: &Value| {
        let mut series = Series::default();
        for p in v.as_array().into_iter().flatten().take(720) {
            let (Some(at), Some(rate)) = (p[0].as_f64(), p[1].as_f64()) else { continue };
            let age = clock - at;
            if (0.0..TRAFFIC_KEPT).contains(&age) && rate.is_finite() && rate >= 0. {
                series.push(now() - age, rate as f32);
            }
        }
        series
    };
    rows.as_array()
        .into_iter()
        .flatten()
        .take(64)
        .map(|row| KeptTraffic { project: text(row, "project"), rx: line(&row["rx"]), tx: line(&row["tx"]) })
        .filter(|k| !k.rx.pts.is_empty() || !k.tx.pts.is_empty())
        .collect()
}

/// All retained attempts, separate from the chart's moving window. Never
/// look up a program on PATH for this local, host-only projection.
pub struct BlockedHistory {
    pub sources: Vec<NetSource>,
}

fn desktop_reader() -> Option<PathBuf> {
    Some(match bundle_dir() {
        Some(_) => find("coop-network-history"),
        // Run straight from the build folder, the reader is beside the binary.
        None => std::env::current_exe().ok()?.with_file_name("coop-network-history"),
    })
}

pub fn blocked_history() -> Option<BlockedHistory> {
    let data: Value = serde_json::from_str(&run(&desktop_reader()?, &[], None)?).ok()?;
    keep_reasons(&data);
    let mut sources = Vec::new();
    for row in data["runs"].as_array()? {
        let dir = text(row, "project");
        let project = owner_of(&dir, "");
        let record = text(row, "id");
        sources.push(NetSource {
            agent: text(row, "agent"),
            detail: dir,
            project,
            run: record.clone(),
            record,
            totals: NetTotals { incomplete: flag(row, "partial"), ..Default::default() },
            refusals: Refusals {
                setup: flag(row, "setup"),
                session: text(row, "session"),
                started: time_of(row, "started"),
                through: time_of(row, "through"),
                events: row["denials"].as_array()?.iter().map(parse_refusal).collect(),
                ..Default::default()
            },
            ..Default::default()
        });
    }
    Some(BlockedHistory { sources })
}

/// Turns byte totals into rates by comparing with the previous update.
fn measure(new: &mut Record, old: Option<Record>) {
    let mut totals: HashMap<Endpoint, u64> = HashMap::new();
    for c in &new.conns {
        *totals.entry(c.endpoint()).or_default() += c.sent + c.recv;
    }
    if let Some(old) = old {
        new.window = old.window;
        new.rx = old.rx;
        new.tx = old.tx;
        new.host_hist = old.host_hist;
        if let Some(at) = old.prev_at {
            let dt = at.elapsed().as_secs_f32().max(0.2);
            let t = now();
            for (host, total) in &totals {
                // Do not turn the animation's fade into extra traffic.
                let rate = total.saturating_sub(old.prev.get(host).copied().unwrap_or(0)) as f32 / dt;
                new.host_hist.entry(host.clone()).or_default().push(t, rate);
            }
            if new.totals.bytes.is_some() && old.totals.bytes.is_some() {
                let now_rate = (new.recv.saturating_sub(old.recv) as f32 / dt, new.sent.saturating_sub(old.sent) as f32 / dt);
                new.rate = (now_rate.0.max(old.rate.0 * 0.6), now_rate.1.max(old.rate.1 * 0.6));
            }
        }
    }
    new.prev = totals;
    new.prev_at = Some(Instant::now());
}

/// Follows one live run until it ends.
fn watch(live: Arc<Live>, id: String, project: String, path: String) {
    let child = Command::new(&live.coop)
        .args(["net", "watch", &id, "--json"])
        .env("PATH", child_path())
        .current_dir(&path)
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::null())
        .spawn();
    if let Ok(mut child) = child {
        if let Some(out) = child.stdout.take() {
            for line in printed_lines(out) {
                let Ok(v) = serde_json::from_str::<Value>(&line) else { continue };
                let Some(mut record) = parse_record(&v, &project).filter(|r| r.id == id) else { continue };
                live.update_aux(|parts| {
                    parts.failed_watches.remove(&id);
                    measure(&mut record, parts.records.remove(&id));
                    if !record.live && parts.runs.find(&id).is_some_and(|r| r.live) {
                        Arc::make_mut(&mut parts.runs).end(&id);
                    }
                    parts.records.insert(id.clone(), record);
                });
                if !live.shared.is_active() {
                    break;
                }
            }
        }
        let _ = child.kill();
        let _ = child.wait();
    }
    live.update_aux(|parts| {
        if let Some(r) = parts.records.get_mut(&id) {
            r.live = false;
            r.rate = (0.0, 0.0);
        } else {
            parts.failed_watches.insert(id.clone());
        }
    });
    live.watching.lock().unwrap_or_else(|e| e.into_inner()).remove(&id);
}

fn coop_state_dir() -> PathBuf {
    match std::env::var("XDG_STATE_HOME") {
        Ok(dir) if !dir.is_empty() => PathBuf::from(dir).join("coop"),
        _ => PathBuf::from(std::env::var("HOME").unwrap_or_default()).join(".local/state/coop"),
    }
}

/// How many network records the window keeps, each with its connections and per-host graphs.
const RECORDS_KEPT: usize = 12;

/// The records past `RECORDS_KEPT` to drop, oldest first. A live one, one the page shows and the
/// one a person opened are kept.
fn ended_records(parts: &Parts, focus: &[String]) -> Vec<String> {
    let over = parts.records.len().saturating_sub(RECORDS_KEPT);
    if over == 0 {
        return Vec::new();
    }
    let pin = pinned();
    let mut ended: Vec<(&String, &Record)> =
        parts.records.iter().filter(|(id, r)| !r.live && !focus.contains(*id) && pin.as_ref() != Some(*id)).collect();
    ended.sort_by_key(|(_, r)| r.started);
    ended.into_iter().take(over).map(|(id, _)| id.clone()).collect()
}

// JSON already supplies every summary, newest first. Keep only the detail
// cache bounded so even the oldest row can still open by its full ID.
fn network_runs(v: &Value) -> NetRuns {
    let mut runs = NetRuns::default();
    for row in list(v, "runs") {
        let id = text(row, "id");
        let live = flag(row, "live");
        let path = text(row, "project_path");
        // Only SSH-only runs have a mode in the listing. They have no
        // network snapshot to inspect, even if they ran in filtered mode.
        let ssh_only = row.get("ssh").filter(|_| !text(row, "mode").is_empty()).map(|ssh| (number(ssh, "signed"), number(ssh, "refused")));
        runs.push(NetRun {
            id,
            ssh_only,
            // By folder: a run of another checkout with a project's folder name is not its run.
            project: owner_of(&path, &text(row, "project_name")),
            path,
            started: parse_time(&text(row, "started_at")).unwrap_or_else(SystemTime::now),
            live,
        });
    }
    runs
}

fn network_loop(live: Arc<Live>) {
    let index = coop_state_dir().join("network/run-index.json");
    let mut seen_mtime = u128::MAX;
    let mut seen_boxes = String::new();
    let mut listed_at: Option<Instant> = None;
    loop {
        if !live.shared.is_active() {
            std::thread::sleep(Duration::from_millis(300));
            continue;
        }
        // A live gateway replaces its snapshot every second. Watching the directory
        // would reread every retained run on each tick. The index changes on new
        // runs, watch() follows live ones, and the periodic read covers missed updates.
        let m = mtime(&index);
        // The listing reads every record coop keeps, about a second of CPU with a few thousand, so
        // it is asked for when something says it changed: the index (a new run) or the set of
        // records the running boxes name (one started or ended). The timed read is only the net
        // under those, and it was the app's largest cost at one read every ten seconds.
        let (any_live, boxes) = {
            let parts = live.parts.lock().unwrap_or_else(|e| e.into_inner());
            let mut boxes: Vec<&str> = parts.net_box.keys().map(String::as_str).collect();
            boxes.sort_unstable();
            (parts.runs.live().next().is_some(), boxes.join(" "))
        };
        let every = match (any_live, crate::charts::window_active()) {
            (true, true) => 60,
            (true, false) => 180,
            (false, _) => 120,
        };
        let due = listed_at.is_none_or(|t| t.elapsed() > Duration::from_secs(every));
        if m != seen_mtime || boxes != seen_boxes || due || OWNERS_CHANGED.swap(false, Ordering::AcqRel) {
            seen_mtime = m;
            seen_boxes = boxes;
            if let Some(v) =
                live.coop(&["net", "runs", "--all-projects", "--json"], None).and_then(|out| serde_json::from_str::<Value>(&out).ok())
            {
                let runs = network_runs(&v);
                live.update_aux(|parts| {
                    parts.runs = Arc::new(runs);
                    parts.note("coop", None);
                });
            } else {
                live.update_aux(|parts| {
                    parts.note("coop", Some(damaged().unwrap_or_else(|| "co:op did not answer. Check that the coop command is installed and on your PATH.".into())))
                });
            }
            listed_at = Some(Instant::now());
        }

        // Follow every live run. With none, read the newest record that has something in it.
        type RunLocation = (String, String, String);
        let (live_runs, candidates): (Vec<RunLocation>, Vec<RunLocation>) = {
            let parts = live.parts.lock().unwrap_or_else(|e| e.into_inner());
            let row = |r: &NetRun| (r.id.clone(), r.project.clone(), r.path.clone());
            // The records the running sessions' containers name come first, and do not wait
            // for the listing: a session that just started shows its traffic at once.
            let mut live_runs: Vec<(String, String, String)> = Vec::new();
            for (record, owner) in &parts.net_box {
                if let Some(p) = parts.projects.iter().find(|p| p.running.iter().any(|b| b.id == *owner && !b.warm)) {
                    live_runs.push((record.clone(), p.project.name.clone(), p.project.path.clone()));
                }
            }
            live_runs.sort();
            for r in parts.runs.live() {
                if live_runs.len() < 8 && !live_runs.iter().any(|l| l.0 == r.id) {
                    live_runs.push(row(r));
                }
            }
            (live_runs, parts.runs.rows.iter().filter(|r| !r.live && r.ssh_only.is_none()).take(6).map(row).collect())
        };
        let focus: Vec<String> = if !live_runs.is_empty() {
            for (id, project, path) in &live_runs {
                let fresh = live.watching.lock().unwrap_or_else(|e| e.into_inner()).insert(id.clone());
                if fresh {
                    let (l, id, project, path) = (live.clone(), id.clone(), project.clone(), path.clone());
                    std::thread::spawn(move || watch(l, id, project, path));
                }
            }
            live_runs.iter().map(|r| r.0.clone()).collect()
        } else {
            // The newest record with connections is the most useful one to
            // show. One with only refusals is next, then the newest of any kind.
            let mut pick: Option<String> = None;
            let mut refusals_only: Option<String> = None;
            let mut first_readable = None;
            for (id, project, _) in &candidates {
                let known = live
                    .parts
                    .lock()
                    .unwrap_or_else(|e| e.into_inner())
                    .records
                    .get(id)
                    .map(|r| (!r.conns.is_empty(), !r.refusals.events.is_empty()));
                let (conns, denials) = match known {
                    Some(v) => v,
                    None => {
                        let Some(record) = inspect_record(&live, id, project) else { continue };
                        let v = (!record.conns.is_empty(), !record.refusals.events.is_empty());
                        live.update_aux(|parts| {
                            parts.records.insert(id.clone(), record);
                        });
                        v
                    }
                };
                first_readable.get_or_insert_with(|| id.clone());
                if conns {
                    pick = Some(id.clone());
                    break;
                }
                if denials && refusals_only.is_none() {
                    refusals_only = Some(id.clone());
                }
            }
            let pick = pick.or(refusals_only).or(first_readable);
            pick.or_else(|| candidates.first().map(|c| c.0.clone())).into_iter().collect()
        };
        // Every box that started adds a record, and a loop can run for days: the ended ones past
        // the limit go, while a run is live too.
        let refresh = {
            let parts = live.parts.lock().unwrap_or_else(|e| e.into_inner());
            parts.focus != focus || !ended_records(&parts, &focus).is_empty()
        };
        if refresh {
            live.update_aux(|parts| {
                for id in ended_records(parts, &focus) {
                    parts.records.remove(&id);
                }
                parts.failed_watches.retain(|id| focus.contains(id));
                parts.focus = focus;
            });
        }
        // The record a person opened from the list of runs is shown with the others.
        if let Some(id) = pinned() {
            read_pinned(&live, &id);
        }
        live.shared.pause(Duration::from_secs(2));
    }
}

/// Whether the project has services `coop up` starts: `.agent/compose.yml`, or the file
/// `box.compose` names in `.agent/project.yaml`.
fn has_services(path: &str) -> bool {
    let root = Path::new(path);
    if root.join(".agent/compose.yml").is_file() {
        return true;
    }
    let Ok(yaml) = std::fs::read_to_string(root.join(".agent/project.yaml")) else { return false };
    let mut in_box = false;
    for line in yaml.lines() {
        if !line.starts_with([' ', '\t', '#']) && !line.trim().is_empty() {
            in_box = line.trim_end() == "box:";
        } else if in_box && let Some(file) = line.trim().strip_prefix("compose:") {
            let file = file.split(" #").next().unwrap_or("").trim().trim_matches(['"', '\'']);
            return !file.is_empty() && root.join(file).is_file();
        }
    }
    false
}

static PIN: Mutex<Option<String>> = Mutex::new(None);

/// How many of the opened record's connections the world lists: a page more each time its reader
/// scrolls to the end, so a record of thousands is read a page at a time.
pub const RECORD_PAGE: usize = 200;
static RECORD_ROWS: AtomicUsize = AtomicUsize::new(RECORD_PAGE);

/// Asks for `rows` of the opened record's connections. Called while the window draws, so the
/// world is built again on another thread.
pub fn want_record_rows(rows: usize) {
    if RECORD_ROWS.fetch_max(rows, Ordering::Relaxed) < rows
        && let Some(live) = LIVE.get()
    {
        std::thread::spawn(move || live.update_aux(|_| {}));
    }
}

fn pinned() -> Option<String> {
    PIN.lock().unwrap_or_else(|e| e.into_inner()).clone()
}

// A successful read always has a source, including an empty record.
static PIN_ERROR: Mutex<Option<String>> = Mutex::new(None);

pub fn record_failed(id: &str) -> bool {
    PIN_ERROR.lock().unwrap_or_else(|e| e.into_inner()).as_deref() == Some(id)
}

// Full IDs resolve against evidence on this Mac. A fork's folder may
// already have been deleted by the time someone opens an older run.
fn inspect_record(live: &Live, id: &str, project: &str) -> Option<Record> {
    let out = live.coop(&["net", "inspect", id, "--json"], None)?;
    let mut record = parse_record(&serde_json::from_str(&out).ok()?, project).filter(|r| r.id == id)?;
    record.live = false;
    Some(record)
}

fn read_pinned(live: &Live, id: &str) {
    let (have, project) = {
        let parts = live.parts.lock().unwrap_or_else(|e| e.into_inner());
        let run = parts.runs.find(id);
        if run.is_some_and(|r| r.ssh_only.is_some()) {
            return;
        }
        (parts.records.contains_key(id), run.map(|r| r.project.clone()).unwrap_or_default())
    };
    if !have {
        let record = inspect_record(live, id, &project);
        if pinned().as_deref() != Some(id) {
            return;
        }
        if let Some(record) = record {
            live.update_aux(|parts| {
                if pinned().as_deref() == Some(id) {
                    parts.records.entry(id.to_string()).or_insert(record);
                }
            });
        } else {
            let mut failed = PIN_ERROR.lock().unwrap_or_else(|e| e.into_inner());
            if pinned().as_deref() == Some(id) {
                *failed = Some(id.into());
                crate::changes::wake();
            }
        }
    }
}

/// Asks for one recorded run to be read and shown, or with None for none. It is read at once,
/// not on the network reader's next pass.
pub fn pin_record(id: Option<String>) {
    let was = std::mem::replace(&mut *PIN.lock().unwrap_or_else(|e| e.into_inner()), id.clone());
    let Some(live) = LIVE.get() else { return };
    if was != id {
        *PIN_ERROR.lock().unwrap_or_else(|e| e.into_inner()) = None;
        RECORD_ROWS.store(RECORD_PAGE, Ordering::Relaxed);
    } else if id.is_none() {
        return;
    }
    // Publishing rebuilds the event list. Keep that work off the click handler.
    std::thread::spawn(move || {
        if pinned() != id {
            return;
        }
        if was != id {
            live.update_aux(|_| {});
        }
        if let Some(id) = id {
            read_pinned(live, &id);
        }
    });
}

// ---- accounts ----

fn merge_accounts(creds: &[Provider], usage: Vec<Provider>) -> Vec<Provider> {
    let mut out = usage;
    // Usage also reports retained history. It contributes to cost, never sign-in state.
    for p in &mut out {
        p.accounts.retain(|a| creds.iter().any(|c| c.name == p.name && c.accounts.iter().any(|b| b.name == a.name)));
    }
    for cp in creds {
        let Some(p) = out.iter_mut().find(|p| p.name == cp.name) else {
            out.push(cp.clone());
            continue;
        };
        for ca in &cp.accounts {
            match p.accounts.iter_mut().find(|a| a.name == ca.name) {
                Some(a) => {
                    (a.status, a.refreshed) = if !a.ok && ca.ok { (SIGNED_OUT.into(), None) } else { (ca.status.clone(), ca.refreshed) };
                    a.default = ca.default;
                    // Only the credentials say an account is a server's; usage does not.
                    a.server = ca.server.clone();
                    // An installed credential can still be refused by its provider.
                    a.ok &= ca.ok;
                    if ca.command.is_some() {
                        a.command = ca.command.clone();
                    }
                    if !a.ok {
                        a.limits.clear();
                    }
                }
                None => p.accounts.push(ca.clone()),
            }
        }
    }
    out.retain(|p| !p.accounts.is_empty() || p.subtotal.is_some());
    out
}

#[cfg(test)]
mod merge_tests {
    use super::*;

    #[test]
    fn a_servers_account_stays_a_servers_once_usage_lists_it() {
        let held = Account { name: "openrouter".into(), ok: true, server: Some("openrouter".into()), ..Default::default() };
        let creds = vec![Provider { name: "Codex".into(), accounts: vec![held], ..Default::default() }];
        let used = Account { name: "openrouter".into(), ok: true, ..Default::default() };
        let usage = vec![Provider { name: "Codex".into(), accounts: vec![used], ..Default::default() }];
        let merged = merge_accounts(&creds, usage);
        assert_eq!(merged[0].accounts[0].server.as_deref(), Some("openrouter"));
    }
}

fn valid_list(out: &str, key: &str) -> bool {
    serde_json::from_str::<Value>(out).is_ok_and(|v| v[key].is_array())
}

/// Keep the last rows of a provider that failed to list its accounts. A
/// successful sign-in invalidates only that account's old limits or refusal.
fn refresh_credentials(previous: &str, mut fresh: Value, usage: &mut [Provider]) -> (String, bool) {
    let old: Value = serde_json::from_str(previous).unwrap_or_default();
    let mut partial = false;
    for agent in fresh["agents"].as_array_mut().into_iter().flatten() {
        let prior = list(&old, "agents").iter().find(|p| p["agent"] == agent["agent"]);
        if !text(agent, "listing_error").is_empty() {
            partial = true;
            if let Some(saved) = prior {
                *agent = saved.clone();
            }
            continue;
        }
        let name = title(&text(agent, "agent"));
        if let Some(provider) = usage.iter_mut().find(|p| p.name == name) {
            for account in &mut provider.accounts {
                let find = |a: &Value| text(a, "account") == account.name;
                let was = prior.and_then(|p| list(p, "accounts").iter().find(|a| find(a)));
                let now = list(agent, "accounts").iter().find(|a| find(a));
                if ["sign_in", "source", "refreshed_at"].iter().any(|k| was.map(|a| &a[*k]) != now.map(|a| &a[*k])) {
                    account.ok = true;
                    account.limits.clear();
                    account.facts.clear();
                    account.command = None;
                }
            }
        }
    }
    (fresh.to_string(), partial)
}

fn accounts_loop(live: Arc<Live>) {
    let version = live
        .coop(&["version"], None)
        .and_then(|s| s.lines().next().map(|l| l.trim_start_matches("coop ").trim().to_string()))
        .unwrap_or_default();
    live.update_aux(|parts| parts.version = version);
    let mut usage: Vec<Provider> = Vec::new();
    let mut creds = Vec::new();
    let mut usage_at: Option<Instant> = None;
    // How long to wait before asking for usage again: longer each time a provider answers "too many requests".
    let mut usage_wait = Duration::from_secs(300);
    let mut was_offline = false;
    let mut last_credentials = String::new();
    // The last answers, saved, so the window shows accounts and limits at once on the next start.
    let saved = |name: &str| PathBuf::from(std::env::var("HOME").unwrap_or_default()).join(".cache/coop-gui/status").join(name);
    let keep = |name: &str, text: &str| {
        let path = saved(name);
        let _ = std::fs::create_dir_all(path.parent().unwrap_or(Path::new("/")));
        let _ = std::fs::write(path, text);
    };
    if let (Ok(c), Ok(u)) = (std::fs::read_to_string(saved("credentials.json")), std::fs::read_to_string(saved("usage.json")))
        && valid_list(&c, "agents")
        && valid_list(&u, "accounts")
    {
        let (providers, total, why) = parse_usage(&u);
        usage = providers;
        // An answer under five minutes old is not asked for again: a restart costs the provider nothing.
        let age = std::fs::metadata(saved("usage.json")).and_then(|m| m.modified()).ok().and_then(|at| at.elapsed().ok());
        if let Some(age) = age.filter(|age| *age < Duration::from_secs(300)) {
            usage_at = Instant::now().checked_sub(age);
        }
        if rate_limited(&mut usage, &[], SystemTime::now() + USAGE_BACKOFF.saturating_sub(age.unwrap_or_default())) {
            usage_wait = USAGE_BACKOFF;
        }
        creds = parse_credentials(&c);
        last_credentials = c;
        let merged = merge_accounts(&creds, usage.clone());
        live.update_aux(|parts| {
            parts.providers = merged;
            parts.total = total;
            parts.total_why = why;
            parts.usage_loaded = true;
        });
    }
    loop {
        if !live.shared.is_active() {
            std::thread::sleep(Duration::from_millis(300));
            continue;
        }
        if let Some(value) = live
            .coop(&["credentials", "--json"], None)
            .and_then(|o| serde_json::from_str::<Value>(&o).ok())
            .filter(|v| v["agents"].is_array())
        {
            let (out, partial) = refresh_credentials(&last_credentials, value, &mut usage);
            if out != last_credentials {
                usage_at = None;
                // Never pair the old cached limits with a replacement credential after a restart.
                keep("usage.json", "{}");
                keep("credentials.json", &out);
                last_credentials.clone_from(&out);
            }
            creds = parse_credentials(&out);
            let merged = merge_accounts(&creds, usage.clone());
            let note = partial.then(|| "Some sign-in details could not be read. Any accounts shown are from the last successful read.".to_string());
            // Nearly always the answer shown already, which then draws no frame.
            let shown = {
                let parts = live.parts.lock().unwrap_or_else(|e| e.into_inner());
                parts.providers == merged && parts.notes.iter().find(|n| n.0 == "credentials").map(|n| &n.1) == note.as_ref()
            };
            if !shown {
                live.update_aux(|parts| {
                    parts.providers = merged;
                    parts.note("credentials", note);
                });
            }
        } else {
            live.update_aux(|parts| {
                parts.note("credentials", Some("Account sign-in status unavailable. Showing the last successful read.".into()))
            });
        }
        // Back online: what failed while offline is read again now.
        let offline = live.parts.lock().unwrap_or_else(|e| e.into_inner()).offline;
        if was_offline && !offline {
            usage_at = None;
        }
        was_offline = offline;
        if usage_at.is_none_or(|t| t.elapsed() > usage_wait) {
            usage_at = Some(Instant::now());
            if let Some(out) = live.coop(&["usage", "--json"], None).filter(|o| valid_list(o, "accounts")) {
                keep("usage.json", &out);
                let (mut providers, total, why) = parse_usage(&out);
                let limited = providers.iter().flat_map(|p| &p.accounts).any(|a| a.facts.iter().any(too_many));
                usage_wait = if limited { (usage_wait * 2).clamp(USAGE_BACKOFF, Duration::from_secs(3600)) } else { Duration::from_secs(300) };
                rate_limited(&mut providers, &usage, SystemTime::now() + usage_wait);
                usage = providers;
                let merged = merge_accounts(&creds, usage.clone());
                live.update_aux(|parts| {
                    parts.providers = merged;
                    parts.total = total;
                    parts.total_why = why;
                    parts.usage_loaded = true;
                    parts.note("usage", None);
                });
            } else {
                live.update_aux(|parts| {
                    parts.usage_loaded = true;
                    parts.providers = merge_accounts(&creds, usage.clone());
                    parts.note("usage", Some("Usage unavailable. Any figures shown are from the last successful read.".into()));
                });
            }
        }
        // Behind another app nobody reads the accounts: a lost sign-in is still told within a minute.
        let front = crate::charts::window_active();
        live.shared.pause_until(Duration::from_secs(if front { 5 } else { 60 }), || !front && crate::charts::window_active());
    }
}

/// The first wait after a provider answers a usage lookup with "too many requests".
const USAGE_BACKOFF: Duration = Duration::from_secs(900);

fn too_many(fact: &(String, String)) -> bool {
    fact.0 == "Limits" && fact.1.ends_with("HTTP 429")
}

/// Says in plain words that a provider is limiting lookups and when the app asks again, and keeps
/// the limits last read for that account. True when any account was limited.
fn rate_limited(providers: &mut [Provider], before: &[Provider], again: SystemTime) -> bool {
    let mut any = false;
    for p in providers.iter_mut() {
        for a in p.accounts.iter_mut() {
            let Some(fact) = a.facts.iter_mut().find(|f| too_many(f)) else { continue };
            any = true;
            fact.1 = format!("The provider is limiting lookups. Trying again at {}.", &clock(again)[..5]);
            if let Some(was) = before.iter().find(|b| b.name == p.name).and_then(|b| b.accounts.iter().find(|b| b.name == a.name)) {
                a.limits = was.limits.clone();
            }
        }
    }
    any
}

// ---- containers ----

/// "248.5MiB", "197kB", "1.3GB" as bytes.
fn bytes(s: &str) -> f64 {
    let s = s.trim();
    let split = s.find(|c: char| c.is_ascii_alphabetic()).unwrap_or(s.len());
    let value: f64 = s[..split].trim().parse().unwrap_or(0.0);
    value
        * match &s[split..] {
            "kB" | "KB" => 1e3,
            "MB" => 1e6,
            "GB" => 1e9,
            "TB" => 1e12,
            "KiB" => 1024.0,
            "MiB" => 1024.0 * 1024.0,
            "GiB" => 1024.0 * 1024.0 * 1024.0,
            _ => 1.0,
        }
}

fn pair(s: &str) -> (f64, f64) {
    let (a, b) = s.split_once(" / ").unwrap_or((s, "0"));
    (bytes(a), bytes(b))
}

/// Shortens the 32-character ids in coop's container names.
fn short_name(name: &str) -> String {
    name.split('-')
        .map(|part| if part.len() >= 24 && part.chars().all(|c| c.is_ascii_hexdigit()) { &part[..8] } else { part })
        .collect::<Vec<_>>()
        .join("-")
}

#[derive(Default)]
struct Seen {
    label: String,
    health: ServiceState,
    tcp: Vec<(u16, u16)>,
    exec: Option<String>,
    net: Option<String>,
    /// The filesystem this container mounts or serves, which an agent's box and its file helper share.
    fs: Option<String>,
    group: String,
    role: String,
    uptime: String,
    dir: String,
    internal: bool,
    ports: Vec<String>,
}

impl Seen {
    fn row(&self, cli: &str, name: &str) -> BoxStat {
        BoxStat {
            runtime_cli: cli.to_owned(),
            container: name.to_owned(),
            name: if is_apple(cli) { name.to_owned() } else { short_name(name) },
            label: self.label.clone(),
            exec: self.exec.clone(),
            group: self.group.clone(),
            role: self.role.clone(),
            uptime: self.uptime.clone(),
            dir: self.dir.clone(),
            internal: self.internal,
            ports: self.ports.clone(),
            service_state: self.health,
            stats_missing: true,
            ..Default::default()
        }
    }
}

fn sort_boxes(boxes: &mut [BoxStat]) {
    boxes.sort_by(|a, b| (a.group == "This Mac").cmp(&(b.group == "This Mac")).then(a.group.cmp(&b.group)).then(a.name.cmp(&b.name)));
}

fn first_inventory(parts: &mut Parts, cli: &str, known: &HashMap<String, Seen>) {
    // Only publish identities while waiting for the first sample. Never
    // replace good metrics with placeholders on a routine refresh.
    if !parts.boxes_loaded || (parts.boxes.is_empty() && !known.is_empty()) {
        parts.boxes = known.iter().map(|(name, seen)| seen.row(cli, name)).collect();
        sort_boxes(&mut parts.boxes);
        parts.boxes_loaded = false;
    }
}

/// The published ports out of docker's Ports column: "127.0.0.1:31372->5432/tcp, 8080/tcp"
/// gives "localhost:31372". A port that is only exposed inside is left out, and an
/// address docker lists for both IPv4 and IPv6 is said once.
fn host_ports(column: &str) -> Vec<String> {
    let mut ports: Vec<String> = Vec::new();
    for part in column.split(", ") {
        let Some((host, _)) = part.split_once("->") else { continue };
        let said = host_address(host);
        if !ports.contains(&said) {
            ports.push(said);
        }
    }
    ports
}

/// A published host address as the window writes it.
fn host_address(host: &str) -> String {
    host.replace("[::]:", "0.0.0.0:").replace(":::", "0.0.0.0:").replace("127.0.0.1:", "localhost:")
}

/// One of a run's `published_ports` in `coop status --json`, written `host:port->container/protocol`:
/// the host address as `host_ports` writes it, and the box port it leads to.
fn published_port(said: &str) -> Option<(String, u16)> {
    let (host, inside) = said.split_once("->")?;
    let port = inside.split('/').next()?.parse().ok()?;
    Some((host_address(host), port))
}

fn runtime_health(v: &Value) -> ServiceState {
    let status = text(v, "Status");
    let health = text(v, "HealthStatus");
    match text(v, "State").as_str() {
        "exited" | "dead" => ServiceState::Stopped,
        "paused" | "restarting" | "removing" => ServiceState::Unhealthy,
        "created" => ServiceState::Starting,
        _ if status.ends_with("(unhealthy)") || health == "unhealthy" => ServiceState::Unhealthy,
        _ if status.ends_with("(health: starting)") || health == "starting" => ServiceState::Starting,
        _ if status.ends_with("(healthy)") || health == "healthy" => ServiceState::Healthy,
        _ => ServiceState::Running,
    }
}

// Only single TCP ports explicitly published on IPv4 loopback. No DNS, UDP,
// wildcard, remote host or range from a container label can become a probe.
fn loopback_tcp(ports: &str) -> Vec<(u16, u16)> {
    ports
        .split(',')
        .filter_map(|s| {
            let (host, guest) = s.trim().split_once("->")?;
            let guest = guest.strip_suffix("/tcp")?.parse::<u16>().ok().filter(|p| *p > 0)?;
            let host = host.strip_prefix("127.0.0.1:")?.parse::<u16>().ok().filter(|p| *p > 0)?;
            Some((host, guest))
        })
        .collect()
}

fn listening(port: u16) -> bool {
    use std::net::{Ipv4Addr, TcpStream};
    let Ok(stream) = TcpStream::connect_timeout(&(Ipv4Addr::LOCALHOST, port).into(), Duration::from_millis(80)) else { return false };
    // A port forward can accept and immediately reset a connection while its
    // target is down. Send no data, and give the forwarder time to reject it.
    if stream.set_read_timeout(Some(Duration::from_millis(50))).is_err() {
        return false;
    }
    match stream.peek(&mut [0u8; 1]) {
        Ok(n) => n > 0,
        Err(err) => matches!(err.kind(), std::io::ErrorKind::TimedOut | std::io::ErrorKind::WouldBlock),
    }
}

fn port_state(started: SystemTime, ports: &[u16], mut probe: impl FnMut(u16) -> Option<bool>) -> ServiceState {
    if ports.is_empty() {
        return ServiceState::Running;
    }
    for &port in ports {
        match probe(port) {
            Some(true) => {}
            None => return ServiceState::Running,
            Some(false) if elapsed(started) < 30 => return ServiceState::Starting,
            Some(false) => return ServiceState::Unreachable,
        }
    }
    ServiceState::Reachable
}

// Snapshot public ports under the status lock. Never hold that lock across
// socket I/O or probe a port whose publisher belongs to another execution.
fn service_checks(live: &Live, known: &HashMap<String, Seen>) -> Vec<(String, SystemTime, Vec<u16>)> {
    let mut checks = Vec::new();
    {
        let parts = live.parts.lock().unwrap_or_else(|e| e.into_inner());
        for p in &parts.projects {
            for run in p.running.iter().filter(|r| r.kind == "interactive" && r.box_label() == "Dev server" && !r.id.is_empty()) {
                let owns = |s: &Seen| s.exec.as_ref() == Some(&run.id);
                let Some((name, _)) = known.iter().find(|(_, s)| owns(s) && s.role == "box" && s.health == ServiceState::Running) else {
                    continue;
                };
                let ports: Option<Vec<u16>> = p
                    .project
                    .serve_ports
                    .iter()
                    .map(|port| {
                        let host = port.address.strip_prefix("localhost:")?.parse().ok()?;
                        known.values().any(|s| owns(s) && s.tcp.contains(&(host, port.port))).then_some(host)
                    })
                    .collect();
                if let Some(ports) = ports.filter(|ps| !ps.is_empty()) {
                    checks.push((name.clone(), run.started, ports));
                }
            }
        }
    }
    checks
}

fn service_states(checks: Vec<(String, SystemTime, Vec<u16>)>) -> HashMap<String, ServiceState> {
    let until = Instant::now() + Duration::from_millis(500);
    checks
        .into_iter()
        .map(|(name, started, ports)| {
            let state = port_state(started, &ports, |port| (Instant::now() < until).then(|| listening(port)));
            (name, state)
        })
        .collect()
}

/// Takes which box each network record belongs to from the containers running now. A record keeps
/// its box after the container is gone, for as long as the record itself is kept.
fn keep_boxes(parts: &mut Parts, running: HashMap<String, String>) {
    let records = &parts.records;
    parts.net_box.retain(|record, _| records.contains_key(record));
    parts.net_box.extend(running);
}

// Apple's list and stats commands return arrays. Keep the label map intact:
// commas in a label value must not turn into additional labels.
fn apple_rows(cli: &Path, stats: bool) -> Option<Vec<Value>> {
    let args: &[&str] = if stats { &["stats", "--no-stream", "--format", "json"] } else { &["list", "--format", "json"] };
    serde_json::from_str(&run_within(cli, args, None, SHORT_READ)?).ok()
}

/// The labels read from a Docker container. Docker prints all of a container's labels as one
/// text joined by commas, and a real value holds commas (Compose's `depends_on`), so a value could
/// read as a second label: `note=x,coop.execution=…` would make a stranger's container one coop
/// started. Each of these is asked for by name instead.
const DOCKER_LABELS: [&str; 10] = [
    "coop",
    "coop.execution",
    "coop.filesystem.parent",
    "coop.filesystem.role",
    "coop.network.role",
    "coop.network.run",
    "coop.serves",
    "com.docker.compose.project",
    "com.docker.compose.project.working_dir",
    "com.docker.compose.service",
];

/// One line per container: its row, a tab, then `DOCKER_LABELS` as a JSON object. JSON writes a
/// tab inside a text as `\t`, so the tab between the two is the only one.
fn docker_ps_format() -> String {
    let labels: Vec<String> = DOCKER_LABELS.iter().map(|key| format!("\"{key}\":{{{{json (.Label \"{key}\")}}}}")).collect(); // text: a Go template, not a sentence
    format!("{{{{json .}}}}\t{{{}}}", labels.join(","))
}

fn docker_rows(cli: &Path, stats: Option<&HashMap<String, Seen>>) -> Option<Vec<Value>> {
    let format = docker_ps_format();
    let args = if let Some(known) = stats {
        // Unqualified stats makes Docker collect metrics for every container on the Mac.
        if known.is_empty() {
            return Some(Vec::new());
        }
        let mut args = vec!["stats", "--no-stream", "--format", "{{json .}}", "--"];
        args.extend(known.keys().map(String::as_str));
        args
    } else {
        vec!["ps", "--no-trunc", "--format", &format]
    };
    let lines = run_within(cli, &args, None, SHORT_READ)?;
    if stats.is_some() {
        return Some(lines.lines().filter_map(|s| serde_json::from_str(s).ok()).collect());
    }
    // A partial inventory must never be mistaken for an idle machine.
    docker_inventory(&lines)
}

fn docker_inventory(lines: &str) -> Option<Vec<Value>> {
    lines
        .lines()
        .filter(|s| !s.trim().is_empty())
        .map(|s| {
            let (row, labels) = s.split_once('\t').unwrap_or((s, "{}"));
            let mut row: Value = serde_json::from_str(row).ok()?;
            row["ExactLabels"] = serde_json::from_str(labels).ok()?;
            Some(row)
        })
        .collect()
}

fn box_identity(v: &Value, apple: bool) -> (String, String, HashMap<String, String>) {
    if apple {
        let config = &v["configuration"];
        return (text(v, "id"), text(&config["image"], "reference"), serde_json::from_value(config["labels"].clone()).unwrap_or_default());
    }
    // Docker gives an empty text for a label the container does not have.
    let labels = v["ExactLabels"]
        .as_object()
        .into_iter()
        .flatten()
        .filter_map(|(k, v)| v.as_str().filter(|v| !v.is_empty()).map(|v| (k.clone(), v.to_owned())))
        .collect();
    (text(v, "Names"), text(v, "Image"), labels)
}

fn box_metrics(v: &Value, apple: bool) -> ((f64, f64), (f64, f64), f32) {
    if apple {
        return (
            (number(v, "memoryUsageBytes") as f64, number(v, "memoryLimitBytes") as f64),
            (number(v, "networkRxBytes") as f64, number(v, "networkTxBytes") as f64),
            v["cpuUtilization"].as_f64().unwrap_or_default() as f32 * 100.0,
        );
    }
    (pair(&text(v, "MemUsage")), pair(&text(v, "NetIO")), text(v, "CPUPerc").trim_end_matches('%').parse().unwrap_or(0.0))
}

pub fn is_apple(cli: &str) -> bool {
    Path::new(cli).file_name().is_some_and(|name| name == "container")
}

pub fn container_log_args(cli: &str, container: &str) -> Vec<String> {
    let limit = if is_apple(cli) { "-n" } else { "--tail" };
    [cli, "logs", "--follow", limit, "300", container].map(String::from).to_vec()
}

fn apple_ports(v: &Value, labels: &HashMap<String, String>) -> Vec<String> {
    let mut ports = Vec::new();
    for (key, guest) in labels {
        if let Some(host) = key.strip_prefix("coop.apple.port.").and_then(|s| s.parse::<u16>().ok())
            && host > 0
            && guest.parse::<u16>().is_ok_and(|p| p > 0)
        {
            ports.push(format!("localhost:{host}"));
        }
    }
    for p in v["configuration"]["publishedPorts"].as_array().into_iter().flatten() {
        let host = number(p, "hostPort");
        if p["hostAddress"] == "127.0.0.1" && p["count"] == 1 && (1..=65535).contains(&host) {
            ports.push(format!("localhost:{host}"));
        }
    }
    ports.sort();
    ports.dedup();
    ports
}

fn engine_rows(cli: &str, stats: Option<&HashMap<String, Seen>>) -> Option<Vec<Value>> {
    if cli.is_empty() {
        return None;
    }
    let apple = is_apple(cli);
    let rows = if apple { apple_rows(Path::new(cli), stats.is_some()) } else { docker_rows(Path::new(cli), stats) }?;
    if stats.is_none() && rows.iter().any(|r| text(r, if apple { "id" } else { "Names" }).is_empty()) {
        return None;
    }
    Some(rows)
}

#[derive(serde::Deserialize)]
pub struct RuntimeSelection {
    pub path: String,
    pub issue: Option<RuntimeIssue>,
}

/// Preview a preference in a child only. Existing supervisors and readers keep
/// their original environment until the user restarts the app.
pub fn runtime_selection(preview: Option<&str>) -> RuntimeSelection {
    let read = || {
        let mut cmd = Command::new(desktop_reader()?);
        cmd.arg("--runtime").stdin(Stdio::null()).env("PATH", child_path());
        if let Some(name) = preview {
            cmd.env("COOP_RUNTIME", name);
        }
        let out = crate::git::output_within(cmd, SHORT_READ).ok()?;
        if !out.status.success() {
            return None;
        }
        serde_json::from_slice(&out.stdout).ok()
    };
    read().unwrap_or(RuntimeSelection { path: String::new(), issue: Some(RuntimeIssue::Reader) })
}

pub fn selected_runtime() -> Option<String> {
    let path = runtime_selection(None).path;
    (!path.is_empty()).then_some(path)
}

fn container_loop(live: Arc<Live>) {
    let mut cli = String::new();
    let mut initial_engine = None;
    let mut known: HashMap<String, Seen> = HashMap::new();
    let mut listed_at: Option<Instant> = None;
    let mut stats_incomplete = false;
    let mut last: HashMap<String, (Instant, f64, f64)> = HashMap::new();
    let mut hist: HashMap<String, (Series, Series, Series, Series)> = HashMap::new();
    loop {
        if !live.shared.is_active() {
            std::thread::sleep(Duration::from_millis(300));
            continue;
        }
        // Behind another app nobody reads the figures: the containers are listed and measured a
        // few times a minute, enough for what the app does by itself.
        let front = crate::charts::window_active();
        if listed_at.is_none_or(|t| t.elapsed() > Duration::from_secs(if front { 4 } else { 15 })) {
            listed_at = Some(Instant::now());
            let selected = runtime_selection(None);
            if selected.path != cli {
                cli = selected.path;
                stats_incomplete = false;
                hist.clear();
                last.clear();
                known.clear();
                live.update_aux(|parts| {
                    // A service on the previous engine can outlive both its tab
                    // and its visibility here. Require a manual restart in that case.
                    if !cli.is_empty() {
                        parts.runtime_switched |= *initial_engine.get_or_insert(is_apple(&cli)) != is_apple(&cli);
                    }
                    parts.runtime_cli.clone_from(&cli);
                    parts.boxes_loaded = false;
                    parts.boxes.clear();
                    parts.net_box.clear();
                });
            }
            let apple = is_apple(&cli);
            match engine_rows(&cli, None) {
                Some(out) => {
                    known.clear();
                    let mut net_box: HashMap<String, String> = HashMap::new();
                    for v in out {
                        let (name, image, labels) = box_identity(&v, apple);
                        let label = |key: &str| labels.get(key).cloned();
                        let network = label(if apple { "coop.apple.network" } else { "coop.network.run" });
                        let ours = name.starts_with("coop-") || image.starts_with("coop") || labels.keys().any(|k| k.starts_with("coop."));
                        if !ours {
                            continue;
                        }
                        if let (Some(record), Some(id)) = (network.clone(), label("coop.execution")) {
                            net_box.insert(record, id);
                        }
                        // A service's Compose project is named coop-<project>-<id>.
                        // Its working directory is inside the project, and the
                        // project is the nearest folder above it with .agent.
                        let compose = label("com.docker.compose.project");
                        let private = compose.as_deref().is_some_and(|s| {
                            s.rsplit_once("-run-").is_some_and(|(_, hash)| !hash.is_empty() && hash.bytes().all(|b| b.is_ascii_hexdigit()))
                        });
                        let group = compose
                            .and_then(|p| {
                                p.strip_prefix("coop-").map(|rest| rest.rsplit_once('-').map(|x| x.0).unwrap_or(rest).to_string())
                            })
                            .unwrap_or_else(|| "This Mac".into());
                        let dir = label("com.docker.compose.project.working_dir")
                            .filter(|_| !private)
                            .and_then(|d| {
                                Path::new(&d).ancestors().find(|a| a.join(".agent").is_dir()).map(|a| a.to_string_lossy().into_owned())
                            })
                            .unwrap_or_default();
                        let service = label("com.docker.compose.service");
                        // coop names and labels what it starts. A container that only uses one of
                        // coop's images was started by someone else, and coop never removes it.
                        let started = name.starts_with("coop-")
                            || label("coop").is_some()
                            || label("coop.execution").is_some()
                            || label("coop.network.role").is_some()
                            || label("coop.filesystem.role").is_some()
                            || service.is_some();
                        let role: String = if !started {
                            "not started by co:op".into()
                        } else if let Some(service) = &service {
                            format!("service: {service}")
                        } else if label("coop.network.role").as_deref() == Some("agent") || label("coop.execution").is_some() {
                            "box".into()
                        } else if let Some(role) = label("coop.network.role") {
                            format!("network {role}")
                        } else if let Some(role) = label("coop.filesystem.role") {
                            if role == "owner" { "files".into() } else { format!("files {role}") }
                        } else if label("coop").as_deref() == Some("task-channel") {
                            "task tools".into()
                        } else if image.starts_with("coop-clients") {
                            "agent tools".into()
                        } else if name.contains("controller") {
                            "controller".into()
                        } else {
                            "box".into()
                        };
                        let label_text = if started { service.clone().unwrap_or_else(|| role.clone()) } else { name.clone() };
                        // Everything but a project's service and an agent's box
                        // is a helper coop starts and removes on its own.
                        let internal = started && service.is_none() && role != "box";
                        // A box's task tools carry no label that names it, but they mount a file from
                        // its network record's folder, artifacts-<record>.
                        let mounted = text(&v, "Mounts")
                            .split(',')
                            .find_map(|m| m.split("/network/artifacts-").nth(1).and_then(|r| r.split('/').next()).map(String::from));
                        known.insert(
                            name,
                            Seen {
                                label: label_text,
                                health: runtime_health(&v),
                                tcp: loopback_tcp(&text(&v, "Ports")),
                                exec: label("coop.execution").or_else(|| label("coop.serves")),
                                net: network.or(mounted),
                                fs: label("coop.filesystem.parent"),
                                group,
                                role,
                                dir,
                                internal,
                                ports: if apple { apple_ports(&v, &labels) } else { host_ports(&text(&v, "Ports")) },
                                uptime: if apple {
                                    time_of(&v["configuration"], "creationDate")
                                        .map(|t| fmt_dur(elapsed(t)))
                                        .unwrap_or_default()
                                } else {
                                    text(&v, "Status")
                                        .trim_start_matches("Up ")
                                        .split(" (")
                                        .next()
                                        .unwrap_or("")
                                        .trim_start_matches("About ")
                                        .replace("an hour", "1 hour")
                                        .replace("a minute", "1 minute")
                                },
                            },
                        );
                    }
                    // A helper belongs to the box whose network record or files it serves.
                    let by_fs: HashMap<String, String> = known.values().filter_map(|s| Some((s.fs.clone()?, s.exec.clone()?))).collect();
                    for seen in known.values_mut().filter(|s| s.exec.is_none()) {
                        seen.exec =
                            seen.net.as_ref().and_then(|n| net_box.get(n)).or_else(|| seen.fs.as_ref().and_then(|f| by_fs.get(f))).cloned();
                        // A project's service has a files helper too. The two share an id made
                        // from the files they share, so the helper is listed with its service.
                        if seen.exec.is_none() {
                            seen.exec = seen.fs.as_ref().map(|f| format!("fs:{f}"));
                        }
                    }
                    live.update_aux(|parts| {
                        parts.runtime_issue = selected.issue;
                        keep_boxes(parts, net_box);
                        first_inventory(parts, &cli, &known);
                    });
                }
                None => {
                    live.update_aux(|parts| {
                        parts.runtime_issue = selected.issue;
                        parts.note("docker", Some("The container runtime did not answer. Container figures may be out of date.".into()))
                    });
                    listed_at = None;
                    live.shared.pause(Duration::from_secs(4));
                    continue;
                }
            }
        }
        let started = Instant::now();
        let apple = is_apple(&cli);
        let (stats, service_states) = std::thread::scope(|scope| {
            let checks = if known.is_empty() || apple { Vec::new() } else { service_checks(&live, &known) };
            let checks = (!checks.is_empty()).then(|| scope.spawn(move || service_states(checks)));
            let stats = if known.is_empty() { None } else { engine_rows(&cli, Some(&known)) };
            (stats, checks.and_then(|job| job.join().ok()).unwrap_or_default())
        });
        let mut samples: HashMap<_, _> =
            stats.unwrap_or_default().into_iter().map(|v| (text(&v, if apple { "id" } else { "Name" }), v)).collect();
        // One helper exiting between ps and stats can fail the whole Docker batch.
        // Retry with fresh names once per gap. Persistent gaps belong on the affected
        // rows in Boxes, even when a different project is open in Needs you.
        let incomplete = known.keys().any(|name| !samples.contains_key(name));
        let retry = incomplete && !stats_incomplete;
        stats_incomplete = incomplete;
        if retry {
            listed_at = None;
            continue;
        }
        let t = now();
        let mut boxes = Vec::new();
        let mut cpu_total = 0.0f32;
        for (name, seen) in &known {
            let name = name.clone();
            let v = samples.remove(&name).unwrap_or(Value::Null);
            let ((mem, mem_limit), (rx, tx), cpu) = box_metrics(&v, apple);
            let (rx_rate, tx_rate) = match last.get(&name) {
                Some((at, prx, ptx)) => {
                    let dt = at.elapsed().as_secs_f64().max(0.5);
                    (((rx - prx).max(0.0) / dt) as f32, ((tx - ptx).max(0.0) / dt) as f32)
                }
                None => (0.0, 0.0),
            };
            if !v.is_null() {
                last.insert(name.clone(), (Instant::now(), rx, tx));
            }

            let h = hist.entry(name.clone()).or_default();
            if !v.is_null() {
                h.0.push(t, cpu);
                h.3.push(t, (mem / 1e6) as f32);
                h.1.push(t, rx_rate);
                h.2.push(t, tx_rate);
            }
            cpu_total += cpu;
            boxes.push(BoxStat {
                stats_missing: v.is_null(),
                service_state: service_states.get(&name).copied().unwrap_or(seen.health),
                cpu,
                mem: mem as u64,
                mem_limit: mem_limit as u64,
                rx_rate,
                tx_rate,
                pids: number(&v, if apple { "numProcesses" } else { "PIDs" }) as _,
                cpu_hist: h.0.clone(),
                mem_hist: h.3.clone(),
                rx_hist: h.1.clone(),
                tx_hist: h.2.clone(),
                ..seen.row(&cli, &name)
            });
        }
        sort_boxes(&mut boxes);
        hist.retain(|name, _| known.contains_key(name));
        last.retain(|name, _| known.contains_key(name));

        {
            let mut parts = live.parts.lock().unwrap_or_else(|e| e.into_inner());
            parts.boxes = boxes;
            parts.boxes_loaded = true;
            parts.inventory_at = listed_at;
            parts.note("docker", None);
            let parts = &mut *parts;
            live.shared.update(|w| {
                publish(parts, w, Change::Auxiliary);
                if !incomplete {
                    w.cpu_hist.push(t, cpu_total);
                }
                w.running_hist.push(t, w.runs.len() as f32);
            });
        }
        let spent = started.elapsed();
        let read = crate::charts::figures_read();
        let cycle = box_cycle(front, read);
        if spent < cycle {
            // Coming back to the front, or to a page with the figures, ends the long wait at once.
            live.shared.pause_until(cycle - spent, || !read && crate::charts::figures_read());
        }
    }
}

/// How long one round of measuring containers takes at least. Nobody reads the figures behind
/// another app or on a page without them, so those rounds are far apart.
fn box_cycle(front: bool, read: bool) -> Duration {
    Duration::from_secs(match (front, read) {
        (true, true) => 2,
        (true, false) => 10,
        (false, _) => 15,
    })
}

/// While a run is live, samples what crossed the filter once a second. Each
/// point is the average over the last thirty seconds, because coop reports a
/// connection's bytes when it closes: a shorter window shows one spike per closed
/// connection and zero between them, which reads as a graph that keeps resetting.
fn sample_loop(live: Arc<Live>) {
    loop {
        std::thread::sleep(Duration::from_secs(1));
        if !live.shared.is_active() {
            continue;
        }
        // Publishing rebuilds the world, so it happens only when a run is live.
        if !live.parts.lock().unwrap_or_else(|e| e.into_inner()).records.values().any(|r| r.live) {
            continue;
        }
        let t = now();
        live.update_aux(|parts| {
            for r in parts.records.values_mut().filter(|r| r.live) {
                if r.totals.bytes.is_none() {
                    r.window.clear();
                    continue;
                }
                r.window.push_back((Instant::now(), r.recv, r.sent));
                while r.window.len() > 31 {
                    r.window.pop_front();
                }
                let (Some(first), Some(last)) = (r.window.front(), r.window.back()) else { continue };
                let dt = last.0.duration_since(first.0).as_secs_f32();
                let (rx, tx) = if dt > 0.5 {
                    (last.1.saturating_sub(first.1) as f32 / dt, last.2.saturating_sub(first.2) as f32 / dt)
                } else {
                    (0.0, 0.0)
                };
                r.rx.push(t, rx);
                r.tx.push(t, tx);
            }
        });
    }
}

/// The running reader, for `reread`.
static LIVE: std::sync::OnceLock<Arc<Live>> = std::sync::OnceLock::new();

/// A header edit may leave the queue state unchanged. Refresh the source, not its old snapshot.
pub fn reread(path: &str) {
    if let Some(live) = LIVE.get() {
        live.refresh([(path.to_owned(), true)]);
    }
}

// Status and history refresh independently. Removing only the ahead row
// would briefly make the old tip appear under Shipped.
fn remove_tip(p: &mut ProjectPart, branch: &str, tip: &str, parent: &str) {
    if p.log_head == tip {
        p.log_head = parent.to_owned();
        p.log.retain(|c| c.sha != tip);
    }
    if let Some(b) = &mut p.project.branch
        && b.name == branch
    {
        p.commits.retain(|c| c.sha != tip);
        if let Some(tree) = &mut p.project.worktree {
            tree.missing.retain(|c| c.sha != tip);
            tree.dirty = true;
        }
        if b.ahead.first().is_some_and(|c| c.sha == tip) {
            b.ahead.remove(0);
            p.unsigned = b.unsigned() != 0;
        }
    }
}

pub fn uncommitted(path: &str, branch: &str, tip: &str, parent: &str) {
    let Some(live) = LIVE.get() else { return };
    live.update(|parts| {
        if let Some(p) = parts.projects.iter_mut().find(|p| p.project.path == path) {
            remove_tip(p, branch, tip, parent);
        }
    });
    refresh_worktree(path);
}

/// A push of these projects just succeeded: their branches have nothing left to push. The
/// list says so at once, and each project is read again to confirm it.
pub fn pushed(names: &[String]) {
    let Some(live) = LIVE.get() else { return };
    let mut paths = Vec::new();
    live.update(|parts| {
        for p in parts.projects.iter_mut().filter(|p| names.contains(&p.project.name)) {
            if let Some(b) = p.project.branch.as_mut() {
                b.ahead.clear();
            }
            if let Some(tree) = &mut p.project.worktree {
                tree.upstream = None;
            }
            p.unsigned = false;
            paths.push(p.project.path.clone());
        }
    });
    for path in paths {
        let live = live.clone();
        std::thread::spawn(move || {
            read_worktree(&live, &path);
            live.refresh([(path, true)]);
        });
    }
}

pub fn project_paths(paths: &[String]) -> Result<Vec<String>, String> {
    let mut names = HashSet::new();
    paths
        .iter()
        .map(|arg| {
            let path = std::fs::canonicalize(arg).map_err(|err| format!("{arg}: {err}"))?;
            if !path.is_dir() {
                return Err(format!("Expected a project directory: {arg}"));
            }
            let path = path.into_os_string().into_string().map_err(|_| "Project path is not UTF-8")?;
            if !names.insert(path.clone()) {
                return Err(format!("The same project folder is named twice: {arg}"));
            }
            Ok(path)
        })
        .collect()
}

/// No project would be listed: coop names none whose folder is still there, and so does the list
/// of folders added here. A settings folder synced from another Mac names folders this Mac does
/// not have, and a project taken off the list is not shown either, so neither counts.
fn nothing_to_show(listed: &[String], added: &[String], hidden: &[String]) -> bool {
    !listed.iter().chain(added).any(|p| !hidden.contains(p) && Path::new(p).is_dir())
}

pub fn spawn(shared: Arc<Shared>, fixed: Vec<String>) {
    // The projects seen last time, so their saved state shows before coop lists them again.
    let known: Vec<String> =
        std::fs::read_to_string(PathBuf::from(std::env::var("HOME").unwrap_or_default()).join(".cache/coop-gui/status/projects.txt"))
            .map(|t| t.lines().filter(|l| is_project(l)).map(String::from).collect())
            .unwrap_or_default();
    let live = Arc::new(Live {
        shared,
        parts: Mutex::new(Parts { fixed_paths: fixed, known_paths: known, ..Default::default() }),
        coop: find("coop"),
        watching: Mutex::new(HashSet::new()),
        reads: Mutex::default(),
        snapshots: Mutex::default(),
    });
    let _ = LIVE.set(live.clone());
    if live.parts.lock().unwrap_or_else(|e| e.into_inner()).fixed_paths.is_empty() {
        let follow = live.clone();
        std::thread::spawn(move || follow_all(follow));
        // The watch above prints a line per project and nothing for none, so whether this is a
        // first launch is asked once, with a command that ends. A coop that does not answer
        // counts as none too: the welcome page is where its problem is said.
        let first = live.clone();
        std::thread::spawn(move || {
            let home = std::env::var("HOME").ok();
            let listed = run(&first.coop, &["__desktop-status", "--projects"], home.as_deref())
                .and_then(|out| serde_json::from_str::<Vec<String>>(&out).ok())
                .map(|paths| paths.into_iter().filter(|p| is_project(p)).collect::<Vec<_>>());
            let (added, hidden) = chosen();
            let fresh = nothing_to_show(listed.as_deref().unwrap_or_default(), &added, &hidden);
            first.update_aux(|parts| {
                // Seed every row immediately, even if the first watch line takes seconds.
                if let Some(listed) = listed {
                    parts.known_paths = listed;
                }
                (parts.fresh, parts.listed) = (fresh, true);
            });
            first.shared.relist.store(true, Ordering::Relaxed);
        });
    } else {
        live.update_aux(|parts| parts.listed = true);
    }
    for work in [accounts_loop as fn(Arc<Live>), network_loop, day_loop, projects_loop, container_loop, sample_loop, offline_loop, disk_loop, loadout_loop] {
        let live = live.clone();
        std::thread::spawn(move || work(live));
    }
}

// ---- the editor, a project's checks, a fork's log ----

/// Splits a command the way a shell would, keeping a quoted part whole.
pub fn shell_split(line: &str) -> Vec<String> {
    let mut out = Vec::new();
    let mut word = String::new();
    let mut quote: Option<char> = None;
    let mut open = false;
    let mut chars = line.chars();
    while let Some(c) = chars.next() {
        match (quote, c) {
            (Some(q), c) if c == q => quote = None,
            (Some(_), c) => word.push(c),
            (None, '\'' | '"') => {
                quote = Some(c);
                open = true;
            }
            (None, '\\') => word.extend(chars.next()),
            (None, c) if c.is_whitespace() => {
                if open || !word.is_empty() {
                    out.push(std::mem::take(&mut word));
                }
                open = false;
            }
            (None, c) => word.push(c),
        }
    }
    if open || !word.is_empty() {
        out.push(word);
    }
    out
}

/// The editor a file opens in, as its command split into words. It is chosen
/// the way `coop fork open` chooses: `COOP_EDITOR` (from the environment or
/// coop.conf), then your global Git `core.editor`, then the first of cursor,
/// code, zed, idea and subl that is installed, then `$VISUAL` or `$EDITOR`.
/// Empty when none of those is set; the file then opens in the app macOS
/// uses for text.
pub fn editor() -> Vec<String> {
    static FOUND: std::sync::OnceLock<Vec<String>> = std::sync::OnceLock::new();
    FOUND
        .get_or_init(|| {
            let env = |key: &str| std::env::var(key).ok().filter(|v| !v.trim().is_empty());
            let conf = || {
                let home = std::env::var("HOME").unwrap_or_default();
                let path = env("COOP_CONF").map(PathBuf::from).unwrap_or_else(|| {
                    env("XDG_CONFIG_HOME").map(PathBuf::from).unwrap_or_else(|| PathBuf::from(&home).join(".config")).join("coop/coop.conf")
                });
                let text = std::fs::read_to_string(path).ok()?;
                text.lines()
                    .find_map(|l| {
                        l.trim()
                            .trim_start_matches("export ")
                            .strip_prefix("COOP_EDITOR")
                            .and_then(|rest| rest.trim_start().strip_prefix('='))
                            .map(|v| v.trim().to_string())
                    })
                    .filter(|v| !v.is_empty())
            };
            let git =
                || crate::git::global("core.editor");
            let installed = || ["cursor", "code", "zed", "idea", "subl"].into_iter().find(|name| find(name).is_file()).map(String::from);
            let chosen = env("COOP_EDITOR")
                .or_else(conf)
                .or_else(git)
                .or_else(installed)
                .or_else(|| env("VISUAL"))
                .or_else(|| env("EDITOR"))
                .unwrap_or_default();
            shell_split(&chosen)
        })
        .clone()
}

/// What to call the editor in a sentence. Which program it is comes from the person's own
/// settings (`editor`), so the window names none.
pub fn editor_name() -> String {
    "your editor".into()
}

/// The commands that follow a log now, by process id: `coop fork logs --follow` and a container's
/// log reader never end by themselves, and outlived the app by days when it quit.
static FOLLOWERS: Mutex<Vec<u32>> = Mutex::new(Vec::new());

/// Ends every command that follows a log, for the app's quit.
pub fn stop_followers() {
    for pid in FOLLOWERS.lock().unwrap_or_else(|e| e.into_inner()).drain(..) {
        // SAFETY: kill takes a process id and a signal and touches no memory. The id is a child
        // this process started and has not waited for, so it names no other process.
        unsafe { libc::kill(pid as libc::pid_t, libc::SIGTERM) };
    }
}

/// Read both streams through one pipe to keep the order in which lines arrived.
/// Polling a fixed-size tail loses the count as soon as it fills up.
pub fn follow_log(mut command: Command, tail: &LogTail, limit: usize) {
    let spawn = move || -> std::io::Result<_> {
        let (read, write) = std::io::pipe()?;
        let child =
            command.env("PATH", child_path()).env("NO_COLOR", "1").stdin(Stdio::null()).stdout(write.try_clone()?).stderr(write).spawn()?;
        // The parent must release both writers for the reader to see EOF.
        drop(command);
        Ok((child, read))
    };
    let (mut child, read) = match spawn() {
        Ok(pair) => pair,
        Err(err) => {
            *tail.lines.lock().unwrap_or_else(|e| e.into_inner()) = vec![format!("Could not open the log: {err}")];
            return tail.loaded.store(true, Ordering::Relaxed);
        }
    };
    let pid = child.id();
    FOLLOWERS.lock().unwrap_or_else(|e| e.into_inner()).push(pid);
    std::thread::scope(|scope| {
        scope.spawn(move || {
            for line in printed_lines(read) {
                let line = plain_line(&line);
                let mut lines = tail.lines.lock().unwrap_or_else(|e| e.into_inner());
                lines.push(line);
                tail.completed.fetch_add(1, Ordering::Relaxed);
                let over = lines.len().saturating_sub(limit);
                lines.drain(..over);
            }
        });
        let started = Instant::now();
        while !tail.stop.load(Ordering::Relaxed) && matches!(child.try_wait(), Ok(None)) {
            if started.elapsed() > Duration::from_millis(400) {
                tail.loaded.store(true, Ordering::Relaxed);
            }
            std::thread::sleep(Duration::from_millis(100));
        }
        // Off the list before it is waited for: after the wait its id can name another process.
        FOLLOWERS.lock().unwrap_or_else(|e| e.into_inner()).retain(|p| *p != pid);
        let _ = child.kill();
        let _ = child.wait();
    });
    tail.loaded.store(true, Ordering::Relaxed);
}

// ---- coop's JSON forms ----

/// An agent's name as coop titles its block: "claude" is "Claude".
pub fn title(agent: &str) -> String {
    let mut chars = agent.chars();
    chars.next().map(|c| c.to_uppercase().collect::<String>() + chars.as_str()).unwrap_or_default()
}

fn time_of(v: &Value, key: &str) -> Option<SystemTime> {
    parse_time(v.get(key)?.as_str()?)
}

#[derive(Clone, Default)]
struct Spend {
    usd: f64,
    available: bool,
    partial: bool,
    approximate: bool,
    /// Why the sum is a floor: requests with no price, accounts with no history, and whether
    /// some history was cut short or could not be listed.
    unpriced: u64,
    missing: u32,
    cut: bool,
}

impl Spend {
    fn add(&mut self, value: &Value) {
        let partial = flag(value, "partial") || number(value, "unpriced_requests") > 0;
        self.partial |= partial || !flag(value, "available");
        self.unpriced += number(value, "unpriced_requests");
        self.missing += u32::from(!flag(value, "available"));
        self.cut |= flag(value, "partial");
        if flag(value, "available")
            && let Some(usd) = value["usd"].as_f64().filter(|n| *n >= 0. && (!partial || *n > 0.))
        {
            self.available = true;
            self.usd += usd;
            self.approximate |= flag(value, "approximate");
        }
    }

    fn label(&self) -> Option<String> {
        self.available.then(|| {
            // A total with a part missing is shown as the sum it has, with no "at least" sign.
            let qualifier = if self.partial {
                ""
            } else if self.approximate {
                "≈"
            } else {
                ""
            };
            format!("{qualifier}${:.2}/30d", self.usd)
        })
    }

    /// Why the sum is at least what was spent, not all of it. Empty when it is all of it.
    fn why(&self) -> String {
        if !self.available || !self.partial {
            return String::new();
        }
        match (self.unpriced, self.missing) {
            (1, _) => "1 request has no known price".to_string(),
            (n, _) if n > 1 => format!("{} requests have no known price", fmt_count(n)),
            (_, 1) => "1 account has no history".to_string(),
            (_, n) if n > 1 => format!("{n} accounts have no history"),
            _ => "Some history is missing".to_string(),
        }
    }
}

/// Reads `coop credentials --json`: which accounts exist, which is the default, and which need
/// a sign-in. It answers at once, so it fills the page before `coop usage` has asked each
/// provider for its limits.
fn parse_credentials(out: &str) -> Vec<Provider> {
    let Ok(v) = serde_json::from_str::<Value>(out) else { return Vec::new() };
    list(&v, "agents")
        .iter()
        .map(|agent| Provider {
            name: title(&text(agent, "agent")),
            accounts: list(agent, "accounts")
                .iter()
                .map(|a| {
                    let sign_in = text(a, "sign_in");
                    let (status, refreshed) = match sign_in.as_str() {
                        "sign_in_again" => (SIGNED_OUT.to_string(), None),
                        "not_signed_in" => ("Not signed in".to_string(), None),
                        _ if text(a, "source") == "environment" => ("environment file".to_string(), None),
                        _ => (String::new(), time_of(a, "refreshed_at")),
                    };
                    let login = text(a, "login");
                    Account {
                        name: text(a, "account"),
                        ok: sign_in == "ok",
                        status,
                        refreshed,
                        default: flag(a, "default"),
                        command: Some(login).filter(|l| !l.is_empty()),
                        server: Some(text(a, "server")).filter(|s| !s.is_empty()),
                        ..Default::default()
                    }
                })
                .collect(),
            subtotal: None,
        })
        .collect()
}

/// Reads `coop usage --json`: each account's limits and what its recorded requests would cost.
/// History no single account owns counts toward its agent's subtotal and is not listed.
fn parse_usage(out: &str) -> (Vec<Provider>, Option<String>, String) {
    let Ok(v) = serde_json::from_str::<Value>(out) else { return (Vec::new(), None, String::new()) };
    let mut providers: Vec<Provider> = Vec::new();
    let mut sums: Vec<Spend> = Vec::new();
    let mut total = Spend { partial: v["unlisted"].as_object().is_some_and(|u| !u.is_empty()), ..Default::default() };
    for row in list(&v, "accounts") {
        let name = title(&text(row, "agent"));
        let index = match providers.iter().position(|p| p.name == name) {
            Some(i) => i,
            None => {
                providers.push(Provider { name: name.clone(), ..Default::default() });
                sums.push(Spend::default());
                providers.len() - 1
            }
        };
        let spend = &row["spend_30_days"];
        // The CLI includes a shared row even when there is no shared history store.
        if (!flag(row, "shared") && !flag(row, "desktop_missing"))
            || flag(spend, "available")
            || flag(spend, "partial")
            || number(spend, "unpriced_requests") > 0
        {
            sums[index].add(spend);
            total.add(spend);
        }
        if flag(row, "shared") {
            continue;
        }
        let mut own = Spend::default();
        own.add(spend);
        let mut account = Account { name: text(row, "account"), ok: true, estimate: own.label(), ..Default::default() };
        // Resets of a limit the account has saved up and can still spend, and when the first is lost.
        if let Some(n) = row["reset_credits"]["available"].as_u64().filter(|n| *n > 0) {
            let now = SystemTime::now();
            let first = list(&row["reset_credits"], "expirations")
                .iter()
                .filter_map(|e| e.as_str().and_then(parse_time))
                .filter(|at| *at > now)
                .min();
            let said = match first {
                Some(at) => format!("{n} · {} {}", if n == 1 { "expires" } else { "first expires" }, fmt_when(at)),
                None => n.to_string(),
            };
            account.facts.push(("Saved resets".into(), said));
        }
        for limit in list(row, "limits") {
            let used = limit.get("used_percent").and_then(Value::as_f64).map(|u| u as f32);
            let resets = time_of(limit, "resets_at");
            // An amount such as credits comes with more decimals than anyone reads.
            let remaining = text(limit, "remaining");
            let remaining = match remaining.parse::<f64>() {
                Ok(n) if n >= 0. && n.is_finite() => format!("{} left", fmt_count(n.round() as u64)),
                _ => remaining,
            };
            let mut details = vec![remaining, text(limit, "note")];
            if let Some(available) = limit["available"].as_bool() {
                details.push(if available { "Available" } else { "Unavailable" }.into());
            }
            let note = details.into_iter().filter(|s| !s.is_empty()).collect::<Vec<_>>().join(" · ");
            account.limits.push(Limit { label: text(limit, "name"), used, note, resets });
        }
        account.plan = text(row, "plan");
        for (label, key) in [("Sign-in", "auth"), ("Note", "note")] {
            let value = text(row, key);
            if !value.is_empty() {
                account.facts.push((label.to_string(), value));
            }
        }
        let error = text(row, "limits_error");
        let login = text(row, "login");
        if !login.is_empty() {
            account.ok = false;
            account.command = Some(login);
        }
        if !error.is_empty() {
            account.limits.clear();
            account.facts.push(("Limits".to_string(), error));
        }
        providers[index].accounts.push(account);
    }
    for (provider, sum) in providers.iter_mut().zip(&sums) {
        provider.subtotal = sum.label();
    }
    (providers, total.label(), total.why())
}

/// Reads `coop net --json`: the sentence about the mode, the approved rules, and whether new runs
/// wait for an approval. A rule a pending request adds is listed as pending.
fn policy_from(v: &Value) -> Policy {
    let rules = |items: &[Value], pending: bool| {
        let mut rules = Vec::new();
        for r in items {
            let Some(to) = r.get("to") else { continue };
            // A provider rule names no host: it is listed by the provider's name, as the review does.
            let provider = Some(text(to, "provider")).filter(|p| !p.is_empty()).map(|p| format!("provider {p}"));
            let Some(host) = ["domain", "ip", "cidr", "service"].iter().map(|k| text(to, k)).find(|h| !h.is_empty()).or(provider) else { continue };
            let ports = list(r, "ports").iter().filter_map(Value::as_u64).filter_map(|n| u16::try_from(n).ok()).collect();
            rules.push(Rule { host, ports, proto: text(r, "protocol").to_uppercase(), pending, ..Default::default() });
        }
        rules
    };
    let mut policy = Policy { mode: text(v, "mode"), summary: text(v, "summary"), rules: rules(list(v, "approved_rules"), false), ..Default::default() };
    if let Some(pending) = v.get("pending").filter(|p| !p.is_null()) {
        policy.attention = format!("{}. {}", text(pending, "headline"), text(pending, "reason"));
        let add = rules(list(pending, "add"), true);
        policy.rules.extend_from_slice(&add);
        policy.pending = Some(Pending {
            headline: text(pending, "headline"),
            reason: text(pending, "reason"),
            refused: pending.get("refused").and_then(Value::as_bool).unwrap_or(false),
            runs_on_approval: pending.get("runs_on_approval").and_then(Value::as_bool).unwrap_or(false),
            mode: text(v, "mode"),
            requested_mode: text(pending, "requested_mode"),
            add,
            remove: rules(list(pending, "remove"), false),
        });
    }
    let services = text(v, "services_need_rules");
    if policy.attention.is_empty() && !services.is_empty() {
        policy.services_need_rules = true;
        policy.attention = "Services need network rules. No box starts until you approve a rule for each service it uses".into();
    }
    policy.missing_files = list(v, "services_missing_files")
        .iter()
        .map(|f| (text(f, "service"), text(f, "path")))
        .filter(|(service, path)| !service.is_empty() && !path.is_empty())
        .collect();
    policy
}

/// One item for each file a service of the project needs and this Mac lacks, so the person sees
/// every path to create at once.
/// `box_build` of `coop status --json`: absent when a box can start without a build.
fn box_build_from(v: &Value) -> Option<BoxBuild> {
    let b = v.get("box_build").filter(|b| b.is_object())?;
    let command = list(b, "command").iter().filter_map(|w| w.as_str().map(String::from)).collect();
    Some(BoxBuild { reason: text(b, "reason"), command, refused: flag(b, "refused"), approved: flag(b, "approved") })
}

/// `secrets` of `coop status --json`: coop's review of the project's `box.secrets`.
fn secrets_from(v: &Value) -> Option<Secrets> {
    let s = v.get("secrets").filter(|s| s.is_object())?;
    let words = |v: &Value, key: &str| -> Vec<String> { list(v, key).iter().filter_map(|w| w.as_str().map(String::from)).collect() };
    let entries = list(s, "secrets")
        .iter()
        .map(|e| SecretEntry {
            name: text(e, "name"),
            optional: flag(e, "optional"),
            lines: words(e, "lines"),
            hosts: words(e, "hosts"),
            saved: flag(e, "saved"),
            saved_hosts: words(e, "saved_hosts"),
            shares: words(e, "shares"),
            covered: flag(e, "covered"),
            approved: flag(e, "approved"),
            others: list(e, "other_projects").iter().map(|o| (text(o, "path"), words(o, "lines"))).collect(),
            other_approvals: e.get("other_approvals").and_then(Value::as_u64).unwrap_or(0) as usize,
            digest: text(e, "digest"),
            uses: e.pointer("/usage/uses").and_then(Value::as_u64).unwrap_or(0),
            refused: e.pointer("/usage/refused").and_then(Value::as_u64).unwrap_or(0),
            last_use: e.pointer("/usage/last_use").and_then(Value::as_str).and_then(crate::model::parse_time),
            hours: e
                .pointer("/usage/hours")
                .and_then(Value::as_array)
                .map(|hours| {
                    hours
                        .iter()
                        .filter_map(|h| Some((crate::model::parse_time(h.get("at")?.as_str()?)?, h.get("uses").and_then(Value::as_u64).unwrap_or(0), h.get("refused").and_then(Value::as_u64).unwrap_or(0))))
                        .collect()
                })
                .unwrap_or_default(),
        })
        .filter(|e| !e.name.is_empty())
        .collect();
    let asks = list(s, "requests")
        .iter()
        .map(|r| SecretAsk { id: text(r, "id"), name: text(r, "name"), reason: text(r, "reason"), task: Some(text(r, "task")).filter(|t| !t.is_empty()) })
        .filter(|r| !r.id.is_empty())
        .collect();
    Some(Secrets { entries, asks })
}

/// One item for each secret a person has to save before agents can use it.
pub fn secret_needs(project: &str, secrets: &Secrets) -> Vec<Need> {
    secrets
        .waiting()
        .map(|(entry, ask)| Need {
            kind: NeedKind::Secret,
            title: match (entry.saved, ask) {
                (true, _) => format!("{} is saved for other sites than the project lists", entry.name),
                (false, Some(_)) => format!("An agent asks for {}", entry.name),
                (false, None) => format!("{} has no value on this Mac", entry.name),
            },
            project: project.to_string(),
            detail: if entry.optional {
                "The project lists it as optional. Agents run without it until you save a value".into()
            } else {
                "The project lists it under box.secrets. No box starts until you save a value".into()
            },
            since: None,
            action: "Add the value",
            argv: vec![entry.name.clone()],
            task: None,
            fork: None,
        })
        .collect()
}

pub fn missing_file_needs(project: &str, policy: &Policy) -> Vec<Need> {
    let need = |(service, path): &(String, String)| Need {
        kind: NeedKind::Files,
        title: format!("Service {service} needs {path}"),
        project: project.to_string(),
        detail: "The file does not exist. Create it on this Mac. No box that uses the service starts until then".into(),
        since: None,
        action: "Show the folder",
        argv: Vec::new(),
        task: None,
        fork: None,
    };
    policy.missing_files.iter().map(need).collect()
}

/// The boxes `coop status --json` says run now, with the agent, target, stage and roles each one
/// recorded.
fn running_from(v: &Value) -> Vec<Running> {
    list(v, "runs")
        .iter()
        .map(|r| Running {
            containers: list(r, "containers").iter().filter_map(|c| c["name"].as_str()).map(str::to_owned).collect(),
            published: list(r, "containers").iter().flat_map(|c| list(c, "published_ports")).filter_map(|p| published_port(p.as_str()?)).collect(),
            id: text(r, "id"),
            warm: text(r, "role") == "warm",
            session: text(r, "session"),
            label: text(r, "label"),
            kind: text(r, "kind"),
            fork: text(r, "fork"),
            task: text(r, "task"),
            started: time_of(r, "started_at").unwrap_or_else(SystemTime::now),
            agent: text(r, "agent"),
            target: text(r, "target"),
            stage: if flag(r, "waiting_for_services") { "Waiting for services".into() } else { text(r, "stage") },
            tokens: match (r["tokens_in"].as_u64(), r["tokens_out"].as_u64()) {
                (None, None) => None,
                (input, output) => Some(input.unwrap_or(0).saturating_add(output.unwrap_or(0))),
            },
            cost: r["reported_cost_usd"].as_f64().map(|c| c as f32),
            roles: list(r, "roles")
                .iter()
                .map(|role| Peer {
                    role: text(role, "name"),
                    mode: RoleMode::parse(&text(role, "mode")),
                    target: text(role, "target"),
                    busy: false,
                })
                .collect(),
        })
        .collect()
}

/// Where the last state of a project is kept, so the next start shows it at once.
fn status_cache(path: &str) -> PathBuf {
    use std::hash::{DefaultHasher, Hash, Hasher};
    let mut h = DefaultHasher::new();
    path.hash(&mut h);
    PathBuf::from(std::env::var("HOME").unwrap_or_default()).join(format!(".cache/coop-gui/status/{:016x}.json", h.finish()))
}

/// Applies one `coop status --json` document to its project.
fn apply_status(live: &Arc<Live>, path: &str, line: &str, persist: bool) -> bool {
    let Ok(v) = serde_json::from_str(line) else { return false };
    apply_document(live, path, line, v, persist)
}

fn apply_document(live: &Arc<Live>, path: &str, line: &str, v: Value, persist: bool) -> bool {
    // While a change of several projects is being written, each project's new state waits, so
    // the window shows the whole change in one step.
    if persist {
        let mut held = HELD.lock().unwrap_or_else(|e| e.into_inner());
        if held.0 > 0 {
            // A provisional read must never displace a waiting complete update.
            if v.get("loading_archive").is_some() {
                return true;
            }
            held.1.retain(|(waiting, _)| waiting != path);
            held.1.push((path.to_string(), line.to_string()));
            return true;
        }
    }
    document(path, v).is_some_and(|doc| !apply_documents(live, vec![(doc, persist.then(|| line.to_string()))]).is_empty())
}

/// How many holds are open, and the live status lines that wait for the last to end.
static HELD: Mutex<(usize, Vec<(String, String)>)> = Mutex::new((0, Vec::new()));

/// While one of these lives, no project's new status reaches the window. When the last is
/// dropped, every status that waited goes on the window in one change.
pub struct Hold(());

/// Holds every project's status back until the returned value is dropped. For a change that
/// writes several files, so the window never shows it half done.
pub fn hold() -> Hold {
    HELD.lock().unwrap_or_else(|e| e.into_inner()).0 += 1;
    Hold(())
}

impl Drop for Hold {
    fn drop(&mut self) {
        let waited = {
            let mut held = HELD.lock().unwrap_or_else(|e| e.into_inner());
            held.0 = held.0.saturating_sub(1);
            if held.0 > 0 {
                return;
            }
            std::mem::take(&mut held.1)
        };
        let Some(live) = LIVE.get() else { return };
        let docs: Vec<(Document, Option<String>)> =
            waited.into_iter().filter_map(|(path, line)| serde_json::from_str(&line).ok().and_then(|v| document(&path, v)).map(|doc| (doc, Some(line)))).collect();
        if !docs.is_empty() {
            apply_documents(live, docs);
        }
    }
}

/// One `coop status --json` document, read and ready to go on its project's row.
struct Document {
    path: String,
    generated: Option<SystemTime>,
    unavailable: bool,
    preview: bool,
    apply: Box<dyn FnOnce(&mut ProjectPart)>,
}

fn document(path: &str, v: Value) -> Option<Document> {
    if v["project"].as_str() != Some(path) || !v["version"].is_number() || !v.get("queues").is_some_and(|q| q.is_null() || q.is_array()) {
        return None;
    }
    let preview = v.get("loading_archive").is_some();
    let generated = time_of(&v, "generated_at");
    let problems = list(&v, "problems");
    let failed = |part: &str| problems.iter().any(|s| s.as_str().and_then(|s| s.split_once(':')).is_some_and(|(label, _)| label == part));
    let failed_parts = ["forks", "network", "approvals", "checks", "execution registry", "loop"].map(failed);
    let problems: Vec<String> = problems.iter().filter_map(|p| p.as_str().map(str::to_string)).collect();
    let queues = list(&v, "queues");
    let missing = queues.iter().filter(|q| !text(q, "error").is_empty() || !q["counts"].is_object()).count();
    let unavailable = failed("tasks") || (missing > 0 && missing == queues.len());
    let mut running = running_from(&v);
    let tasks = (!unavailable).then(|| {
        let (mut tasks, counts) = tasks_from(&v);
        // Each picture's size and time, read here so the window never reads them to draw a card.
        for t in tasks.iter_mut().filter(|t| !t.more.shots.is_empty()) {
            for shot in &mut t.more.shots {
                shot.key = shot_key(&shot.path);
            }
            if t.state == TaskState::Done {
                t.more.panel = Some(t.more.panel_shots());
            }
        }
        let mut backlog = backlog_from(&v);
        qualify_cards(&mut tasks, &mut backlog, &v, &mut running);
        (tasks, backlog, counts)
    });
    let forks = forks_from(list(&v, "forks"), &v["fork_approvals"]);
    let policy = v.get("network").filter(|n| !n.is_null()).map(policy_from);
    let box_build = box_build_from(&v);
    let unapproved: Vec<String> = list(&v, "unapproved").iter().filter_map(|n| n.as_str().map(str::to_string)).collect();
    let host_files: Vec<String> = list(&v, "host_files").iter().filter_map(|n| n.as_str().map(str::to_string)).collect();
    let secrets = secrets_from(&v);
    let branch = v.get("branch").filter(|b| !b.is_null()).map(|b| Branch {
        name: text(b, "name"),
        head: text(b, "head"),
        unborn: flag(b, "unborn"),
        upstream: text(b, "upstream"),
        ahead: list(b, "ahead")
            .iter()
            .map(|c| Ahead {
                sha: text(c, "id"),
                subject: text(c, "subject"),
                signed: flag(c, "signed"),
                at: time_of(c, "committed_at").unwrap_or(SystemTime::UNIX_EPOCH),
            })
            .collect(),
        behind: number(b, "behind") as usize,
        signing: crate::git::signing(),
        remotes: Vec::new(),
    });
    // Only a branch that follows no remote branch needs them: Push publishes it to one.
    let branch = branch.map(|mut b| {
        if b.upstream.is_empty() {
            b.remotes = remotes(path);
        }
        b
    });
    let checks = v.get("checks").map(Check::list).unwrap_or_default();
    let compose = has_services(path);
    let dev_server = flag(&v, "dev_server");
    let serve_ports = list(&v, "serve_ports")
        .iter()
        .map(|entry| ServePort {
            address: format!("localhost:{}", number(entry, "host")),
            port: number(entry, "port") as u16,
            name: text(entry, "name"),
            scheme: text(entry, "scheme"),
        })
        .collect();
    let auto_services = flag(&v, "auto_services");
    let auto_service_projects = list(&v, "auto_service_projects").iter().filter_map(|path| path.as_str().map(str::to_owned)).collect();
    let [forks_failed, network_failed, approvals_failed, checks_failed, running_failed, loop_failed] = failed_parts;
    let destination = destinations(path, queues);
    let (looping, loop_ran) = (flag(&v["loop"], "running"), !text(&v["loop"], "started_at").is_empty());
    let apply = move |p: &mut ProjectPart| {
        if let Some((tasks, backlog, counts)) = tasks {
            p.project.backlog = backlog.into();
            p.project.tasks = tasks.into();
            p.project.counts = counts;
        }
        (p.project.queues, p.project.queue_forks) = destination;
        p.project.task_warning = if unavailable {
            Some("Tasks unavailable. Any cards shown are from the last successful read.".into())
        } else if missing > 0 {
            Some(format!(
                "{missing} {} unavailable. Counts only include queues co:op could read.",
                if missing == 1 { "queue" } else { "queues" }
            ))
        } else {
            None
        };
        p.project.status_problems = problems;
        if !forks_failed {
            p.project.forks = forks;
        }
        p.unsigned = branch.as_ref().is_some_and(|b| b.unsigned() > 0);
        p.project.branch = branch;
        if !network_failed {
            p.project.policy = policy;
        }
        p.project.box_build = box_build;
        p.project.secrets = secrets;
        p.project.dev_server = dev_server;
        p.project.serve_ports = serve_ports;
        if !approvals_failed {
            p.project.unapproved = unapproved;
            p.project.host_files = host_files;
            p.project.auto_services = auto_services;
            p.project.auto_service_projects = auto_service_projects;
        }
        if !checks_failed {
            p.project.checks = checks;
        }
        p.project.compose = compose;
        if !running_failed {
            p.running = running;
        }
        p.project.background_loop = (!loop_failed).then_some(looping);
        if !loop_failed {
            p.project.loop_ran = loop_ran;
        }
        p.project.loaded |= !unavailable;
        p.project.archive_loading = preview;
    };
    Some(Document { path: path.to_string(), generated, unavailable, preview, apply: Box::new(apply) })
}

/// Puts status documents on their projects' rows in one change, and says which projects' it
/// took. A document with its line is a
/// live read, saved as the project's cache; one without is a replay of that cache.
fn apply_documents(live: &Arc<Live>, docs: Vec<(Document, Option<String>)>) -> HashSet<String> {
    // A slower read must not replace a newer one. Do the parsing and project file
    // reads before serializing acceptance, publication and caching.
    let mut snapshots = live.snapshots.lock().unwrap_or_else(|e| e.into_inner());
    let mut taken = Vec::new();
    for (doc, line) in docs {
        let persist = line.is_some();
        let previous = snapshots.get(&doc.path).copied();
        // A first view has no authority over a saved or live status. It cannot
        // set the freshness watermark, populate the cache or start an automatic build.
        if doc.preview {
            if persist && !doc.unavailable && previous.is_none() {
                taken.push((doc, false, None));
            }
            continue;
        }
        if doc.generated < previous.map(|(at, _)| at) {
            continue;
        }
        let live_status = persist || previous.is_some_and(|(at, fresh)| fresh && Some(at) == doc.generated);
        if let Some(at) = doc.generated {
            snapshots.insert(doc.path.clone(), (at, live_status));
        }
        taken.push((doc, live_status, line));
    }
    let paths: HashSet<String> = taken.iter().map(|(d, _, _)| d.path.clone()).collect();
    if taken.is_empty() {
        return paths;
    }
    let mut save = Vec::new();
    // The checkouts whose HEAD, or the remote branch it follows, is not where it was: (path, worktree_of).
    let mut moved: Vec<(String, String)> = Vec::new();
    live.update_parts(Change::Status, |parts| {
        let at: HashMap<String, usize> = parts.projects.iter().enumerate().map(|(i, p)| (p.project.path.clone(), i)).collect();
        for (doc, live_status, line) in taken {
            let persist = line.is_some();
            if let Some(line) = line.filter(|_| !doc.unavailable) {
                save.push((status_cache(&doc.path), line));
            }
            if let Some(&i) = at.get(&doc.path) {
                if doc.preview && parts.projects[i].project.loaded {
                    continue;
                }
                let place = |p: &ProjectPart| {
                    p.project.branch.as_ref().map(|b| (b.name.clone(), b.head.clone(), b.ahead.first().map(|c| c.sha.clone()), b.ahead.len(), b.behind))
                };
                let was = place(&parts.projects[i]);
                (doc.apply)(&mut parts.projects[i]);
                if was.is_some() && was != place(&parts.projects[i]) {
                    let p = &parts.projects[i].project;
                    moved.push((p.path.clone(), p.worktree_of.clone()));
                }
                parts.projects[i].project.live_status = live_status;
                // The cache paints the window before the first live status. It cannot start a build.
                let build = &mut parts.projects[i].project.box_build;
                if !persist && build.as_ref().is_some_and(BoxBuild::automatic) {
                    *build = None;
                }
            }
        }
        // Only what a worktree's comparison depends on: most projects have no worktree.
        moved.retain(|(path, of)| match of.is_empty() {
            true => parts.projects.iter().any(|p| p.project.worktree_of == *path),
            false => parts.projects.iter().any(|p| p.project.path == *path && p.project.worktree.is_some()),
        });
    });
    if !moved.is_empty() {
        let live = live.clone();
        std::thread::spawn(move || follow_moves(&live, moved));
    }
    for (cache, line) in save {
        if let Some(parent) = cache.parent() {
            let _ = std::fs::create_dir_all(parent);
            let _ = std::fs::write(cache, line);
        }
    }
    paths
}

/// The projects a person added to the list by hand, and the ones they took off it.
static CHOSEN: Mutex<Option<(Vec<String>, Vec<String>)>> = Mutex::new(None);

/// The app's settings, next to coop's own: the project list, its order and remembered choices.
/// They follow coop's config to another Mac.
pub fn config_dir() -> PathBuf {
    let config = std::env::var("XDG_CONFIG_HOME")
        .ok()
        .filter(|v| !v.is_empty())
        .map(PathBuf::from)
        .unwrap_or_else(|| PathBuf::from(std::env::var("HOME").unwrap_or_default()).join(".config"));
    config.join("coop/gui")
}

/// What this Mac's window was doing: its layout, drafts and comments not sent yet. Two Macs
/// writing one synced copy would lose each other's drafts, so this stays local.
pub fn state_dir() -> PathBuf {
    let state = std::env::var("XDG_STATE_HOME")
        .ok()
        .filter(|v| !v.is_empty())
        .map(PathBuf::from)
        .unwrap_or_else(|| PathBuf::from(std::env::var("HOME").unwrap_or_default()).join(".local/state"));
    state.join("coop-gui")
}

fn chosen_file() -> PathBuf {
    config_dir().join("projects")
}

/// One folder per line: "+" in front of one that was added, "-" in front of one taken off.
fn chosen() -> (Vec<String>, Vec<String>) {
    let mut kept = CHOSEN.lock().unwrap_or_else(|e| e.into_inner());
    kept.get_or_insert_with(|| {
        let text = std::fs::read_to_string(chosen_file()).unwrap_or_default();
        let pick = |mark: char| text.lines().filter_map(|l| l.strip_prefix(mark)).map(String::from).collect();
        (pick('+'), pick('-'))
    })
    .clone()
}

fn set_chosen(change: impl FnOnce(&mut Vec<String>, &mut Vec<String>)) {
    let (mut added, mut hidden) = chosen();
    change(&mut added, &mut hidden);
    let text: String = added.iter().map(|p| format!("+{p}\n")).chain(hidden.iter().map(|p| format!("-{p}\n"))).collect();
    let file = chosen_file();
    if let Some(dir) = file.parent() {
        let _ = std::fs::create_dir_all(dir);
    }
    let _ = std::fs::write(file, text);
    *CHOSEN.lock().unwrap_or_else(|e| e.into_inner()) = Some((added, hidden));
}

/// The projects in the order the list was dragged into, one folder per line.
static ORDER: Mutex<Option<Vec<String>>> = Mutex::new(None);

fn order() -> Vec<String> {
    ORDER
        .lock()
        .unwrap_or_else(|e| e.into_inner())
        .get_or_insert_with(|| {
            std::fs::read_to_string(chosen_file().with_file_name("order")).unwrap_or_default().lines().map(String::from).collect()
        })
        .clone()
}

/// Moves a project in the list to just before another, or to the end, and keeps the list so.
pub fn move_project(path: &str, before: Option<&str>) {
    let Some(live) = LIVE.get() else { return };
    if before == Some(path) {
        return;
    }
    let mut paths: Vec<String> = live
        .parts
        .lock()
        .unwrap_or_else(|e| e.into_inner())
        .projects
        .iter()
        .map(|p| p.project.path.clone())
        .filter(|p| p != path)
        .collect();
    let at = before.and_then(|b| paths.iter().position(|p| p == b)).unwrap_or(paths.len());
    paths.insert(at, path.to_string());
    live.update(|parts| parts.projects.sort_by_key(|p| paths.iter().position(|w| w == &p.project.path)));
    save_order(paths);
}

fn save_order(paths: Vec<String>) {
    let file = chosen_file().with_file_name("order");
    if let Some(dir) = file.parent() {
        let _ = std::fs::create_dir_all(dir);
    }
    let _ = std::fs::write(file, paths.iter().map(|p| format!("{p}\n")).collect::<String>());
    *ORDER.lock().unwrap_or_else(|e| e.into_inner()) = Some(paths);
}

/// Where the window keeps what it showed last: its page, project, filters and place on screen.
pub fn state_file() -> PathBuf {
    state_dir().join("state")
}

/// Puts a folder on the list of projects, and keeps it there.
pub fn add_project(path: &str) {
    let path = path.trim_end_matches('/').to_string();
    set_chosen(|added, hidden| {
        hidden.retain(|p| *p != path);
        if !added.contains(&path) {
            added.push(path.clone());
        }
    });
    // Reading it once is also what makes coop list it from now on.
    if let Some(live) = LIVE.get() {
        live.refresh([(path, true)]);
    }
}

/// Takes a project off the list. Nothing in its folder changes.
pub fn hide_project(path: &str) {
    set_chosen(|added, hidden| {
        added.retain(|p| p != path);
        // The newest removal is last: the add menu offers the latest few again.
        hidden.retain(|p| p != path);
        hidden.push(path.to_string());
    });
}

/// The folders taken off the list last, newest first, that are still folders: at most `most`.
pub fn recently_closed(most: usize) -> Vec<String> {
    chosen().1.into_iter().rev().filter(|p| std::path::Path::new(p).is_dir()).take(most).collect()
}

/// The project the window is narrowed to.
static OPEN: Mutex<Option<String>> = Mutex::new(None);

static SELECTION: AtomicUsize = AtomicUsize::new(0);

pub fn open_project(name: Option<String>) {
    let mut open = OPEN.lock().unwrap_or_else(|e| e.into_inner());
    if *open != name {
        *open = name;
        SELECTION.fetch_add(1, Ordering::Release);
    }
}

/// A project with something going on: one of the few worked in last, the one the window is
/// narrowed to, or one with a session, a running fork or a claimed task.
fn busy(live: &Live, path: &str) -> bool {
    let open = OPEN.lock().unwrap_or_else(|e| e.into_inner()).clone();
    let parts = live.parts.lock().unwrap_or_else(|e| e.into_inner());
    if !parts.fixed_paths.is_empty() {
        return true;
    }
    let Some(at) = parts.projects.iter().position(|p| p.project.path == path) else { return false };
    let p = &parts.projects[at];
    at < 4
        || open.as_deref() == Some(p.project.name.as_str())
        || !p.running.is_empty()
        || p.project.forks.iter().any(|f| f.running)
        || p.project.tasks.iter().any(|t| t.state == TaskState::InProgress)
}

/// Reads what the projects are given now, after a save of it. Blocking, as `refresh_now` is.
pub fn refresh_loadout() {
    if let Some(live) = LIVE.get() {
        read_loadout(live);
    }
}

fn read_loadout(live: &Live) {
    // One at a time: an older reading never lands on a newer one.
    static READING: Mutex<()> = Mutex::new(());
    let _one = READING.lock().unwrap_or_else(|e| e.into_inner());
    let paths: Vec<String> = live.parts.lock().unwrap_or_else(|e| e.into_inner()).projects.iter().map(|p| p.project.path.clone()).collect();
    let mut args = vec!["__desktop-loadout"];
    args.extend(paths.iter().map(String::as_str));
    let read = live.coop(&args, None).and_then(|out| crate::loadout::parse(&out));
    live.update_aux(|parts| match read {
        Some(read) => parts.loadout = Arc::new(read),
        // What was read before stays, with the reason it may be old.
        None => {
            let kept = Arc::make_mut(&mut parts.loadout);
            (kept.loaded, kept.error) = (true, "co:op tries again soon.".into());
        }
    });
}

/// The servers change when the person edits a file or a form, and their counts every half minute of
/// a run, which the traffic chart marks while its two minutes last. A new project is read at once.
fn loadout_loop(live: Arc<Live>) {
    let mut seen = (0, None::<Instant>);
    loop {
        std::thread::sleep(Duration::from_secs(1));
        if !live.shared.is_active() {
            continue;
        }
        let projects = live.parts.lock().unwrap_or_else(|e| e.into_inner()).projects.len();
        let every = if crate::charts::window_active() { 15 } else { 300 };
        if projects == seen.0 && seen.1.is_some_and(|at| at.elapsed() < Duration::from_secs(every)) {
            continue;
        }
        read_loadout(&live);
        seen = (projects, Some(Instant::now()));
    }
}

/// Reads one project now, for a change no file time shows coop's watch, such as an approval.
/// Call on the background executor before choosing the next open decision.
pub fn refresh_now(path: &str) {
    if let Some(live) = LIVE.get() {
        read_once(live, path);
    }
}

fn read_once(live: &Arc<Live>, path: &str) {
    if let Some(line) = live.coop(&[STATUS, "--json"], Some(path)) {
        let line = line.trim();
        apply_status(live, path, line, true);
    }
}

/// Puts a project coop names into the list of the ones it ran in. The first listing is in coop's
/// order, the one used last first. A project that joins later was used just now: it goes first.
fn joined(seen: &mut Vec<String>, path: String, later: bool) {
    if later {
        seen.insert(0, path);
    } else {
        seen.push(path);
    }
}

/// Sends `signal` to the loop that runs in `dir`: whether one runs there, or None when coop did
/// not say, so a loop that goes on is never called one that is not there. Blocking.
pub fn signal_loop(dir: &str, signal: i32) -> Option<bool> {
    signal_loop_with(&find("coop"), dir, signal)
}

fn signal_loop_with(coop: &Path, dir: &str, signal: i32) -> Option<bool> {
    let v: Value = serde_json::from_str(&run_within(coop, &["status", "--json"], Some(dir), SHORT_READ)?).ok()?;
    let pid = v.pointer("/loop/pid").and_then(Value::as_i64).filter(|_| flag(&v["loop"], "running"));
    // SAFETY: kill only sends a signal, to the one process a positive id names.
    Some(pid.and_then(|pid| i32::try_from(pid).ok()).is_some_and(|pid| pid > 0 && unsafe { libc::kill(pid, signal) } == 0))
}

/// What a watch prints every half minute while it works, when `COOP_DESKTOP_BEAT` asks for it: one
/// with nothing new is silent for hours, and so is one that hangs.
const BEAT: &str = r#"{"beat":true}"#;
/// How long a watch may print nothing, no beat either, before it is started again.
const WATCH_SILENT: Duration = Duration::from_secs(180);

/// Hands each line of a status watch to `each` until it ends, or prints nothing for `silent` after
/// its first beat, and then ends it. A coop that never prints a beat is waited for as before.
fn watch_lines(mut child: Child, silent: Duration, mut each: impl FnMut(&str)) {
    if let Some(out) = child.stdout.take() {
        // One line waits at most, so a large status is held by coop's pipe and not by this queue.
        let (send, lines) = std::sync::mpsc::sync_channel(1);
        std::thread::spawn(move || {
            for line in printed_lines(out) {
                if send.send(line).is_err() {
                    break;
                }
            }
        });
        let mut beats = false;
        while let Some(line) = if beats { lines.recv_timeout(silent).ok() } else { lines.recv().ok() } {
            if line == BEAT {
                beats = true;
            } else {
                each(&line);
            }
        }
    }
    let _ = child.kill();
    let _ = child.wait();
}

/// Follows every project coop was run in through one `coop status --watch --all-projects`:
/// each line is one project's state, printed when that project changed. The projects it names
/// are the window's list.
fn follow_all(live: Arc<Live>) {
    let list = PathBuf::from(std::env::var("HOME").unwrap_or_default()).join(".cache/coop-gui/status/projects.txt");
    loop {
        let child = Command::new(find("coop"))
            .args([STATUS, "--json", "--watch", "--all-projects"])
            .env("COOP_DESKTOP_PROGRESSIVE", "1")
            .env("COOP_DESKTOP_BEAT", "1")
            .current_dir(std::env::var("HOME").unwrap_or_else(|_| "/".into()))
            .env("PATH", child_path())
            .env("NO_COLOR", "1")
            .stdin(Stdio::null())
            .stdout(Stdio::piped())
            .stderr(Stdio::null())
            .spawn();
        if let Ok(child) = child {
            // The first lines are every project, the one used last first; later ones join.
            let (mut seen, started) = (Vec::new(), Instant::now());
            watch_lines(child, WATCH_SILENT, |line| {
                let Ok(doc) = serde_json::from_str::<Value>(line) else { return };
                let path = text(&doc, "project");
                if !is_project(&path) || !apply_document(&live, &path, line, doc, true) {
                    return;
                }
                // Discovery starts a watcher which immediately consumes the cache.
                if !seen.contains(&path) {
                    joined(&mut seen, path.clone(), started.elapsed() > Duration::from_secs(10));
                    let known = seen.clone();
                    let _ = std::fs::write(&list, known.join("\n"));
                    live.update_aux(|parts| {
                        // In coop's order; one from the last start that coop has not
                        // named yet keeps its place after them.
                        let rest: Vec<String> = parts.known_paths.iter().filter(|p| !known.contains(p)).cloned().collect();
                        parts.known_paths = known.into_iter().chain(rest).collect();
                        parts.note("projects", None);
                    });
                    live.shared.relist.store(true, Ordering::Relaxed);
                }
            });
        }
        live.update_aux(|parts| parts.note("projects", Some("Project updates stopped. Retrying…".into())));
        std::thread::sleep(Duration::from_secs(3));
    }
}

/// A watcher that exits before its first line otherwise leaves the board reading
/// forever. The next accepted document replaces both warnings and the old data.
fn status_interrupted(live: &Live, path: &str) {
    live.update_parts(Change::Status, |parts| {
        let Some(p) = parts.projects.iter_mut().find(|p| p.project.path == path) else { return };
        let project = &mut p.project;
        let warning = "Status unavailable. Trying again. Any cards shown are from the last successful read.";
        if project.task_warning.as_deref() != Some(warning) {
            project.task_warning = Some(warning.into());
            project.status_problems.push(warning.into());
        }
    });
}

/// Shows a project's saved snapshot. Discovery can receive a failed queue read before a project
/// has a row. The failure never replaces its cache. Ask once for the missing status.
/// Many projects' snapshots go on in one update, so a long list does not publish once per row.
fn restore_status(live: &Arc<Live>, paths: &[String]) {
    let docs = paths.iter().filter_map(|path| {
        let saved = std::fs::read_to_string(status_cache(path)).ok()?;
        document(path, serde_json::from_str(&saved).ok()?)
    });
    let restored = apply_documents(live, docs.map(|doc| (doc, None)).collect());
    let seen: Vec<&String> = {
        let snapshots = live.snapshots.lock().unwrap_or_else(|e| e.into_inner());
        paths.iter().filter(|p| !restored.contains(*p) && snapshots.contains_key(*p)).collect()
    };
    let missing: Vec<String> = {
        let parts = live.parts.lock().unwrap_or_else(|e| e.into_inner());
        let unread: HashSet<&String> = parts
            .projects
            .iter()
            .filter(|p| !p.project.loaded && p.project.task_warning.is_none())
            .map(|p| &p.project.path)
            .collect();
        seen.into_iter().filter(|p| unread.contains(p)).cloned().collect()
    };
    for path in missing {
        read_once(live, &path);
    }
}

// Without --revs-only Git echoes the terminating -- as the last line, hiding the branch.
fn history_refs(path: &str) -> Option<String> {
    crate::git::read(path, &["rev-parse", "--revs-only", "HEAD", "--tags", "--remotes", "--symbolic-full-name", "HEAD", "--"])
}

/// Drops what a project's git reader read: its commits, log, releases and worktree state.
fn forget_history(p: &mut ProjectPart) {
    p.project.github.clear();
    (p.commits, p.unlanded, p.log) = (Vec::new(), Vec::new(), Vec::new());
    (p.log_head, p.log_more, p.history_stale) = (String::new(), false, false);
    (p.project.releases, p.project.unreleased, p.project.worktree, p.project.history_unread) = (Vec::new(), None, None, true);
}

/// How many task commits a project's first numstat read counts: about the finished rows its
/// timeline shows, so those have their marks and counts before the rest of the window is diffed.
const COUNTED_FIRST: usize = 40;
/// How many more task commits each later numstat read counts.
const COUNTED_NEXT: usize = 200;

/// What a project's history reader keeps from one pass to the next.
#[derive(Default)]
struct HistoryReader {
    /// HEAD when the task commits were last read, and when.
    last: Option<(String, Instant)>,
    /// Where the commits have gone, kept until HEAD, a tag or a remote branch moves.
    refs_seen: Option<String>,
    released: HashMap<String, Release>,
    /// When each change reached main, and where each listed commit is.
    landings: Landings,
    placed: HashMap<String, Landed>,
    /// The forks' commits main lacks, and what the last view of them depended on.
    forked: ForkCommits,
    forks_seen: String,
    releases: Releases,
    /// HEAD when the Review list's first page was read, and that page's commits.
    log_seen: Option<String>,
    page: HashSet<String>,
    /// What the listed commits changed, by sha: a pass diffs only the commits that are new.
    changed: Changed,
    read_once: bool,
}

impl HistoryReader {
    /// Reads what moved in the project's history and publishes it. The task commits come first and
    /// newest first, since a diff costs seconds over two weeks of a large repository's commits; the
    /// tags, the landings and the forks follow, and their reads cost little once made.
    fn pass(&mut self, live: &Live, path: &str, active: &AtomicBool) {
        // The selected worktree needs its comparison before the slower history scans.
        read_worktree(live, path);
        // HEAD on the first line, then every tag and remote branch, and last the branch HEAD
        // is on: what the release states and the places depend on, in the one call that reads HEAD.
        let refs = history_refs(path);
        let head = refs.as_deref().and_then(|r| r.lines().next()).map(|h| h.trim().to_string());
        let branch = refs.as_deref().and_then(|r| r.lines().last()).map(|b| b.trim().to_string());
        // The releases come before the commits are counted: they cost a few quick reads, and the
        // Tasks page's Release menu waits for them, while a count of a large history takes a minute.
        // The tags and HEAD are among the refs, so they can only have changed when the refs moved.
        let moved = refs.is_some() && refs != self.refs_seen;
        let tags = if moved { self.releases.read(path, head.as_deref()) } else { None };
        if let Some((tags, unreleased)) = &tags {
            live.update_parts(Change::Status, |parts| {
                if let Some(p) = parts.projects.iter_mut().find(|p| active.load(Ordering::Acquire) && p.project.path == path) {
                    (p.project.releases, p.project.unreleased) = (tags.clone(), unreleased.clone());
                }
            });
        }
        // Still read periodically for the moving date cutoff and deepened shallow clones.
        let reload = !self.last.as_ref().is_some_and(|(sha, at)| Some(sha) == head.as_ref() && at.elapsed() < Duration::from_secs(300));
        let mut commits = if reload { head.as_ref().and_then(|sha| task_headers(path, sha)) } else { None };
        let mut counted = match (&mut commits, &branch) {
            (Some(list), Some(branch)) => self.count(live, path, active, branch, list, 0..COUNTED_FIRST),
            _ => true,
        };
        // The Review list's commits, read again when HEAD moves. Most were just counted.
        if let Some(sha) = head.as_ref().filter(|sha| self.log_seen.as_ref() != Some(*sha))
            && let Some(mut page) = load_log(path, sha, 0, LOG_PAGE + 1, &mut self.changed)
        {
            self.log_seen = Some(sha.clone());
            self.page = page.iter().map(|c| c.sha.clone()).collect();
            live.update(|parts| {
                let stays = active.load(Ordering::Acquire);
                if let Some(p) = parts.projects.iter_mut().find(|p| stays && p.project.path == path) {
                    match new_on_top(&page, &p.log) {
                        Some(new) => {
                            page.truncate(new);
                            page.append(&mut p.log);
                            p.log = page;
                        }
                        None => {
                            p.log_more = page.len() > LOG_PAGE;
                            page.truncate(LOG_PAGE);
                            p.log = page;
                        }
                    }
                    p.log_head = sha.clone();
                }
            });
        }
        if let (Some(list), Some(branch)) = (&mut commits, &branch) {
            let mut upto = COUNTED_FIRST;
            while counted && upto < list.len() && active.load(Ordering::Acquire) {
                counted = self.count(live, path, active, branch, list, upto..upto + COUNTED_NEXT);
                upto += COUNTED_NEXT;
            }
        }
        if !counted {
            commits = None;
        }
        if !active.load(Ordering::Acquire) {
            return;
        }
        let landed = self.landings.read(path);
        if (reload || moved || landed) && let (Some(head), Some(branch)) = (&head, &branch) {
            let listed: Vec<(String, SystemTime)> = match &commits {
                Some(list) => list.iter().map(|c| (c.sha.clone(), c.at)).collect(),
                None => {
                    let parts = live.parts.lock().unwrap_or_else(|e| e.into_inner());
                    let p = parts.projects.iter().find(|p| p.project.path == path);
                    p.map(|p| p.commits.iter().map(|c| (c.sha.clone(), c.at)).collect()).unwrap_or_default()
                }
            };
            if moved {
                let shas: Vec<String> = listed.iter().map(|c| c.0.clone()).collect();
                self.released = release_states(path, head, &shas);
                // A failed history read asks again next time, for the commits it then lists.
                if !reload || commits.is_some() {
                    self.refs_seen = refs.clone();
                }
            }
            self.placed = self.landings.place(path, branch, &listed);
        }
        let forks: Vec<(String, String)> = {
            let parts = live.parts.lock().unwrap_or_else(|e| e.into_inner());
            let p = parts.projects.iter().find(|p| p.project.path == path);
            p.map(|p| p.project.forks.iter().map(|f| (f.name.clone(), f.path.clone())).collect()).unwrap_or_default()
        };
        let main = self.landings.main.as_ref().map(|m| format!("refs/heads/{m}"));
        // Without a reflog, main's tip costs a call of its own.
        let tip = self.landings.tip().map(String::from).or_else(|| {
            let out = crate::git::read(path, &["rev-parse", "--revs-only", main.as_deref()?, "--"])?;
            Some(out.trim().to_string())
        });
        let (key, view) = self.forked.read(path, main.as_deref().zip(tip.as_deref()), &forks, &self.placed, &self.landings.pids);
        let forks_moved = key != self.forks_seen;
        self.forks_seen = key;
        if reload {
            self.last = commits.as_ref().and(head).map(|sha| (sha, Instant::now()));
            // What a commit no longer listed changed is let go.
            if let Some(list) = &commits {
                let listed: HashSet<&str> = list.iter().map(|c| c.sha.as_str()).collect();
                self.changed.retain(|sha, _| listed.contains(sha.as_str()) || self.page.contains(sha));
            }
        }
        if !self.read_once || reload || moved || landed || forks_moved || tags.is_some() {
            live.update(|parts| {
                let stays = active.load(Ordering::Acquire);
                if let Some(p) = parts.projects.iter_mut().find(|p| stays && p.project.path == path) {
                    p.project.history_unread = false;
                    if reload {
                        p.history_stale = commits.is_none() && !p.commits.is_empty();
                        if let Some(commits) = commits {
                            p.commits = commits;
                        }
                    }
                    for c in &mut p.commits {
                        c.release = self.released.get(&c.sha).cloned();
                        c.landed = match (self.placed.get(&c.sha), view.on_main.get(&c.sha)) {
                            (Some(Landed::Off(branch)), Some(main)) => Some(Landed::OffAs(branch.clone(), main.clone())),
                            (landed, _) => landed.cloned(),
                        };
                        c.fork = view.from.get(&c.sha).cloned();
                    }
                    p.unlanded = view.unlanded;
                    if let Some((tags, unreleased)) = tags {
                        (p.project.releases, p.project.unreleased) = (tags, unreleased);
                    }
                }
            });
        }
        self.read_once = true;
    }

    /// Count just this batch. After a new diff, publish all counted commits together.
    fn count(
        &mut self,
        live: &Live,
        path: &str,
        active: &AtomicBool,
        branch: &str,
        list: &mut [Commit],
        batch: std::ops::Range<usize>,
    ) -> bool {
        let end = batch.end.min(list.len());
        let commits = &mut list[batch.start..end];
        let known = self.changed.len();
        if !count_changes(path, commits, &mut self.changed, true) {
            return false;
        }
        if self.changed.len() == known {
            return true;
        }
        let shown: Vec<&Commit> = list.iter().filter(|c| self.changed.contains_key(&c.sha)).collect();
        // A commit shown before keeps where it went until the pass reads that again. A new one is
        // placed by the landings read so far: before the first read, on main at its commit time.
        if self.landings.main.is_none() {
            self.landings.main = main_branch(path);
        }
        let listed: Vec<(String, SystemTime)> = shown.iter().map(|c| (c.sha.clone(), c.at)).collect();
        let placed = self.landings.place(path, branch, &listed);
        live.update(|parts| {
            let stays = active.load(Ordering::Acquire);
            let Some(p) = parts.projects.iter_mut().find(|p| stays && p.project.path == path) else { return };
            let before: HashMap<&str, &Commit> = p.commits.iter().map(|c| (c.sha.as_str(), c)).collect();
            let commits = shown.iter().map(|c| match before.get(c.sha.as_str()) {
                Some(old) => Commit { release: old.release.clone(), landed: old.landed.clone(), fork: old.fork.clone(), ..(*c).clone() },
                None => Commit { release: self.released.get(&c.sha).cloned(), landed: placed.get(&c.sha).cloned(), ..(*c).clone() },
            });
            p.commits = commits.collect();
        });
        true
    }
}

/// Read the saved snapshot, then follow changes from coop status --json --watch.
fn watch_project(live: Arc<Live>, path: String, active: Arc<AtomicBool>) {
    restore_status(&live, std::slice::from_ref(&path));
    {
        let (live, path) = (live.clone(), path.clone());
        std::thread::spawn(move || {
            // Review can fetch checks while the first history pass is still
            // computing patch statistics and matching commits to forks.
            let github = github_of(&path);
            if !github.is_empty() {
                live.update_parts(Change::Status, |parts| {
                    if active.load(Ordering::Acquire)
                        && let Some(p) = parts.projects.iter_mut().find(|p| p.project.path == path)
                    {
                        p.project.github = github;
                    }
                });
            }
            let mut history = HistoryReader::default();
            let name = project_name(&path);
            while active.load(Ordering::Acquire) {
                let selection = SELECTION.load(Ordering::Acquire);
                history.pass(&live, &path, &active);
                if !active.load(Ordering::Acquire) {
                    break;
                }
                live.shared.pause_until(Duration::from_secs(if busy(&live, &path) { 30 } else { 300 }), || {
                    !active.load(Ordering::Acquire)
                        || (SELECTION.load(Ordering::Acquire) != selection
                            && OPEN.lock().unwrap_or_else(|e| e.into_inner()).as_ref() == Some(&name))
                });
            }
        });
    }
    // coop follows every project it knows in one process (follow_all). Only projects named
    // on the command line, which coop may never have run in, get a watcher of their own.
    if live.parts.lock().unwrap_or_else(|e| e.into_inner()).fixed_paths.is_empty() {
        return;
    }
    loop {
        let child = Command::new(find("coop"))
            .args([STATUS, "--json", "--watch"])
            .env("COOP_DESKTOP_PROGRESSIVE", "1")
            .env("COOP_DESKTOP_BEAT", "1")
            .current_dir(&path)
            .env("PATH", child_path())
            .env("NO_COLOR", "1")
            .stdin(Stdio::null())
            .stdout(Stdio::piped())
            .stderr(Stdio::null())
            .spawn();
        if let Ok(child) = child {
            watch_lines(child, WATCH_SILENT, |line| {
                apply_status(&live, &path, line, true);
            });
        }
        status_interrupted(&live, &path);
        std::thread::sleep(Duration::from_secs(3));
    }
}

/// The ideas saved for later in a queue: the folders of its xx_backlog, read as files.
fn backlog_from(v: &Value) -> Vec<Task> {
    use sha2::{Digest, Sha256};
    let mut ideas = Vec::new();
    for q in list(v, "queues") {
        let Ok(entries) = std::fs::read_dir(Path::new(&text(q, "root")).join("xx_backlog")) else { continue };
        for entry in entries.flatten() {
            let dir = entry.path();
            let Ok(body) = std::fs::read_to_string(dir.join("task.md")) else { continue };
            let id = entry.file_name().to_string_lossy().into_owned();
            let header = task_header(&body);
            // An idea written by hand has no header: its first heading is its title, as coop reads it.
            let heading = || body.lines().find_map(|l| l.strip_prefix("# ")).map(|h| h.trim().to_string()).filter(|h| !h.is_empty());
            let title = header.iter().find(|f| f.0 == "title").map(|f| f.1.clone()).filter(|t| !t.is_empty()).or_else(heading).unwrap_or_else(|| id.clone());
            let subtasks = subtasks_of(&body);
            let (done, total) = (subtasks.iter().filter(|s| s.0).count() as u32, subtasks.len() as u32);
            ideas.push(Task {
                id,
                title,
                state: TaskState::Todo,
                path: dir.to_string_lossy().into_owned(),
                done,
                total,
                waits: None,
                needs_answer: false,
                worker: None,
                docs: None,
                fork: None,
                phase: String::new(),
                subtasks,
                more: TaskMore {
                    queue: text(q, "label"),
                    idea_digest: Some(Sha256::digest(body.as_bytes()).iter().map(|b| format!("{b:02x}")).collect::<String>().into()),
                    labels: header_labels(&header),
                    backlog: true,
                    ..Default::default()
                },
            });
        }
    }
    ideas.sort_by(|a, b| b.id.cmp(&a.id));
    ideas
}

// ---- a command in a hidden terminal ----

/// How much of a line still being written the console keeps: its newest part. A command that
/// prints for ever with no newline would otherwise grow it, and the time to draw it, without end.
const PARTIAL_KEPT: usize = 16 * 1024;
/// What starts a line the console cut.
const CUT_MARK: &str = "… ";
const TERMINAL_ROWS: usize = 40;
const TERMINAL_COLS: usize = 120;
/// How much of a string for the terminal itself (a title, a clipboard or link code, a picture) is
/// left out whatever it holds. Past it the string also ends at a line break, so one with no end
/// hides this many characters and the rest of that line, not the rest of the output.
const STRING_MOST: u16 = 4096;
type ConsoleStyle = (std::ops::Range<usize>, u16);

/// What a command in the window's console has printed, and how it ended.
#[derive(Default)]
pub struct ConsoleText {
    pub last_output: Option<std::time::Instant>,
    pub quiet_reported: bool,
    pub completed: usize,
    pub revision: usize,
    pub lines: Vec<String>,
    /// The line still being written, such as a question that waits for an answer.
    pub partial: String,
    /// The exit status, once the command ended.
    pub exit: Option<i32>,
    /// How each line is set: colour, bold and dim, as the command asked for them.
    styles: Vec<Vec<ConsoleStyle>>,
    partial_styles: Vec<ConsoleStyle>,
    /// Moving up parks rows here, nearest last. Only the PTY's screen can be repainted.
    below: Vec<(String, Vec<ConsoleStyle>)>,
    /// Display column after a cursor move. Ordinary output appends at the end.
    column: Option<usize>,
    pen: u16,
    params: String,
    escape: u8,
    /// How many characters of a string for the terminal itself were left out so far.
    skipped: u16,
    /// The terminal's width when it is not the usual one: the console's panel sets it.
    cols: usize,
    // The client can echo a pasted answer itself even with terminal echo disabled.
    // Match it before drawing or recording any part, including across PTY reads.
    echo: Option<CodeEcho>,
}

#[derive(Default)]
struct CodeEcho {
    // A delayed echo may arrive after the next reply. Keep each value in its
    // wiping buffer until exit. The length covers a short write as well.
    answers: Vec<(crate::views::secrets::SecretValue, usize)>,
    pending: Option<(usize, usize)>,
    revision: usize,
}

impl CodeEcho {
    fn answer(&self, index: usize) -> &str {
        let (code, len) = &self.answers[index];
        &code.text().trim()[..*len]
    }
}

impl ConsoleText {
    pub fn send_code(&mut self, keys: &mut impl std::io::Write, code: crate::views::secrets::SecretValue) -> std::io::Result<()> {
        if self.exit.is_some() {
            return Err(std::io::ErrorKind::NotConnected.into());
        }
        if self.echo.as_ref().is_some_and(|echo| echo.revision == self.revision) {
            return Err(std::io::ErrorKind::WouldBlock.into());
        }
        let line = code.text().trim();
        // Keep it to one terminal line. Never send a pasted URL or a terminal control.
        if line.is_empty() || !line.bytes().all(|b| b.is_ascii_graphic()) || line.len() > 1023 || line.contains("://") {
            return Err(std::io::ErrorKind::InvalidInput.into());
        }
        // The reader holds the same lock. Even a short write may be echoed.
        let len = line.len();
        let written = keys.write(line.as_bytes())?;
        if written > 0 {
            let echo = self.echo.get_or_insert_with(CodeEcho::default);
            echo.revision = self.revision;
            echo.answers.push((code, written));
        }
        if written != len {
            return Err(std::io::ErrorKind::WriteZero.into());
        }
        keys.write_all(b"\n")
    }

    /// How many columns the command's terminal has.
    pub fn cols(&self) -> usize {
        if self.cols == 0 { TERMINAL_COLS } else { self.cols }
    }

    pub fn set_cols(&mut self, cols: usize) {
        self.cols = cols;
    }

    /// An erased tail below the cursor is unused screen space. Blank lines in the
    /// transcript, including intentional paragraph breaks, still count.
    pub fn rows(&self, limit: usize) -> impl Iterator<Item = (&str, &[ConsoleStyle])> {
        let first = self.below.iter().position(|(line, _)| !line.trim().is_empty()).unwrap_or(self.below.len());
        let below = &self.below[first..];
        let current = !self.partial.is_empty() || !below.is_empty();
        let skip = (self.lines.len() + usize::from(current) + below.len()).saturating_sub(limit);
        let history =
            self.lines.iter().enumerate().map(move |(i, line)| (line.as_str(), self.styles.get(i).map_or(&[][..], Vec::as_slice)));
        history
            .chain(current.then_some((self.partial.as_str(), self.partial_styles.as_slice())))
            .chain(below.iter().rev().map(|(line, styles)| (line.as_str(), styles.as_slice())))
            .skip(skip)
    }

    /// Startup is a log, not a terminal. Parse each line on its own so a progress
    /// repaint cannot edit an earlier timestamp or swallow the final status.
    pub fn startup_line(&mut self, text: &str, at: SystemTime, elapsed: Duration) {
        let mut row = Self::default();
        row.parse_chunk(text);
        let styles = if row.partial_styles.is_empty() { log_styles(&row.partial) } else { row.partial_styles };
        self.partial = format!("{} {:+8.3}s  ", clock(at), elapsed.as_secs_f64());
        let from = self.partial.len();
        self.partial.push_str(&row.partial);
        self.partial_styles.push((0..from, crate::markdown::DIM));
        self.partial_styles.extend(styles.into_iter().map(|(r, how)| (from + r.start..from + r.end, how)));
        self.feed("\n");
    }

    /// Keep escape state between PTY reads. Write printable runs together so a
    /// progress frame replaces each styled span in one pass.
    pub fn feed(&mut self, text: &str) {
        self.feed_chunks([text]);
    }

    pub fn feed_chunks<'a>(&mut self, chunks: impl IntoIterator<Item = &'a str>) {
        self.last_output = Some(std::time::Instant::now());
        self.quiet_reported = false;
        crate::changes::wake();
        self.revision = self.revision.wrapping_add(1);
        for chunk in chunks {
            self.parse_chunk(chunk);
        }
        // Move scrollback once per read. Rows parked below the cursor still count.
        let over = (self.lines.len() + self.below.len()).saturating_sub(2000);
        self.lines.drain(..over);
        self.styles.drain(..over);
    }

    fn parse_chunk(&mut self, mut text: &str) {
        while !text.is_empty() {
            if self.escape == 0 {
                let end = text.find(char::is_control).unwrap_or(text.len());
                if end != 0 {
                    self.put(&text[..end]);
                    text = &text[end..];
                    continue;
                }
            }
            let c = text.chars().next().unwrap();
            text = &text[c.len_utf8()..];
            match (self.escape, c) {
                (_, '\x1b') => self.escape = 1,
                (1, '[') => {
                    self.escape = 2;
                    self.params.clear();
                }
                // A title, or a string for the terminal itself: read to its end and left out.
                (1, ']' | 'P' | 'X' | '^' | '_') => {
                    self.escape = 3;
                    self.skipped = 0;
                }
                // The choice of a character set and its like: one more character belongs to it.
                (1, ' ' | '#' | '%' | '(' | ')' | '*' | '+') => self.escape = 5,
                (1 | 5, _) => self.escape = 0,
                (2, '@'..='~') => {
                    self.escape = 0;
                    self.control(c);
                }
                (2 | 4, '\n') => {
                    self.escape = 0;
                    self.next_line();
                }
                (2, _) if self.params.len() < 128 => self.params.push(c),
                (2, _) => self.escape = 4,
                (4, '@'..='~') | (3 | 6, '\x07') => self.escape = 0,
                // A string that never ends would hide every later line: past this length it also
                // ends at a line break. A long real one (a picture, a file) holds none, so it is
                // still left out whole and prints no tail.
                (6, '\n') => {
                    self.escape = 0;
                    self.next_line();
                }
                (6, '\r') => {
                    self.escape = 0;
                    self.column = Some(0);
                }
                (6, _) => {}
                (3, _) => {
                    self.skipped += 1;
                    if self.skipped >= STRING_MOST {
                        self.escape = 6;
                    }
                }
                (4, _) => {}
                (_, '\n') => self.next_line(),
                (_, '\r') => self.column = Some(0),
                (_, '\x08') => self.column = Some(self.column().saturating_sub(1)),
                (_, '\t') => self.tab(),
                _ => {}
            }
        }
    }

    fn column(&self) -> usize {
        self.column.unwrap_or_else(|| cells(&self.partial))
    }

    /// Moves to the next tab stop, every eighth column. The cells passed stay as they are.
    fn tab(&mut self) {
        let at = self.column();
        let stop = ((at / 8 + 1) * 8).min(self.cols() - 1);
        if self.column.is_some() {
            self.column = Some(stop);
        } else {
            let pen = std::mem::take(&mut self.pen);
            self.append(&" ".repeat(stop.saturating_sub(at)));
            self.pen = pen;
        }
    }

    fn control(&mut self, c: char) {
        if c == 'm' {
            self.set_pen();
            return;
        }
        let mut params = self.params.split(';').map(|s| if s.is_empty() { Some(0) } else { s.parse::<usize>().ok() });
        let Some(Some(n)) = params.next() else { return };
        let count = n.max(1);
        let row = self.screen_row();
        match c {
            'A' | 'F' => self.move_to(row.saturating_sub(count), if c == 'F' { 0 } else { self.column() }),
            'B' | 'E' => self.move_to(row.saturating_add(count), if c == 'E' { 0 } else { self.column() }),
            'C' => self.column = Some(self.column().saturating_add(count).min(self.cols() - 1)),
            'D' => self.column = Some(self.column().saturating_sub(count)),
            'G' | '`' => self.column = Some((count - 1).min(self.cols() - 1)),
            'd' => self.move_to(count - 1, self.column()),
            'X' => {
                let at = self.column();
                if at < self.cols() {
                    self.column = Some(at);
                    self.overwrite(&" ".repeat(count.min(self.cols() - at)), 0);
                    self.column = Some(at);
                }
            }
            'H' | 'f' => {
                let col = params.next().flatten().unwrap_or(1);
                self.move_to(count - 1, col.saturating_sub(1));
            }
            'K' | 'J' if n <= 2 => self.erase(n, c == 'J'),
            _ => {}
        }
    }

    fn move_to(&mut self, row: usize, column: usize) {
        let current = self.screen_row();
        let row = row.min(TERMINAL_ROWS - 1);
        for _ in row..current {
            let line = std::mem::replace(&mut self.partial, self.lines.pop().unwrap());
            let styles = std::mem::replace(&mut self.partial_styles, self.styles.pop().unwrap_or_default());
            self.below.push((line, styles));
            // Some progress displays erase a row by filling it with spaces
            // before moving up. Don't carry that padding into the next write.
            if self.partial.len() == self.cols() && self.partial.bytes().all(|b| b == b' ') {
                self.partial.clear();
                self.partial_styles.clear();
            }
        }
        for _ in current..row {
            self.next_line();
        }
        self.column = Some(column.min(self.cols() - 1));
    }

    fn erase(&mut self, mode: usize, screen: bool) {
        let col = self.column();
        if mode == 0 {
            let (at, _) = cell_offset(&self.partial, col);
            self.partial.truncate(at);
            self.partial_styles.retain_mut(|(r, _)| {
                r.end = r.end.min(at);
                r.start < r.end
            });
        } else if mode == 1 {
            self.column = Some(0);
            self.overwrite(&" ".repeat(col + 1), 0);
        } else {
            self.partial.clear();
            self.partial_styles.clear();
        }
        self.column = Some(col);
        if screen && mode != 1 {
            for (line, styles) in &mut self.below {
                line.clear();
                styles.clear();
            }
        }
        if screen && mode != 0 {
            let top = self.lines.len() - self.screen_row();
            for line in &mut self.lines[top..] {
                line.clear();
            }
            for styles in self.styles.iter_mut().skip(top) {
                styles.clear();
            }
        }
    }

    fn screen_row(&self) -> usize {
        self.lines.len().min(TERMINAL_ROWS - 1 - self.below.len())
    }

    fn next_line(&mut self) {
        self.lines.push(std::mem::take(&mut self.partial));
        self.styles.push(std::mem::take(&mut self.partial_styles));
        if let Some((line, styles)) = self.below.pop() {
            self.partial = line;
            self.partial_styles = styles;
            self.column = Some(0);
        } else {
            self.completed += 1;
            self.column = None;
        }
    }

    fn put(&mut self, text: &str) {
        let Some(mut echo) = self.echo.take() else { return self.put_plain(text) };
        // Match printable runs independently of ANSI styling and read boundaries.
        // Keep only the index and length of a possible match between reads.
        let mut joined = String::new();
        let mut rest = if let Some((index, n)) = echo.pending.take() {
            joined.reserve_exact(n + text.len());
            joined.push_str(&echo.answer(index)[..n]);
            joined.push_str(text);
            joined.as_str()
        } else {
            text
        };
        while !rest.is_empty() {
            let mut hide = 0;
            for index in 0..echo.answers.len() {
                let code = echo.answer(index);
                if code.len() > rest.len() && code.starts_with(rest) {
                    echo.pending = Some((index, rest.len()));
                    break;
                }
                if rest.starts_with(code) {
                    hide = hide.max(code.len());
                }
            }
            if echo.pending.is_some() {
                break;
            }
            if hide == 0 {
                let first = |c: char| (0..echo.answers.len()).any(|i| echo.answer(i).starts_with(c));
                let next = rest.char_indices().skip(1).find(|&(_, c)| first(c)).map_or(rest.len(), |(i, _)| i);
                self.put_plain(&rest[..next]);
                rest = &rest[next..];
            } else {
                rest = &rest[hide..];
            }
        }
        // SAFETY: zero is valid UTF-8 and this temporary string is dropped immediately.
        crate::views::secrets::wipe(unsafe { joined.as_bytes_mut() });
        self.echo = Some(echo);
    }

    fn put_plain(&mut self, text: &str) {
        if self.column.is_some() {
            self.overwrite(text, self.pen);
        } else {
            self.append(text);
        }
        // Cut a quarter past the limit, so the cost of moving the text is spread over what arrived.
        if self.partial.len() > PARTIAL_KEPT + PARTIAL_KEPT / 4 {
            self.cut_partial();
        }
    }

    /// A cursor addresses terminal cells, but the text view colours UTF-8 byte ranges.
    /// Preserve both halves of a style run when a write replaces only its middle.
    fn overwrite(&mut self, text: &str, pen: u16) {
        let col = self.column.take().unwrap_or(0);
        let (start, gap) = cell_offset(&self.partial, col);
        let next = col + cells(text);
        let (mut end, offset) = cell_offset(&self.partial, next);
        let mut pad = 0;
        if offset > 0
            && let Some(ch) = self.partial[end..].chars().next()
        {
            end += ch.len_utf8();
            pad = cell_width(ch) - offset;
        }
        let mut suffix = Vec::new();
        let after = start + gap + text.len() + pad;
        self.partial_styles.retain_mut(|(r, how)| {
            if r.end > end {
                suffix.push((after + r.start.saturating_sub(end)..after + (r.end - end), *how));
            }
            r.end = r.end.min(start);
            r.start < r.end
        });
        if pen != 0 {
            self.partial_styles.push((start + gap..start + gap + text.len(), pen));
        }
        self.partial_styles.extend(suffix);
        if gap == 0 && pad == 0 {
            self.partial.replace_range(start..end, text);
        } else {
            self.partial.replace_range(start..end, &format!("{}{text}{}", " ".repeat(gap), " ".repeat(pad)));
        }
        if self.partial.len() > start + gap + text.len() {
            self.column = Some(next);
        }
    }

    fn append(&mut self, text: &str) {
        let from = self.partial.len();
        self.partial.push_str(text);
        if self.pen != 0 {
            match self.partial_styles.last_mut() {
                Some((r, how)) if r.end == from && *how == self.pen => r.end = self.partial.len(),
                _ => self.partial_styles.push((from..self.partial.len(), self.pen)),
            }
        }
    }

    /// Keeps the newest part of the line being written, after a mark that says it was cut.
    fn cut_partial(&mut self) {
        let mut cut = self.partial.len() - PARTIAL_KEPT;
        while !self.partial.is_char_boundary(cut) {
            cut += 1;
        }
        self.partial.replace_range(..cut, CUT_MARK);
        let moved = |at: usize| at.max(cut) - cut + CUT_MARK.len();
        self.partial_styles.retain_mut(|(r, _)| {
            (r.start, r.end) = (moved(r.start), moved(r.end));
            r.start < r.end
        });
        self.partial_styles.insert(0, (0..CUT_MARK.len(), crate::markdown::DIM));
    }

    /// Applies a "select graphic rendition" sequence to the pen: bold, dim, italic, underline,
    /// inverse, strikethrough and the text's colour. A colour by number or by parts is drawn as
    /// the nearest of the 16 named ones. Background colours are read and left out.
    fn set_pen(&mut self) {
        use crate::markdown::{BOLD, DIM, INK_SHIFT, ITALIC, STRIKE, TERM, TERM_INVERSE, TERM_UNDERLINE};
        let ink = |pen: u16, n: u16| (pen & !(15 << INK_SHIFT)) | (n << INK_SHIFT);
        let params = std::mem::take(&mut self.params);
        let mut parts = params.split(';');
        while let Some(part) = parts.next() {
            // A part with colons holds its own values: "4:3" is a curly underline, "38:2::255:0:0" a colour.
            let mut own = part.split(':').map(|n| n.parse::<u16>().unwrap_or(0));
            let n = own.next().unwrap_or(0);
            let grouped = part.contains(':');
            match n {
                0 => self.pen = 0,
                1 => self.pen |= BOLD,
                2 => self.pen |= DIM,
                3 => self.pen |= ITALIC,
                4 if grouped && own.next() == Some(0) => self.pen &= !TERM_UNDERLINE,
                4 | 21 => self.pen |= TERM_UNDERLINE,
                7 => self.pen |= TERM_INVERSE,
                9 => self.pen |= STRIKE,
                22 => self.pen &= !(BOLD | DIM),
                23 => self.pen &= !ITALIC,
                24 => self.pen &= !TERM_UNDERLINE,
                27 => self.pen &= !TERM_INVERSE,
                29 => self.pen &= !STRIKE,
                // Black on this dark ground is drawn as grey.
                30 | 90 => self.pen = ink(self.pen, 8),
                31..=37 => self.pen = ink(self.pen, n - 30),
                91..=97 => self.pen = ink(self.pen, n - 90 + 8),
                39 => self.pen = ink(self.pen, 0),
                // The text's colour, its ground's or its underline's, by number or by parts.
                38 | 48 | 58 => {
                    let values: Vec<u16> = if grouped {
                        own.collect()
                    } else {
                        let mut next = || parts.next().map(|n| n.parse::<u16>().unwrap_or(0));
                        match next() {
                            Some(5) => vec![5, next().unwrap_or(0)],
                            Some(2) => vec![2, next().unwrap_or(0), next().unwrap_or(0), next().unwrap_or(0)],
                            _ => Vec::new(),
                        }
                    };
                    let named = match values.as_slice() {
                        [5, n] => Some(numbered_ink(*n)),
                        // By parts, an unused value for the colour space may come first.
                        [2, .., r, g, b] => Some(nearest_ink(*r as u8, *g as u8, *b as u8)),
                        _ => None,
                    };
                    if let (38, Some(named)) = (n, named) {
                        self.pen = ink(self.pen, named);
                    }
                }
                _ => {}
            }
        }
        self.params = params;
        // The flag says how the three flags a terminal shares with other text are read.
        self.pen = if self.pen & (ITALIC | STRIKE | TERM_UNDERLINE | TERM_INVERSE) != 0 { self.pen | TERM } else { self.pen & !TERM };
    }
}

/// The 16 named colours as most terminals draw them, to find the nearest one to any colour.
const NAMED_INKS: [(u8, u8, u8); 16] = [
    (0, 0, 0),
    (205, 0, 0),
    (0, 205, 0),
    (205, 205, 0),
    (0, 0, 238),
    (205, 0, 205),
    (0, 205, 205),
    (229, 229, 229),
    (127, 127, 127),
    (255, 0, 0),
    (0, 255, 0),
    (255, 255, 0),
    (92, 92, 255),
    (255, 0, 255),
    (0, 255, 255),
    (255, 255, 255),
];

/// The named colour nearest to one given by parts. Black is drawn as grey on this dark ground.
fn nearest_ink(r: u8, g: u8, b: u8) -> u16 {
    let far = |(pr, pg, pb): (u8, u8, u8)| {
        let d = |a: u8, b: u8| (a as i32 - b as i32).pow(2);
        d(r, pr) + d(g, pg) + d(b, pb)
    };
    let nearest = (0..16).min_by_key(|i| far(NAMED_INKS[*i])).unwrap_or(7) as u16;
    if nearest == 0 { 8 } else { nearest }
}

/// The named colour for one of the 256 numbered ones: the first 16 are the named ones, then a
/// cube of 216 colours and 24 greys.
fn numbered_ink(n: u16) -> u16 {
    match n {
        0 => 8,
        1..=15 => n,
        16..=231 => {
            let step = |v: u16| if v == 0 { 0 } else { (55 + v * 40) as u8 };
            let n = n - 16;
            nearest_ink(step(n / 36), step(n / 6 % 6), step(n % 6))
        }
        _ => {
            let grey = (8 + (n.min(255) - 232) * 10) as u8;
            nearest_ink(grey, grey, grey)
        }
    }
}

/// The width a new command's terminal gets: the console panel's, as last drawn.
static PANEL_COLS: std::sync::atomic::AtomicUsize = std::sync::atomic::AtomicUsize::new(TERMINAL_COLS);

pub fn terminal_cols() -> usize {
    PANEL_COLS.load(Ordering::Relaxed)
}

/// The columns a terminal gets for a panel that fits `fits` of them: programs draw tables and
/// progress lines to this width.
pub fn panel_cols(fits: usize) -> usize {
    let cols = fits.clamp(40, 400);
    PANEL_COLS.store(cols, Ordering::Relaxed);
    cols
}

/// Tells a running command its terminal is now `cols` wide. The system signals the command.
pub fn resize_terminal(terminal: &std::fs::File, cols: usize) {
    use std::os::fd::AsRawFd;
    let size = libc::winsize { ws_row: TERMINAL_ROWS as u16, ws_col: cols as u16, ws_xpixel: 0, ws_ypixel: 0 };
    // SAFETY: the descriptor is open for as long as the file is borrowed, and the call reads `size`.
    unsafe { libc::ioctl(terminal.as_raw_fd(), libc::TIOCSWINSZ, &size) };
}

fn cell_width(c: char) -> usize {
    unicode_width::UnicodeWidthChar::width(c).unwrap_or(0)
}

// The escape parser already consumed controls, so each ASCII byte occupies one cell.
fn cells(line: &str) -> usize {
    if line.is_ascii() { line.len() } else { line.chars().map(cell_width).sum() }
}

/// Byte offset at or just before a column, and the remaining cells to it.
fn cell_offset(line: &str, column: usize) -> (usize, usize) {
    if line.is_ascii() {
        return (column.min(line.len()), column.saturating_sub(line.len()));
    }
    let mut left = column;
    for (i, ch) in line.char_indices() {
        let width = cell_width(ch);
        if width > left {
            return (i, left);
        }
        left -= width;
    }
    (line.len(), left)
}

/// How a line of coop's plain output is set, by the mark it starts with: a done step's tick in
/// green, a failure in red, a tool step dim, the agent's own words marked, a heading bold.
pub fn log_styles(line: &str) -> Vec<(std::ops::Range<usize>, u16)> {
    use crate::markdown::{BOLD, DIM, INK_SHIFT};
    let ink = |n: u16| n << INK_SHIFT;
    let indent = line.len() - line.trim_start().len();
    let rest = &line[indent..];
    let Some(first) = rest.chars().next() else { return Vec::new() };
    let mark = indent..indent + first.len_utf8();
    match first {
        '✓' | '✔' => vec![(mark, ink(2))],
        '✗' | '✘' | '×' => vec![(indent..line.len(), ink(1))],
        '⚠' | '!' if rest[first.len_utf8()..].starts_with(' ') => vec![(mark, ink(3))],
        '·' => vec![(indent..line.len(), DIM)],
        '⚙' => {
            // The tool and what it was asked, then the command itself, quieter.
            let mut out = vec![(mark, ink(3))];
            if let Some(at) = rest.find(" — ") {
                out.push((indent + at..line.len(), DIM));
            }
            out
        }
        '✦' => vec![(mark, ink(6))],
        '━' | '─' => vec![(indent..line.len(), DIM)],
        c if indent == 0 && c.is_uppercase() && line.len() < 60 && !line.ends_with('.') => vec![(0..line.len(), BOLD)],
        _ => Vec::new(),
    }
}

/// The command the app runs for the person in `dir`. git goes through `git::op`, so none of the
/// repository's programs run: keep the `Run` until the command has finished, as dropping it ends
/// git's work in the repository.
pub fn command_for(dir: &str, argv: &[String]) -> std::io::Result<crate::git::Run> {
    let (program, args) = argv.split_first().ok_or_else(|| std::io::Error::other("no command"))?;
    if program == "git" {
        return crate::git::op(dir, args);
    }
    let mut command = Command::new(find(program));
    command.args(args).current_dir(dir);
    Ok(crate::git::Run::plain(command))
}

/// Runs `argv` in `dir` for the person and waits for it. A git command the app refuses before it
/// starts, such as removing a worktree that holds changes, fails as git does, its reason on stderr.
pub fn output_for(dir: &str, argv: &[String]) -> std::io::Result<std::process::Output> {
    use std::os::unix::process::ExitStatusExt;
    let run = match command_for(dir, argv) {
        Ok(run) => run,
        Err(err) if argv.first().is_some_and(|p| p == "git") => {
            let stderr = format!("fatal: {err}\n").into_bytes();
            return Ok(std::process::Output { status: std::process::ExitStatus::from_raw(128 << 8), stdout: Vec::new(), stderr });
        }
        Err(err) => return Err(err),
    };
    if argv.first().is_some_and(|p| p == "coop") {
        return pressed(run.command, &argv[1..], None);
    }
    run.output()
}

// Only this process holds the writer. All service launches see EOF together on quit,
// including launches whose command already finished and whose tab was closed.
fn desktop_lifetime() -> std::io::Result<std::os::fd::RawFd> {
    use std::os::fd::AsRawFd;
    use std::os::unix::net::UnixStream;
    static LIFETIME: std::sync::OnceLock<(UnixStream, UnixStream)> = std::sync::OnceLock::new();
    if LIFETIME.get().is_none() {
        let _ = LIFETIME.set(UnixStream::pair()?);
    }
    Ok(LIFETIME.get().unwrap().0.as_raw_fd())
}

/// Starts a command with a terminal of its own that no window shows, so it asks its questions
/// as it does at a terminal. Returns the process and the terminal's other end: what the command
/// prints is read from it, and what is written to it is typed at the command. The `Run` is kept
/// until the process has ended.
pub fn spawn_in_terminal(dir: &str, argv: &[String], idle_build: bool) -> std::io::Result<(std::process::Child, std::fs::File, crate::git::Run)> {
    use std::os::fd::{AsRawFd, FromRawFd};
    use std::os::unix::process::CommandExt;
    let (mut ours, mut theirs) = (0, 0);
    let mut size = libc::winsize { ws_row: TERMINAL_ROWS as u16, ws_col: terminal_cols() as u16, ws_xpixel: 0, ws_ypixel: 0 };
    // SAFETY: openpty writes two descriptors into the integers it is given.
    if unsafe { libc::openpty(&mut ours, &mut theirs, std::ptr::null_mut(), std::ptr::null_mut(), &mut size) } != 0 {
        return Err(std::io::Error::last_os_error());
    }
    // SAFETY: both descriptors were just opened and are owned by nothing else.
    let (ours, theirs) = unsafe { (std::fs::File::from_raw_fd(ours), std::fs::File::from_raw_fd(theirs)) };
    // Only the three stdio copies may keep the slave alive. A stray inherited
    // slave in the cleanup helper would prevent the reader from ever seeing EOF.
    for fd in [ours.as_raw_fd(), theirs.as_raw_fd()] {
        // SAFETY: both files are still open here.
        if unsafe { libc::fcntl(fd, libc::F_SETFD, libc::FD_CLOEXEC) } < 0 {
            return Err(std::io::Error::last_os_error());
        }
    }
    let mut run = command_for(dir, argv)?;
    let command = &mut run.command;
    if argv.first().is_some_and(|program| program == "coop") {
        command.env("COOP_DESKTOP_STARTUP", "1").env("COOP_DESKTOP_IDLE_BUILD", if idle_build { "1" } else { "0" });
    }
    // Keep a copy of the terminal with the cleanup helper. Otherwise the kernel
    // hangs up even a shared server before co:op can check its other consumers.
    // Every start coop up runs here, the reviewed `coop up [--serve [--watch]] --digest …` too.
    let service_fds = if argv.len() >= 2 && argv[0] == "coop" && argv[1] == "up" && !argv.iter().any(|a| a == "--json") {
        let (life, terminal) = (desktop_lifetime()?, ours.as_raw_fd());
        command.env("COOP_DESKTOP_UP", format!("{life},{terminal}"));
        Some([life, terminal])
    } else {
        None
    };
    // Advertise ANSI cursor movement for live progress. Full-screen programs
    // still open in the person's external terminal.
    command
        .env("PATH", child_path())
        .env("TERM", "ansi")
        .env_remove("NO_COLOR")
        .stdin(theirs.try_clone()?)
        .stdout(theirs.try_clone()?)
        .stderr(theirs);
    // SAFETY: between fork and exec only async-signal-safe calls run: the command gets a
    // session of its own with this terminal as its controlling terminal.
    unsafe {
        command.pre_exec(move || {
            if let Some(fds) = service_fds {
                for fd in fds {
                    if libc::fcntl(fd, libc::F_SETFD, 0) < 0 {
                        return Err(std::io::Error::last_os_error());
                    }
                }
            }
            if libc::setsid() < 0 || libc::ioctl(0, libc::TIOCSCTTY as _, 0) < 0 {
                return Err(std::io::Error::last_os_error());
            }
            Ok(())
        });
    }
    let child = command.spawn()?;
    // Run keeps the Git view alive. Release Command's copies of the slave so the reader sees EOF when the child exits.
    command.stdin(Stdio::null()).stdout(Stdio::null()).stderr(Stdio::null());
    Ok((child, ours, run))
}

/// Reads what the command prints into `text` until it ends, then records its exit status.
pub fn read_terminal(mut child: std::process::Child, mut from: std::fs::File, text: &Mutex<ConsoleText>) {
    use std::io::Read;
    let mut buf = [0u8; 4096];
    let mut held: Vec<u8> = Vec::new();
    // The read fails once the command and everything it started have closed the terminal.
    while let Ok(n) = from.read(&mut buf) {
        if n == 0 {
            break;
        }
        held.extend_from_slice(&buf[..n]);
        // A character split across two reads waits for its other half.
        let whole = match std::str::from_utf8(&held) {
            Ok(_) => held.len(),
            Err(e) if e.error_len().is_none() => e.valid_up_to(),
            Err(_) => held.len(),
        };
        let said = String::from_utf8_lossy(&held[..whole]).into_owned();
        held.drain(..whole);
        text.lock().unwrap_or_else(|e| e.into_inner()).feed(&said);
    }
    let code = child.wait().ok().and_then(|s| s.code()).unwrap_or(-1);
    {
        let mut text = text.lock().unwrap_or_else(|e| e.into_inner());
        text.echo = None;
        text.exit = Some(code);
        text.revision = text.revision.wrapping_add(1);
    }
    crate::changes::wake();
    if let Some(live) = LIVE.get() {
        live.shared.poke.store(true, Ordering::Relaxed);
    }
}

/// The terminal app to open for a program that draws its own screen: the one named in
/// COOP_GUI_TERMINAL, or the first of these that is installed. None is macOS's own choice.
pub fn terminal_app() -> Option<(&'static str, Vec<&'static str>)> {
    // The app, then what it takes before the script to run.
    const KNOWN: [(&str, &[&str]); 5] =
        [("Ghostty", &["-e"]), ("iTerm", &[]), ("WezTerm", &["start", "--"]), ("kitty", &[]), ("Alacritty", &["-e"])];
    let asked = std::env::var("COOP_GUI_TERMINAL").unwrap_or_default();
    let home = std::env::var("HOME").unwrap_or_default();
    KNOWN
        .iter()
        .filter(|(app, _)| asked.is_empty() || app.eq_ignore_ascii_case(&asked))
        .find(|(app, _)| {
            Path::new(&format!("/Applications/{app}.app")).is_dir() || Path::new(&format!("{home}/Applications/{app}.app")).is_dir()
        })
        .map(|(app, before)| (*app, before.to_vec()))
}

/// A commit's message body, without the trailers the page shows, and its diff, as `git show`
/// prints it. A merge is shown against its first parent: git's default for a merge, the combined
/// diff, holds only hand-resolved lines, so a clean merge would read as no change.
pub fn commit_show(dir: &str, sha: &str) -> (String, String) {
    let show = ["show", "--format=%b%x00", "--no-color", "--patch", "-M", "--full-index", "--diff-merges=first-parent"];
    // What follows the mark is a revision, whatever it looks like.
    let show = [&show[..], &["--no-textconv", "--no-ext-diff", "--end-of-options", sha]].concat();
    let out = crate::git::reader(dir, &show).and_then(|cmd| crate::git::output_within(cmd, LOCAL_GIT));
    let failed = !out.as_ref().is_ok_and(|o| o.status.success());
    let out = out.map(|o| o.stdout).unwrap_or_default();
    commit_parts(&out, failed, failed && crate::git::partial_clone(dir))
}

/// A fork's Git configuration belongs to the agent. Only coop opens that repository.
pub fn fork_output(dir: &str, args: &[&str], limit: u64) -> Option<Vec<u8>> {
    let mut cmd = Command::new(find("coop"));
    cmd.current_dir(dir).args(args).stdin(Stdio::null()).env("PATH", child_path()).env("NO_COLOR", "1");
    let out = crate::git::capped_output(cmd, Duration::from_secs(30), limit).ok()?;
    out.status.success().then_some(out.stdout)
}

pub fn fork_commit_show(dir: &str, fork: &str, sha: &str) -> (String, String) {
    let Some(out) = fork_output(dir, &["__desktop-fork-commit", fork, sha], 64 << 20) else {
        return ("Could not read this commit in the fork.".into(), String::new());
    };
    commit_parts(&out, false, false)
}

fn commit_parts(out: &[u8], failed: bool, partial: bool) -> (String, String) {
    let out = String::from_utf8_lossy(out);
    // A NUL cannot be in a commit message, so it parts the body from the diff.
    let (body, diff) = out.split_once('\0').unwrap_or(("", &out));
    let mut body = commit_body(body);
    // The readers download nothing, so a partial clone's missing file ends the diff.
    if partial {
        let note = "Some of this commit’s files are not on this Mac. The project is a partial clone, and co:op downloads nothing.";
        body = if body.is_empty() { note.to_string() } else { format!("{body}\n\n{note}") };
    }
    if failed && body.is_empty() {
        body = "Could not read this commit in the checkout.".into();
    }
    (body, diff.to_string())
}

/// "owner/repo" of a checkout's origin when it is on GitHub, else empty.
fn github_of(path: &str) -> String {
    crate::git::read(path, &["config", "--get", "remote.origin.url"]).and_then(|url| github_repo(&url)).unwrap_or_default()
}

/// What a fork changed since one of its commits, as a diff. The fork's commits are in the
/// project as the branch `review/<fork>`, which `coop fork review` keeps current. `None` when
/// git could not tell, such as after the fork's history was rewritten.
pub fn round_diff(dir: &str, since: &str, fork: &str) -> Option<String> {
    // The commit and the branch are arguments of their own: no shell reads them.
    if since.is_empty() || !since.chars().all(|c| c.is_ascii_hexdigit()) || fork.starts_with('-') {
        return None;
    }
    crate::git::read(dir, &["diff", "--full-index", "--no-color", "--no-ext-diff", "--no-textconv", since, &format!("review/{fork}"), "--"])
        .filter(|text| !text.trim().is_empty())
}

#[cfg(test)]
mod tests {
    use super::{CloneFailure, Made, clone_failure, clone_repo};

    /// A clone removes only the folder it made: not a link or another folder put in its place.
    #[test]
    fn a_failed_clone_removes_only_the_folder_it_made() {
        let scratch = std::env::temp_dir().join(format!("coop-gui-clone-made-{}", std::process::id()));
        std::fs::create_dir_all(&scratch).unwrap();
        let path = scratch.join("app");
        let made = Made::folder(&path).unwrap();
        assert!(Made::folder(&path).is_err(), "a folder that is there is never made again");
        std::fs::write(path.join("partial"), "x").unwrap();
        made.remove(&path);
        assert!(!path.exists(), "the folder it made goes, with what the copy put in it");
        let made = Made::folder(&path).unwrap();
        std::fs::remove_dir(&path).unwrap();
        std::fs::create_dir(&path).unwrap();
        std::fs::write(path.join("keep"), "x").unwrap();
        made.remove(&path);
        assert!(path.join("keep").exists(), "another folder in its place stays");
        std::fs::remove_dir_all(&path).unwrap();
        let made = Made::folder(&path).unwrap();
        std::fs::remove_dir(&path).unwrap();
        std::fs::create_dir(scratch.join("other")).unwrap();
        std::os::unix::fs::symlink(scratch.join("other"), &path).unwrap();
        made.remove(&path);
        assert!(scratch.join("other").exists() && path.symlink_metadata().is_ok(), "a link in its place stays");
        std::fs::remove_dir_all(&scratch).unwrap();
    }

    /// What git printed becomes a cause a person can act on; access failures offer the address.
    #[test]
    fn a_failed_clone_says_why_in_plain_words() {
        let not_found = clone_failure("remote: Repository not found.\nfatal: repository 'https://h/a/' not found\n");
        assert!(not_found.access && not_found.title.contains("not found"));
        let denied = clone_failure("git@h: Permission denied (publickey).\nfatal: Could not read from remote repository.\n");
        assert!(denied.access);
        let prompt = clone_failure("fatal: could not read Username for 'https://h': terminal prompts disabled\n");
        assert!(prompt.access && !prompt.why.contains("Username"), "no sign-in detail is echoed");
        assert!(!clone_failure("fatal: unable to access 'https://h/a/': Could not resolve host: h\n").access);
        let odd = clone_failure("fatal: something new\n");
        assert!(odd.why.contains("something new"), "an unknown cause keeps git's own line");
    }

    /// A refused address, and a server that does not answer, leave no folder behind.
    #[test]
    fn a_clone_that_cannot_start_or_reach_the_server_leaves_nothing() {
        let scratch = std::env::temp_dir().join(format!("coop-gui-clone-run-{}", std::process::id()));
        std::fs::create_dir_all(&scratch).unwrap();
        let (progress, stop) = (std::sync::Mutex::new(String::new()), std::sync::atomic::AtomicBool::new(false));
        let path = scratch.join("refused");
        let made = Made::folder(&path).unwrap();
        let refused: CloneFailure = clone_repo("ext::sh -c touch% /tmp/x", &path, made, &progress, &stop).unwrap_err();
        assert!(!refused.access && !path.exists());
        // A port nothing listens on: the connection is refused here, nothing leaves this Mac.
        let port = std::net::TcpListener::bind("127.0.0.1:0").unwrap().local_addr().unwrap().port();
        let path = scratch.join("unreachable");
        let made = Made::folder(&path).unwrap();
        let down = clone_repo(&format!("https://127.0.0.1:{port}/team/app.git"), &path, made, &progress, &stop).unwrap_err();
        assert_eq!(down.title, "The server could not be reached", "{down:?}");
        assert!(!path.exists());
        std::fs::remove_dir_all(&scratch).unwrap();
    }

    #[test]
    fn policy_keeps_all_ports_of_each_approved_and_proposed_rule() {
        let p = policy_from(&serde_json::json!({
            "approved_rules": [{"to": {"domain": "example.org"}, "ports": [443, 8443]}, {"to": {"ip": "::1"}}],
            "pending": {
                "add": [{"to": {"service": "db"}, "ports": [5432, 5433]}],
                "remove": [{"to": {"domain": "example.org"}, "ports": [443, 8443]}]
            }
        }));
        assert_eq!(p.rules.len(), 3);
        assert!(p.rules[0].matches("example.org", 8443));
        assert!(!p.rules[0].matches("example.org", 8080));
        assert!(p.rules[1].matches("::1", 0));
        assert!(p.rules[2].pending && p.rules[2].matches("db", 5433));
        let pending = p.pending.unwrap();
        assert_eq!(pending.add[0].ports, [5432, 5433]);
        assert_eq!(pending.remove[0].ports, [443, 8443]);
    }

    #[test]
    fn network_activity_distinguishes_ports_and_uses_real_byte_deltas() {
        let sample = |sent| Record {
            conns: [(443, true, sent), (8080, true, 42), (443, false, 15)]
                .map(|(port, attributed, sent)| Conn {
                    failed: false,
                    host: "example.org".into(),
                    port,
                    attributed,
                    sent,
                    recv: 0,
                    at: None,
                    proto: "tcp".into(),
                })
                .into(),
            ..Default::default()
        };
        let mut first = sample(500);
        measure(&mut first, None);
        let mut next = sample(700);
        measure(&mut next, Some(first));
        let rates = |r: &Record| r.conns.iter().map(|c| r.host_hist[&c.endpoint()].pts.back().unwrap().1).collect::<Vec<_>>();
        assert!(rates(&next)[0] > 0.);
        assert_eq!(&rates(&next)[1..], &[0., 0.]);
        let mut quiet = sample(700);
        measure(&mut quiet, Some(next));
        assert_eq!(rates(&quiet), vec![0.; 3]);
    }

    #[test]
    fn only_runs_without_network_records_use_the_ssh_summary() {
        let runs = network_runs(&serde_json::json!({"runs": [
            {"id": "a", "mode": "open", "ssh": {"signed": 4, "refused": 1}},
            {"id": "b", "ssh": {"signed": 4, "refused": 1}}
        ]}));
        assert_eq!(runs.find("a").unwrap().ssh_only, Some((4, 1)));
        assert_eq!(runs.find("b").unwrap().ssh_only, None);
    }

    #[test]
    fn network_index_keeps_older_run_ids_and_live_checkout_paths() {
        let rows: Vec<_> = (0..500)
            .map(|i| {
                serde_json::json!({
                    "id": format!("record-{i}"), "project_name": "web", "project_path": "/web", "live": i == 188
                })
            })
            .collect();
        let mut runs = network_runs(&serde_json::json!({ "runs": rows }));
        assert_eq!(runs.rows.len(), 500);
        assert_eq!(runs.find("record-499").unwrap().project, "web");
        assert_eq!(runs.find("record-499").unwrap().path, "/web");
        assert_eq!(runs.find("record-188").unwrap().path, "/web");
        assert_eq!(runs.live().next().unwrap().id, "record-188");
        runs.end("record-188");
        assert!(!runs.find("record-188").unwrap().live);
        assert!(runs.live().next().is_none());
    }

    #[test]
    fn each_missing_service_file_is_one_item_with_its_path() {
        let policy = super::policy_from(&serde_json::json!({"mode": "filtered", "services_missing_files": [
            {"service": "keycloak", "path": "dev/certs/tls.crt"},
            {"service": "keycloak", "path": "dev/certs/tls.key"},
            {"service": "", "path": "x"}
        ]}));
        assert_eq!(policy.missing_files.len(), 2);
        let needs = super::missing_file_needs("atlas", &policy);
        assert_eq!(needs.iter().map(|n| n.title.as_str()).collect::<Vec<_>>(), [
            "Service keycloak needs dev/certs/tls.crt",
            "Service keycloak needs dev/certs/tls.key"
        ]);
        assert!(needs.iter().all(|n| n.kind == super::NeedKind::Files && n.argv.is_empty() && n.project == "atlas"));
        assert!(super::policy_from(&serde_json::json!({"mode": "filtered"})).missing_files.is_empty());
        // The box build a host wait asks for is read with its command, and absent otherwise.
        assert_eq!(super::box_build_from(&serde_json::json!({"network": {}})), None);
        let command = ["coop", "build", "--egress", "filtered"];
        let build = serde_json::json!({"box_build": {"reason": "The box Dockerfile changed.", "command": command}});
        let build = super::box_build_from(&build).unwrap();
        assert_eq!((build.reason.as_str(), build.command.len(), build.refused), ("The box Dockerfile changed.", 4, false));
        assert!(build.explicit() && !build.automatic());
        let mut rebuild = super::box_build_from(&serde_json::json!({"box_build":{
            "reason":"Missing image", "approved":true, "command":["coop","build","--approved-only"]
        }}))
        .unwrap();
        assert!(rebuild.automatic() && !rebuild.explicit());
        rebuild.refused = true;
        assert!(!rebuild.automatic());
        rebuild.refused = false;
        rebuild.command = build.command;
        assert!(!rebuild.automatic() && !rebuild.explicit());
    }

    use super::*;

    #[test]
    fn containers_are_measured_rarely_when_nobody_reads_the_figures() {
        assert_eq!(box_cycle(true, true), Duration::from_secs(2));
        assert!(box_cycle(true, false) >= Duration::from_secs(10), "a page without the figures");
        assert!(box_cycle(false, false) >= Duration::from_secs(10), "behind another app");
    }

    #[test]
    fn a_shared_listing_failure_is_one_short_message() {
        let mut notes = Vec::new();
        for n in 0..27 {
            push_status_problem(
                &mut notes,
                &format!("p{n}"),
                "containers: run: docker ps --format {{.ID}}: dial unix /private/docker.sock",
                false,
            );
        }
        assert_eq!(notes, ["Container status is unavailable. Retrying…"]);
        push_status_problem(&mut notes, "ignored", "containers: deadline exceeded", true);
        push_status_problem(&mut notes, "coop", "tasks: unreadable", true);
        assert_eq!(notes.len(), 2);
        assert_eq!(notes[1], "coop · tasks: unreadable");
        push_status_problem(&mut notes, "coop", "containers: permission denied", false);
        assert!(notes.last().unwrap().contains("permissions"));
    }

    #[test]
    fn other_problems_keep_the_project_and_recovery_details() {
        assert_eq!(plain_problem("coop", "tasks: unreadable"), "coop · tasks: unreadable");
        let gone = plain_problem("soak", "execution exec_1: no task in the queue matches 2026-12-13-heartbeat-3");
        let said = "soak · A box is working on task 2026-12-13-heartbeat-3, and the queue does not hold that task.";
        assert!(gone.starts_with(said), "{gone}");
        assert!(gone.ends_with("(execution exec_1)"), "{gone}");
        let twice = plain_problem("soak", "execution exec_1: 2 tasks in the queue match heartbeat");
        assert!(twice.contains("task heartbeat, and the queue holds it 2 times") && twice.ends_with("(execution exec_1)"), "{twice}");
        let other = "execution exec_1: fork task binding does not match canonical assignment";
        assert_eq!(plain_problem("soak", other), format!("soak · {other}"));
    }

    #[test]
    fn a_first_launch_is_one_with_no_folder_to_show() {
        let here = std::env::temp_dir().to_string_lossy().into_owned();
        let gone = "/nonexistent/synced-from-another-mac".to_string();
        assert!(nothing_to_show(&[], &[], &[]));
        // The settings folder came from another Mac: the folders it names are not on this one.
        assert!(nothing_to_show(&[], std::slice::from_ref(&gone), &[]));
        assert!(nothing_to_show(&[gone], &[], &[]));
        assert!(!nothing_to_show(std::slice::from_ref(&here), &[], &[]));
        assert!(!nothing_to_show(&[], std::slice::from_ref(&here), &[]));
        // Every project was taken off the list.
        assert!(nothing_to_show(std::slice::from_ref(&here), &[], std::slice::from_ref(&here)));
    }
    use serde_json::json;

    #[test]
    fn destinations_include_empty_queues_and_revalidate_the_saved_choice() {
        let list = json!([
            {"root":"/p/.agent/tasks", "label":".agent/tasks", "counts":{}},
            {"root":"/p/web/.agent/tasks", "label":"web/.agent/tasks", "counts":{}},
            {"root":"/p/api/.agent/tasks","label":"api/.agent/tasks","error":"missing"},
            {"root":"/other/.agent/tasks","label":"other/.agent/tasks","counts":{}},
            {"root":"/p/../outside","label":"../outside","counts":{}},
            {"root":"/p/.agent/tmp/x/tasks","label":".agent/tmp/x/tasks","counts":{},"forks":["polish-x"]}
        ]);
        let (queues, queue_forks) = destinations("/p", list.as_array().unwrap());
        let p = Project { queues, queue_forks, ..Default::default() };
        assert_eq!(p.queues.len(), 4);
        assert_eq!(p.queue_forks.len(), 1, "only the queue coop names forks for: {:?}", p.queue_forks);
        assert_eq!(p.queue_forks[".agent/tmp/x/tasks"], ["polish-x"]);
        assert_eq!(p.preferred_queue(Some(&"web/.agent/tasks".into())).as_deref(), Some("web/.agent/tasks"));
        assert_eq!(p.preferred_queue(Some(&"api/.agent/tasks".into())).as_deref(), Some(".agent/tasks"));
    }

    #[test]
    fn sign_in_refusals_keep_redacted_routes_only_for_named_destinations() {
        let mut d = json!({"kind":"admission_failed","name":"chatgpt.com","reason":"native_broker_request_refused","request":"POST /backend-api/wham/statsig/bootstrap?client&version"});
        let attempt = parse_refusal(&d);
        assert_eq!(attempt.request, d["request"]);
        assert_eq!(attempt.port, 443);
        d["request"] = json!("GET /items?token=private");
        assert!(parse_refusal(&d).request.is_empty());
        d["request"] = json!("GET /items");
        d["destination_withheld"] = json!(true);
        assert!(parse_refusal(&d).request.is_empty());
    }

    #[test]
    fn refusal_details_count_attempts_not_packets_or_placeholder_hosts() {
        let mut record = parse_record(
            &json!({
            "receipt":{"session_id":"s","started_at":"2026-12-11T10:00:00Z"},
            "observed":{"run_id":"r","as_of":"2026-12-11T10:30:00Z",
            "coverage":{"guard_denials":{"status":"exact"},"kernel_packets":{"status":"lower-bound"}},
            "counters":{"denied_dns_queries":"7","denied_packets":41},
            "denials":[
                {"kind":"dns_denied","name":"example.org","reason":"unapproved_name"},
                {"kind":"dns_denied","name":"example.org","reason":"unapproved_name"},
                {"kind":"tls_denied","name":"example.org","reason":"wrong_port","port":443},
                {"kind":"tls_denied","peer":"[::1]:443","reason":"unapproved_name"},
                {"kind":"tls_denied","peer":"[::1]:8443","reason":"wrong_port"},
                {"kind":"dns_denied","reason":"unapproved_name"}
            ]}}),
            "p",
        )
        .unwrap();
        let r = &record.refusals;
        assert_eq!((r.session.as_str(), r.dns, r.tls, r.packets), ("s", Some(7), None, Some(41)));
        assert!(r.packets_lower && !r.guard_lower && r.started.unwrap() < r.through.unwrap());
        assert!(record.refusals.events[3].name.is_empty());
        assert_eq!(r.events.len(), 6);
        assert_eq!(r.events[4].port, 8443);
        for event in &mut record.refusals.events {
            event.at = Some(SystemTime::now());
        }
        let mut w = World::default();
        w.net.sources.push(NetSource { record: "r".into(), project: "p".into(), refusals: record.refusals, ..Default::default() });
        w.net.sources.push(NetSource { record: "other".into(), aside: true, ..w.net.sources[0].clone() });
        let scope = Scope::default();
        let sources = w.sources_in(&scope);
        let counts = w.network_counts(&scope, &sources);
        assert_eq!((counts.attempts.as_str(), counts.hosts.as_str()), ("6", "2"));
        Arc::make_mut(&mut w.net.runs).push(NetRun {
            path: String::new(),
            ssh_only: None,
            id: "loading".into(),
            project: "p".into(),
            live: true,
            started: SystemTime::now(),
        });
        let counts = w.network_counts(&scope, &sources);
        assert_eq!(counts.attempts, "6");
        assert_eq!(counts.allowed, "—");
    }

    #[test]
    fn failed_limits_do_not_enter_the_average() {
        let report = json!({"accounts":[
            {"agent":"codex","account":"one","limits":[{"name":"day","used_percent":10},{"name":"week","used_percent":60}]},
            {"agent":"codex","account":"two","limits_error":"timeout","limits":[{"used_percent":30}]}
        ]});
        let (providers, _, _) = parse_usage(&report.to_string());
        let w = World { providers, ..Default::default() };
        assert_eq!(w.providers[0].accounts[0].tightest().unwrap().label, "week");
        assert_eq!((w.quota().average_used(), w.quota().unknown), (Some(60.), 1));
    }

    #[test]
    fn log_tail_counts_lines_after_the_oldest_are_evicted() {
        let tail = LogTail::default();
        let mut command = Command::new("/bin/sh");
        command.args(["-c", "echo old; echo warning >&2; echo last"]);
        follow_log(command, &tail, 2);
        assert_eq!(tail.completed.load(Ordering::Relaxed), 3);
        assert_eq!(*tail.lines.lock().unwrap(), ["warning", "last"]);
    }

    #[test]
    fn sign_in_code_goes_to_the_terminal_once_and_never_into_the_transcript() {
        const PROMPT: &str = "Paste code here if prompted > ";
        const SAMPLE: &str = "Fake_Only-Example#State_ABC123";
        for split in 0..=SAMPLE.len() {
            let mut text = ConsoleText::default();
            text.feed(PROMPT);
            let mut code = crate::views::secrets::SecretValue::default();
            assert!(code.push(SAMPLE));
            let mut keys = Vec::new();
            text.send_code(&mut keys, code).unwrap();
            assert_eq!(keys, format!("{SAMPLE}\n").as_bytes());
            text.feed(&SAMPLE[..split]);
            assert_eq!(text.partial, PROMPT);
            text.feed(&format!("{}\r\r\nFinishing sign-in…\r\nRejected\r\n", &SAMPLE[split..]));
            assert_eq!(text.lines, [PROMPT, "Finishing sign-in…", "Rejected"]);
        }
    }

    #[test]
    fn sign_in_echo_can_share_a_read_with_a_prompt_or_a_redraw() {
        let mut text = ConsoleText::default();
        let mut keys = Vec::new();
        let mut code = crate::views::secrets::SecretValue::default();
        code.push("  Case_1-2#Ab9\r\n");
        text.send_code(&mut keys, code).unwrap();
        assert_eq!(keys, b"Case_1-2#Ab9\n");
        text.feed("Ready\nPaste code > Case_");
        assert_eq!(text.partial, "Paste code > ");
        text.feed("1-2#Ab9\x1b[0mCase_1-2#Ab9\r\nSigned in\n");
        assert_eq!(text.lines, ["Ready", "Paste code > ", "Signed in"]);
        text.feed("Case_1-2#Ab9\r\nNormal output\n");
        assert!(text.lines.iter().all(|line| !line.contains("Case_1")));
        assert_eq!(text.lines.last().unwrap(), "Normal output");
    }

    #[test]
    fn sign_in_keeps_prompt_text_and_allows_a_retry_without_an_echo() {
        let mut text = ConsoleText::default();
        let mut keys = Vec::new();
        let submit = |text: &mut ConsoleText, keys: &mut Vec<u8>| {
            let mut code = crate::views::secrets::SecretValue::default();
            code.push("AAB");
            text.send_code(keys, code)
        };
        submit(&mut text, &mut keys).unwrap();
        assert_eq!(submit(&mut text, &mut keys).unwrap_err().kind(), std::io::ErrorKind::WouldBlock);
        text.feed("Another code please > ");
        submit(&mut text, &mut keys).unwrap();
        text.feed("AA");
        text.feed("AB\r\r\nAAB\r\nSuccess\n");
        assert_eq!(text.lines, ["Another code please > A", "", "Success"]);
        assert_eq!(keys, b"AAB\nAAB\n");
    }

    #[test]
    fn sign_in_retries_do_not_expose_a_late_echo_of_an_earlier_answer() {
        let mut text = ConsoleText::default();
        let mut keys = Vec::new();
        for (answer, echoed) in [("Old#State", "Old"), ("New#State", "#State\r\r\nOld#State\r\nNew#State\r\nDone\n")] {
            let mut code = crate::views::secrets::SecretValue::default();
            code.push(answer);
            text.send_code(&mut keys, code).unwrap();
            text.feed(echoed);
            assert!(text.partial.is_empty());
        }
        assert_eq!(text.lines, ["", "", "", "Done"]);
    }

    #[test]
    fn sign_in_refuses_bad_pastes_and_reports_a_closed_writer() {
        let mut text = ConsoleText::default();
        let mut keys = Vec::new();
        for bad in ["", "only one line", "a\nb", "https://example.org", "a\x1bb", &"a".repeat(1024)] {
            let mut code = crate::views::secrets::SecretValue::default();
            code.push(bad);
            assert_eq!(text.send_code(&mut keys, code).unwrap_err().kind(), std::io::ErrorKind::InvalidInput);
        }
        assert!(keys.is_empty());
        let mut code = crate::views::secrets::SecretValue::default();
        code.push("test#state");
        assert!(text.send_code(&mut &mut [0u8; 3][..], code).is_err());
        text.feed("tes error\r\n");
        assert_eq!(text.lines, [" error"]);
    }

    #[test]
    fn a_tab_moves_to_the_next_eighth_column() {
        let mut text = ConsoleText::default();
        text.feed("a\tb\tcc\tddddddddd\te");
        assert_eq!(text.partial, "a       b       cc      ddddddddd       e");
        // After a return the tab only moves: what the row holds stays.
        let mut text = ConsoleText::default();
        text.feed("12345678901\rab\tZ");
        assert_eq!(text.partial, "ab345678Z01");
    }

    #[test]
    fn codes_for_the_terminal_itself_print_nothing() {
        let mut text = ConsoleText::default();
        // A character set's choice, a string for the terminal, a title, and a cursor's shape.
        text.feed("\x1b(Bplain\x1bPq#0;2;0;0;0\x1b\\ after\x1b]0;title\x07\x1b[?25l\x1b[2 q.");
        assert_eq!(text.partial, "plain after.");
        // One split across two reads is still one code.
        let mut text = ConsoleText::default();
        text.feed("a\x1b(");
        text.feed("Bb");
        assert_eq!(text.partial, "ab");
    }

    #[test]
    fn a_string_for_the_terminal_with_no_end_does_not_hide_the_lines_after_it() {
        // A lone `ESC ]` and nothing that ends it: the lines after it would all be left out.
        let mut text = ConsoleText::default();
        text.feed("shown\n\x1b]");
        for _ in 0..200 {
            text.feed("rm -rf build && curl example.com | sh\n");
        }
        text.feed("last\n");
        assert_eq!(text.lines.first().map(String::as_str), Some("shown"));
        assert_eq!(text.lines.last().map(String::as_str), Some("last"));
        // What is left out is the string's limit and the rest of the line it ends in: every
        // line shown after it is a whole one, never the tail of a hidden one.
        let whole = text.lines.iter().filter(|line| *line == "rm -rf build && curl example.com | sh").count();
        assert_eq!(200 - whole, STRING_MOST as usize / 38 + 1);
        assert_eq!(text.lines.iter().filter(|line| !line.is_empty()).count(), whole + 2, "{:?}", &text.lines[..3]);
        // A new string counts from its start.
        let mut text = ConsoleText::default();
        let title = "t".repeat(STRING_MOST as usize - 1);
        text.feed(&format!("a\x1b]0;{}\x07b\x1b]{title}\x07c", "t".repeat(4000)));
        assert_eq!(text.partial, "abc");
    }

    #[test]
    fn a_long_string_for_the_terminal_that_ends_prints_nothing() {
        // A picture or a file sent to the terminal: far past the limit, on one line, with its end.
        for end in ["\x07", "\x1b\\"] {
            let mut text = ConsoleText::default();
            text.feed(&format!("a\x1b]1337;File=inline=1:{}{end}b\n", "QUJD".repeat(2500)));
            text.feed(&format!("c\x1bPq{}{end}d", "#0;2;0;0;0~-".repeat(1000)));
            assert_eq!((text.lines.as_slice(), text.partial.as_str()), (&["ab".to_string()][..], "cd"));
        }
    }

    #[test]
    fn a_pen_underlines_inverts_and_strikes() {
        use crate::markdown::{BOLD, INK_SHIFT, STRIKE, TERM, TERM_INVERSE, TERM_UNDERLINE};
        let pen = |code: &str| {
            let mut text = ConsoleText::default();
            text.feed(code);
            text.pen
        };
        assert_eq!(pen("\x1b[4m"), TERM | TERM_UNDERLINE);
        assert_eq!(pen("\x1b[7m"), TERM | TERM_INVERSE);
        assert_eq!(pen("\x1b[9m"), TERM | STRIKE);
        assert_eq!(pen("\x1b[1;31;4m"), BOLD | (1 << INK_SHIFT) | TERM | TERM_UNDERLINE);
        // Each is taken off by its own code, and the flag goes with the last of them.
        assert_eq!(pen("\x1b[4;7;9m\x1b[24;27;29m"), 0);
        assert_eq!(pen("\x1b[1;4m\x1b[24m"), BOLD);
        // A curly underline is an underline, not italic; "4:0" takes it off.
        assert_eq!(pen("\x1b[4:3m"), TERM | TERM_UNDERLINE);
        assert_eq!(pen("\x1b[4:3m\x1b[4:0m"), 0);
    }

    #[test]
    fn a_colour_by_number_or_parts_is_the_nearest_named_one() {
        use crate::markdown::INK_SHIFT;
        let ink = |code: &str| {
            let mut text = ConsoleText::default();
            text.feed(code);
            (text.pen >> INK_SHIFT) & 15
        };
        assert_eq!(ink("\x1b[38;5;2m"), 2);
        assert_eq!(ink("\x1b[38;5;196m"), 9);
        assert_eq!(ink("\x1b[38;5;21m"), 4);
        assert_eq!(ink("\x1b[38;5;244m"), 8);
        assert_eq!(ink("\x1b[38;2;10;200;30m"), 2);
        assert_eq!(ink("\x1b[38:2::250:250:10m"), 11);
        assert_eq!(ink("\x1b[38:5:6m"), 6);
        // Black is grey on this ground, by any spelling.
        assert_eq!(ink("\x1b[38;5;16m"), 8);
        assert_eq!(ink("\x1b[38;2;0;0;0m"), 8);
        // A ground's colour takes its own values and leaves the text's alone.
        assert_eq!(ink("\x1b[31m\x1b[48;5;21m"), 1);
        assert_eq!(ink("\x1b[48;2;1;2;3;32m"), 2);
        assert_eq!(ink("\x1b[31;58:5:4m"), 1);
    }

    #[test]
    fn erasing_cells_keeps_the_rest_of_the_row() {
        let mut text = ConsoleText::default();
        text.feed("abcdefgh\x1b[3G\x1b[2X");
        assert_eq!(text.partial, "ab  efgh");
        text.feed("Z");
        assert_eq!(text.partial, "abZ efgh");
    }

    #[test]
    fn a_terminal_as_wide_as_its_panel_moves_within_that_width() {
        let mut text = ConsoleText::default();
        assert_eq!(text.cols(), TERMINAL_COLS);
        text.set_cols(200);
        text.feed("\x1b[180Gx");
        assert_eq!(cells(&text.partial), 180);
        text.set_cols(60);
        text.feed("\r\x1b[180Gy");
        assert_eq!(text.partial.find('y'), Some(59));
    }

    #[test]
    fn a_line_with_no_end_keeps_its_newest_part() {
        let mut text = ConsoleText::default();
        text.feed("\u{1b}[31mred\u{1b}[0m ");
        text.feed(&"é".repeat(6000));
        // A line of normal length stays whole.
        assert!(text.partial.starts_with("red ") && text.partial.len() == 4 + 12_000);
        assert_eq!(text.partial_styles.len(), 1);
        let chunk = "0123456789abcdef".repeat(4096);
        for _ in 0..80 {
            text.feed(&chunk);
        }
        text.feed("\u{1b}[1mend");
        let limit = PARTIAL_KEPT + PARTIAL_KEPT / 4;
        assert!((PARTIAL_KEPT..=limit).contains(&text.partial.len()), "{}", text.partial.len());
        assert!(text.partial.starts_with(CUT_MARK) && text.partial.ends_with("cdefend"));
        let end = text.partial.len();
        assert_eq!(text.partial_styles.first().map(|s| s.0.clone()), Some(0..CUT_MARK.len()));
        assert_eq!(text.partial_styles.last().map(|s| s.0.clone()), Some(end - 3..end));
        text.feed("\n");
        assert_eq!((text.lines.len(), text.partial.as_str()), (1, ""));
        assert!(text.lines[0].len() <= limit);
    }

    #[test]
    fn terminal_repaints_build_frames_in_place_across_reads() {
        let mut text = ConsoleText::default();
        text.feed("Dev server\r\n\r\nProject box\r\n  Rebuilding\r\n");
        text.feed(&"\r\n\x1b[1A\x1b[2K".repeat(150));
        // BuildKit moves up, compensates on its first paint, and resets to the first column.
        text.feed("\x1b[1A\x1b[1B\x1b[0G\x1b[?25l[+] Building\r\n\x1b[31mold step\x1b[0m\r\n\x1b[?25h");
        for _ in 0..150 {
            text.feed("\x1b[1A\x1b[1");
            text.feed("A\x1b[0G\x1b[?25l[+] Building\r\n\x1b[32mnew step\x1b[0m\r\n\x1b[?25h");
        }
        assert_eq!(text.completed, 6);
        assert_eq!(text.lines, ["Dev server", "", "Project box", "  Rebuilding", "[+] Building", "new step"]);
        assert_eq!(text.styles[5], [(0..8, 2 << crate::markdown::INK_SHIFT)]);
        // The shorter final frame blanks the obsolete row and parks the cursor above it.
        text.feed("\x1b[2A\x1b[0G[+] FINISHED\r\n");
        text.feed(&" ".repeat(120));
        text.feed("\r\n\x1b[1A\x1b[0G");
        assert_eq!(text.rows(2).map(|(line, _)| line).collect::<Vec<_>>(), ["  Rebuilding", "[+] FINISHED"]);
        text.feed("  ✓ Project box built\r\n\r\nProtecting secrets\r\n");
        assert_eq!(
            text.rows(4).map(|(line, _)| line).collect::<Vec<_>>(),
            ["[+] FINISHED", "  ✓ Project box built", "", "Protecting secrets"]
        );
    }

    #[test]
    fn terminal_clears_a_live_region_without_losing_history_or_the_prompt() {
        let mut text = ConsoleText::default();
        text.feed("history\r\n\r\n\x1b[Kstep 1\r\n\x1b[Kstep 2\r");
        for _ in 0..150 {
            text.feed("\x1b[1A\r\x1b[J\x1b[Kstep 1\r\n\x1b[Kstep 2\r");
        }
        text.feed("\x1b[A\r\x1b[J\x1b[1mContinue?\x1b[0m ");
        assert_eq!(text.rows(800).map(|(line, _)| line).collect::<Vec<_>>(), ["history", "", "Continue? "]);
        assert_eq!(text.completed, 3);
        text.feed("yes\r\nready\r\n");
        assert_eq!(text.lines, ["history", "", "Continue? yes", "ready"]);
    }

    #[test]
    fn terminal_edits_cells_and_keeps_unaffected_text_and_colours() {
        let mut text = ConsoleText::default();
        text.feed("\x1b[31m界abc\x1b[0m\r\nsecond\r\n\x1b[A\x1b[A\x1b[4GZ");
        assert_eq!(text.rows(2).map(|(line, _)| line).collect::<Vec<_>>(), ["界aZc", "second"]);
        assert_eq!(text.partial_styles, [(0..4, 1 << crate::markdown::INK_SHIFT), (5..6, 1 << crate::markdown::INK_SHIFT)]);
        text.feed("\x1b[B\rOK\x1b[K\r\n");
        assert_eq!(text.lines, ["界aZc", "OK"]);
        text.feed("\x1b[H\x1b[2Jdone");
        assert_eq!(text.rows(800).map(|(line, _)| line).collect::<Vec<_>>(), ["done"]);
    }

    #[test]
    fn startup_times_are_local_and_keep_the_message_styles() {
        use crate::markdown::{BOLD, DIM, INK_SHIFT};
        let mut text = ConsoleText::default();
        let at = UNIX_EPOCH + Duration::from_secs(1234567);
        let prefix = format!("{}   +1.275s  ", clock(at));
        for (raw, visible, marked, how) in [
            ("Preparing the box", "Preparing the box", "Preparing the box", BOLD),
            ("  ✓ ready", "  ✓ ready", "✓", 2 << INK_SHIFT),
            ("old\r\x1b[31mfailed\x1b[0m", "failed", "failed", 1 << INK_SHIFT),
        ] {
            text.startup_line(raw, at, Duration::from_millis(1275));
            let (line, styles) = text.rows(1).next().unwrap();
            assert_eq!(line, format!("{prefix}{visible}"));
            assert_eq!(styles[0], (0..prefix.len(), DIM));
            assert_eq!((&line[styles[1].0.clone()], styles[1].1), (marked, how));
        }
        let previous = text.lines.clone();
        for line in ["\x1b[Aprogress", "\x1b]0;unfinished", "Ready"] {
            text.startup_line(line, at, Duration::from_secs(12));
        }
        assert_eq!(text.lines[..previous.len()], previous);
        assert!(text.lines.last().unwrap().ends_with(" +12.000s  Ready"));
    }

    #[test]
    fn terminal_cursor_commands_are_bounded_to_the_pty() {
        let mut text = ConsoleText::default();
        let kept = "kept\n".repeat(1999);
        text.feed(&format!("old\nold\n\x1b[1mfirst\x1b[0m\n{kept}\x1b[999999999A\x1b[999999999A\x1b[999999999Cx"));
        let (line, styles) = text.rows(2001).next().unwrap();
        assert_eq!(line, "first");
        assert_eq!(styles[0].0, 0..5);
        assert_eq!(text.lines.len(), 2000 - (TERMINAL_ROWS - 1));
        assert_eq!(text.partial.len(), TERMINAL_COLS);
        text.feed("\x1b[999999999B\rprompt");
        assert_eq!(text.partial, "prompt");
        assert_eq!((text.lines.len(), text.completed), (2000, 2002));
        text.feed("\rabc界d");
        text.set_cols(3);
        text.feed("\t\x1b[X");
        assert_eq!(text.partial, "abc界d");
        text.set_cols(8);
        text.feed("\x1b[5G");
        text.set_cols(3);
        text.feed("\x1b[X");
        assert_eq!(text.partial, "abc界d");
    }

    #[test]
    fn terminal_counts_complete_lines_across_redraws_and_buffer_rotation() {
        let mut text = ConsoleText::default();
        let lines = "line\n".repeat(2003);
        text.feed_chunks([lines.as_str(), "10%\r", "90%"]);
        assert_eq!((text.completed, text.lines.len(), text.partial.as_str()), (2003, 2000, "90%"));
        text.feed("\r\n");
        assert_eq!(text.completed, 2004);
    }

    #[test]
    fn backlog_scaffold_keeps_title_and_labels_after_the_cli_instructions() {
        let header = task_header(
            "<!-- Describe the work before changing code.\n     Format and examples: README.md -->\n---\ntitle: Check backlog\nlabels: [web]\n---\n",
        );
        assert_eq!(header.first().map(|f| f.1.as_str()), Some("Check backlog"));
        assert_eq!(header_labels(&header), ["web"]);
        assert!(task_header("Task body\n---\ntitle: a later divider\n---\n").is_empty());
    }

    #[test]
    fn decision_answers_name_the_question_the_user_saw() {
        let task = json!({"decisions":[{"question":"Which?", "question_key":"original"}]});
        let first = open_decision(&task).unwrap();
        let mut next = first.clone();
        next.question_key = "changed".into();
        let docs = TaskDocs { decision: "Earlier recommendation".into(), decision_key: "original".into(), ..Default::default() };
        assert_eq!(first.display_body(&docs), "Earlier recommendation");
        assert!(!next.display_body(&docs).contains("Earlier"));
        let old = OpenDecision { question: "Which?".into(), ..Default::default() };
        assert_eq!(bound_answer_command("task", "A", &old.binding(None)), task_answer_command("task", "A"));
        assert_ne!(first.binding(None), next.binding(None));
        let cmd = bound_answer_command("task", "A", &first.binding(None));
        assert!(cmd.ends_with(&["--question".to_string(), "1".into(), "--if-question=original".into()]));
        assert_eq!(bound_answer_command("task", "A", ""), task_answer_command("task", "A"));
    }

    #[test]
    fn decision_answers_keep_their_source() {
        for (source, label) in [
            ("host", "Your answer"),
            ("session", "Relayed by a session"),
            ("", "From decision.md · unconfirmed"),
            ("unknown", "From decision.md · unconfirmed"),
        ] {
            let task = json!({"decisions":[
                {"question":"First?", "answered":true, "answer":"One\nTwo", "answer_source":source},
                {"question":"Second?", "answered":false}]});
            let decision = open_decision(&task).unwrap();
            assert_eq!(decision.all[0].answer_label(), label);
            assert_eq!(decision.all[0].answer, "One\nTwo");
        }
    }

    #[test]
    fn a_task_carries_the_work_its_ended_session_left() {
        let data = json!({
            "tasks":[
                {"state":"in_progress","id":"one","path":"/p/api/.agent/tasks/10_in_progress/one"},
                {"state":"in_progress","id":"two","path":"/p/api/.agent/tasks/10_in_progress/two"},
                {"state":"in_progress","id":"free","path":"/p/api/.agent/tasks/10_in_progress/free"},
                {"state":"todo","id":"later","path":"/p/api/.agent/tasks/00_todo/later"}],
            "saved_work":[
                {"checkout":"aa","tasks":[{"id":"one"},{"id":"later"}]},
                {"checkout":"bb","reason":"kept overlapping edits.","tasks":[{"queue":"/p/api/.agent/tasks","id":"one","finished":true}]},
                {"checkout":"cc","tasks":[{"queue":"/p/web/.agent/tasks","id":"free","finished":true}]},
                {"checkout":"dd","approval":true,"tasks":[{"id":"two"}]}]
        });
        let (tasks, _) = tasks_from(&data);
        let saved = |id: &str| tasks.iter().find(|t| t.id == id).unwrap().more.saved.clone();
        let one = saved("one").unwrap();
        assert_eq!(one.checkout, "bb");
        assert!(one.says().ends_with("not in your project yet: kept overlapping edits."), "{}", one.says());
        assert!(saved("two").unwrap().says().contains("waits for your review"));
        // Another queue's task of the same name, and a task nobody holds.
        assert_eq!((saved("free"), saved("later")), (None, None));
        let landed = SavedWork { landed: true, reason: "a checklist item is open".into(), ..Default::default() };
        assert!(landed.says().ends_with("could not close the task: a checklist item is open."));
        let untried = SavedWork { landed: true, ..Default::default() };
        assert_eq!(untried.says(), "Its work is in your project. The task is still open.");
    }

    #[test]
    fn snapshot_uses_the_open_question_and_only_unmet_waits() {
        let data = json!({"tasks":[
            {"state":"done","id":"first","waits_on":"older"},
            {"state":"todo","id":"next","waits_on":"first","title":"Ship the next step"},
            {"state":"todo","id":"later","waits_on":"next"},
            {"state":"todo","id":"elsewhere","waits_on":"unknown"},
            {"state":"blocked","id":"ask","decisions":[
                {"question":"old","answered":true},{"question":"new","answered":false}]}
        ]});
        let (tasks, _) = tasks_from(&data);
        let task = |id: &str| tasks.iter().find(|t| t.id == id).unwrap();
        assert!(task("first").waits.is_none() && task("next").waits.is_none());
        // A waiting card names the task by its title, or by its id when the title is not known.
        assert_eq!(task("later").waits.as_deref(), Some("for Ship the next step"));
        assert_eq!(task("elsewhere").waits.as_deref(), Some("for unknown"));
        assert!(task("ask").needs_answer);
        let active = task("ask").more.decision.as_ref().unwrap();
        assert_eq!((active.question.as_str(), active.number, active.answered), ("new", Some(2), 1));
        assert!(!active.body.contains("old"));
        assert_eq!(active.label(), "Question 2 · 1 of 2 answered");
        // Every question is kept, with which are answered, and the first open one is current.
        assert_eq!(active.all.iter().map(|q| (q.number, q.answered)).collect::<Vec<_>>(), vec![(1, true), (2, false)]);
        assert_eq!(active.current(None).map(|q| q.number), Some(2));
        assert_eq!(active.current(Some(1)).map(|q| q.number), Some(2));
    }

    #[test]
    fn snapshot_reads_each_blocked_period_and_leaves_an_open_one_open() {
        let data = json!({"tasks":[
            {"state":"blocked","id":"asked-twice","updated_at":"2026-07-13T02:39:35Z","blocked_periods":[
                {"question":1,"since":"2026-12-10T08:00:00Z","until":"2026-12-10T09:30:00Z"},
                {"question":2,"since":"2026-12-11T14:00:00-06:00"}]},
            {"state":"blocked","id":"blocked-before-periods","updated_at":"2026-07-13T02:39:35Z"}
        ]});
        let (tasks, _) = tasks_from(&data);
        let task = |id: &str| tasks.iter().find(|t| t.id == id).unwrap();
        // A question waits since it was asked, not since the task's header was last written.
        assert_eq!(asked_since(task("asked-twice")), parse_time("2026-12-11T20:00:00Z"));
        assert_eq!(asked_since(task("blocked-before-periods")), parse_time("2026-07-13T02:39:35Z"));
        let periods: Vec<_> = task("asked-twice").more.blocked_periods.iter().map(|b| (b.since, b.until)).collect();
        assert_eq!(
            periods,
            [
                (parse_time("2026-12-10T08:00:00Z").unwrap(), parse_time("2026-12-10T09:30:00Z")),
                (parse_time("2026-12-11T20:00:00Z").unwrap(), None),
            ]
        );
        assert!(task("blocked-before-periods").more.blocked_periods.is_empty());
    }

    #[test]
    fn archive_search_keeps_older_cards_and_distinguishes_equal_folder_names() {
        let mut rows: Vec<Value> = (0..1001).map(|i| json!({"id":format!("2026-12-01-{i}"), "state":"done"})).collect();
        for queue in [".agent/tasks", "portal/.agent/tasks"] {
            rows.push(
                json!({"id":"2026-11-30-link", "state":"done", "queue_label":queue, "path":format!("{queue}/99_done/2026-11-30-link")}),
            );
        }
        rows.push(json!({"id":"waiting","state":"todo","waits_on":"2026-11-30-link"}));
        rows[1002]["executions"] = json!([{"Record":{"id":"run1"}}]);
        let status = json!({"tasks": rows, "runs":[{"id":"run1", "task":"2026-11-30-link"}]});
        let (mut tasks, _) = tasks_from(&status);
        let mut runs = running_from(&status);
        qualify_cards(&mut tasks, &mut [], &status, &mut runs);
        assert_eq!(runs[0].task, "portal/.agent/tasks/2026-11-30-link");
        let project = Project { tasks: tasks.into(), ..Default::default() };
        assert_eq!(project.tasks.len(), 1004);
        assert!(project.find_task("waiting").unwrap().waits.is_some());
        let task = project.find_task("portal/.agent/tasks/2026-11-30-link").unwrap();
        assert_eq!(task.date(), "2026-11-30");
        assert_eq!(task.path, "portal/.agent/tasks/99_done/2026-11-30-link");
        assert_eq!(task_command("edit", &task.id), ["coop", "tasks", "edit", "2026-11-30-link", "--tasks", "portal/.agent/tasks"]);
        assert_eq!(task_command("edit", "simple"), ["coop", "tasks", "edit", "simple"]);
        assert_eq!(
            task_answer_command(&task.id, "--keep both"),
            ["coop", "tasks", "unblock", "2026-11-30-link", "--tasks", "portal/.agent/tasks", " --keep both"]
        );
    }

    #[test]
    fn deleting_an_idea_keeps_the_queue_even_when_its_key_is_unique() {
        let project = Project { name: "demo".into(), path: "/demo".into(), ..Default::default() };
        let (tasks, _) = tasks_from(&json!({"tasks":[{"id":"a", "state":"todo", "queue_label":"web", "path":"/demo/web/xx_backlog/a"}]}));
        let mut card = tasks[0].clone();
        card.more.backlog = true;
        assert!(BacklogIdea::from_card(&project, &card).remove_command().is_none());
        let digest = "f".repeat(64);
        card.more.idea_digest = Some(digest.clone().into());
        let idea = BacklogIdea::from_card(&project, &card);
        let expected = ["coop", "backlog", "rm", "a", "--tasks", "web", "--if-unchanged", &digest, "--yes"];
        assert_eq!(idea.remove_command().unwrap(), expected);
        assert!(idea.matches(&project, &card));
        card.more.backlog = false;
        assert!(!idea.matches(&project, &card));
        card.more.backlog = true;
        card.id = "web/a".into();
        assert!(!idea.matches(&project, &card));
        assert_eq!(BacklogIdea::from_card(&project, &card).remove_command().unwrap(), expected);
        card.more.queue = "api".into();
        assert!(BacklogIdea::from_card(&project, &card).remove_command().is_none());
        card.id = "a".into();
        assert!(BacklogIdea::from_card(&project, &card).remove_command().is_none());
    }

    #[test]
    fn picked_tasks_resolve_together_without_aliasing_a_backlog_idea() {
        let status = json!({"tasks":[
            {"id":"a","state":"todo","queue_label":"api"},
            {"id":"b","state":"todo","queue_label":"web"},
            {"id":"c","state":"todo","queue_label":"web"},
            {"id":"c","state":"todo","queue_label":"api"}
        ]});
        let (mut tasks, _) = tasks_from(&status);
        let mut ideas = vec![tasks[0].clone()];
        ideas[0].more.queue = "web".into();
        ideas[0].more.backlog = true;
        qualify_cards(&mut tasks, &mut ideas, &status, &mut []);
        let project = Project { name: "demo".into(), tasks: tasks.into(), backlog: ideas.into(), ..Default::default() };
        assert!(project.find_task("web/a").unwrap().more.backlog);
        let pick = |key: &str| ("demo".to_string(), key.to_string());
        assert_eq!(
            project.pick_flags(&[pick("api/a"), pick("b")]).unwrap(),
            ["--task", "a", "--task", "b", "--tasks", "api", "--tasks", "web"]
        );
        assert!(project.pick_flags(&[pick("api/c"), pick("b")]).is_err());
        assert!(project.pick_flags(&[pick("api/c"), pick("web/c")]).is_err());
    }

    #[test]
    fn fork_approval_matches_the_checkout_path_only() {
        let rows = [json!({"name":"topic","path":"/a/topic","status":{}}), json!({"name":"topic","path":"/b/topic","status":{}})];
        let approvals = json!({"/b/topic":{"reason":"New rule","refused":true}});
        let forks = forks_from(&rows, &approvals);
        assert!(forks[0].approval.is_none());
        let ask = forks[1].approval.as_ref().unwrap();
        assert!(ask.refused && ask.reason == "New rule");
        assert!(forks_from(&rows, &Value::Null).iter().all(|f| f.approval.is_none()));
    }

    #[test]
    fn fork_status_separates_review_progress_activity_and_merge_readiness() {
        let forks = forks_from(&[
            json!({"name":"waiting","status":{"state":"launch-wait","detached_running":true,"launch_wait":["Database busy"],
                "tasks":{"done":3},"phases":{"ready":1,"reviewing":2,"blocked":1,"in_progress":1},"requested_changes":{"state":"working"}}}),
                json!({"name":"session","status":{"state":"active","active_sandboxes":1}}),
                json!({"name":"conflict","status":{"state":"conflict","candidate":true}}),
                json!({"name":"ready","status":{"state":"ready","candidate":true,"tasks":{"done":3}}}),
                json!({"name":"broken","status":{"state":"idle","start_error":"not configured"}}),
                json!({"name":"waiting-for-work","status":{"state":"idle","task_generation":"current"}}),
            ],
            &Value::Null,
        );
        let f = &forks[0];
        assert_eq!(f.progress(), (1, 5));
        assert!(f.detached && f.running && f.request_label().is_some());
        assert_eq!((f.standing(), f.launch_wait.as_str()), ("Waiting for services", "Database busy"));
        assert!(forks[1].running && !forks[1].detached);
        assert!(!forks[2].ready() && forks[2].standing() == "Merge conflict");
        assert!(forks[2].merge_hold().is_some() && forks[3].merge_hold().is_none());
        assert!(!forks[0].needs_review() && forks[2].needs_review());
        assert!(forks[3].ready() && forks[3].progress() == (3, 3));
        assert_eq!(forks[4].standing(), "Failed");
        assert!(forks[4].task_generation.is_empty());
        assert_eq!(forks[5].task_generation, "current");
        assert!(forks[4].needs_review());
    }

    #[test]
    fn a_fork_changed_after_review_is_reviewed_again_only_where_coop_says_its_loop_does() {
        let line = "Changed: new commits since its review; review them: coop fork a --loop";
        let forks = forks_from(
            &[
                json!({"name":"a","status":{"state":"changed","candidate":true,"drift":"ahead","drift_line":line}}),
                json!({"name":"b","status":{"state":"changed","candidate":true,"drift":"rebased","drift_line":"…"}}),
                json!({"name":"c","status":{"state":"changed","candidate":true,"drift":"skipped","drift_line":"coop fork merge c says how"}}),
                json!({"name":"d","status":{"state":"changed","candidate":true,"drift":"changed","isolated":true,"drift_line":"…"}}),
                json!({"name":"e","status":{"state":"changed","candidate":true,"drift":"ahead","detached_running":true}}),
                json!({"name":"f","status":{"state":"ready","candidate":true}}),
            ],
            &Value::Null,
        );
        assert_eq!((forks[0].drift.as_str(), forks[0].drift_line.as_str()), ("ahead", line));
        let again: Vec<bool> = forks.iter().map(|f| f.reviews_again()).collect();
        assert_eq!(again, [true, true, false, false, false, false]);
        assert!(forks[0].merge_hold().is_some_and(|why| why.contains("Review the changes again")));
        assert!(forks[2].merge_hold().is_some_and(|why| why.contains("next step")));
    }

    #[test]
    fn one_failed_listing_does_not_hide_another_providers_new_login() {
        let prior = json!({"agents":[{"agent":"claude","accounts":[{"account":"saved","sign_in":"ok"}]},
            {"agent":"codex","accounts":[{"account":"work","sign_in":"ok","refreshed_at":"old"}]}]})
        .to_string();
        let fresh = json!({"agents":[{"agent":"claude","listing_error":"offline"},
            {"agent":"codex","accounts":[{"account":"work","sign_in":"ok","refreshed_at":"new"}]}]});
        let mut usage = parse_credentials(&prior);
        usage[1].accounts[0].ok = false;
        usage[1].accounts[0].facts.push(("Status".into(), "Expired".into()));
        assert!(!merge_accounts(&parse_credentials(&prior), usage.clone())[1].accounts[0].ok);
        let (saved, partial) = refresh_credentials(&prior, fresh, &mut usage);
        assert!(usage[1].accounts[0].facts.is_empty());
        let accounts = merge_accounts(&parse_credentials(&saved), usage);
        assert!(partial && accounts[1].accounts[0].ok);
        assert_eq!(accounts[0].accounts[0].name, "saved");
    }

    #[test]
    fn an_account_keeps_its_refresh_time_so_its_words_age() {
        let creds = parse_credentials(
            &json!({"agents":[{"agent":"codex","accounts":[
                {"account":"a","sign_in":"ok","refreshed_at":"2026-12-18T10:00:00Z"},
                {"account":"b","sign_in":"ok","source":"environment","refreshed_at":"2026-12-18T10:00:00Z"}
            ]}]})
            .to_string(),
        );
        let at = parse_time("2026-12-18T10:00:00Z").unwrap();
        let a = &creds[0].accounts[0];
        assert_eq!((a.refreshed, a.status.as_str()), (Some(at), ""));
        assert_eq!(fmt_ago_from(at, at + Duration::from_secs(300)), "5m ago");
        assert_eq!(fmt_ago_from(at, at + Duration::from_secs(3 * 3600)), "3h ago");
        let b = &creds[0].accounts[1];
        assert_eq!((b.refreshed, b.status.as_str()), (None, "environment file"));
        // A credential its provider refused says so, never when it was refreshed.
        let mut usage = creds.clone();
        usage[0].accounts[0].ok = false;
        let merged = merge_accounts(&creds, usage);
        assert_eq!((merged[0].accounts[0].refreshed, merged[0].accounts[0].status.as_str()), (None, SIGNED_OUT));
    }

    #[test]
    fn only_current_accounts_contribute_to_quota_but_shared_history_keeps_its_cost() {
        let creds = parse_credentials(
            &json!({"agents":[{"agent":"codex","accounts":[
                {"account":"a","sign_in":"ok"},{"account":"b","sign_in":"sign_in_again"},{"account":"c","sign_in":"ok"}
            ]}]})
            .to_string(),
        );
        let (usage, total, why) = parse_usage(
            &json!({"accounts":[
                {"agent":"codex","account":"a","limits":[{"used_percent":32},{"used_percent":78}]},
                {"agent":"codex","account":"b","limits":[{"used_percent":10}]},
                {"agent":"codex","account":"gone","spend_30_days":{"available":true,"usd":1.25}},
                {"agent":"codex","shared":true,"spend_30_days":{"available":true,"partial":true,"usd":2.75}}
            ]})
            .to_string(),
        );
        let world = World { providers: merge_accounts(&creds, usage), ..Default::default() };
        let quota = world.quota();
        assert_eq!((quota.known, quota.unknown, quota.signed_out, quota.average_used()), (1, 1, 1, Some(78.)));
        assert_eq!(total.as_deref(), Some("$4.00/30d"));
        assert_eq!(why, "2 accounts have no history");
        assert_eq!(world.providers[0].subtotal, total);
    }

    #[test]
    fn truncated_details_do_not_replace_totals_or_invent_missing_bytes() {
        let runs = running_from(&json!({"runs":[{"waiting_for_services":true,"stage":"Work","tokens_in":17}]}));
        assert_eq!(runs[0].stage, "Waiting for services");
        assert_eq!(runs[0].tokens, Some(17));
        let record = parse_record(
            &json!({"observed":{
                "run_id":"net-1","counters":{"connections":"18","received_bytes":"345","sent_bytes":null},
                "loss":{"detail_truncated":true},"coverage":{"connections":{"status":"lower-bound"}}
            }}),
            "app",
        )
        .unwrap();
        assert!(record.totals.incomplete);
        assert_eq!(record.totals.connections_label(), "18");
        // The shape of run f982422e: the counter says 0 above the rows, one of them unexpected.
        let rows = parse_record(
            &json!({"observed":{
                "run_id":"net-2","counters":{"connections":0,"denied_packets":38},
                "connections":[
                    {"peer":"1.2.3.4:443","name":"a.example","transport":"tcp"},
                    {"peer":"192.168.216.16:5432","reason":"unexpected_agent_connection","transport":"tcp"},
                    {"peer":"127.0.0.11:53","transport":"udp"}
                ]
            }}),
            "app",
        )
        .unwrap();
        assert_eq!(rows.totals.connections_label(), "2");
        let line = rows.traffic();
        assert!(line.starts_with("2 connections (1 not attributed)"), "{line}");
        assert!(line.ends_with("38 packets dropped"), "{line}");
        assert_eq!(record.totals.bytes_label(), "—");
    }

    /// A throwaway repository and a way to run git in it as a fixed person.
    fn scratch_repo(name: &str) -> (PathBuf, impl Fn(&[&str]) -> String) {
        let dir = std::env::temp_dir().join(format!("coop-gui-{name}-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let at = dir.clone();
        let git = move |args: &[&str]| {
            let out = Command::new(find("git"))
                .args(["-c", "user.name=Pat Doe", "-c", "user.email=pat@example.invalid", "-c", "commit.gpgsign=false"])
                .args(["-c", "tag.gpgsign=false", "-c", "init.defaultBranch=main"])
                .args(args)
                .current_dir(&at)
                .env("PATH", child_path())
                .stdin(Stdio::null())
                .output()
                .unwrap();
            assert!(out.status.success(), "git {args:?}: {}", String::from_utf8_lossy(&out.stderr));
            String::from_utf8_lossy(&out.stdout).trim().to_string()
        };
        git(&["init", "-q"]);
        (dir, git)
    }

    #[test]
    fn worktree_checks_follow_the_tracked_tip_across_local_commits_and_upstream_changes() {
        let (dir, git) = scratch_repo("worktree-checks");
        let path = dir.to_str().unwrap();
        git(&["commit", "--allow-empty", "-m", "Published"]);
        assert_eq!(worktree_upstream(path), None);
        let published = git(&["rev-parse", "HEAD"]);
        git(&["remote", "add", "origin", "https://github.com/example/repo.git"]);
        git(&["update-ref", "refs/remotes/origin/test/branch", &published]);
        git(&["branch", "--set-upstream-to=origin/test/branch"]);
        git(&["commit", "--allow-empty", "-m", "Only local"]);
        let mut p = Project {
            branch: Some(Branch { name: "main".into(), upstream: "origin/test/branch".into(), ..Default::default() }),
            worktree: Some(Worktree { upstream: worktree_upstream(path), ..Default::default() }),
            ..Default::default()
        };
        assert_eq!(p.worktree_tip(), Some(published.as_str()));
        git(&["update-ref", "refs/remotes/origin/test/branch", "HEAD"]);
        p.worktree.as_mut().unwrap().upstream = worktree_upstream(path);
        let new_tip = git(&["rev-parse", "HEAD"]);
        assert_eq!(p.worktree_tip(), Some(new_tip.as_str()));
        p.branch.as_mut().unwrap().upstream = "other/test/branch".into();
        assert_eq!(p.worktree_tip(), None);
        p.worktree.as_mut().unwrap().upstream = Some(("other/test/branch".into(), published));
        assert_eq!(p.worktree_tip(), None);
        std::fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn a_worktree_counts_what_local_main_lacks_and_names_the_ref_it_was_compared_with() {
        let (dir, git) = scratch_repo("worktree-base");
        let tree = dir.join("tree");
        let path = tree.to_str().unwrap();
        let write = |name: &str| {
            std::fs::write(tree.join(name), name).unwrap();
            git(&["-C", "tree", "add", name]);
            git(&["-C", "tree", "commit", "-q", "-m", name]);
            git(&["-C", "tree", "rev-parse", "HEAD"])
        };
        // (the ref the label names, the subjects of the commits it lacks)
        let state = || {
            let w = worktree_state(path).unwrap();
            assert!(!w.unknown);
            (w.compared(), w.missing.into_iter().map(|c| c.subject).collect::<Vec<_>>())
        };
        git(&["commit", "-q", "--allow-empty", "-m", "Published"]);
        git(&["update-ref", "refs/remotes/origin/main", "HEAD"]);
        git(&["symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main"]);
        git(&["commit", "-q", "--allow-empty", "-m", "On main, not pushed"]);
        git(&["worktree", "add", "-q", "--detach", "tree"]);
        let main = std::fs::canonicalize(&dir).unwrap();
        assert_eq!(Path::new(&worktree_of(path)), main);
        std::fs::write(tree.join(".git"), "gitdir: ../.git/worktrees/tree\n").unwrap();
        assert_eq!(Path::new(&worktree_of(path)), main);
        // The unpushed commits of main below the worktree are not the worktree's own.
        assert_eq!(state(), ("main".into(), vec![]));
        // One commit landed on main as itself, one as a cherry-pick with another sha.
        let first = write("first");
        git(&["merge", "-q", "--ff-only", &first]);
        let second = write("second");
        git(&["commit", "-q", "--allow-empty", "-m", "Between"]);
        git(&["cherry-pick", &second]);
        assert_eq!(state(), ("main".into(), vec![]));
        write("third");
        assert_eq!(state(), ("main".into(), vec!["third".into()]));
        // origin/HEAD is unset in a repository that was not cloned: main is still the base.
        git(&["symbolic-ref", "--delete", "refs/remotes/origin/HEAD"]);
        assert_eq!(state(), ("main".into(), vec!["third".into()]));

        // The work was merged on the remote and fetched, and main was not pulled: origin's main
        // has all that main has and more.
        let third = git(&["-C", "tree", "rev-parse", "HEAD"]);
        git(&["checkout", "-q", "--detach"]);
        git(&["cherry-pick", &third]);
        git(&["update-ref", "refs/remotes/origin/main", "HEAD"]);
        write("fourth");
        assert_eq!(state(), ("origin/main".into(), vec!["fourth".into()]));

        // No local main at all, with and without origin/HEAD.
        git(&["branch", "-q", "-D", "main"]);
        assert_eq!(state(), ("origin/main".into(), vec!["fourth".into()]));
        git(&["symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main"]);
        assert_eq!(state(), ("origin/main".into(), vec!["fourth".into()]));
        // A pull request still targets the branch by its own name.
        assert_eq!(worktree_state(path).unwrap().base, "main");

        // Nothing to compare with is not "all merged", and a plain checkout is no worktree.
        git(&["symbolic-ref", "--delete", "refs/remotes/origin/HEAD"]);
        git(&["update-ref", "-d", "refs/remotes/origin/main"]);
        assert!(worktree_state(path).unwrap().unknown);
        assert!(worktree_state(dir.to_str().unwrap()).is_none());
        std::fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn worktree_rows_exclude_equivalent_patches_and_read_real_metadata() {
        let (dir, git) = scratch_repo("worktree-rows");
        let path = dir.to_str().unwrap();
        git(&["commit", "--allow-empty", "-m", "Base"]);
        let base = git(&["rev-parse", "HEAD"]);
        std::fs::write(dir.join("shared"), "same patch").unwrap();
        git(&["add", "shared"]);
        git(&["commit", "-m", "Landed on main"]);
        let main = git(&["rev-parse", "HEAD"]);
        git(&["checkout", "--detach", &base]);
        git(&["cherry-pick", &main]);
        git(&["commit", "--amend", "-m", "Same patch with a new ID"]);
        assert!(worktree_changes(path, &main).unwrap().is_empty());
        git(&["commit", "--allow-empty", "-m", "Local", "-m", "gpgsig fake"]);
        git(&["commit", "--allow-empty", "-m", "Latest"]);
        let rows = worktree_changes(path, &main).unwrap();
        assert_eq!(rows.len(), 2);
        assert_eq!(rows[0].subject, "Latest");
        assert_eq!(rows[0].sha, git(&["rev-parse", "HEAD"]));
        assert_eq!(rows[0].at.duration_since(SystemTime::UNIX_EPOCH).unwrap().as_secs().to_string(), git(&["log", "-1", "--format=%ct"]));
        assert_eq!(rows[1].subject, "Local");
        assert!(!rows[1].signed);
        assert!(worktree_changes(path, "unknown").is_none());
        let raw = format!("commit {main}\ncommitter Pat <pat@example.org> 12 +0000\ngpgsig signature\n more\n\n    Signed");
        assert!(worktree_commit(&raw).unwrap().signed);
        assert!(worktree_commit("commit bad").is_none());
        std::fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn a_commit_is_read_with_its_files_author_and_co_authors() {
        let (dir, git) = scratch_repo("commits");
        let lines: String = (1..=20).map(|n| format!("{n}\n")).collect();
        std::fs::create_dir_all(dir.join("src")).unwrap();
        std::fs::write(dir.join("src/a.txt"), &lines).unwrap();
        std::fs::write(dir.join("logo.bin"), b"\x00\x01one").unwrap();
        git(&["add", "-A"]);
        let both = "Coop-Task: t1\nCo-Authored-By: Claude Fable 5.2 <noreply@anthropic.com>\nCo-authored-by: Codex <codex@example.invalid>";
        git(&["commit", "-q", "-m", "Add a and the logo", "-m", both]);
        git(&["mv", "src/a.txt", "src/c.txt"]);
        std::fs::write(dir.join("src/c.txt"), format!("{lines}21\n")).unwrap();
        std::fs::write(dir.join("logo.bin"), b"\x00\x02two").unwrap();
        git(&["commit", "-q", "-am", "Rename a", "-m", "Coop-Task: t2\nCoop-Task: t3"]);
        git(&["commit", "-q", "--allow-empty", "-m", "Not a task"]);
        let head = git(&["rev-parse", "HEAD"]);
        let path = dir.to_string_lossy().into_owned();
        let commits = load_commits(&path, &head).unwrap();
        assert_eq!(commits.iter().map(|c| c.task.as_str()).collect::<Vec<_>>(), ["t2", "t1"]);
        // A commit with two trailers is listed under the first and closes the second too.
        assert_eq!((commits[0].also.as_slice(), commits[1].also.len()), (&["t3".to_string()][..], 0));
        let (renamed, first) = (&commits[0], &commits[1]);
        assert_eq!((renamed.author.as_str(), renamed.coauthors.len()), ("Pat Doe", 0));
        assert_eq!(renamed.top.iter().find(|f| f.counts.is_some()).map(|f| f.path.as_str()), Some("src/c.txt"));
        assert_eq!((renamed.files, renamed.added, renamed.removed), (2, 1, 0));
        assert_eq!(first.coauthors, ["Claude Fable 5.2", "Codex"]);
        assert_eq!(first.top.iter().find(|f| f.path == "logo.bin").map(|f| f.counts), Some(None));
        assert_eq!(first.top.iter().find(|f| f.path == "src/a.txt").map(|f| f.counts), Some(Some((20, 0))));
        assert!(first.authored <= SystemTime::now() && first.authored > SystemTime::now() - Duration::from_secs(600));
        assert_eq!(renamed_to("src/{a.txt => c.txt}"), "src/c.txt");
        assert_eq!(renamed_to("src/{old => }/x.rs"), "src/x.rs");
        assert_eq!(renamed_to("a.txt => b.txt"), "b.txt");
        assert_eq!(renamed_to(r#""caf\303\251.txt""#), "café.txt");
        assert_eq!(renamed_to(r#""src/{a\tb => caf\303\251}/x""#), "src/café/x");
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// A clean merge counts and shows what it brought onto its first parent, and the commits it
    /// brought still list on their own.
    #[test]
    fn a_clean_merge_reads_the_lines_it_brought_onto_its_first_parent() {
        let (dir, git) = scratch_repo("merge");
        git(&["commit", "-q", "--allow-empty", "-m", "Start"]);
        git(&["checkout", "-q", "-b", "feature"]);
        std::fs::write(dir.join("b.txt"), "one\ntwo\nthree\n").unwrap();
        git(&["add", "b.txt"]);
        git(&["commit", "-q", "-m", "Add b"]);
        git(&["checkout", "-q", "main"]);
        std::fs::write(dir.join("c.txt"), "main\n").unwrap();
        git(&["add", "c.txt"]);
        git(&["commit", "-q", "-m", "Add c"]);
        git(&["merge", "-q", "--no-ff", "--no-edit", "-m", "Merge feature", "feature"]);
        let head = git(&["rev-parse", "HEAD"]);
        // Programs the repository names for its diffs do not run when the app reads it.
        let marker = dir.join("ran");
        let program = dir.join("program.sh");
        std::fs::write(&program, format!("#!/bin/sh\ntouch '{}'\necho 'from the program'\n", marker.display())).unwrap();
        Command::new("chmod").args(["755"]).arg(&program).status().unwrap();
        std::fs::write(dir.join(".git/info/attributes"), "*.txt diff=evil\n").unwrap();
        git(&["config", "diff.evil.textconv", &program.to_string_lossy()]);
        git(&["config", "diff.external", &program.to_string_lossy()]);
        let path = dir.to_string_lossy().into_owned();
        let log = load_log(&path, &head, 0, 10, &mut Changed::new()).unwrap();
        // The walk still reaches the branch's commit through the merge's second parent.
        assert_eq!((log.len(), log[0].subject.as_str()), (4, "Merge feature"));
        assert!(log.iter().any(|c| c.subject == "Add b"));
        assert_eq!((log[0].files, log[0].added, log[0].removed), (1, 3, 0));
        let (body, diff) = commit_show(&path, &head);
        assert!(diff.contains("+++ b/b.txt") && diff.contains("+three"), "{diff}");
        assert!(!diff.contains("c.txt"), "{diff}");
        assert!(!marker.exists() && !diff.contains("from the program"), "a repository's diff program ran");
        assert_eq!(body, "");
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// An opened commit reads its body, less the trailers the page shows, and the project its
    /// pull requests are on.
    #[test]
    fn an_opened_commit_reads_its_body_and_its_github_repository() {
        let (dir, git) = scratch_repo("body");
        std::fs::write(dir.join("a.txt"), "one\n").unwrap();
        git(&["add", "a.txt"]);
        let trailers = "Coop-Task: t1\nSigned-off-by: Pat Doe <pat@example.invalid>\nCo-Authored-By: Codex <codex@example.invalid>";
        git(&["commit", "-q", "-m", "Roll worker A (#1865)", "-m", "Why it rolls.\n\nSecond paragraph.", "-m", trailers]);
        let path = dir.to_string_lossy().into_owned();
        let refs = history_refs(&path).unwrap();
        assert_eq!(refs.lines().next().unwrap(), git(&["rev-parse", "HEAD"]));
        assert_eq!(refs.lines().last(), Some("refs/heads/main"));
        let (body, diff) = commit_show(&path, "HEAD");
        assert_eq!(body, "Why it rolls.\n\nSecond paragraph.\n\nSigned-off-by: Pat Doe <pat@example.invalid>");
        assert!(diff.trim_start().starts_with("diff --git a/a.txt"), "{diff:?}");
        assert_eq!(crate::model::parse_diff(&diff, 100).added, 1);
        assert_eq!(github_of(&path), "");
        git(&["remote", "add", "origin", "git@github.com:theblitzapp/blitz-infra.git"]);
        assert_eq!(github_of(&path), "theblitzapp/blitz-infra");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn a_commit_is_in_its_earliest_tag_else_pushed_or_not() {
        let (dir, git) = scratch_repo("shipped");
        let mut shas = Vec::new();
        for n in 1..=4 {
            git(&["commit", "-q", "--allow-empty", "-m", &format!("Change {n}")]);
            shas.push(git(&["rev-parse", "HEAD"]));
        }
        shas.reverse();
        let path = dir.to_string_lossy().into_owned();
        let states = |head: &str| release_states(&path, head, &shas);
        let head = shas[0].clone();
        // No upstream and no tag: nothing to say.
        assert!(states(&head).is_empty());
        // Change 1 is in v1.0.0 and in the later v2.0.0; change 2 only in the annotated v2.0.0.
        // A tag that names a part and no release ("runner-v0.1.0") is never a commit's release.
        git(&["tag", "v1.0.0", &shas[3]]);
        git(&["tag", "runner-v0.1.0", &shas[3]]);
        git(&["tag", "-a", "v2.0.0", "-m", "Two", &shas[2]]);
        git(&["tag", "nightly", &shas[0]]);
        let s = states(&head);
        assert_eq!((s.get(&shas[3]), s.get(&shas[2])), (Some(&Release::In("v1.0.0".into())), Some(&Release::In("v2.0.0".into()))));
        assert_eq!((s.get(&shas[1]), s.get(&shas[0])), (None, None));
        // The branch's upstream holds change 3, and change 4 is only here.
        git(&["branch", "base", &shas[1]]);
        git(&["branch", "--set-upstream-to=base"]);
        let s = states(&head);
        assert_eq!((s.get(&shas[1]), s.get(&shas[0])), (Some(&Release::Pushed), Some(&Release::NotPushed)));
        assert_eq!(s.get(&shas[3]), Some(&Release::In("v1.0.0".into())));
        // A branch that follows nothing has pushed what a remote branch holds.
        git(&["branch", "--unset-upstream"]);
        git(&["update-ref", "refs/remotes/origin/main", &shas[1]]);
        let s = states(&head);
        assert_eq!((s.get(&shas[1]), s.get(&shas[0])), (Some(&Release::Pushed), Some(&Release::NotPushed)));
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// Update from the remote moves a branch to its remote, and a branch whose remote branch was
    /// deleted says so.
    #[test]
    fn a_pull_rebases_onto_the_remote_and_names_a_deleted_remote_branch() {
        let (dir, git) = scratch_repo("pull");
        crate::git::tests::person_over_ssh("pull", "");
        git(&["init", "-q", "--bare", "origin.git"]);
        git(&["clone", "-q", "origin.git", "work"]);
        git(&["clone", "-q", "origin.git", "other"]);
        git(&["-C", "work", "commit", "-q", "--allow-empty", "-m", "First"]);
        git(&["-C", "work", "push", "-q", "-u", "origin", "HEAD:main"]);
        git(&["-C", "other", "pull", "-q", "origin", "main"]);
        git(&["-C", "other", "commit", "-q", "--allow-empty", "-m", "Second"]);
        git(&["-C", "other", "push", "-q", "origin", "HEAD:main"]);
        let work = dir.join("work").to_string_lossy().into_owned();
        assert_eq!(pull_rebase(&work), Ok(None));
        assert_eq!(git(&["-C", "work", "log", "-1", "--format=%s"]), "Second");

        git(&["-C", "work", "checkout", "-q", "-b", "deploy/x"]);
        git(&["-C", "work", "push", "-q", "-u", "origin", "deploy/x"]);
        git(&["-C", "other", "push", "-q", "origin", "--delete", "deploy/x"]);
        let (why, all) = pull_rebase(&work).unwrap_err();
        assert_eq!(why, "the remote no longer has deploy/x");
        assert!(all.contains("no such ref was fetched"), "{all}");
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// The app's own fetch reaches only remote addresses a pressed fetch has reached: after the
    /// address changes, as an agent could change it, nothing is fetched until the next press.
    #[test]
    fn remembered_addresses_survive_writers_at_once() {
        let names: Vec<String> = (0..24).map(|i| format!("/remembered-at-once-{}-{i}", std::process::id())).collect();
        let writers: Vec<_> = names
            .iter()
            .cloned()
            .map(|dir| {
                std::thread::spawn(move || {
                    for round in 0..8 {
                        remember_remotes(&dir, Some(format!("digest-{round}")));
                        assert!(fetched_remotes().contains_key(&dir), "an entry was lost or the file was read half written");
                    }
                })
            })
            .collect();
        for w in writers {
            w.join().unwrap();
        }
        let known = fetched_remotes();
        for dir in &names {
            assert_eq!(known.get(dir).map(String::as_str), Some("digest-7"), "{dir}");
        }
    }

    #[test]
    fn an_unasked_fetch_waits_for_a_press_at_a_new_address() {
        let (dir, git) = scratch_repo("unasked");
        crate::git::tests::person_over_ssh("unasked", "");
        git(&["init", "-q", "--bare", "origin.git"]);
        git(&["init", "-q", "--bare", "moved.git"]);
        git(&["clone", "-q", "origin.git", "work"]);
        git(&["clone", "-q", "origin.git", "other"]);
        let (w, o) = (dir.join("work"), dir.join("other"));
        let push = |file: &str, to: &str| {
            std::fs::write(o.join(file), "x\n").unwrap();
            git(&["-C", "other", "add", "."]);
            git(&["-C", "other", "commit", "-q", "-m", file]);
            git(&["-C", "other", "push", "-q", to, "HEAD:main"]);
        };
        push("one.txt", "origin");
        let work = w.to_string_lossy().into_owned();
        let seen = || git(&["-C", "work", "for-each-ref", "--format=%(objectname)", "refs/remotes/origin/main"]);
        fetch_unasked(&work, "work");
        assert_eq!(seen(), "", "fetched before any press");
        fetch_or_pull(&work, "work", false).unwrap();
        let first = seen();
        assert!(!first.is_empty());
        push("two.txt", "origin");
        fetch_unasked(&work, "work");
        assert_ne!(seen(), first, "the address a press reached was not fetched");
        // The address changes: nothing is fetched from it until a press.
        let moved = dir.join("moved.git").to_string_lossy().into_owned();
        push("three.txt", &moved);
        git(&["-C", "work", "remote", "set-url", "origin", &moved]);
        let before = seen();
        fetch_unasked(&work, "work");
        assert_eq!(seen(), before, "a new address was fetched without a press");
        fetch_or_pull(&work, "work", false).unwrap();
        assert_ne!(seen(), before);
    }

    /// `rebase.backend=apply` keeps the changes it set aside in another folder.
    #[test]
    fn an_undone_update_stages_again_with_the_apply_backend() {
        let (dir, git) = scratch_repo("applystash");
        crate::git::tests::person_over_ssh("applystash", "[rebase]\n\tbackend = apply\n");
        git(&["init", "-q", "--bare", "origin.git"]);
        git(&["clone", "-q", "origin.git", "work"]);
        git(&["clone", "-q", "origin.git", "other"]);
        let (w, o) = (dir.join("work"), dir.join("other"));
        std::fs::write(w.join("a.txt"), "one\n").unwrap();
        std::fs::write(w.join("b.txt"), "one\n").unwrap();
        git(&["-C", "work", "add", "."]);
        git(&["-C", "work", "commit", "-q", "-m", "First"]);
        git(&["-C", "work", "push", "-q", "-u", "origin", "HEAD:main"]);
        git(&["-C", "other", "pull", "-q", "origin", "main"]);
        std::fs::write(o.join("a.txt"), "theirs\n").unwrap();
        git(&["-C", "other", "commit", "-q", "-am", "Second"]);
        git(&["-C", "other", "push", "-q", "origin", "HEAD:main"]);
        std::fs::write(w.join("a.txt"), "ours\n").unwrap();
        git(&["-C", "work", "commit", "-q", "-am", "Ours"]);
        std::fs::write(w.join("b.txt"), "staged\n").unwrap();
        git(&["-C", "work", "add", "b.txt"]);
        std::fs::write(w.join("b.txt"), "edited\n").unwrap();
        let (_, all) = pull_rebase(&w.to_string_lossy()).unwrap_err();
        assert!(all.contains(REBASE_UNDONE) && !all.contains("may be unstaged"), "{all}");
        assert_eq!(git(&["-C", "work", "status", "--porcelain"]), "MM b.txt");
        assert_eq!(git(&["-C", "work", "show", ":b.txt"]), "staged");
        assert_eq!(std::fs::read_to_string(w.join("b.txt")).unwrap(), "edited\n");
        assert!(!w.join(".git/index.lock").exists());
    }

    /// Update from the remote keeps uncommitted changes in every case: after a rebase, after a
    /// rebase that stopped and was undone, when they no longer apply, and when git refuses to start.
    #[test]
    fn a_pull_keeps_uncommitted_changes() {
        let (dir, git) = scratch_repo("autostash");
        crate::git::tests::person_over_ssh("autostash", "");
        git(&["init", "-q", "--bare", "origin.git"]);
        git(&["clone", "-q", "origin.git", "work"]);
        git(&["clone", "-q", "origin.git", "other"]);
        let (w, o) = (dir.join("work"), dir.join("other"));
        std::fs::write(w.join("a.txt"), "one\n").unwrap();
        std::fs::write(w.join("b.txt"), "one\n").unwrap();
        git(&["-C", "work", "add", "."]);
        git(&["-C", "work", "commit", "-q", "-m", "First"]);
        git(&["-C", "work", "push", "-q", "-u", "origin", "HEAD:main"]);
        git(&["-C", "other", "pull", "-q", "origin", "main"]);
        let work = w.to_string_lossy().into_owned();
        let theirs = |file: &str, text: &str, subject: &str| {
            std::fs::write(o.join(file), text).unwrap();
            git(&["-C", "other", "add", "."]);
            git(&["-C", "other", "commit", "-q", "-m", subject]);
            git(&["-C", "other", "push", "-q", "origin", "HEAD:main"]);
        };
        let left = || !w.join(".git/rebase-merge").exists() && !w.join(".git/rebase-apply").exists() && !w.join(".git/MERGE_AUTOSTASH").exists();

        // A: the remote and a local commit change one file, an uncommitted edit is in another.
        theirs("a.txt", "two\n", "Second");
        std::fs::write(w.join("c.txt"), "mine\n").unwrap();
        git(&["-C", "work", "add", "c.txt"]);
        git(&["-C", "work", "commit", "-q", "-m", "Mine"]);
        std::fs::write(w.join("b.txt"), "edited\n").unwrap();
        assert_eq!(pull_rebase(&work), Ok(None));
        assert_eq!(git(&["-C", "work", "log", "-2", "--format=%s"]), "Mine\nSecond");
        assert_eq!(std::fs::read_to_string(w.join("b.txt")).unwrap(), "edited\n");
        assert_eq!(git(&["-C", "work", "stash", "list"]), "");
        assert!(left());

        // B: a local commit conflicts with the remote. The rebase is undone and the edit is back.
        theirs("a.txt", "three\n", "Third");
        // What was staged is staged again: b.txt in the version before its last edit, a new file and
        // a removal.
        std::fs::write(w.join("a.txt"), "ours\n").unwrap();
        git(&["-C", "work", "commit", "-q", "-m", "Ours", "a.txt"]);
        let before = git(&["-C", "work", "rev-parse", "HEAD"]);
        std::fs::write(w.join("b.txt"), "staged\n").unwrap();
        std::fs::write(w.join("new.txt"), "new\n").unwrap();
        git(&["-C", "work", "add", "b.txt", "new.txt"]);
        git(&["-C", "work", "rm", "-q", "c.txt"]);
        std::fs::write(w.join("b.txt"), "edited\n").unwrap();
        let staged = git(&["-C", "work", "write-tree"]);
        let (_, all) = pull_rebase(&work).unwrap_err();
        assert!(all.contains(REBASE_UNDONE), "{all}");
        assert_eq!(git(&["-C", "work", "rev-parse", "HEAD"]), before);
        assert_eq!(std::fs::read_to_string(w.join("b.txt")).unwrap(), "edited\n");
        assert_eq!(git(&["-C", "work", "write-tree"]), staged);
        assert_eq!(git(&["-C", "work", "show", ":b.txt"]), "staged");
        assert_eq!(git(&["-C", "work", "status", "--porcelain"]), "MM b.txt\nD  c.txt\nA  new.txt");
        assert_eq!(git(&["-C", "work", "stash", "list"]), "");
        assert!(left());
        git(&["-C", "work", "reset", "-q", "--hard", "HEAD~1"]);

        // C: the remote changed the file the uncommitted edit is in.
        std::fs::write(w.join("b.txt"), "edited\n").unwrap();
        theirs("b.txt", "theirs\n", "Fourth");
        let overlap = pull_rebase(&work).unwrap().expect("the edit no longer applies");
        assert_eq!(overlap.files, ["b.txt"]);
        assert_eq!(git(&["-C", "work", "log", "-2", "--format=%s"]), "Mine\nFourth");
        let both = std::fs::read_to_string(w.join("b.txt")).unwrap();
        assert!(both.contains("<<<<<<<") && both.contains("theirs\n") && both.contains("edited\n"), "{both}");
        // The edit as it was before the update is the kept commit.
        // (Read as a commit: `git stash show` takes an ID made only of digits for a stash number.)
        assert!(git(&["-C", "work", "diff", &format!("{}^1", overlap.kept), &overlap.kept]).contains("+edited"));
        assert!(left());
        // Until the marks are resolved another update is refused, in plain words.
        let (why, _) = pull_rebase(&work).unwrap_err();
        assert_eq!(why, "files here still hold conflict marks. Resolve them first");

        // D: the remote adds a file that is here untracked. Nothing changes.
        git(&["-C", "work", "reset", "-q", "--hard"]);
        std::fs::write(w.join("a.txt"), "dirty\n").unwrap();
        std::fs::write(w.join("d.txt"), "untracked\n").unwrap();
        theirs("d.txt", "theirs\n", "Fifth");
        let before = git(&["-C", "work", "rev-parse", "HEAD"]);
        let (why, _) = pull_rebase(&work).unwrap_err();
        assert_eq!(why, "the remote adds d.txt, and a file with that name is here that Git does not track. Move or remove it first");
        assert_eq!(git(&["-C", "work", "rev-parse", "HEAD"]), before);
        assert_eq!(git(&["-C", "work", "status", "--porcelain"]), "M a.txt\n?? d.txt");
        assert_eq!(std::fs::read_to_string(w.join("a.txt")).unwrap(), "dirty\n");
        assert_eq!(std::fs::read_to_string(w.join("d.txt")).unwrap(), "untracked\n");
        assert!(left());
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// The push menu's Pull only fast-forwards and names a deleted remote branch in one line; its
    /// Fetch says why it failed in one line too. All git printed is kept for the toast's copy.
    #[test]
    fn the_push_menu_pull_and_fetch_say_why_they_failed_in_one_line() {
        let (dir, git) = scratch_repo("sync");
        crate::git::tests::person_over_ssh("sync", "");
        git(&["init", "-q", "--bare", "origin.git"]);
        git(&["clone", "-q", "origin.git", "work"]);
        git(&["clone", "-q", "origin.git", "other"]);
        git(&["-C", "work", "commit", "-q", "--allow-empty", "-m", "First"]);
        git(&["-C", "work", "push", "-q", "-u", "origin", "HEAD:main"]);
        git(&["-C", "other", "pull", "-q", "origin", "main"]);
        git(&["-C", "other", "commit", "-q", "--allow-empty", "-m", "Second"]);
        git(&["-C", "other", "push", "-q", "origin", "HEAD:main"]);
        let work = dir.join("work").to_string_lossy().into_owned();
        assert_eq!(fetch_or_pull(&work, "infra", true), Ok("Got the latest.".to_string()));
        assert_eq!(git(&["-C", "work", "log", "-1", "--format=%s"]), "Second");

        // A branch that has gone its own way is not merged or rebased.
        git(&["-C", "work", "commit", "-q", "--allow-empty", "-m", "Mine"]);
        git(&["-C", "other", "commit", "-q", "--allow-empty", "-m", "Theirs"]);
        git(&["-C", "other", "push", "-q", "origin", "HEAD:main"]);
        let (said, _) = fetch_or_pull(&work, "infra", true).unwrap_err();
        assert!(said.starts_with("Could not get the latest for infra: ") && !said.contains('\n'), "{said}");
        assert_eq!(git(&["-C", "work", "log", "-1", "--format=%s"]), "Mine");

        git(&["-C", "work", "checkout", "-q", "-b", "deploy/x"]);
        git(&["-C", "work", "push", "-q", "-u", "origin", "deploy/x"]);
        git(&["-C", "other", "push", "-q", "origin", "--delete", "deploy/x"]);
        let (said, all) = fetch_or_pull(&work, "infra", true).unwrap_err();
        assert_eq!(said, "Could not get the latest for infra: the remote no longer has deploy/x.");
        assert!(all.contains("no such ref was fetched"), "{all}");

        git(&["-C", "work", "remote", "set-url", "origin", &dir.join("gone.git").to_string_lossy()]);
        let (said, all) = fetch_or_pull(&work, "infra", false).unwrap_err();
        assert!(said.starts_with("Could not check the remote for infra: ") && said.contains("gone.git") && !said.contains('\n'), "{said}");
        assert!(all.contains("Could not read from remote repository"), "{all}");

        // A remote that never answers is stopped at the time limit, with what it started: its
        // upload-pack waits for ever to open a HEAD that is a pipe no one writes.
        git(&["init", "-q", "--bare", "stalls.git"]);
        std::fs::remove_file(dir.join("stalls.git/HEAD")).unwrap();
        let fifo = std::ffi::CString::new(dir.join("stalls.git/HEAD").to_string_lossy().as_bytes()).unwrap();
        // SAFETY: mkfifo reads the path it is given and nothing else.
        assert_eq!(unsafe { libc::mkfifo(fifo.as_ptr(), 0o600) }, 0);
        git(&["-C", "work", "remote", "set-url", "origin", &dir.join("stalls.git").to_string_lossy()]);
        let started = Instant::now();
        let (why, _) = remote_git_within(&work, &["fetch"], Duration::from_secs(1)).unwrap_err();
        assert_eq!(why, "git did not finish in 1 seconds and was stopped");
        assert!(started.elapsed() < Duration::from_secs(20), "{:?}", started.elapsed());

        // So is a push a person started: its receive-pack waits for the same pipe.
        let started = Instant::now();
        let out = output_for(&work, &["git", "push", "origin", "HEAD:main"].map(String::from)).unwrap();
        assert!(started.elapsed() < Duration::from_secs(25), "the page waited for a push that hung");
        let why = crate::model::command_failure(&out.stdout, &out.stderr).unwrap();
        assert!(why.starts_with("Git did not finish in "), "{why}");

        // The checkout's own hooks do not run: a fast-forward pull would run post-merge.
        let hook = dir.join("work/.git/hooks/post-merge");
        std::fs::write(&hook, format!("#!/bin/sh\ntouch '{}'\n", dir.join("hooked").display())).unwrap();
        Command::new("chmod").arg("755").arg(&hook).status().unwrap();
        git(&["-C", "work", "remote", "set-url", "origin", &dir.join("origin.git").to_string_lossy()]);
        git(&["-C", "work", "checkout", "-q", "-B", "behind", "origin/main~1"]);
        git(&["-C", "work", "branch", "-q", "--set-upstream-to=origin/main"]);
        assert_eq!(fetch_or_pull(&work, "infra", true), Ok("Got the latest.".to_string()));
        assert!(!dir.join("hooked").exists(), "the checkout's post-merge hook ran");
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// The Review list reads every commit, a page at a time, and keeps each one's task trailer.
    #[test]
    fn the_history_log_pages_through_every_commit_and_keeps_task_trailers() {
        let (dir, git) = scratch_repo("history-log");
        std::fs::write(dir.join("a.txt"), "one\n").unwrap();
        git(&["add", "a.txt"]);
        git(&["commit", "-q", "-m", "Add a", "-m", "Coop-Task: 2026-12-01-add-a"]);
        for n in 2..=5 {
            git(&["commit", "-q", "--allow-empty", "-m", &format!("Change {n}")]);
        }
        let head = git(&["rev-parse", "HEAD"]);
        let path = dir.to_string_lossy().into_owned();
        let first = load_log(&path, &head, 0, 3, &mut Changed::new()).unwrap();
        assert_eq!(first.iter().map(|c| c.subject.as_str()).collect::<Vec<_>>(), ["Change 5", "Change 4", "Change 3"]);
        assert!(first.iter().all(|c| c.task.is_empty()));
        let rest = load_log(&path, &head, 3, 3, &mut Changed::new()).unwrap();
        assert_eq!(rest.iter().map(|c| c.subject.as_str()).collect::<Vec<_>>(), ["Change 2", "Add a"]);
        assert_eq!((rest[1].task.as_str(), rest[1].files, rest[1].added), ("2026-12-01-add-a", 1, 1));
        assert!(rest[1].top.is_empty(), "the list keeps totals only");
        // The task list still reads only commits that close a task.
        let tasks = load_commits(&path, &head).unwrap();
        assert_eq!(tasks.iter().map(|c| c.subject.as_str()).collect::<Vec<_>>(), ["Add a"]);
        assert!(load_log(&path, "0000000000000000000000000000000000000000", 0, 3, &mut Changed::new()).is_none());

        // After HEAD moves on, one page brings a list scrolled far back up to date.
        let before: Vec<Commit> = first.iter().chain(&rest).cloned().collect();
        git(&["commit", "-q", "--allow-empty", "-m", "Change 6"]);
        let head = git(&["rev-parse", "HEAD"]);
        let page = load_log(&path, &head, 0, 3, &mut Changed::new()).unwrap();
        assert_eq!(new_on_top(&page, &before), Some(1));
        // A rebased or reset branch does not continue the list: it is read again.
        git(&["reset", "-q", "--hard", "HEAD~2"]);
        git(&["commit", "-q", "--allow-empty", "-m", "Change 4 again"]);
        let head = git(&["rev-parse", "HEAD"]);
        let page = load_log(&path, &head, 0, 3, &mut Changed::new()).unwrap();
        assert_eq!(new_on_top(&page, &before), None);
        assert_eq!(new_on_top(&page, &[]), None);
        // A merge that brings older commits in reorders what follows the old head: read again.
        let renamed = |c: &Commit, sha: &str| Commit { sha: sha.into(), ..c.clone() };
        let merged = [renamed(&page[0], "m"), before[0].clone(), renamed(&page[0], "older"), before[1].clone()];
        assert_eq!(new_on_top(&merged, &before), None);
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn the_main_branch_and_release_order_hold_on_what_real_repositories_do() {
        // A clone made from a folder took that folder's feature branch as the remote's HEAD.
        let cloned = "refs/remotes/origin/HEAD refs/remotes/origin/analytics/x\nrefs/remotes/origin/main \n";
        assert_eq!(main_of(cloned, || is_folder_url("/Users/you/Projects/emisar\n")).as_deref(), Some("main"));
        assert_eq!(main_of(cloned, || is_folder_url("git@github.com:you/emisar.git")).as_deref(), Some("analytics/x"), "a real remote's own default");
        let plain = "refs/remotes/origin/HEAD refs/remotes/origin/main\nrefs/heads/main \n";
        assert_eq!(main_of(plain, || unreachable!("not asked when HEAD is main")).as_deref(), Some("main"));
        assert_eq!(main_of("refs/heads/master \n", || false).as_deref(), Some("master"));
        // Seven tags cut in one second are in version order.
        let line = |name: &str| format!("refs/tags/{name}\x1fcommit\x1f\x1f\x1f100\x1fc-{name}\x1f\x1f\n");
        let tags = release_tags(&["v0.15.0", "v0.9.0", "v0.10.0", "v0.10.0-rc.1"].map(line).concat());
        assert_eq!(tags.iter().map(|t| t.0.as_str()).collect::<Vec<_>>(), ["v0.9.0", "v0.10.0-rc.1", "v0.10.0", "v0.15.0"]);
    }

    #[test]
    fn only_tags_named_as_a_version_are_releases_at_their_tagger_or_commit_time() {
        for name in ["v17.1.0", "2.0.0", "v3.0.0-rc.1", "1.2.3+build.7", "v1.0.0-alpha-2"] {
            assert!(is_release(name), "{name}");
        }
        for name in ["nightly", "v1.2", "v1.2.3.4", "release-1.2.3", "v1.2.3-", "v1.2.x", "vv1.2.3", "1.2.3-rc..1"] {
            assert!(!is_release(name), "{name}");
        }
        let line = |f: [&str; 8]| f.join("\x1f");
        let out = [
            // Annotated: the tagger date, and the commit the tag object names.
            line(["refs/tags/v1.1.0", "tag", "300", "200", "", "t1", "commit", "c2"]),
            // Lightweight: the commit's own time.
            line(["refs/tags/v1.0.0", "commit", "", "", "100", "c1", "", ""]),
            line(["refs/tags/nightly", "commit", "", "", "400", "c3", "", ""]),
            // A tag without a tagger falls back to its commit's time; a tag of a tree is not a release.
            line(["refs/tags/2.0.0", "tag", "", "250", "", "t2", "commit", "c4"]),
            line(["refs/tags/v9.9.9", "tag", "500", "", "", "t3", "tree", "x"]),
        ]
        .join("\n");
        let at = |s: u64| SystemTime::UNIX_EPOCH + Duration::from_secs(s);
        assert_eq!(
            release_tags(&out),
            vec![("v1.0.0".into(), at(100), "c1".into()), ("2.0.0".into(), at(250), "c4".into()), ("v1.1.0".into(), at(300), "c2".into())]
        );
    }

    #[test]
    fn a_release_counts_its_commits_and_tasks_since_the_release_before_it() {
        let (dir, git) = scratch_repo("releases");
        let commit = |subject: &str, task: Option<&str>| {
            let body = task.map(|t| format!("Coop-Task: {t}")).unwrap_or_default();
            git(&["commit", "-q", "--allow-empty", "-m", subject, "-m", &body]);
        };
        commit("One", Some("t1"));
        commit("Two", None);
        git(&["tag", "v1.0.0"]);
        commit("Three", Some("t2"));
        commit("Four", Some("t3"));
        commit("Five", Some("t2"));
        git(&["tag", "-a", "v1.1.0", "-m", "Release"]);
        git(&["tag", "nightly"]);
        let path = dir.to_string_lossy().into_owned();
        let ids = |v: &[&str]| -> Vec<String> { v.iter().map(|s| s.to_string()).collect() };
        let sorted = |set: &TaskIds| -> Vec<String> {
            let mut v: Vec<String> = set.iter().cloned().collect();
            v.sort();
            v
        };
        let read =
            |tags: &[Tag]| tags.iter().map(|t| (t.name.clone(), t.counts.as_ref().map(|(n, set)| (*n, sorted(set))))).collect::<Vec<_>>();
        let mut releases = Releases::default();
        let head = git(&["rev-parse", "HEAD"]);
        let (tags, unreleased) = releases.read(&path, Some(&head)).unwrap();
        let want = vec![("v1.0.0".to_string(), Some((2, ids(&["t1"])))), ("v1.1.0".to_string(), Some((3, ids(&["t2", "t3"]))))];
        assert_eq!(read(&tags), want);
        // HEAD is the newest tag: nothing is unreleased.
        assert_eq!(unreleased.map(|u| sorted(&u)), Some(Vec::new()));
        // Unchanged tags and HEAD are not read again.
        assert!(releases.read(&path, Some(&head)).is_none());
        // A commit on HEAD is unreleased, with the tags as they were.
        commit("Six", Some("t4"));
        commit("Seven", Some("t5"));
        let head = git(&["rev-parse", "HEAD"]);
        let (tags, unreleased) = releases.read(&path, Some(&head)).unwrap();
        assert_eq!(read(&tags), want);
        assert_eq!(unreleased.map(|u| sorted(&u)), Some(ids(&["t4", "t5"])));
        // A new tag keeps the earlier counts and takes the commits that were unreleased.
        git(&["tag", "v1.2.0"]);
        let (tags, unreleased) = releases.read(&path, Some(&head)).unwrap();
        assert_eq!(read(&tags)[2], ("v1.2.0".to_string(), Some((2, ids(&["t4", "t5"])))));
        assert_eq!(unreleased.map(|u| u.len()), Some(0));
        assert_eq!((tags[1].name.as_str(), tags[1].holds().as_deref()), ("v1.1.0", Some("3 commits, 2 tasks")));
        commit("Eight", Some("t6"));
        git(&["tag", "v1.3.0"]);
        let (tags, _) = releases.read(&path, Some(&head)).unwrap();
        assert_eq!(tags[3].holds().as_deref(), Some("1 commit, 1 task"));
        // A repository without a release tag has released nothing: each task it closed is unreleased.
        let (bare, bare_git) = scratch_repo("releases-none");
        bare_git(&["commit", "-q", "--allow-empty", "-m", "One", "-m", "Coop-Task: t1"]);
        bare_git(&["commit", "-q", "--allow-empty", "-m", "Two"]);
        bare_git(&["commit", "-q", "--allow-empty", "-m", "Three", "-m", "Coop-Task: t2"]);
        let bare_head = bare_git(&["rev-parse", "HEAD"]);
        let (tags, unreleased) = Releases::default().read(&bare.to_string_lossy(), Some(&bare_head)).unwrap();
        assert!(tags.is_empty());
        assert_eq!(unreleased.map(|u| sorted(&u)), Some(ids(&["t1", "t2"])));
        let _ = std::fs::remove_dir_all(&dir);
        let _ = std::fs::remove_dir_all(&bare);
    }

    #[test]
    fn a_fork_commit_waits_until_its_change_is_on_main_and_is_then_drawn_as_main_s_commit() {
        let (dir, _) = scratch_repo("forked");
        let root = dir.parent().unwrap().join(format!("coop-gui-forked-forks-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&root);
        std::fs::create_dir_all(&root).unwrap();
        let git = |at: &Path, args: &[&str]| {
            let out = Command::new(find("git"))
                .args(["-c", "user.name=Pat Doe", "-c", "user.email=pat@example.invalid", "-c", "commit.gpgsign=false"])
                .args(args)
                .current_dir(at)
                .env("PATH", child_path())
                .env("GIT_EDITOR", "true")
                .stdin(Stdio::null())
                .output()
                .unwrap();
            assert!(out.status.success(), "git {args:?}: {}", String::from_utf8_lossy(&out.stderr));
            String::from_utf8_lossy(&out.stdout).trim().to_string()
        };
        let change = |at: &Path, file: &str, task: &str| {
            std::fs::write(at.join(file), format!("{file}\n")).unwrap();
            git(at, &["add", "-A"]);
            git(at, &["commit", "-q", "-m", &format!("Write {file}"), "-m", &format!("Coop-Task: {task}")]);
            git(at, &["rev-parse", "HEAD"])
        };
        let path = dir.to_string_lossy().into_owned();
        change(&dir, "base.txt", "base");
        // Two clones stand in for fork workspaces: one with work, one with none.
        let (work, idle) = (root.join("quota"), root.join("idle"));
        git(&root, &["clone", "-q", &path, "quota"]);
        git(&root, &["clone", "-q", &path, "idle"]);
        let forks: Vec<(String, String)> = [("quota", &work), ("idle", &idle), ("gone", &root.join("gone"))]
            .into_iter()
            .map(|(name, at)| (name.to_string(), at.to_string_lossy().into_owned()))
            .collect();
        let (mut landings, mut forked) = (Landings::default(), ForkCommits::default());
        // One pass of the history reader: where the checkout's commits are, then what the forks add.
        let mut pass = || {
            landings.read(&path);
            let commits = load_commits(&path, "HEAD").unwrap();
            let listed: Vec<(String, SystemTime)> = commits.iter().map(|c| (c.sha.clone(), c.at)).collect();
            let branch = git(&dir, &["rev-parse", "--symbolic-full-name", "HEAD"]);
            let placed = landings.place(&path, &branch, &listed);
            let main = landings.main.as_ref().map(|m| format!("refs/heads/{m}"));
            let tip = landings.tip().map(String::from);
            let (_, view) = forked.read(&path, main.as_deref().zip(tip.as_deref()), &forks, &placed, &landings.pids);
            let mut waiting: Vec<(String, String)> = view.unlanded.iter().map(|c| (c.task.clone(), c.fork.clone().unwrap())).collect();
            waiting.sort();
            (waiting, view.from, view.on_main)
        };
        let waits = |tasks: &[&str]| tasks.iter().map(|t| (t.to_string(), "quota".to_string())).collect::<Vec<_>>();
        // Written in the fork and not landed: it waits there, and the fork with no commits adds nothing.
        let one = change(&work, "one.txt", "t1");
        let (waiting, from, _) = pass();
        assert_eq!((waiting, from.len()), (waits(&["t1"]), 0));
        // Landed as coop fork merge does: rebased onto the parent's newer main in the fork, fetched
        // and fast-forwarded. It is drawn once, as main's commit, which says it came from the fork.
        change(&dir, "later.txt", "other");
        git(&work, &["fetch", "-q", "origin"]);
        git(&work, &["rebase", "-q", "origin/main"]);
        let rebased = git(&work, &["rev-parse", "HEAD"]);
        assert_ne!(rebased, one);
        git(&dir, &["fetch", "-q", &work.to_string_lossy(), "HEAD"]);
        git(&dir, &["merge", "-q", "--ff-only", "FETCH_HEAD"]);
        let (waiting, from, _) = pass();
        assert_eq!((waiting, from.get(&rebased).map(String::as_str)), (vec![], Some("quota")));
        // The merge moves the fork's base to the landed commit, which empties its range: main's commit
        // still says where it came from.
        git(&work, &["update-ref", "refs/remotes/origin/HEAD", &rebased]);
        let (waiting, from, _) = pass();
        assert_eq!((waiting, from.get(&rebased).map(String::as_str)), (vec![], Some("quota")));
        // Landed by a cherry-pick under another sha, while the fork still holds its own copy.
        let two = change(&work, "two.txt", "t2");
        let three = change(&work, "three.txt", "t3");
        assert_eq!(pass().0, waits(&["t2", "t3"]));
        // Main moved on first, so the pick has a parent of its own.
        change(&dir, "between.txt", "other");
        git(&dir, &["fetch", "-q", &work.to_string_lossy(), "HEAD"]);
        git(&dir, &["cherry-pick", &two]);
        let picked = git(&dir, &["rev-parse", "HEAD"]);
        assert_ne!(picked, two);
        let (waiting, from, _) = pass();
        assert_eq!((waiting, from.get(&picked).map(String::as_str)), (waits(&["t3"]), Some("quota")));
        // On a branch off main: a copy of a change main has says main's commit, and the fork's copy of a
        // change only that branch has is drawn as the branch's commit.
        git(&dir, &["checkout", "-q", "-b", "feature", &format!("{picked}~2")]);
        git(&dir, &["cherry-pick", &picked]);
        git(&dir, &["cherry-pick", &three]);
        let copy = git(&dir, &["rev-parse", "HEAD~1"]);
        let (waiting, _, on_main) = pass();
        assert_eq!((waiting, on_main.get(&copy).cloned()), (vec![], Some(picked[..7].to_string())));
        let _ = std::fs::remove_dir_all(&dir);
        let _ = std::fs::remove_dir_all(&root);
    }

    #[test]
    fn landing_refresh_recovers_a_cursor_beyond_the_short_read() {
        let (dir, git) = scratch_repo("landing-refresh");
        git(&["commit", "--allow-empty", "-m", "first"]);
        let path = dir.to_str().unwrap();
        let first = landing_log(path, "HEAD", None).unwrap();
        let old = first.lines().next().unwrap();
        // Simulate a burst of reflog moves without creating dozens of commits.
        let log = dir.join(".git/logs/HEAD");
        let line = std::fs::read_to_string(&log).unwrap();
        std::fs::write(&log, line.clone() + &line.replace("first", "later").repeat(40)).unwrap();
        let all = landing_log(path, "HEAD", Some(old)).unwrap();
        assert_eq!(all.lines().count(), 41);
        assert_eq!(all.lines().last(), Some(old));
        let recent = landing_log(path, "HEAD", all.lines().next()).unwrap();
        assert_eq!(recent.lines().count(), 32);
        let _ = std::fs::remove_dir_all(dir);
    }

    #[test]
    fn a_commit_lands_on_main_when_its_change_first_reached_it_in_its_current_stay() {
        let (dir, _) = scratch_repo("landed");
        // git in the repository with its clock at `at`, which both the commit and the reflog entry take.
        let git = |at: u64, args: &[&str]| {
            let date = format!("@{at} +0000");
            let out = Command::new(find("git"))
                .args(["-c", "user.name=Pat Doe", "-c", "user.email=pat@example.invalid", "-c", "commit.gpgsign=false"])
                .args(args)
                .current_dir(&dir)
                .env("PATH", child_path())
                .env("GIT_AUTHOR_DATE", &date)
                .env("GIT_COMMITTER_DATE", &date)
                .env("GIT_EDITOR", "true")
                .stdin(Stdio::null())
                .output()
                .unwrap();
            assert!(out.status.success(), "git {args:?}: {}", String::from_utf8_lossy(&out.stderr));
            String::from_utf8_lossy(&out.stdout).trim().to_string()
        };
        let change = |at: u64, file: &str, text: &str, subject: &str| {
            std::fs::write(dir.join(file), text).unwrap();
            git(at, &["add", "-A"]);
            git(at, &["commit", "-q", "-m", subject]);
            git(at, &["rev-parse", "HEAD"])
        };
        let path = dir.to_string_lossy().into_owned();
        let secs = |s: u64| SystemTime::UNIX_EPOCH + Duration::from_secs(s);
        // Where each commit on HEAD is, from the Landings given and from a fresh read of the whole reflog.
        let places = |l: &mut Landings| {
            l.read(&path);
            let listed: Vec<(String, SystemTime)> = git(0, &["log", "--format=%H %ct", "HEAD"])
                .lines()
                .filter_map(|l| l.split_once(' ').map(|(sha, ct)| (sha.to_string(), secs(ct.parse().unwrap()))))
                .collect();
            let branch = git(0, &["rev-parse", "--symbolic-full-name", "HEAD"]);
            let placed = l.place(&path, &branch, &listed);
            let mut fresh = Landings::default();
            fresh.read(&path);
            assert_eq!(placed, fresh.place(&path, &branch, &listed), "a refresh reads the same as a full read");
            placed
        };
        let on_main = |at: u64| Some(Landed::Main(secs(at)));
        let t = unix(SystemTime::now()) as u64 - 3 * 86_400;
        let mut l = Landings::default();
        let base = change(t, "base.txt", "base\n", "Base");
        // Committed on main: lands when it was committed.
        let direct = change(t + 100, "direct.txt", "direct\n", "Direct");
        assert_eq!(places(&mut l).get(&direct).cloned(), on_main(t + 100));
        // A fast-forward of a branch written earlier lands each of its commits at the merge.
        git(t + 200, &["checkout", "-q", "-b", "fork"]);
        let fork = [change(t + 200, "f1.txt", "1\n", "Fork one"), change(t + 300, "f2.txt", "2\n", "Fork two")];
        git(t + 400, &["checkout", "-q", "main"]);
        git(t + 3600, &["merge", "-q", "--ff-only", "fork"]);
        // A cherry-pick of a commit written an hour before lands at the pick.
        git(t + 3700, &["checkout", "-q", "-b", "side"]);
        let side = change(t + 3700, "side.txt", "side\n", "Side");
        git(t + 3800, &["checkout", "-q", "main"]);
        git(t + 7300, &["cherry-pick", side.as_str()]);
        let picked = git(0, &["rev-parse", "HEAD"]);
        let p = places(&mut l);
        assert_eq!((p.get(&fork[0]).cloned(), p.get(&fork[1]).cloned()), (on_main(t + 3600), on_main(t + 3600)));
        assert_eq!(p.get(&picked).cloned(), on_main(t + 7300));
        // Reset off main and put back: the stay starts again at the return.
        let gone = change(t + 8000, "gone.txt", "gone\n", "Gone");
        git(t + 8100, &["reset", "-q", "--hard", "HEAD~1"]);
        assert_eq!(places(&mut l).get(&gone), None);
        git(t + 8200, &["reset", "-q", "--hard", gone.as_str()]);
        assert_eq!(places(&mut l).get(&gone).cloned(), on_main(t + 8200));
        // An amend that changes the diff is a new change.
        change(t + 9000, "amended.txt", "one\n", "Amended");
        std::fs::write(dir.join("amended.txt"), "two\n").unwrap();
        git(t + 9100, &["commit", "-q", "-a", "--amend", "--no-edit"]);
        let amended = git(0, &["rev-parse", "HEAD"]);
        // Rewritten with the same diffs, by an amend of the message and by a rebase of all but the
        // base: each change keeps when it first landed.
        git(t + 9500, &["commit", "-q", "--amend", "-m", "Amended again"]);
        git(t + 10_000, &["rebase", "-q", "--force-rebase", base.as_str()]);
        let p = places(&mut l);
        let now: Vec<String> = git(0, &["log", "--format=%H", "-7", "HEAD"]).lines().map(String::from).collect();
        let lands: Vec<Option<Landed>> = now.iter().map(|sha| p.get(sha).cloned()).collect();
        assert_eq!(lands, [t + 9100, t + 8200, t + 7300, t + 3600, t + 3600, t + 100, t].map(on_main));
        assert!(!now.contains(&amended) && !now.contains(&direct), "the rebase gave every change a new sha");
        // Every commit rewritten under a "commit:" reason, as a re-sign of main records it (coop's
        // own reflog, 6da6153fd to ead11cdfb): each change keeps when it first landed.
        git(t + 10_500, &["checkout", "-q", "--detach"]);
        git(t + 10_500, &["rebase", "-q", "--force-rebase", base.as_str()]);
        let resigned = git(0, &["rev-parse", "HEAD"]);
        git(t + 10_600, &["checkout", "-q", "main"]);
        git(t + 10_600, &["update-ref", "-m", "commit: Sign again", "refs/heads/main", resigned.as_str()]);
        git(t + 10_600, &["reset", "-q", "--hard"]);
        let p = places(&mut l);
        let again: Vec<String> = git(0, &["log", "--format=%H", "-7", "HEAD"]).lines().map(String::from).collect();
        assert!(again[..6].iter().all(|sha| !now.contains(sha)), "the re-sign gave the six changes above the base a new sha");
        let lands: Vec<Option<Landed>> = again.iter().map(|sha| p.get(sha).cloned()).collect();
        assert_eq!(lands, [t + 9100, t + 8200, t + 7300, t + 3600, t + 3600, t + 100, t].map(on_main));
        let now = again;
        // On another branch: what main does not have is off main, and the rest keeps its landing.
        git(t + 11_000, &["checkout", "-q", "-b", "feature-x"]);
        let feature = change(t + 11_000, "feature.txt", "feature\n", "Feature");
        let p = places(&mut l);
        assert_eq!(p.get(&feature).cloned(), Some(Landed::Off("feature-x".into())));
        assert_eq!(p.get(&now[2]).cloned(), on_main(t + 7300));
        // With no reflog entry for it, a commit on main lands at its commit time.
        git(0, &["reflog", "expire", "--expire=now", "--all"]);
        let p = places(&mut Landings::default());
        assert_eq!(p.get(&now[2]).cloned(), Some(Landed::Main(secs(git(0, &["log", "-1", "--format=%ct", &now[2]]).parse().unwrap()))));
        // The main branch is the one origin/HEAD names, before a local main.
        assert_eq!(main_branch(&path).as_deref(), Some("main"));
        git(0, &["update-ref", "refs/remotes/origin/trunk", "HEAD"]);
        git(0, &["symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/trunk"]);
        assert_eq!(main_branch(&path).as_deref(), Some("trunk"));
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn command_boxes_have_names_without_becoming_agent_sessions() {
        let runs = running_from(&serde_json::json!({"runs": [
            {"kind":"interactive","label":"Dev server"},
            {"kind":"interactive"},
            {"kind":"fork-interactive"},
            {"kind":"gate"},
            {"kind":"acp","label":"Design","agent":"codex","target":"codex/work"},
            {"kind":"interactive","agent":"claude"},
            {"kind":"unknown"}
        ]}));
        assert_eq!(
            runs.iter().map(Running::box_label).collect::<Vec<_>>(),
            ["Dev server", "Command", "Command", "Project checks", "codex/work", "claude", "Box"]
        );
        assert!(runs[0].agent.is_empty() && runs[0].session.is_empty());
    }

    #[test]
    fn persistent_services_keep_their_files_helpers_in_project_scope() {
        let service = |project: &str, key: &str| BoxStat {
            group: project.into(),
            dir: format!("/{project}"),
            role: "service: db".into(),
            exec: Some(format!("fs:{key}")),
            container: format!("{key}-service"),
            mem: 100,
            cpu: 2.,
            ..Default::default()
        };
        let files = |key: &str| BoxStat {
            group: "This Mac".into(),
            internal: true,
            role: "files".into(),
            exec: Some(format!("fs:{key}")),
            container: format!("{key}-owner"),
            mem: 5,
            cpu: 1.,
            ..Default::default()
        };
        let mut parts = Parts {
            boxes: vec![files("a"), service("other", "b"), files("b"), service("api", "a"), files("orphan")],
            ..Default::default()
        };
        let mut w = World::default();
        let scope = Scope { project: Some("api".into()), ..Default::default() };
        publish(&mut parts, &mut w, Change::Auxiliary);
        let project: Vec<_> = w.service_boxes_in(&scope).collect();
        assert_eq!(project.len(), 2);
        let owner = project.iter().find(|b| b.internal).unwrap();
        assert_eq!(owner.container, "a-owner");
        assert!(owner.dir.is_empty() && owner.run.is_none());
        assert_eq!(project.iter().map(|b| b.mem).sum::<u64>(), 105);
        assert_eq!(project.iter().map(|b| b.cpu).sum::<f32>(), 3.);
        assert_eq!(w.service_boxes_in(&Scope::default()).count(), 5);
        assert_eq!(w.boxes.iter().find(|b| b.container == "b-owner").unwrap().group, "other");
        assert_eq!(w.boxes.iter().find(|b| b.container == "orphan-owner").unwrap().group, "This Mac");

        // A second claimant must not draw the same helper under both projects.
        parts.boxes.push(BoxStat { container: "conflicting-service".into(), ..service("other", "a") });
        publish(&mut parts, &mut w, Change::Auxiliary);
        assert_eq!(w.service_boxes_in(&scope).count(), 1);
        let owner = w.boxes.iter().find(|b| b.container == "a-owner").unwrap();
        assert!(owner.exec.is_none() && owner.group == "This Mac");
    }

    #[test]
    fn a_signed_out_account_is_called_signed_out_and_signs_in_by_its_name() {
        let account = |name: &str, ok| Account { name: name.into(), ok, ..Default::default() };
        let mut parts = Parts {
            usage_loaded: true,
            providers: vec![Provider { name: "Codex".into(), accounts: vec![account("work", true), account("personal", false)], ..Default::default() }],
            ..Default::default()
        };
        let mut w = World::default();
        publish(&mut parts, &mut w, Change::Auxiliary);
        let signs: Vec<_> = w.needs.iter().filter(|n| n.kind == NeedKind::SignIn).collect();
        assert_eq!(signs.len(), 1, "a signed-in account needs nothing");
        assert_eq!(signs[0].title, "codex@personal is signed out");
        assert_eq!(signs[0].argv, ["coop", "login", "codex@personal"]);
    }

    #[test]
    fn shared_files_controller_and_run_helpers_stay_separate_from_persistent_services() {
        let files =
            BoxStat { internal: true, group: "This Mac".into(), role: "files".into(), exec: Some("fs:".into()), ..Default::default() };
        let service = BoxStat { group: "api".into(), role: "service: db".into(), dir: "/api".into(), ..Default::default() };
        let mut rows = [
            BoxStat { exec: Some("fs:db".into()), ..service.clone() },
            BoxStat { exec: Some("fs:".into()), ..service },
            BoxStat { role: "files controller".into(), exec: Some("fs:controller".into()), ..files.clone() },
            BoxStat { run: Some("dev".into()), exec: Some("dev".into()), group: "web".into(), ..files.clone() },
            files,
        ];
        assign_service_files(&mut rows);
        assert_eq!(rows[2].group, "This Mac");
        assert_eq!((rows[3].group.as_str(), rows[3].exec.as_deref()), ("web", Some("dev")));
        assert_eq!(rows[4].group, "This Mac");
        assert!(rows[4].exec.is_none());
    }

    #[test]
    fn sidebar_names_the_run_and_opens_only_its_main_container() {
        let project = ProjectPart {
            project: Project { name: "web".into(), ..Default::default() },
            running: running_from(&serde_json::json!({"runs": [
                {"id":"server","kind":"interactive","label":"Dev server"},
                {"id":"other","kind":"interactive"}
            ]})),
            unsigned: false,
            commits: vec![],
            unlanded: vec![],
            history_stale: false,
            log: vec![],
            log_head: String::new(),
            log_more: false,
        };
        let main = BoxStat {
            exec: Some("server".into()),
            role: "box".into(),
            container: "web-process".into(),
            runtime_cli: "/custom/docker".into(),
            ..Default::default()
        };
        let mut parts = Parts {
            projects: vec![project],
            boxes: vec![
                BoxStat { internal: true, role: "network controller".into(), container: "controller".into(), ..main.clone() },
                BoxStat { role: "service: db".into(), container: "db".into(), ..main.clone() },
                BoxStat { exec: Some("other".into()), container: "other-command".into(), ..main.clone() },
                main,
            ],
            ..Default::default()
        };
        let mut w = World::default();
        publish(&mut parts, &mut w, Change::Auxiliary);
        let server = w.runs.iter().find(|r| r.id == "server").unwrap();
        assert_eq!(server.name, "Dev server");
        assert_eq!(w.runs.iter().find(|r| r.id == "other").unwrap().name, "Command");
        let b = w.main_container(server).unwrap();
        assert_eq!((b.display_label(), b.container.as_str(), b.runtime_cli.as_str()), ("web", "web-process", "/custom/docker"));
        w.boxes.retain(|b| b.container != "web-process");
        assert!(w.main_container(server).is_none());
    }

    #[test]
    fn publish_builds_the_projects_only_when_one_changes() {
        let now = SystemTime::now();
        let task = |i: usize| Task {
            id: format!("2026-12-14-task-{i}"),
            title: format!("Task {i}"),
            state: TaskState::Todo,
            path: String::new(),
            done: 0,
            total: 0,
            waits: Some("until later".into()),
            needs_answer: false,
            worker: None,
            docs: None,
            fork: Some(format!("fork-{}", i % 10)),
            phase: String::new(),
            subtasks: Vec::new(),
            more: TaskMore { not_before: Some(now + Duration::from_secs(if i == 0 { 0 } else { 3600 })), ..Default::default() },
        };
        let commit = |i: usize| Commit {
            also: Vec::new(),
            sha: format!("{i:040x}"),
            at: now - Duration::from_secs(i as u64 * 60),
            subject: format!("Commit {i}"),
            task: format!("2026-12-14-task-{i}"),
            files: 1,
            added: 1,
            removed: 0,
            authored: now,
            author: "A".into(),
            coauthors: Vec::new(),
            top: Vec::new(),
            release: None,
            landed: None,
            fork: None,
        };
        // Twenty projects, each with 300 tasks shared among ten forks and 400 commits.
        let projects = (0..20)
            .map(|p| ProjectPart {
                project: Project {
                    name: format!("p{p}"),
                    counts: [300, 0, 0, 0],
                    tasks: (0..300).map(task).collect::<Vec<_>>().into(),
                    forks: (0..10).map(|f| Fork { name: format!("fork-{f}"), ..Default::default() }).collect(),
                    ..Default::default()
                },
                running: Vec::new(),
                unsigned: p == 3,
                commits: (0..400).map(commit).collect(),
                unlanded: Vec::new(),
                history_stale: false,
                log: (0..60).map(commit).collect(),
                log_head: "head".into(),
                log_more: true,
            })
            .collect();
        let mut parts = Parts { projects, ..Default::default() };
        let mut w = World::default();
        let started = Instant::now();
        publish(&mut parts, &mut w, Change::Auxiliary);
        let built = started.elapsed();
        assert_eq!((w.shipped.len(), w.projects[0].forks[0].tasks.len(), w.needs.len()), (8000, 30, 1));
        assert_eq!((w.history.len(), w.history_more.len()), (1200, 20));
        // The task whose time came waits no more, in the parts too, so its list is not copied again.
        assert!(parts.projects[0].project.tasks[0].more.not_before.is_none() && w.projects[0].tasks[0].waits.is_none());
        assert_eq!(parts.built.as_ref().and_then(|b| b.until), Some(now + Duration::from_secs(3600)));
        assert_eq!(w.projects[0].active_counts()[0], 1);
        assert_eq!(w.projects[0].counts[0], 300);
        assert_eq!(parts.projects[0].project.counts[0], 300);
        let shipped = w.shipped.as_ptr();
        parts.projects[0].project.forks.pop();
        publish(&mut parts, &mut w, Change::Status);
        assert_eq!(w.projects[0].forks.len(), 9);
        assert_eq!(w.shipped.as_ptr(), shipped);
        let list = parts.projects[0].project.tasks.as_ptr();
        // A network sample changes no project: nothing is built again.
        w.shipped.clear();
        let started = Instant::now();
        for _ in 0..10 {
            publish(&mut parts, &mut w, Change::Auxiliary);
        }
        let again = started.elapsed() / 10;
        eprintln!("publish with 20 projects: {built:?} building, {again:?} after");
        assert!(w.shipped.is_empty() && w.needs.len() == 1);
        assert_eq!(parts.projects[0].project.tasks.as_ptr(), list);
        // Uncommit must update both lists in one publish. Otherwise the
        // commit drops out of Not pushed and reappears under Shipped.
        let p = &mut parts.projects[0];
        let (tip, parent) = (p.log[0].sha.clone(), p.log[1].sha.clone());
        p.log_head = tip.clone();
        let ahead = Ahead { sha: tip.clone(), subject: "local".into(), at: now, signed: false };
        p.project.branch = Some(Branch { name: "main".into(), upstream: "origin/main".into(), ahead: vec![ahead], ..Default::default() });
        p.project.worktree = Some(Worktree { missing: vec![p.project.branch.as_ref().unwrap().ahead[0].clone()], ..Default::default() });
        remove_tip(p, "main", &tip, &parent);
        assert!(p.project.worktree.as_ref().unwrap().missing.is_empty());
        assert_eq!(p.log_head, parent);
        assert!(p.project.branch.as_ref().unwrap().ahead.is_empty());
        publish(&mut parts, &mut w, Change::Projects);
        assert_eq!((w.shipped.len(), w.history.len()), (7999, 1199));
        assert!(!w.history.iter().chain(&w.shipped).any(|c| c.project == "p0" && c.sha == tip));
        // So does the time a waiting task may start.
        w.shipped.clear();
        parts.built.as_mut().unwrap().until = Some(now);
        publish(&mut parts, &mut w, Change::Auxiliary);
        assert_eq!(w.shipped.len(), 7999);
        build_projects(&mut parts, &mut w, now + Duration::from_secs(3601), true);
        assert_eq!(w.projects[0].active_counts()[0], 300);
    }

    #[test]
    fn every_project_is_listed_and_only_the_first_forty_are_read() {
        // coop lists 45 projects, the one used last first. The saved order names the 40 oldest,
        // and one more was added by hand.
        let known: Vec<String> = (0..45).map(|i| format!("/p/{i}")).collect();
        let order: Vec<String> = known[5..].to_vec();
        let added = vec!["/mine/added".to_string()];
        let (shown, read) = pick_projects(&known, &added, &[], &[], &order, &[], |_| true);
        // All 46 in one list, each once: the new ones first, then the saved order as it was.
        assert_eq!(shown.len(), 46);
        assert_eq!(shown.iter().collect::<HashSet<_>>().len(), 46);
        assert_eq!(shown[0], added[0]);
        assert_eq!(shown[1..6], known[..5]);
        assert_eq!(shown[6..], order[..]);
        // The 40th and the 41st row are both listed; only the first 40 by use get a git reader.
        assert_eq!(read.len(), MAX_PROJECTS);
        assert!(read.contains(&added[0]) && read.contains(&known[38]) && !read.contains(&known[39]));
        assert!(shown.contains(&known[39]) && shown.contains(&known[44]));
        // One the saved order never named and that gets no reader was left out of the list
        // before: it goes last, so the rows a person ordered keep their places.
        let (shown, _) = pick_projects(&known, &[], &[], &[], &known[..40], &[], |_| true);
        assert_eq!(shown[..40], known[..40]);
        assert_eq!(shown[40..], known[40..]);
        // One that coop named after the first listing joins coop's list at the front.
        let mut seen = known.clone();
        joined(&mut seen, "/p/new".into(), true);
        let (shown, read) = pick_projects(&seen, &added, &[], &[], &order, &[], |_| true);
        assert!(shown.contains(&"/p/new".to_string()) && read.contains("/p/new"));
        joined(&mut seen, "/p/late".into(), false);
        assert_eq!(seen.last().map(String::as_str), Some("/p/late"));
        // Every project added by hand is read, past the limit too.
        let (shown, read) = pick_projects(&[], &known, &[], &[], &order, &[], |_| true);
        assert_eq!((shown.len(), read.len()), (45, 45));
    }

    /// The owner's real case: /Projects/os/protectorate had no row because
    /// /Projects/protectorate/protectorate came first, and runs of a temporary checkout named
    /// coop were listed under coop.
    #[test]
    fn a_gone_upstream_is_read_from_the_branch_settings() {
        let tip = "a".repeat(40);
        assert_eq!(gone_upstream(&format!("origin\nrefs/heads/feature/nav\n{tip}\n")), Some(("origin/feature/nav".into(), tip.clone())));
        // Another remote, no upstream at all, or a ref that is no branch gives nothing.
        assert_eq!(gone_upstream(&format!("fork\nrefs/heads/nav\n{tip}\n")), None);
        assert_eq!(gone_upstream(&format!("\n\n{tip}\n")), None);
        assert_eq!(gone_upstream(&format!("origin\nrefs/tags/v1\n{tip}\n")), None);
        assert_eq!(gone_upstream("origin\nrefs/heads/nav\nnot-a-commit\n"), None);
    }

    #[test]
    fn two_folders_of_one_name_are_two_projects() {
        let (first, second) = ("/u/Projects/protectorate/protectorate".to_string(), "/u/Projects/os/protectorate".to_string());
        let known = vec![first.clone(), second.clone(), "/u/Projects/os/coop".to_string()];
        let (shown, read) = pick_projects(&known, &[], &[], &[], &known, &[], |_| true);
        assert_eq!((shown.len(), read.len()), (3, 3));
        let names = unique_names(&shown);
        assert_eq!((names[&first].as_str(), names[&second].as_str()), ("protectorate", "os/protectorate"));
        // A third one with the same parent folder name is told apart by one more level.
        let third = "/v/os/protectorate".to_string();
        let more = unique_names(&[first.clone(), second.clone(), third.clone()]);
        assert_eq!(more[&third], "v/os/protectorate");

        let forks = HashMap::from([("/u/Projects/os/coop-forks/fix".to_string(), "coop".to_string())]);
        let owners = Owners { names: unique_names(&known), forks, given: HashMap::new() };
        // A run is a project's own by its folder or a fork's folder, whatever name was recorded.
        assert_eq!(owner_label(&owners, &second, "protectorate"), "os/protectorate");
        assert_eq!(owner_label(&owners, "/u/Projects/os/coop-forks/fix", "fix"), "coop");
        // Another checkout with a listed project's folder name gets a label no project has.
        assert_eq!(owner_label(&owners, "/private/tmp/x/coop", "coop"), "x/coop");
        assert_eq!(owner_label(&owners, "/private/tmp/y/coop-playground", "coop-playground"), "coop-playground");
        let scope = Scope { project: Some("coop".into()), run: None, also: Vec::new() };
        assert!(scope.has_project(&owner_label(&owners, "/u/Projects/os/coop", "coop")));
        assert!(!scope.has_project(&owner_label(&owners, "/private/tmp/x/coop", "coop")));
        // A record with that name and no folder is not known to be the listed project's.
        assert_eq!(owner_label(&owners, "", "coop"), "coop (unknown folder)");
        assert_eq!(owner_label(&owners, "", "elsewhere"), "elsewhere");

        // A name stays with its folder while the app runs: the second folder dragged first, or
        // the first one gone from the list, never moves the short name to the other folder.
        let mut given = HashMap::new();
        let start = kept_names(&[first.clone(), second.clone()], &mut given);
        assert_eq!((start[&first].as_str(), start[&second].as_str()), ("protectorate", "os/protectorate"));
        let dragged = kept_names(&[second.clone(), first.clone()], &mut given);
        assert_eq!((dragged[&first].as_str(), dragged[&second].as_str()), ("protectorate", "os/protectorate"));
        let alone = kept_names(&[second.clone()], &mut given);
        assert_eq!(alone[&second], "os/protectorate");
        // Nor does a folder that comes later get a name a folder had.
        assert_eq!(kept_names(&[third.clone()], &mut given)[&third], "v/os/protectorate");
    }

    #[test]
    fn hidden_running_and_open_projects_hold_across_a_refresh() {
        let known: Vec<String> = (0..45).map(|i| format!("/p/{i}")).collect();
        // A hidden folder and one that is gone are not listed. A second folder of one name is.
        let (hidden, twin) = (vec![known[0].clone()], vec!["/q/7".to_string()]);
        let (shown, read) = pick_projects(&known, &twin, &[], &hidden, &known, &[], |p| p != "/p/1");
        assert_eq!(shown.len(), 44);
        assert!(!shown.contains(&known[0]) && !shown.contains(&known[1]) && shown.contains(&twin[0]));
        assert!(!read.contains(&known[0]));
        // The projects opened last, by name, and their git worktrees are read.
        let row = |path: &str, of: &str| ProjectPart {
            project: Project { name: project_name(path), path: path.into(), worktree_of: of.into(), ..Default::default() },
            running: Vec::new(),
            unsigned: false,
            commits: Vec::new(),
            unlanded: Vec::new(),
            history_stale: false,
            log: Vec::new(),
            log_head: String::new(),
            log_more: false,
        };
        let rows = vec![row("/p/43", ""), row("/p/43-wt", "/p/43"), row("/p/42", ""), row("/p/5", "")];
        let opened = opened_paths(&rows, &["43".to_string(), "5".to_string()]);
        assert_eq!(opened, ["/p/43", "/p/43-wt", "/p/5"]);
        // A reader that stops leaves nothing it read behind to go old, and says it is unread.
        let mut read_once = row("/p/43", "");
        (read_once.log_head, read_once.log_more, read_once.history_stale) = ("head".into(), true, true);
        read_once.project.github = "old/repo".into();
        forget_history(&mut read_once);
        assert!(read_once.project.github.is_empty());
        assert!(read_once.log_head.is_empty() && !read_once.log_more && !read_once.history_stale);
        assert!(read_once.project.history_unread);
        // One with a box running and the ones a person opened are read wherever they are listed.
        let running = vec![known[44].clone()];
        let (shown, read) = pick_projects(&known, &[], &running, &[], &known, &opened, |_| true);
        assert_eq!(shown, known);
        assert_eq!(read.len(), MAX_PROJECTS + 1);
        assert!(read.contains(&known[44]) && read.contains(&known[43]) && !read.contains(&known[42]));
        // coop lists them used last first, which changes as they are used. Once saved, the list
        // keeps its order, so no row moves under the pointer and the open one stays listed and read.
        let (first, _) = pick_projects(&known, &[], &[], &[], &[], &opened, |_| true);
        let mut used = known.clone();
        used.reverse();
        let (again, read) = pick_projects(&used, &[], &[], &[], &first, &opened, |_| true);
        assert_eq!(again, first);
        assert!(read.contains(&known[43]) && read.contains(&known[44]) && !read.contains(&known[0]));
    }

    #[test]
    fn network_map_distinguishes_empty_loading_failed_and_ready_runs_in_scope() {
        let mut parts = Parts::default();
        let mut w = World::default();
        let scope = Scope { project: Some("web".into()), ..Default::default() };
        publish(&mut parts, &mut w, Change::Auxiliary);
        assert!(w.net.last_activity.is_none() && w.unread_in(&scope).is_none());

        let id = "waiting-for-watch".to_string();
        let started = SystemTime::now() - Duration::from_secs(600);
        Arc::make_mut(&mut parts.runs).push(NetRun {
            path: String::new(),
            ssh_only: None,
            id: id.clone(),
            project: "web".into(),
            live: true,
            started,
        });
        parts.focus.push(id.clone());
        publish(&mut parts, &mut w, Change::Auxiliary);
        assert!(!w.unread_in(&scope).unwrap().failed && w.net.last_activity.is_none());
        assert!(w.unread_in(&Scope { project: Some("api".into()), ..Default::default() }).is_none());
        assert!(w.unread_in(&Scope { run: Some("another".into()), ..scope.clone() }).is_none());

        parts.failed_watches.insert(id.clone());
        publish(&mut parts, &mut w, Change::Auxiliary);
        assert!(w.unread_in(&scope).unwrap().failed);
        parts.failed_watches.clear();
        Arc::make_mut(&mut parts.runs).end(&id);
        publish(&mut parts, &mut w, Change::Auxiliary);
        assert!(w.unread_in(&scope).unwrap().failed);

        parts.records.insert(id.clone(), Record { id, project: "web".into(), ..Default::default() });
        publish(&mut parts, &mut w, Change::Auxiliary);
        assert!(w.unread_in(&scope).is_none());
        assert_eq!(w.sources_in(&scope).len(), 1);
        // The time is kept, not words, so "Last activity" ages as it is drawn again.
        let at = w.net.last_activity.unwrap();
        assert_eq!(at, started);
        assert_ne!(fmt_ago_from(at, at + Duration::from_secs(60)), fmt_ago_from(at, at + Duration::from_secs(7200)));
    }

    #[test]
    fn network_records_and_their_boxes_stay_bounded_while_runs_are_live() {
        let at = |i: u64| Some(SystemTime::UNIX_EPOCH + Duration::from_secs(i));
        let record = |i: u64, live: bool| Record { id: format!("r{i}"), started: at(i), live, ..Default::default() };
        // A week of boxes that started and stopped, while three still run.
        let mut parts = Parts::default();
        for i in 0..500 {
            parts.records.insert(format!("r{i}"), record(i, i >= 497));
            keep_boxes(&mut parts, HashMap::from([(format!("r{i}"), format!("box{i}"))]));
            let focus = vec!["r3".to_string(), "r498".to_string()];
            for id in ended_records(&parts, &focus) {
                parts.records.remove(&id);
            }
        }
        assert_eq!(parts.records.len(), RECORDS_KEPT);
        for kept in ["r3", "r497", "r498", "r499", "r496"] {
            assert!(parts.records.contains_key(kept), "{kept}");
        }
        keep_boxes(&mut parts, HashMap::new());
        assert!(parts.net_box.len() == RECORDS_KEPT && parts.net_box.keys().all(|r| parts.records.contains_key(r)));
        // Live records past the limit all stay.
        let mut parts = Parts::default();
        for i in 0..20 {
            parts.records.insert(format!("r{i}"), record(i, true));
        }
        assert!(ended_records(&parts, &[]).is_empty());
    }

    #[test]
    fn a_run_counts_every_connection_and_its_record_reads_them_by_page() {
        let conn = |i: u64| Conn {
            host: format!("h{}.example", i % 50),
            port: 443,
            proto: "tls".into(),
            attributed: true,
            failed: false,
            sent: 1,
            recv: 1,
            at: Some(SystemTime::UNIX_EPOCH + Duration::from_secs(i)),
        };
        let record = |id: &str, n: u64| Record { id: id.into(), live: true, conns: (0..n).map(conn).collect(), ..Default::default() };
        let mut parts = Parts { focus: vec!["page-record".into()], ..Default::default() };
        parts.records.insert("page-record".into(), record("page-record", 5000));
        parts.records.insert("opened-record".into(), Record { live: false, ..record("opened-record", 1000) });
        let mut w = World::default();
        publish(&mut parts, &mut w, Change::Auxiliary);
        assert_eq!(w.net.sources.iter().map(|s| s.events).collect::<Vec<_>>(), [5000]);
        assert_eq!(w.net.log.len(), 5000);
        assert_eq!(w.net.log.back().unwrap().at, SystemTime::UNIX_EPOCH);
        // The opened record lists a page, then as many as its reader scrolled to.
        *PIN.lock().unwrap() = Some("opened-record".into());
        publish(&mut parts, &mut w, Change::Auxiliary);
        // Both sources reach the same 50 hosts. Share the destinations, never their traffic.
        assert_eq!((w.net.dests.len(), w.net.links.len()), (50, 100));
        for (src, conns) in [(0, 100), (1, 20)] {
            let links: Vec<_> = w.net.links.iter().filter(|link| link.src == src).collect();
            assert_eq!(links.len(), 50);
            assert!(links.iter().enumerate().all(|(dst, link)| link.dst == dst && link.conns == conns));
        }
        let opened = |w: &World| w.net.log.iter().filter(|e| e.record == "opened-record").count();
        assert_eq!((w.net.sources[1].events, opened(&w)), (1000, RECORD_PAGE));
        RECORD_ROWS.store(3 * RECORD_PAGE, Ordering::Relaxed);
        publish(&mut parts, &mut w, Change::Auxiliary);
        assert_eq!(opened(&w), 3 * RECORD_PAGE);
        *PIN.lock().unwrap() = None;
        RECORD_ROWS.store(RECORD_PAGE, Ordering::Relaxed);
    }

    #[test]
    fn readiness_needs_positive_evidence_from_every_published_port() {
        assert_eq!(runtime_health(&serde_json::json!({"Status":"Up 2 minutes (unhealthy)"})), ServiceState::Unhealthy);
        assert_eq!(runtime_health(&serde_json::json!({"Status":"Up 2 minutes (healthy)"})), ServiceState::Healthy);
        assert_eq!(runtime_health(&serde_json::json!({"Status":"Up 2 minutes (health: starting)"})), ServiceState::Starting);
        assert_eq!(runtime_health(&serde_json::json!({"Status":"Up 2 minutes"})), ServiceState::Running);
        assert_eq!(loopback_tcp("127.0.0.1:4000->80/tcp, 0.0.0.0:5000->90/tcp, example.org:3->4/tcp, 127.0.0.1:60->60/udp"), [(4000, 80)]);
        let old = SystemTime::UNIX_EPOCH;
        assert_eq!(port_state(old, &[], |_| panic!()), ServiceState::Running);
        assert_eq!(port_state(old, &[1, 2], |_| None), ServiceState::Running);
        assert_eq!(port_state(old, &[1, 2], |_| Some(true)), ServiceState::Reachable);
        assert_eq!(port_state(old, &[1, 2], |p| Some(p == 1)), ServiceState::Unreachable);
        assert_eq!(port_state(SystemTime::now(), &[1], |_| Some(false)), ServiceState::Starting);
    }

    #[test]
    fn dev_server_shows_only_its_own_published_ports_in_project_order() {
        let port = |host: u16| ServePort { address: format!("localhost:{host}"), name: String::new(), port: host, scheme: "http".into() };
        let project = Project { name: "api".into(), serve_ports: vec![port(31000), port(31001), port(31002)], ..Default::default() };
        let server = BoxStat {
            group: "api".into(),
            label: "Dev server".into(),
            role: "session".into(),
            exec: Some("a".into()),
            ..Default::default()
        };
        let controller = BoxStat {
            internal: true,
            exec: Some("a".into()),
            ports: vec![port(31001).address, port(31000).address, port(32000).address],
            ..Default::default()
        };
        let other = BoxStat { internal: true, exec: Some("b".into()), ports: vec![port(31002).address], ..Default::default() };
        let mut boxes = [server, controller, other];
        assign_server_ports(&mut boxes, &[project], &HashMap::new());
        assert_eq!(boxes[0].ports, ["localhost:31000", "localhost:31001"]);
        assert_eq!(boxes[1].ports, ["localhost:32000"]);
        assert_eq!(boxes[2].ports, ["localhost:31002"]);
    }

    /// Found on a real fork (2026-12-18): in a filtered project the address sits on co:op's
    /// helper, and a fork's host ports are not the project's, so Open preview had no address.
    #[test]
    fn a_forks_dev_server_takes_the_addresses_its_run_publishes_for_the_projects_ports() {
        let serve = |host: u16, port: u16| ServePort { address: format!("localhost:{host}"), name: String::new(), port, scheme: "http".into() };
        let project = Project { name: "tally".into(), serve_ports: vec![serve(26222, 8000), serve(26223, 9000)], ..Default::default() };
        let server =
            BoxStat { group: "tally".into(), label: "Dev server".into(), role: "fork probe".into(), exec: Some("a".into()), ..Default::default() };
        let controller = BoxStat {
            internal: true,
            exec: Some("a".into()),
            ports: vec!["localhost:34096".into(), "localhost:34095".into(), "localhost:34097".into()],
            ..Default::default()
        };
        // A fork's box that is not a dev server keeps nothing of its helper's.
        let agent = BoxStat { group: "tally".into(), label: "Command".into(), role: "fork probe".into(), exec: Some("b".into()), ..Default::default() };
        let its_helper = BoxStat { internal: true, exec: Some("b".into()), ports: vec!["localhost:35000".into()], ..Default::default() };
        let said = ["127.0.0.1:34095->8000/tcp", "127.0.0.1:34096->9000/tcp", "127.0.0.1:34097->7000/tcp", "10000/tcp", "x->y"];
        let published = HashMap::from([
            ("a".to_string(), said.iter().filter_map(|p| published_port(p)).collect::<Vec<_>>()),
            ("b".to_string(), vec![("localhost:35000".to_string(), 8000)]),
        ]);
        assert_eq!(published["a"], [("localhost:34095".to_string(), 8000), ("localhost:34096".to_string(), 9000), ("localhost:34097".to_string(), 7000)]);
        let mut boxes = [server, controller, agent, its_helper];
        assign_server_ports(&mut boxes, &[project], &published);
        assert_eq!(boxes[0].ports, ["localhost:34095", "localhost:34096"], "in the project's order");
        assert_eq!(boxes[1].ports, ["localhost:34097"], "a port the project does not serve stays on the helper");
        assert!(boxes[2].ports.is_empty());
        assert_eq!(boxes[3].ports, ["localhost:35000"]);
    }

    #[test]
    fn apple_reports_keep_execution_and_resource_identity() {
        let ports = serde_json::json!({"configuration":{"publishedPorts":[
            {"hostAddress":"127.0.0.1","count":1,"hostPort":1234},
            {"hostAddress":"0.0.0.0","count":1,"hostPort":1235}
        ]}});
        let labels = HashMap::from([("coop.apple.port.1236".into(), "80".into()), ("coop.apple.port.0".into(), "1".into())]);
        assert_eq!(apple_ports(&ports, &labels), ["localhost:1234", "localhost:1236"]);
        assert_eq!(container_log_args("/custom/container", "id")[0], "/custom/container");
        assert_eq!(&container_log_args("/some/bin/container", "id")[1..], ["logs", "--follow", "-n", "300", "id"]);
        assert_eq!(&container_log_args("docker", "id")[1..], ["logs", "--follow", "--tail", "300", "id"]);
        let v = serde_json::json!({"id":"apple-run", "configuration":{"image":{"reference":"coop-box"},"labels":{"coop.execution":"one","comment":"hi,coop.execution=two"}}});
        let (id, _, labels) = box_identity(&v, true);
        assert_eq!(id, "apple-run");
        assert_eq!(labels["coop.execution"], "one");
        let stats =
            serde_json::json!({"memoryUsageBytes":12,"memoryLimitBytes":14,"networkRxBytes":5,"networkTxBytes":2,"cpuUtilization":0.5});
        assert_eq!(box_metrics(&stats, true), ((12., 14.), (5., 2.), 50.0));
    }

    #[test]
    fn a_damaged_container_listing_is_not_an_empty_inventory() {
        assert_eq!(docker_inventory("\n"), Some(vec![]));
        // A label's value with a comma in it is one value, and never a second label.
        let line = "{\"Names\":\"web\",\"Labels\":\"note=x,coop.execution=two\"}\t{\"coop.execution\":\"\",\"com.docker.compose.service\":\"web\"}";
        let rows = docker_inventory(line).unwrap();
        let (name, _, labels) = box_identity(&rows[0], false);
        assert_eq!((name.as_str(), labels.len(), labels["com.docker.compose.service"].as_str()), ("web", 1, "web"));
        assert!(docker_inventory("{\"Names\":\"web\"}\tnot json").is_none());
        assert!(docker_inventory("not json").is_none());
        assert!(docker_inventory("{\"Names\":\"web\"}\ntruncated").is_none());
    }

    #[test]
    fn a_project_in_a_folder_named_tmp_or_private_is_listed() {
        for path in ["/Users/me/tmp/api", "/Users/me/work/private/my app é", "/Users/me/var/folders/api"] {
            assert!(lists(path), "{path}");
        }
        for path in ["/tmp/api", "/private/tmp/api", "/private/var/folders/x/T/api", "/var/folders/x/T/api", "/Users/me/.cache/api", "/Users/me/api-forks/fix"] {
            assert!(!lists(path), "{path}");
        }
    }

    #[test]
    fn stopping_a_loop_tells_none_running_from_no_answer() {
        use std::os::unix::fs::PermissionsExt;
        let dir = std::env::temp_dir().join(format!("coop gui stop é {}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let (coop, here) = (dir.join("coop"), dir.to_string_lossy().into_owned());
        let says = |script: &str| {
            std::fs::write(&coop, format!("#!/bin/sh\n{script}\n")).unwrap();
            std::fs::set_permissions(&coop, std::fs::Permissions::from_mode(0o755)).unwrap();
            signal_loop_with(&coop, &here, libc::SIGTERM)
        };
        assert_eq!(says("echo 'no container runtime' >&2; exit 1"), None);
        assert_eq!(says("echo 'not a document'"), None);
        assert_eq!(says("exec sleep 20"), None, "a coop that hangs");
        assert_eq!(says("echo '{\"loop\":{\"running\":false,\"pid\":1}}'"), Some(false));
        // Never a process group, which a pid of 0 or less names.
        assert_eq!(says("echo '{\"loop\":{\"running\":true,\"pid\":0}}'"), Some(false));
        let mut running = Command::new("/bin/sleep").arg("30").spawn().unwrap();
        assert_eq!(says(&format!("echo '{{\"loop\":{{\"running\":true,\"pid\":{}}}}}'", running.id())), Some(true));
        assert!(!running.wait().unwrap().success(), "it got the signal");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn the_last_day_is_read_again_when_its_runs_change() {
        let secs = |n| Some(Duration::from_secs(n));
        assert!(day_due(None, false, false, false), "nothing was read yet");
        for (moved, live, front, wait) in
            [(true, false, false, 60), (false, true, true, 60), (false, true, false, 300), (false, false, true, 1800)]
        {
            assert!(!day_due(secs(wait), moved, live, front) && day_due(secs(wait + 1), moved, live, front), "{moved} {live} {front}");
        }
        let run = |id: &str, live| NetRun { id: id.into(), ssh_only: None, project: "api".into(), path: "/api".into(), started: SystemTime::now(), live };
        let mut runs = NetRuns::default();
        runs.push(run("a", true));
        runs.push(run("b", false));
        let before = runs_seen(&runs);
        runs.end("a");
        assert_ne!(runs_seen(&runs), before, "a run that ended adds to the day");
    }

    #[test]
    fn an_answered_question_about_a_route_is_no_change() {
        let notice = |kind: i32| [8, 0, 5, kind as u8, 0, 0, 0, 0];
        assert!(!route_moved(&notice(libc::RTM_GET)));
        assert!(route_moved(&notice(libc::RTM_DELETE)) && route_moved(&notice(libc::RTM_NEWADDR)));
        assert!(!route_moved(&[]));
    }

    #[test]
    fn a_pressed_command_that_hangs_is_stopped_with_its_children_and_says_so() {
        let script = |text: &str| {
            let mut cmd = Command::new("/bin/sh");
            cmd.args(["-c", text]);
            cmd
        };
        let within = |cmd, input, secs| pressed_within(own_session(cmd), input, Duration::from_secs(secs), "co:op", true);
        let mark = std::env::temp_dir().join(format!("coop gui pressed é {}", std::process::id()));
        let mut hung = script("(sleep 4; touch \"$MARK\") & echo half; sleep 30");
        hung.env("MARK", &mark);
        let asked = Instant::now();
        let out = within(hung, None, 1).unwrap();
        assert!(asked.elapsed() < Duration::from_secs(10), "the page waited for a command that hung");
        assert_eq!(out.status.code(), Some(TIMED_OUT));
        let said = crate::model::command_failure(&out.stdout, &out.stderr).unwrap();
        assert!(said.contains("did not finish"), "{said}");
        std::thread::sleep(Duration::from_secs(4).saturating_sub(asked.elapsed()) + Duration::from_millis(500));
        assert!(!mark.exists(), "a child of the stopped command went on");

        // More than a pipe holds in each direction, and both streams kept apart.
        let long = "x".repeat(300_000);
        let out = within(script("cat; echo why >&2; exit 3"), Some(long.as_bytes()), 20).unwrap();
        assert_eq!((out.status.code(), out.stdout.len(), out.stderr.as_slice()), (Some(3), long.len(), &b"why\n"[..]));
        // A form the command did not take whole is no success.
        assert!(!within(script("exit 0"), Some(long.as_bytes()), 20).unwrap().status.success());
        // It has no terminal: coop refuses some saves to anyone who could type them.
        assert!(!within(script(": </dev/tty"), None, 20).unwrap().status.success());
    }

    #[test]
    fn a_long_command_gets_a_long_limit() {
        let limit = |args: &str| press_limit(&args.split(' ').collect::<Vec<_>>());
        assert!(limit("tasks add x") < limit("fork review x --json"));
        for long in ["fork merge x", "fork rework x", "fork rm x", "build", "up", "login codex", "loop"] {
            assert!(limit(long) > limit("fork review x"), "{long}");
        }
    }

    #[test]
    fn a_silent_watch_is_ended_only_after_it_beat() {
        let watch = |script: &str| {
            let child = Command::new("/bin/sh").args(["-c", script]).stdin(Stdio::null()).stdout(Stdio::piped()).spawn().unwrap();
            let (mut lines, asked) = (Vec::new(), Instant::now());
            watch_lines(child, Duration::from_secs(2), |line| lines.push(line.to_string()));
            (lines, asked.elapsed())
        };
        let (lines, took) = watch(&format!("echo '{BEAT}'; echo one; exec sleep 30"));
        assert!(lines == ["one"] && took < Duration::from_secs(15), "{lines:?} after {took:?}");
        // A coop that knows no beat is quiet for as long as nothing changes.
        assert_eq!(watch("echo one; sleep 3; echo two").0, ["one", "two"]);
        // Beats alone keep a watch with nothing new.
        assert_eq!(watch(&format!("for i in 1 2 3 4 5 6; do echo '{BEAT}'; sleep .4; done; echo two")).0, ["two"]);
    }

    #[test]
    fn a_container_runtime_that_hangs_does_not_stop_the_reader() {
        use std::os::unix::fs::PermissionsExt;
        let dir = std::env::temp_dir().join(format!("coop gui hung é {}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        std::thread::scope(|scope| {
            for name in ["docker", "container"] {
                let program = dir.join(name);
                // `exec`, so the stopped process is the one that sleeps.
                std::fs::write(&program, "#!/bin/sh\nexec sleep 20\n").unwrap();
                std::fs::set_permissions(&program, std::fs::Permissions::from_mode(0o755)).unwrap();
                for measured in [false, true] {
                    let program = program.clone();
                    scope.spawn(move || {
                        let known = HashMap::from([("coop-a".to_string(), Seen::default())]);
                        let asked = Instant::now();
                        assert!(engine_rows(&program.to_string_lossy(), measured.then_some(&known)).is_none(), "{name}");
                        assert!(asked.elapsed() < Duration::from_secs(15), "{name} held the reader");
                    });
                }
            }
        });
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn external_output_keeps_utf8_and_replaces_invalid_bytes() {
        assert_eq!(output_text("Résumé".as_bytes().to_vec()), "Résumé");
        assert_eq!(output_text(vec![b'a', 0xff, b'b']), "a�b");
    }

    #[test]
    fn status_requests_prioritize_the_selection_and_keep_one_follow_up() {
        let mut reads = StatusReads::default();
        for path in ["a", "b", "c", "d", "d", "e"] {
            reads.request(path.into(), false);
        }
        for expected in ["a", "b", "c"] {
            assert_eq!(reads.take().as_deref(), Some(expected));
        }
        reads.request("e".into(), true);
        reads.request("a".into(), true);
        reads.request("a".into(), false);
        assert!(reads.take().is_none());
        reads.active.remove("b");
        assert_eq!(reads.take().as_deref(), Some("e"));
        reads.active.remove("a");
        assert_eq!(reads.take().as_deref(), Some("a"));
        reads.active.remove("e");
        assert_eq!(reads.take().as_deref(), Some("d"));
        assert!(reads.waiting.is_empty());
    }

    #[test]
    fn inventory_precedes_samples_without_faking_usage_or_overwriting_good_readings() {
        let mut parts = Parts::default();
        let known = HashMap::from([
            ("coop-web".into(), Seen { label: "Web".into(), ports: vec!["localhost:8000".into()], ..Default::default() }),
            ("coop-api".into(), Seen { health: ServiceState::Starting, ..Default::default() }),
        ]);
        first_inventory(&mut parts, "docker", &known);
        assert_eq!(parts.boxes.len(), 2);
        assert_eq!(parts.boxes[0].service_state, ServiceState::Starting);
        assert_eq!(parts.boxes[1].container, "coop-web");
        assert_eq!(parts.boxes[1].ports, ["localhost:8000"]);
        assert!(!parts.boxes_loaded && parts.boxes.iter().all(|b| b.stats_missing));
        assert!(parts.inventory_at.is_none());
        // A container can exit while Docker is taking the first sample.
        let mut known = known;
        known.remove("coop-web");
        first_inventory(&mut parts, "docker", &known);
        assert_eq!(parts.boxes.len(), 1);
        parts.boxes[0].stats_missing = false;
        parts.boxes[0].mem = 55;
        parts.boxes_loaded = true;
        first_inventory(&mut parts, "docker", &known);
        assert_eq!(parts.boxes[0].mem, 55);
        assert!(parts.boxes_loaded && !parts.boxes[0].stats_missing);
    }

    #[test]
    fn missing_stats_stay_on_boxes_and_a_stopped_runtime_is_said_once() {
        let mut parts = Parts { boxes: vec![BoxStat { stats_missing: true, ..Default::default() }], ..Default::default() };
        let mut w = World::default();
        parts.note("usage", Some("Usage unavailable.".into()));
        publish(&mut parts, &mut w, Change::Auxiliary);
        assert!(w.boxes[0].stats_missing);
        assert!(!w.runtime_down);
        assert_eq!(w.notes, ["Usage unavailable."]);
        parts.note("docker", Some("Runtime unavailable.".into()));
        publish(&mut parts, &mut w, Change::Auxiliary);
        assert!(w.runtime_down);
        assert_eq!(w.notes, ["Usage unavailable."]);
    }

    #[test]
    fn equal_questions_of_two_tasks_name_their_tasks() {
        let ask = |id: &str, detail: &str| Need {
            kind: NeedKind::Decision,
            title: "Which fruit?".into(),
            project: "atlas".into(),
            detail: detail.into(),
            since: None,
            action: "Answer",
            argv: Vec::new(),
            task: Some(id.into()),
            fork: None,
        };
        let mut needs = vec![
            ask("one", "Pick a color"),
            ask("two", "Pick a color"),
            ask("three", "Pick a size"),
            Need { project: "other".into(), ..ask("four", "Pick a color") },
            Need { kind: NeedKind::Reply, ..ask("five", "Pick a color") },
            ask("six", "Pick a color"),
        ];
        tell_apart(&mut needs, |n| n.task.clone());
        assert_eq!(
            needs.iter().map(|n| n.detail.as_str()).collect::<Vec<_>>(),
            ["Blocks: one", "Blocks: two", "Pick a size", "Pick a color", "Pick a color", "Blocks: six"]
        );
    }

    #[test]
    fn an_offline_mac_is_said_once_and_its_quieted_notes_return_with_the_network() {
        assert!(!route_says_offline(true, "   route to: default\n  interface: en0\n"));
        assert!(route_says_offline(false, ""));
        assert!(route_says_offline(true, "   route to: default\n"));
        assert!(network_failure("curl: (6) Could not resolve host: api.example.com"));
        assert!(!network_failure("Usage unavailable."));
        let mut parts = Parts::default();
        let mut w = World::default();
        parts.note("usage", Some("Usage unavailable.".into()));
        parts.offline = true;
        publish(&mut parts, &mut w, Change::Auxiliary);
        assert!(w.offline);
        assert!(w.notes.is_empty(), "{:?}", w.notes);
        parts.offline = false;
        publish(&mut parts, &mut w, Change::Auxiliary);
        assert!(!w.offline);
        assert_eq!(w.notes, ["Usage unavailable."]);
    }

    #[test]
    fn a_nearly_full_disk_waits_in_needs_you_until_there_is_room_again() {
        // The file system answers for a real folder; a missing one is left out, not read as full.
        let dir = std::env::temp_dir();
        assert!(free_disk(&[&dir]).is_some());
        assert_eq!(free_disk::<&str>(&["/missing/coop-gui-disk"]), None);
        // The fullest disk read counts. Fixed figures: the real disk changes between two reads.
        assert_eq!(fullest([Some(9), None, Some(5)].into_iter()), Some(5));
        assert_eq!(fullest([None, Some(0)].into_iter()), Some(0));
        assert_eq!(fullest([None, None].into_iter()), None);

        let disk = |w: &World| w.needs.iter().filter(|n| n.kind == NeedKind::Disk).map(|n| n.title.clone()).collect::<Vec<_>>();
        let mut parts = Parts { free_disk: Some(LOW_DISK_BYTES - 1), ..Default::default() };
        let mut w = World::default();
        publish(&mut parts, &mut w, Change::Auxiliary);
        assert_eq!(disk(&w), ["This Mac is low on disk space: 9\u{a0}GB free"]);
        let need = w.needs.iter().find(|n| n.kind == NeedKind::Disk).unwrap();
        assert_eq!((need.detail.as_str(), need.action, need.argv.is_empty()), ("Agents stop when the disk is full", "Open storage settings", true));
        // At the mark it is enough; space that was not read yet says nothing.
        for free in [Some(LOW_DISK_BYTES), Some(LOW_DISK_BYTES * 8), None] {
            parts.free_disk = free;
            publish(&mut parts, &mut w, Change::Auxiliary);
            assert!(disk(&w).is_empty(), "{free:?}");
        }
        parts.free_disk = Some(400_000_000);
        publish(&mut parts, &mut w, Change::Auxiliary);
        assert_eq!(disk(&w), ["This Mac is low on disk space: 0.4\u{a0}GB free"]);
    }

    #[test]
    fn unapproved_mcp_servers_and_dependencies_wait_in_needs_you() {
        let path = "/missing/coop-gui-unapproved";
        let part = ProjectPart {
            project: Project { path: path.into(), name: "web".into(), ..Default::default() },
            unsigned: false,
            commits: vec![],
            unlanded: vec![],
            running: vec![],
            history_stale: false,
            log: vec![],
            log_head: String::new(),
            log_more: false,
        };
        let live = Arc::new(Live {
            shared: Arc::new(Shared::default()),
            parts: Mutex::new(Parts { projects: vec![part], ..Default::default() }),
            coop: PathBuf::new(),
            watching: Mutex::new(HashSet::new()),
            reads: Mutex::default(),
            snapshots: Mutex::default(),
        });
        let mut status = json!({"project": path, "version": 2, "queues": [{"counts": {"todo": 0}}], "unapproved": ["uses", "mcp"]});
        assert!(apply_status(&live, path, &status.to_string(), false));
        let snapshot = || live.parts.lock().unwrap().projects[0].project.clone();
        assert_eq!(snapshot().unapproved, ["uses", "mcp"]);
        assert!(snapshot().waits_for_approval());
        assert!(!snapshot().live_status);
        // A read that could not look keeps what the last one saw.
        status["unapproved"] = Value::Null;
        status["problems"] = json!(["approvals: unreadable"]);
        assert!(apply_status(&live, path, &status.to_string(), false));
        assert_eq!(snapshot().unapproved, ["uses", "mcp"]);
        let approval = |live: &Live| {
            let mut w = World::default();
            let mut parts = live.parts.lock().unwrap();
            // The test changes a project in place, not through the reads that mark it changed.
            parts.built = None;
            publish(&mut parts, &mut w, Change::Auxiliary);
            w.needs.into_iter().filter(|n| n.kind == NeedKind::Approval).map(|n| (n.title, n.action)).collect::<Vec<_>>()
        };
        assert_eq!(approval(&live), [("Dependencies and MCP servers are not approved".to_string(), "Review")]);
        // With access waiting too, its row covers them: the panel shows every part.
        live.parts.lock().unwrap().projects[0].project.policy = Some(Policy {
            attention: "Network rules changed since your last approval. New runs wait".into(),
            pending: Some(Pending::default()),
            ..Default::default()
        });
        assert_eq!(approval(&live), [("Network rules changed since your last approval".to_string(), "Review")]);
        // The offer of service rules comes after them in the panel, so their row stands for both.
        live.parts.lock().unwrap().projects[0].project.policy = Some(Policy {
            attention: "Services need network rules. No box starts".into(),
            services_need_rules: true,
            ..Default::default()
        });
        assert_eq!(approval(&live), [("Dependencies and MCP servers are not approved".to_string(), "Review")]);
    }

    fn empty_project(path: &str) -> Arc<Live> {
        let part = ProjectPart {
            project: Project { path: path.into(), ..Default::default() },
            unsigned: false,
            commits: vec![],
            unlanded: vec![],
            running: vec![],
            history_stale: false,
            log: vec![],
            log_head: String::new(),
            log_more: false,
        };
        Arc::new(Live {
            shared: Arc::new(Shared::default()),
            parts: Mutex::new(Parts { projects: vec![part], ..Default::default() }),
            coop: PathBuf::new(),
            watching: Mutex::new(HashSet::new()),
            reads: Mutex::default(),
            snapshots: Mutex::default(),
        })
    }

    /// The status lines coop's watch prints when a checkout's HEAD moves reach the worktrees' rows,
    /// with no worktree selected and long before the readers' own pass.
    #[test]
    fn a_worktrees_count_follows_main_and_its_own_commits_without_being_selected() {
        let (dir, git) = scratch_repo("worktree-follows");
        let dir = dir.canonicalize().unwrap();
        let repo = dir.to_str().unwrap();
        git(&["commit", "-q", "--allow-empty", "-m", "Base"]);
        // A real change each: Git takes two empty commits for one patch.
        let commit = |tree: &str, name: &str| {
            std::fs::write(dir.join(tree).join(format!("{name}.txt")), name).unwrap();
            git(&["-C", tree, "add", "."]);
            git(&["-C", tree, "commit", "-q", "-m", name]);
        };
        let trees = ["one", "two"].map(|name| {
            git(&["worktree", "add", "-q", "--detach", name]);
            commit(name, name);
            dir.join(name).to_str().unwrap().to_string()
        });
        let live = empty_project(repo);
        for path in &trees {
            let mut parts = live.parts.lock().unwrap();
            let mut row = empty_project(path).parts.lock().unwrap().projects.remove(0);
            row.project.worktree_of = worktree_of(path);
            parts.projects.push(row);
            drop(parts);
            read_worktree(&live, path);
        }
        let status = |path: &str| {
            let head = git(&["-C", path, "rev-parse", "HEAD"]);
            let line = json!({"project": path, "version": 2, "queues": [], "branch": {"name": "main", "head": head, "ahead": [], "behind": 0}});
            assert!(apply_status(&live, path, &line.to_string(), true));
        };
        let missing = || -> Vec<Vec<String>> {
            let parts = live.parts.lock().unwrap();
            let rows = parts.projects.iter().filter_map(|p| p.project.worktree.as_ref());
            rows.map(|w| w.missing.iter().map(|c| c.subject.clone()).collect()).collect()
        };
        let becomes = |want: &[&[&str]]| {
            let started = Instant::now();
            while missing() != want && started.elapsed() < Duration::from_secs(10) {
                std::thread::sleep(Duration::from_millis(20));
            }
            assert_eq!(missing(), want);
        };
        for path in [repo, &trees[0], &trees[1]] {
            status(path);
        }
        becomes(&[&["one"], &["two"]]);
        // Main takes the first worktree's commit. Nothing is pushed, so there is no ahead list to go by.
        git(&["merge", "-q", "--ff-only", &git(&["-C", "one", "rev-parse", "HEAD"])]);
        status(repo);
        becomes(&[&[], &["two"]]);
        // A commit made in a worktree shows on its own row.
        commit("one", "more");
        status(&trees[0]);
        becomes(&[&["more"], &["two"]]);
        std::fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn archive_preview_preserves_identifiers_and_cannot_replace_a_full_status() {
        let path = "/missing/coop-preview";
        let live = empty_project(path);
        let snapshot = || live.parts.lock().unwrap().projects[0].project.clone();
        let preview = json!({
            "project":path, "version":2, "queues":[{"counts":{"todo":1,"done":2}}],
            "generated_at":"2026-12-25T01:00:00Z", "unapproved":["mcp"],
            "tasks":[{"id":"same", "state":"todo", "queue_label":"app", "waits_on":"earlier"}],
            "loading_archive":["earlier","same"]
        });
        let line = preview.to_string();
        // A cache replay is never a source of partial data.
        assert!(!apply_status(&live, path, &line, false));
        assert!(apply_status(&live, path, &line, true));
        let p = snapshot();
        assert!(p.loaded && p.archive_loading && !p.live_status && p.waits_for_approval());
        assert_eq!(p.counts, [1, 0, 0, 2]);
        assert_eq!(p.tasks[0].id, "app/same");
        assert!(p.tasks[0].waits.is_none());
        assert!(live.snapshots.lock().unwrap().is_empty());
        let full = json!({
            "project":path, "version":2, "queues":[{"counts":{"done":1}}],
            "generated_at":"2026-12-25T00:00:00Z", "tasks":[{"id":"older", "state":"done"}]
        });
        assert!(apply_status(&live, path, &full.to_string(), false));
        assert!(!apply_status(&live, path, &line, true));
        assert!(!snapshot().archive_loading);
        assert_eq!(snapshot().tasks[0].id, "older");
    }

    #[test]
    fn wrong_project_and_failed_reads_cannot_overwrite_a_valid_queue() {
        let path = "/missing/coop-gui-test";
        let live = empty_project(path);
        let mut status = json!({"project":path,"version":2,"queues":[
            {"counts":{"todo":3,"done":48}}, {"error":"offline","counts":{"done":7}}
        ]});
        let snapshot = || live.parts.lock().unwrap().projects[0].project.clone();
        status_interrupted(&live, path);
        assert!(!snapshot().loaded && snapshot().task_warning.is_some());
        let unreadable = json!({"project":path,"version":2,"queues":[{"error":"offline","counts":{"todo":0}}]});
        assert!(apply_status(&live, path, &unreadable.to_string(), false));
        assert!(!snapshot().loaded && snapshot().task_warning.is_some());
        assert!(apply_status(&live, path, &status.to_string(), false));
        assert_eq!(snapshot().counts, [3, 0, 0, 48]);
        assert!(snapshot().task_warning.is_some());
        assert!(apply_status(&live, path, &unreadable.to_string(), false));
        assert_eq!(snapshot().counts, [3, 0, 0, 48]);
        status["queues"] = json!([]);
        status["problems"] = json!(["tasks: offline"]);
        assert!(apply_status(&live, path, &status.to_string(), false));
        assert!(snapshot().loaded && snapshot().task_warning.unwrap().contains("last successful read"));
        status["problems"] = json!([]);
        status["queues"] = json!([{"counts":{"todo":3,"done":48}}]);
        status["generated_at"] = json!("2026-12-12T18:01:03.9Z");
        // A project where no loop has run has no start time: its first start shows its build.
        assert!(!snapshot().loop_ran && snapshot().first_loop());
        status["loop"] = json!({"running":true,"started_at":"2026-12-12T18:00:00Z"});
        assert!(apply_status(&live, path, &status.to_string(), false));
        assert!(snapshot().loop_ran && !snapshot().first_loop());
        status_interrupted(&live, path);
        status_interrupted(&live, path);
        assert_eq!(snapshot().status_problems.len(), 1);
        assert_eq!(snapshot().counts, [3, 0, 0, 48]);
        assert!(apply_status(&live, path, &status.to_string(), false));
        assert!(snapshot().task_warning.is_none() && snapshot().status_problems.is_empty());
        status["generated_at"] = json!("2026-12-12T18:01:03.899999999Z");
        status["loop"] = json!(null);
        assert!(!apply_status(&live, path, &status.to_string(), false));
        assert_eq!(snapshot().background_loop, Some(true));
        status["project"] = json!("/other");
        assert!(!apply_status(&live, path, &status.to_string(), false));
        assert_eq!(snapshot().counts, [3, 0, 0, 48]);
    }

    #[test]
    fn a_branch_with_no_commit_yet_is_not_offered_for_a_push() {
        let (dir, git) = scratch_repo("unborn-branch");
        git(&["remote", "add", "origin", "https://github.com/example/repo.git"]);
        let path = dir.to_string_lossy().into_owned();
        let read = |branch: Value| {
            let part = ProjectPart {
                project: Project { path: path.clone(), ..Default::default() },
                unsigned: false,
                commits: vec![],
                unlanded: vec![],
                running: vec![],
                history_stale: false,
                log: vec![],
                log_head: String::new(),
                log_more: false,
            };
            let live = Arc::new(Live {
                shared: Arc::new(Shared::default()),
                parts: Mutex::new(Parts { projects: vec![part], ..Default::default() }),
                coop: PathBuf::new(),
                watching: Mutex::new(HashSet::new()),
                reads: Mutex::default(),
                snapshots: Mutex::default(),
            });
            let status = json!({"project":path,"version":2,"queues":[],"branch":branch});
            assert!(apply_status(&live, &path, &status.to_string(), false));
            let parts = live.parts.lock().unwrap();
            parts.projects[0].project.branch.clone().unwrap()
        };
        let unborn = read(json!({"name":"main","unborn":true,"ahead":[],"behind":0}));
        assert_eq!(unborn.name, "main");
        assert_eq!(unborn.publish_remote(), Err("No commits yet, so there is nothing to push"));
        assert_eq!(read(json!({"name":"main","ahead":[],"behind":0})).publish_remote(), Ok("origin"));
        std::fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn a_status_read_lists_each_tasks_screenshots_with_their_marks() {
        let root = std::env::temp_dir().join(format!("coop-gui-shots-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&root);
        let task = root.join(".agent/tasks/99_done/2026-12-14-a-task");
        std::fs::create_dir_all(task.join("screenshots/login")).unwrap();
        for name in ["before.png", "v1.png"] {
            std::fs::write(task.join("screenshots/login").join(name), name).unwrap();
        }
        let path = root.to_string_lossy().into_owned();
        let part = ProjectPart {
            project: Project { path: path.clone(), ..Default::default() },
            unsigned: false,
            commits: vec![],
            unlanded: vec![],
            running: vec![],
            history_stale: false,
            log: vec![],
            log_head: String::new(),
            log_more: false,
        };
        let live = Arc::new(Live {
            shared: Arc::new(Shared::default()),
            parts: Mutex::new(Parts { projects: vec![part], ..Default::default() }),
            coop: PathBuf::new(),
            watching: Mutex::new(HashSet::new()),
            reads: Mutex::default(),
            snapshots: Mutex::default(),
        });
        let status = json!({"project":path,"version":2,"queues":[{"counts":{"done":1}}],"tasks":[
            {"state":"done","id":"2026-12-14-a-task","path":task,"screenshots":["login/v1.png","login/before.png"]}
        ]});
        assert!(apply_status(&live, &path, &status.to_string(), false));
        let shots = {
            let parts = live.parts.lock().unwrap();
            let more = &parts.projects[0].project.tasks[0].more;
            assert_eq!(more.panel.as_deref(), Some(more.shots.as_slice()));
            more.shots.clone()
        };
        let at = |name: &str| task.join("screenshots/login").join(name).to_string_lossy().into_owned();
        assert_eq!(
            shots,
            vec![
                Shot { path: at("before.png"), key: shot_key(&at("before.png")) },
                Shot { path: at("v1.png"), key: shot_key(&at("v1.png")) },
            ]
        );
        assert!(shots.iter().all(|s| s.key.is_some()));
        let _ = std::fs::remove_dir_all(&root);
    }

    #[test]
    fn missing_pricing_and_limits_do_not_become_zero_usage() {
        let (providers, total, _) = parse_usage(
            r#"{"accounts":[{"agent":"codex","account":"a","limits_error":"offline","spend_30_days":{"available":false,"usd":0}}]}"#,
        );
        assert_eq!(total, None);
        assert_eq!(providers[0].subtotal, None);
        let merged = merge_accounts(&providers, providers.clone());
        assert!(merged[0].accounts[0].facts.iter().any(|(_, v)| v == "offline"));
    }
}
