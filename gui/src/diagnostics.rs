//! Local operational history. Only call with fixed labels, counts or exit codes.
//! Never persist arguments, terminal output, prompts or credentials.
mod view;
pub use view::{View, render};

use crate::{files, live, model::Op, ui::Shell};
use gpui::Context;
use serde::{Deserialize, Serialize};
use std::{
    collections::VecDeque,
    fs,
    os::unix::fs::DirBuilderExt,
    path::Path,
    sync::{
        Arc, LazyLock, Mutex, OnceLock, Weak,
        atomic::{AtomicBool, AtomicUsize, Ordering},
        mpsc,
    },
    time::{Instant, SystemTime, UNIX_EPOCH},
};

const MAX: usize = 160;

// A log is only reachable while its exact source is still in memory.
// Neither the reference nor any of its output goes into recent.json.
#[derive(Clone)]
pub enum Source {
    Terminal(Weak<Mutex<live::ConsoleText>>),
    Startup { thread: usize, started: Instant },
    Operation(Weak<Op>),
}

// Several events can share a timestamp. Keep row identity across inserts and sorts.
fn next_id() -> usize {
    static NEXT: AtomicUsize = AtomicUsize::new(1);
    NEXT.fetch_add(1, Ordering::Relaxed)
}

#[derive(Serialize, Deserialize, Clone)]
struct Entry {
    #[serde(skip, default = "next_id")]
    id: usize,
    #[serde(skip)]
    source: Option<Source>,
    at: u64,
    project: String,
    step: String,
    seconds: f64,
    detail: String,
    /// One step of an agent's startup ended, apart from the startup's own total.
    #[serde(default, skip_serializing_if = "is_false")]
    phase: bool,
    /// The sentence the window showed for a failure, for this session only: it can quote a
    /// command's output, a path or an argument, so it is never written to the history.
    #[serde(skip)]
    said: Option<String>,
}

fn is_false(on: &bool) -> bool {
    !on
}
// Scrolling only needs a handle to the current snapshot. Only the writer mutates history.
static LOG: LazyLock<Mutex<Arc<VecDeque<Entry>>>> = LazyLock::new(Default::default);
static WRITE: OnceLock<mpsc::SyncSender<Entry>> = OnceLock::new();
// A window on simulated data (the demo, the self-test, a screenshot) keeps its events in memory.
// Its staged failures once landed in this Mac's history as rows such as "Failed · A".
static SIMULATED: AtomicBool = AtomicBool::new(false);

/// Keeps this window's events in memory only: it shows simulated data.
pub fn simulate() {
    SIMULATED.store(true, Ordering::Relaxed);
}

/// The history file this window reads and writes, or none when it shows simulated data.
fn history_file() -> Option<std::path::PathBuf> {
    if SIMULATED.load(Ordering::Relaxed) {
        return None;
    }
    home().ok().map(|d| d.join("recent.json"))
}

fn home() -> std::io::Result<std::path::PathBuf> {
    let dir = live::state_dir().join("diagnostics");
    fs::DirBuilder::new().recursive(true).mode(0o700).create(&dir)?;
    if !dir.symlink_metadata()?.is_dir() {
        return Err(std::io::Error::other("Invalid diagnostics directory"));
    }
    Ok(dir)
}

fn writer() -> &'static mpsc::SyncSender<Entry> {
    WRITE.get_or_init(|| {
        let (tx, rx) = mpsc::sync_channel::<Entry>(MAX);
        std::thread::spawn(move || {
            let path = history_file();
            if let Some(p) = path.as_ref()
                && p.symlink_metadata().is_ok_and(|m| m.is_file() && m.len() < 512 * 1024)
                && let Ok(bytes) = fs::read(p)
                && let Ok(mut old) = serde_json::from_slice::<VecDeque<Entry>>(&bytes)
            {
                old.truncate(MAX);
                *LOG.lock().unwrap_or_else(|e| e.into_inner()) = Arc::new(old);
                crate::changes::wake();
            }
            while let Ok(item) = rx.recv() {
                let snapshot = {
                    let mut log = LOG.lock().unwrap_or_else(|e| e.into_inner());
                    let rows = Arc::make_mut(&mut log);
                    rows.push_front(item);
                    for next in rx.try_iter() {
                        rows.push_front(next);
                    }
                    rows.truncate(MAX);
                    log.clone()
                };
                crate::changes::wake();
                if let Some(p) = path.as_ref()
                    && let Ok(json) = serde_json::to_string(&*snapshot)
                {
                    let _ = files::replace(p, &json);
                }
            }
        });
        tx
    })
}

pub fn note(project_dir: &str, step: &str, elapsed_secs: f64, detail: &str) {
    record(project_dir, step, elapsed_secs, detail, None);
}

pub fn record(project_dir: &str, step: &str, elapsed_secs: f64, detail: &str, source: Option<Source>) {
    send(Entry { source, ..entry(project_dir, step, elapsed_secs, detail) });
}

