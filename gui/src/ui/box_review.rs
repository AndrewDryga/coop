//! The review lives only as long as its private coop build process. The
//! approved build continues in a normal read-only console.
use super::*;
use std::io::{BufRead, BufReader, Read, Write};
use std::os::fd::OwnedFd;
use std::os::unix::process::CommandExt;
use std::process::{ChildStdin, Command, Stdio};

pub struct Review {
    pub project: String,
    dir: String,
    pub id: Arc<()>,
    pub files: Option<Files>,
    pub changed: bool,
    waiting: bool,
    pub submitting: bool,
    pub error: Option<String>,
    pub output: Option<Arc<Console>>,
    pub opened: bool,
}

pub struct Files {
    pub changes: Vec<crate::approve::FileChange>,
    pub folder: String,
    pub external: bool,
    pub more: u64,
    token: String,
    input: Option<ChildStdin>,
}

enum Update {
    Ready(Files),
    Changed,
    Started(Arc<Console>),
    Failed(String, Option<Arc<Console>>),
}

impl Files {
    fn parse(doc: serde_json::Value, input: Option<ChildStdin>) -> Option<Self> {
        let token = doc["token"].as_str()?;
        let folder = doc["directory"].as_str()?;
        let changes = crate::approve::group_changes(&doc);
        if token.is_empty() || !token.bytes().all(|b| b.is_ascii_alphanumeric()) || !folder.starts_with('/') || changes.is_empty() {
            return None;
        }
        Some(Self {
            changes,
            folder: folder.into(),
            external: doc["external"].as_bool()?,
            more: doc["more"].as_u64()?,
            token: token.into(),
            input,
        })
    }
}

/// How long coop may take to list the build files. An approved or expired review is answered
/// within coop's own 10 minutes, so its second answer gets twice this.
const ANSWER: Duration = Duration::from_secs(if cfg!(test) { 3 } else { 10 * 60 });

/// The next line coop prints, and the pipe for the one after. None when none came in `limit`. The
/// thread that reads is left to end with the pipe, which a process coop started can hold open.
fn next_line<R: BufRead + Send + 'static>(mut output: R, limit: Duration) -> std::io::Result<Option<(String, R)>> {
    let (send, line) = std::sync::mpsc::channel();
    std::thread::spawn(move || {
        let mut text = String::new();
        let read = output.read_line(&mut text);
        let _ = send.send(read.map(|_| (text, output)));
    });
    line.recv_timeout(limit).ok().transpose()
}

/// Stops the coop of a review and what it started. Asked first, so it removes what it made.
fn stop(console: &Console) {
    let signal = |signal| {
        // SAFETY: kill only sends a signal, to the group coop leads.
        unsafe { libc::kill(-console.pid, signal) };
    };
    signal(libc::SIGTERM);
    let asked = std::time::Instant::now();
    while asked.elapsed() < Duration::from_secs(3) && console.text.lock().unwrap_or_else(|e| e.into_inner()).exit.is_none() {
        std::thread::sleep(Duration::from_millis(20));
    }
    signal(libc::SIGKILL);
}

fn run(coop: std::path::PathBuf, project: &str, dir: &str, waiting: bool, send: &async_channel::Sender<Update>) -> std::io::Result<()> {
    let mut child = Command::new(coop)
        .args(["build", "--review-json"])
        .args(waiting.then_some("--waiting"))
        .current_dir(dir)
        .env("PATH", live::child_path())
        .env("COOP_DESKTOP_STARTUP", "1")
        .env("NO_COLOR", "1")
        .process_group(0)
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()?;
    let output = BufReader::new(child.stdout.take().unwrap().take(16 << 20));
    let input = child.stdin.take();
    let stderr = std::fs::File::from(OwnedFd::from(child.stderr.take().unwrap()));
    let console = Arc::new(Console {
        label: box_label(project),
        title: "coop build".into(),
        login: None,
        dir: dir.into(),
        pid: child.id() as i32,
        follows: false,
        asks_nothing: true.into(),
        text: Default::default(),
        keys: Default::default(),
        operation: Default::default(),
        stops: None,
        work: Default::default(),
    });
    let text = console.text.clone();
    let checkout = dir.to_owned();
    std::thread::spawn(move || {
        live::read_terminal(child, stderr, &text);
        live::reread(&checkout);
    });
    let late = |what: &str, limit: Duration| {
        stop(&console);
        let why = format!("{what} took more than {} minutes, so the app stopped co:op.", limit.as_secs().div_ceil(60));
        let _ = send.send_blocking(Update::Failed(why, Some(console.clone())));
    };
    let Some((line, output)) = next_line(output, ANSWER)? else {
        late("Listing the build files", ANSWER);
        return Ok(());
    };
    let review = serde_json::from_str(&line).ok().and_then(|doc| Files::parse(doc, input));
    if let Some(files) = review {
        if send.send_blocking(Update::Ready(files)).is_err() {
            return Ok(());
        }
        let Some((line, _)) = next_line(output, 2 * ANSWER)? else {
            late("Answering the review", 2 * ANSWER);
            return Ok(());
        };
        let update = match line.trim() {
            "\"building\"" => Update::Started(console),
            "\"changed\"" => Update::Changed,
            "\"closed\"" => Update::Failed("This review expired. Review the files again.".into(), None),
            _ => Update::Failed("The build could not start.".into(), Some(console)),
        };
        let _ = send.send_blocking(update);
    } else {
        let _ = send.send_blocking(Update::Failed("Could not read the build files.".into(), Some(console)));
    }
    Ok(())
}

