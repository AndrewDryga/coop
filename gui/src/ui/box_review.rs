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

fn run(project: &str, dir: &str, waiting: bool, send: &async_channel::Sender<Update>) -> std::io::Result<()> {
    let mut child = Command::new(live::find("coop"))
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
    let mut output = BufReader::new(child.stdout.take().unwrap().take(16 << 20));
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
    let mut line = String::new();
    output.read_line(&mut line)?;
    let review = serde_json::from_str(&line).ok().and_then(|doc| Files::parse(doc, input));
    if let Some(files) = review {
        if send.send_blocking(Update::Ready(files)).is_err() {
            return Ok(());
        }
        line.clear();
        output.read_line(&mut line)?;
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
            if let Err(e) = run(&project, &dir, waiting, &send) {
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
}