/// The end of one step of an agent's startup, which the Startup steps tab lists apart from the
/// startup's total.
pub fn record_phase(project_dir: &str, step: &str, elapsed_secs: f64, detail: &str, source: Source) {
    send(Entry { source: Some(source), phase: true, ..entry(project_dir, step, elapsed_secs, detail) });
}

/// A failure the window showed while the person was `doing` something: "Failed" when a command
/// ran, "Warning" for a problem the app found itself. Only those words reach the history; `said`,
/// the sentence on screen, stays in this session's row.
pub fn failure(project_dir: &str, doing: &str, command_ran: bool, said: &str) {
    send(failure_entry(project_dir, doing, command_ran, said));
}

fn failure_entry(project_dir: &str, doing: &str, command_ran: bool, said: &str) -> Entry {
    let ended = if command_ran { "Failed" } else { "Warning" };
    Entry { said: Some(said.chars().take(400).collect()), ..entry(project_dir, doing, 0., ended) }
}

fn entry(project_dir: &str, step: &str, elapsed_secs: f64, detail: &str) -> Entry {
    let project = Path::new(project_dir).file_name().and_then(|s| s.to_str()).unwrap_or("co:op");
    Entry {
        id: next_id(),
        source: None,
        at: SystemTime::now().duration_since(UNIX_EPOCH).unwrap_or_default().as_secs(),
        project: project.chars().take(96).collect(),
        step: step.chars().take(96).collect(),
        seconds: elapsed_secs.max(0.),
        detail: detail.chars().take(160).collect(),
        phase: false,
        said: None,
    }
}

fn send(entry: Entry) {
    if cfg!(test) {
        return;
    }
    let _ = writer().try_send(entry);
}

/// Simulated events for the demo's Diagnostics page: repeated readings, failures, warnings,
/// timed steps and startup phases, so each tab and the details panel have something to show.
/// Held in memory only; nothing is written to this Mac's diagnostics file. The failed project
/// checks keep `checks`, the output of a console, so their row opens it.
pub fn stage_demo_events(checks: &Arc<Mutex<live::ConsoleText>>) {
    let now = SystemTime::now().duration_since(UNIX_EPOCH).unwrap_or_default().as_secs();
    // (minutes ago, project, step, seconds, detail), newest first.
    let rows: [(u64, &str, &str, f64, &str); 14] = [
        (1, "co:op", "Memory pressure", 0., "High · 91% used"),
        (2, "co:op", "Memory pressure", 0., "High · 91% used"),
        (3, "co:op", "Memory pressure", 0., "High · 89% used"),
        (6, "atlas-api", "Agent startup", 14.2, "Ready"),
        (6, "atlas-api", "Pull image", 9.8, "Step finished"),
        (6, "atlas-api", "Start container", 3.1, "Step finished"),
        (9, "ledger", "Project checks", 61.4, "Failed · exit 2"),
        (14, "orbit-web", "Loop", 90., "No output · review terminal"),
        (22, "dispatch", "Merge", 12.7, "Finished"),
        (31, "atlas-api", "ACP connection", 4.6, "Connection failed"),
        (48, "co:op", "Window reopened", 0., "Checking running containers and messages"),
        (55, "ledger", "Agent startup", 31.9, "Ready"),
        (70, "orbit-web", "Fork command", 2.2, "Incomplete · 1 of 2 forks read"),
        (95, "co:op", "Docker recovery", 18.5, "Normal"),
    ];
    let entries = rows
        .iter()
        .map(|&(ago, project, step, seconds, detail)| Entry {
            id: next_id(),
            source: (step == "Project checks").then(|| Source::Terminal(Arc::downgrade(checks))),
            at: now.saturating_sub(ago * 60),
            project: project.into(),
            step: step.into(),
            seconds,
            detail: detail.into(),
            phase: detail == "Step finished",
            said: None,
        })
        .collect();
    *LOG.lock().unwrap_or_else(|e| e.into_inner()) = Arc::new(entries);
    crate::changes::wake();
}

// A live window holds this lock. A marker left behind without a lock identifies
// an unclean shutdown, even if the OS already reused that process's PID.
pub struct Session {
    file: fs::File,
    pub recovering: bool,
}
impl Session {
    pub fn begin() -> Option<Session> {
        use std::io::Write;
        use std::os::{fd::AsRawFd, unix::fs::OpenOptionsExt};
        if cfg!(test) {
            return None;
        }
        let _ = writer();
        let mut file = fs::OpenOptions::new()
            .read(true)
            .write(true)
            .create(true)
            .truncate(false)
            .mode(0o600)
            .custom_flags(libc::O_NOFOLLOW | libc::O_NONBLOCK)
            .open(home().ok()?.join("session"))
            .ok()?;
        // SAFETY: file owns the descriptor for the lifetime of the call.
        if !file.metadata().ok()?.is_file() || unsafe { libc::flock(file.as_raw_fd(), libc::LOCK_EX | libc::LOCK_NB) } != 0 {
            return None;
        }
        let recovering = file.metadata().ok()?.len() != 0;
        file.write_all(b"1").ok()?;
        Some(Session { file, recovering })
    }

    pub fn finish(self) {
        let _ = self.file.set_len(0);
    }
}