impl Shell {
    pub fn review_box(&mut self, project: &str, dir: &str, waiting: bool, cx: &mut Context<Self>) {
        self.open_box_review(project.into(), dir.into(), waiting, false, cx);
    }

    fn open_box_review(&mut self, project: String, dir: String, waiting: bool, changed: bool, cx: &mut Context<Self>) {
        if let Some(console) = self.active_console(&box_label(&project), &dir) {
            self.build_review = None;
            return self.show_console(console, cx);
        }
        self.approval_folds.clear();
        self.scroll("build-files").handle.set_offset(gpui::point(px(0.), px(0.)));
        let id = Arc::new(());
        let mut review = Review {
            project: project.clone(),
            dir: dir.clone(),
            id: id.clone(),
            files: None,
            waiting,
            changed,
            submitting: false,
            error: None,
            output: None,
            opened: false,
        };
        if self.mode == Mode::Demo {
            review.files = Files::parse(
                serde_json::json!({
                    "token":"demo", "directory":"/demo", "external":false, "more":0,
                    "changes":[{"path_display":".agent/Dockerfile", "operation":"edit", "diff":[
                        {"kind":"context","text":"FROM node:22-alpine"},
                        {"kind":"context","text":"WORKDIR /app"},
                        {"kind":"context","text":"COPY package*.json ./"},
                        {"kind":"remove","text":"RUN npm install"},
                        {"kind":"add","text":"RUN npm ci"},
                        {"kind":"context","text":"COPY . ."}]},
                        {"path_display":".dockerignore", "operation":"edit", "diff":[
                        {"kind":"context","text":"node_modules"}, {"kind":"add","text":"coverage"}]}]
                }),
                None,
            );
            self.build_review = Some(review);
            cx.notify();
            return;
        }
        self.build_review = Some(review);
        cx.notify();
        let (send, updates) = async_channel::unbounded();
        std::thread::spawn(move || {
            if let Err(e) = run(live::find("coop"), &project, &dir, waiting, &send) {
                let _ = send.send_blocking(Update::Failed(e.to_string(), None));
            }
        });
        cx.spawn(async move |this, cx| {
            while let Ok(update) = updates.recv().await {
                if this
                    .update(cx, |this, cx| {
                        let active = this.build_review.as_mut().filter(|r| Arc::ptr_eq(&r.id, &id));
                        if let Update::Started(console) = update {
                            if active.is_some() {
                                this.build_review = None;
                            }
                            this.box_attempt = Some(console.dir.clone());
                            this.consoles.push(console);
                        } else if let Some(review) = active {
                            match update {
                                Update::Ready(files) => review.files = Some(files),
                                Update::Failed(error, output) => {
                                    review.output = output;
                                    review.files = None;
                                    review.error = Some(error);
                                    review.submitting = false;
                                }
                                Update::Changed => this.refresh_box_review(true, cx),
                                Update::Started(_) => unreachable!(),
                            }
                        }
                        cx.notify();
                    })
                    .is_err()
                {
                    break;
                }
            }
        })
        .detach();
    }

    pub fn refresh_box_review(&mut self, changed: bool, cx: &mut Context<Self>) {
        if let Some(old) = self.build_review.take() {
            self.open_box_review(old.project, old.dir, old.waiting, changed, cx);
        }
    }

