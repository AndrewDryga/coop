//! Local operational history. Only call with fixed labels, counts or exit codes.
//! Never persist arguments, terminal output, prompts or credentials.
use crate::{files, live, model::fmt_ago, theme, ui::*};
use gpui::{Context, Div, FontWeight, div, prelude::*, px};
use serde::{Deserialize, Serialize};
use std::{
    collections::VecDeque,
    fs,
    os::unix::fs::DirBuilderExt,
    path::Path,
    sync::{Mutex, OnceLock, mpsc},
    time::{Duration, SystemTime, UNIX_EPOCH},
};

const MAX: usize = 160;
#[derive(Serialize, Deserialize, Clone)]
struct Entry {
    at: u64,
    project: String,
    step: String,
    seconds: f64,
    detail: String,
}
static LOG: Mutex<VecDeque<Entry>> = Mutex::new(VecDeque::new());
static WRITE: OnceLock<mpsc::SyncSender<Entry>> = OnceLock::new();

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
            let path = home().ok().map(|d| d.join("recent.json"));
            if let Some(p) = path.as_ref()
                && p.symlink_metadata().is_ok_and(|m| m.is_file() && m.len() < 512 * 1024)
                && let Ok(bytes) = fs::read(p)
                && let Ok(mut old) = serde_json::from_slice::<VecDeque<Entry>>(&bytes)
            {
                old.truncate(MAX);
                *LOG.lock().unwrap_or_else(|e| e.into_inner()) = old;
            }
            while let Ok(item) = rx.recv() {
                let snapshot = {
                    let mut rows = LOG.lock().unwrap_or_else(|e| e.into_inner());
                    rows.push_front(item);
                    for next in rx.try_iter() {
                        rows.push_front(next);
                    }
                    rows.truncate(MAX);
                    rows.clone()
                };
                crate::changes::wake();
                if let Some(p) = path.as_ref()
                    && let Ok(json) = serde_json::to_string(&snapshot)
                {
                    let _ = files::replace(p, &json);
                }
            }
        });
        tx
    })
}

pub fn note(project_dir: &str, step: &str, elapsed_secs: f64, detail: &str) {
    if cfg!(test) {
        return;
    }
    let project = Path::new(project_dir).file_name().and_then(|s| s.to_str()).unwrap_or("Coop");
    let _ = writer().try_send(Entry {
        at: SystemTime::now().duration_since(UNIX_EPOCH).unwrap_or_default().as_secs(),
        project: project.chars().take(96).collect(),
        step: step.chars().take(96).collect(),
        seconds: elapsed_secs.max(0.),
        detail: detail.chars().take(160).collect(),
    });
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
    if let Some(high) = pressure() {
        if *previous != Some(high) {
            note("", "Memory pressure", 0., if high { "High · pausing spare agents" } else { "Normal" });
            *previous = Some(high);
        }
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
        _ => "Coop command",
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
        self.diagnostics_open = true;
        cx.notify();
    }
}

pub fn render(shell: &Shell, cx: &mut Context<Shell>) -> Div {
    let all = shell.diagnostic_steps;
    let rows = LOG.lock().unwrap_or_else(|e| e.into_inner()).clone();
    let mut page = div()
        .flex_1()
        .min_h_0()
        .flex()
        .flex_col()
        .px(px(24.))
        .gap(px(12.))
        .child(
            div()
                .flex()
                .items_center()
                .gap(px(12.))
                .child(button("diagnostic-back", if shell.setup.is_some() || shell.page != Page::Boxes { "Back" } else { "Back to Boxes" }, false).on_click(cx.listener(|this, _, _, cx| {
                    this.diagnostics_open = false;
                    cx.notify();
                })))
                .child(div().font_weight(FontWeight::SEMIBOLD).child("Local diagnostics"))
                .child(div().flex_1())
                .child(button("diagnostic-details", if all { "Hide startup steps" } else { "Show startup steps" }, false).on_click(
                    cx.listener(|this, _, _, cx| {
                        this.diagnostic_steps = !this.diagnostic_steps;
                        cx.notify();
                    }),
                )),
        )
        .child(div().text_color(theme::muted()).child("Last 160 events on this device across all projects"));
    let mut list = div().id("diagnostics-history").flex_1().min_h_0().overflow_y_scroll();
    for (index, (to, queue)) in shell.queues.lines().enumerate() {
        use crate::queue::To;
        if queue.paused.is_none() || queue.items.is_empty() {
            continue;
        }
        let (project, task) = match to {
            To::Agent(project) => (project.clone(), String::new()),
            To::Fork(project, fork) => (project.clone(), format!("fork:{fork}")),
            To::Task(project, task) => (project.clone(), task.clone()),
        };
        let qty = queue.items.len();
        list = list.child(
            div()
                .flex()
                .items_center()
                .gap(px(12.))
                .py(px(8.))
                .child(div().flex_1().min_w_0().clipped(format!("{project} · {qty} queued · paused")))
                .child(button(("recovered-chat", index), "Review messages", false).on_click(cx.listener(move |this, _, _, cx| {
                    this.open_talk(&project, &task, cx);
                }))),
        );
    }
    for (index, command) in shell.consoles.iter().enumerate() {
        if !command.text.try_lock().is_ok_and(|t| t.quiet_reported && t.exit.is_none()) {
            continue;
        }
        let command = command.clone();
        list = list.child(
            div()
                .flex()
                .items_center()
                .gap(px(12.))
                .py(px(8.))
                .child(div().flex_1().min_w_0().clipped(format!("{} · no recent output", command.label)))
                .child(button(("quiet-command", index), "View terminal", false).on_click(cx.listener(move |this, _, _, cx| {
                    this.show_console(command.clone(), cx);
                }))),
        );
    }
    let mut count = 0;
    for event in rows {
        if !all
            && (event.detail == "Step finished"
                || (event.step != "Agent startup" && matches!(event.detail.as_str(), "Ready" | "Stopped" | "Failed")))
        {
            continue;
        }
        count += 1;
        let elapsed = if event.seconds > 0. { format!("{:.2}s", event.seconds) } else { String::new() };
        let failed = event.detail.contains("exit ")
            || event.detail.to_lowercase().contains("fail")
            || event.detail.contains("error")
            || event.detail.starts_with("High");
        list = list.child(
            div()
                .flex()
                .items_center()
                .gap(px(12.))
                .py(px(10.))
                .border_b_1()
                .border_color(theme::rule())
                .child(
                    div()
                        .w(px(84.))
                        .text_color(theme::muted())
                        .child(fmt_ago(UNIX_EPOCH.checked_add(Duration::from_secs(event.at)).unwrap_or(UNIX_EPOCH))),
                )
                .child(div().w(px(145.)).clipped(event.project))
                .child(div().flex_1().min_w_0().clipped(event.step))
                .child(div().w(px(82.)).font_family(theme::MONO).child(elapsed))
                .child(div().flex_1().min_w_0().text_color(if failed { theme::amber() } else { theme::muted() }).clipped(event.detail)),
        );
    }
    if count == 0 {
        page = page.child(div().text_color(theme::muted()).child("No events recorded yet."));
    }
    page.child(list)
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn arguments_and_project_commands_never_enter_the_event_name() {
        assert_eq!(command(&["coop".into(), "up".into(), "--serve".into(), "private".into()]), "Dev server");
        assert_eq!(command(&["private".into()]), "Terminal command");
    }
}