#[cfg(target_os = "macos")]
fn pressure() -> Option<bool> {
    let mut level = 0_u32;
    let mut size = std::mem::size_of_val(&level);
    // SAFETY: the output buffer and its length remain valid during the read-only query.
    let status = unsafe {
        libc::sysctlbyname(
            c"kern.memorystatus_vm_pressure_level".as_ptr(),
            (&mut level as *mut u32).cast(),
            &mut size,
            std::ptr::null_mut(),
            0,
        )
    };
    (status == 0 && size == 4).then_some(level > 1)
}
#[cfg(target_os = "linux")]
fn pressure() -> Option<bool> {
    let raw = fs::read_to_string("/proc/meminfo").ok()?;
    let value = |key: &str| raw.lines().find_map(|s| s.strip_prefix(key))?.split_whitespace().next()?.parse::<u64>().ok();
    let available = value("MemAvailable:")?;
    Some(available < value("MemTotal:")? / 10)
}
#[cfg(not(any(target_os = "linux", target_os = "macos")))]
fn pressure() -> Option<bool> {
    None
}

pub fn check_memory(previous: &mut Option<bool>) {
    if let Some(high) = pressure()
        && *previous != Some(high)
    {
        note("", "Memory pressure", 0., if high { "High · pausing spare agents" } else { "Normal" });
        *previous = Some(high);
    }
}

pub fn command(argv: &[String]) -> &'static str {
    if argv.first().map(String::as_str) != Some("coop") {
        return "Terminal command";
    }
    match argv.get(1).map(String::as_str) {
        Some("up") if argv.iter().any(|s| s == "--serve") => "Dev server",
        Some("up") => "Service startup",
        Some("build") => "Box build",
        Some("approve") => "Network approval",
        Some("loop") => "Loop",
        Some("fork") => "Fork command",
        Some("down") => "Stop services",
        _ => "co:op command",
    }
}

impl Shell {
    pub fn show_logs(&mut self, cx: &mut Context<Self>) {
        match home() {
            Ok(dir) => {
                let recent = dir.join("recent.json");
                cx.reveal_path(if recent.is_file() { &recent } else { &dir });
            }
            Err(_) => self.warn("Could not open the local diagnostics folder.", cx),
        }
    }

    pub fn show_diagnostics(&mut self, cx: &mut Context<Self>) {
        self.dismiss_transient_controls();
        self.diagnostics.open = true;
        cx.notify();
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn history_keeps_only_event_metadata_and_does_not_retain_logs() {
        let output = Arc::new(Mutex::new(live::ConsoleText::default()));
        let entry = Entry {
            id: next_id(),
            source: Some(Source::Terminal(Arc::downgrade(&output))),
            at: 42,
            project: "one".into(),
            step: "Box build".into(),
            seconds: 1.5,
            detail: "Finished".into(),
            phase: false,
            said: None,
        };
        let stored = serde_json::to_value(&entry).unwrap();
        assert_eq!(stored, serde_json::json!({"at":42,"project":"one","step":"Box build","seconds":1.5,"detail":"Finished"}));
        let restored: Entry = serde_json::from_value(stored).unwrap();
        assert!(restored.source.is_none());
        assert_ne!(restored.id, entry.id);
        assert_eq!(Arc::strong_count(&output), 1);
    }

    #[test]
    fn a_failure_keeps_none_of_its_message_in_the_history_and_shows_it_this_session() {
        let marker = "ghp_MARKER0123456789";
        let said = format!("Could not push to https://x:{marker}@github.com/a/b.git from /Users/someone/secret");
        let failed = failure_entry("/Users/someone/project", "Push", true, &said);
        let stored = serde_json::to_string(&failed).unwrap();
        for absent in [marker, "github.com", "/Users", "Could not"] {
            assert!(!stored.contains(absent), "{absent} reached the history: {stored}");
        }
        assert_eq!(serde_json::from_str::<serde_json::Value>(&stored).unwrap()["detail"], "Failed");
        assert_eq!(failed.said.as_deref(), Some(said.as_str()), "this session's row keeps the sentence");
        let restored: Entry = serde_json::from_str(&stored).unwrap();
        assert!(restored.said.is_none() && !restored.phase);
        assert_eq!(failure_entry("", "App message", false, "x").detail, "Warning");
        // A startup step's end is told by its kind, which the history keeps.
        let step = Entry { phase: true, ..entry("/p/one", "Preparing the box", 1., "Failed") };
        assert!(serde_json::from_str::<Entry>(&serde_json::to_string(&step).unwrap()).unwrap().phase);
    }

    #[test]
    fn a_simulated_window_neither_reads_nor_writes_this_macs_history() {
        // Only the simulated side: the other would make the real folder.
        simulate();
        assert!(history_file().is_none());
    }

    #[test]
    fn arguments_and_project_commands_never_enter_the_event_name() {
        assert_eq!(command(&["coop".into(), "up".into(), "--serve".into(), "private".into()]), "Dev server");
        assert_eq!(command(&["private".into()]), "Terminal command");
    }
}