    pub fn show_build_files(&mut self, cx: &mut Context<Self>) {
        if self.mode == Mode::Demo {
            return self.say("Simulated build files.", cx);
        }
        let Some(review) = self.build_review.as_ref() else { return };
        let Some(files) = &review.files else { return };
        let id = review.id.clone();
        let folder = files.folder.clone();
        cx.spawn(async move |this, cx| {
            let opened = cx
                .background_executor()
                .spawn(async move { Command::new("/usr/bin/open").arg(folder).status().is_ok_and(|s| s.success()) })
                .await;
            let _ = this.update(cx, |this, cx| {
                if let Some(r) = this.build_review.as_mut().filter(|r| Arc::ptr_eq(&r.id, &id)) {
                    if opened {
                        r.opened = true;
                    } else {
                        this.warn("Could not open the saved folder.", cx);
                    }
                    cx.notify();
                }
            });
        })
        .detach();
    }

    pub fn answer_build_click(&mut self, click: &gpui::ClickEvent, id: &Arc<()>, cx: &mut Context<Self>) {
        if click.click_count() != 1 {
            return;
        }
        let Some(r) = self.build_review.as_mut().filter(|r| Arc::ptr_eq(&r.id, id) && !r.submitting) else { return };
        let Some(files) = r.files.as_mut().filter(|f| !f.external || r.opened) else { return };
        if self.mode == Mode::Demo {
            self.build_review = None;
            return self.say("Simulated build. No files changed.", cx);
        }
        if let Some(mut input) = files.input.take() {
            r.submitting = true;
            if writeln!(input, "{}", files.token).is_err() {
                self.refresh_box_review(true, cx);
            }
            cx.notify();
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn build_rows_use_file_diffs_without_accepting_an_access_review() {
        let mut doc = json!({"token":"ABC234","directory":"/private/snapshot","external":false,"more":0,
            "changes":[{"path_display":".agent/Dockerfile","operation":"edit",
                        "diff":[{"kind":"remove","text":"old"},{"kind":"add","text":"new"}]},
                       {"path_display":"a.txt","operation":"delete"}]});
        let files = Files::parse(doc.clone(), None).unwrap();
        assert_eq!(files.changes.len(), 2);
        assert_eq!(files.changes[0].rows.iter().map(|r| r.mark).collect::<String>(), "-+");
        assert_eq!(files.changes[1].rows[0].text, "No longer included in the build.");
        for key in ["token", "directory", "changes", "external", "more"] {
            let mut bad = doc.clone();
            bad[key] = serde_json::Value::Null;
            assert!(Files::parse(bad, None).is_none());
        }
        doc["token"] = "a\nb".into();
        assert!(Files::parse(doc, None).is_none());
    }

    /// The panel gets an answer from a coop that never lists the files, and that coop is stopped
    /// with what it started, even when one of its programs keeps the pipe open.
    #[test]
    fn a_review_whose_coop_hangs_is_stopped_and_says_so() {
        let dir = std::env::temp_dir().join(format!("coop gui build é {}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let coop = dir.join("coop");
        std::fs::write(&coop, "#!/bin/sh\necho $$ >pid\n(sleep 40; touch late) &\nsleep 40\n").unwrap();
        std::fs::set_permissions(&coop, std::os::unix::fs::PermissionsExt::from_mode(0o755)).unwrap();
        let (send, updates) = async_channel::unbounded();
        let at = dir.to_string_lossy().into_owned();
        let asked = std::time::Instant::now();
        run(coop, "api", &at, false, &send).unwrap();
        assert!(asked.elapsed().as_secs() < 30, "the panel waited {:?} for a coop that hung", asked.elapsed());
        let Ok(Update::Failed(why, Some(console))) = updates.try_recv() else { panic!("no reason was given") };
        assert!(why.starts_with("Listing the build files took more than "), "{why}");
        // The process and its children are gone, and the console says it ended.
        let pid: i32 = std::fs::read_to_string(dir.join("pid")).unwrap().trim().parse().unwrap();
        while asked.elapsed().as_secs() < 35 && console.text.lock().unwrap().exit.is_none() {
            std::thread::sleep(std::time::Duration::from_millis(20));
        }
        assert!(console.text.lock().unwrap().exit.is_some());
        // SAFETY: signal 0 only asks whether the group still has a process.
        assert_ne!(unsafe { libc::kill(-pid, 0) }, 0, "a child of the stopped coop went on");
        let _ = std::fs::remove_dir_all(&dir);
    }
}
