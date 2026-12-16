use super::*;
use crate::live;
use std::process::{Command, Stdio};

pub(super) fn summary(selection: &Selection) -> String {
    let files = selection.values().filter(|p| matches!(p, Pick::File)).count();
    let hunks = selection
        .values()
        .map(|p| match p {
            Pick::Hunks { ids, .. } => ids.len(),
            Pick::File => 0,
        })
        .sum::<usize>();
    let mut parts = Vec::new();
    if files > 0 {
        parts.push(if files == 1 { "1 file".into() } else { format!("{files} files") });
    }
    if hunks > 0 {
        parts.push(if hunks == 1 { "1 hunk".into() } else { format!("{hunks} hunks") });
    }
    parts.join(" and ")
}

fn generate(dir: &str, target: String, snapshot: &Snapshot, selection: &Selection) -> anyhow::Result<String> {
    let patch = checkout::draft_patch(dir, snapshot, selection)?;
    let paths: Vec<_> = selection.keys().map(|&i| &snapshot.files[i].path).collect();
    let payload = serde_json::json!({"target":target,"paths":paths,"patch":patch});
    let mut child = Command::new(live::find("coop"))
        .arg("__desktop-commit-message")
        .current_dir(dir)
        .env("PATH", live::child_path())
        .env("NO_COLOR", "1")
        .env("COOP_NO_UPDATE_CHECK", "1")
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()?;
    let sent = serde_json::to_writer(child.stdin.take().unwrap(), &payload);
    let out = child.wait_with_output()?;
    if !out.status.success() {
        anyhow::bail!(
            "{}",
            crate::model::command_failure(&out.stdout, &out.stderr).unwrap_or_else(|| "Check the selected agent and try again.".into())
        );
    }
    sent?;
    let message: String = serde_json::from_slice(&out.stdout)?;
    anyhow::ensure!(!message.trim().is_empty(), "The agent returned an empty message.");
    Ok(message)
}

fn draft_target(shell: &Shell, dir: &str) -> String {
    let (agent, (account, model, effort, _)) = shell.pick_of(1, dir);
    if shell.is_preset(dir, &agent) {
        return String::new();
    }
    crate::model::run_spec(&agent, model.as_deref(), effort.as_deref(), account.as_deref())
}

impl Shell {
    fn draft_checkout_message(&mut self, cx: &mut Context<Self>) {
        let Some(dir) = self.checkout.as_ref().map(|r| &r.dir) else { return };
        let target = draft_target(self, dir);
        let Some(r) = &mut self.checkout else { return };
        if r.drafting
            || r.checked.is_empty()
            || r.pending.is_some()
            || self.checkout_writing
            || !r.message.read(cx).text().trim().is_empty()
        {
            return;
        }
        let selection = r.checked.clone();
        let snapshot = r.snapshot.clone();
        let field = r.message.clone();
        let dir = r.dir.clone();
        r.drafting = true;
        r.error = None;
        let demo = self.mode == Mode::Demo;
        cx.spawn(async move |this, cx| {
            let (ticket, chosen) = (snapshot.clone(), selection.clone());
            let result = cx
                .background_executor()
                .spawn(async move {
                    if demo {
                        Ok("Increase the request limit to ten per minute".to_string())
                    } else {
                        generate(&dir, target, &snapshot, &selection)
                    }
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                let Some(r) = this.checkout.as_mut().filter(|r| r.message == field) else { return };
                r.drafting = false;
                if !this.checkout_writing
                    && r.pending.is_none()
                    && r.checked == chosen
                    && Arc::ptr_eq(&ticket, &r.snapshot)
                    && field.read(cx).text().trim().is_empty()
                {
                    match result {
                        Ok(text) => {
                            field.update(cx, |f, cx| f.set_text(&text, cx));
                            r.generated = Some(text);
                        }
                        Err(e) => r.error = Some(format!("{e:#}")),
                    }
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }
}

pub(super) fn card(shell: &Shell, r: &Review, disabled: bool, cx: &mut Context<Shell>) -> Div {
    let empty = r.message.read(cx).text().trim().is_empty();
    let target = draft_target(shell, &r.dir);
    let label = if r.checked.is_empty() { "Select files or hunks".into() } else { format!("{} selected", summary(&r.checked)) };
    let tools = div()
        .flex()
        .items_center()
        .min_w_0()
        .gap(px(10.))
        .pl(px(6.))
        .child(icon("commit", 15., theme::muted()))
        .child(num(label).text_size(px(12.)).text_color(if disabled { theme::muted() } else { theme::body() }))
        .child(div().w(px(1.)).h(px(14.)).bg(theme::rule()))
        .child(if r.drafting {
            busy_button("drafting", "Drafting")
        } else {
            let enabled = !disabled && empty;
            let hint = if disabled {
                "Select files or hunks first.".into()
            } else if !empty {
                "Clear the message to generate a new draft.".into()
            } else {
                format!(
                    "Send only the selected changes to {} for an editable draft.",
                    if target.is_empty() { "the first signed-in provider" } else { &target }
                )
            };
            action_if("generate-commit", enabled)
                .h(px(28.))
                .px(px(6.))
                .rounded(px(6.))
                .flex()
                .items_center()
                .gap(px(6.))
                .text_size(px(12.5))
                .font_weight(FontWeight::MEDIUM)
                .text_color(if enabled { theme::body() } else { theme::muted() })
                .child(icon("sparkles", 14., if enabled { theme::amber() } else { theme::muted() }))
                .child("Generate message")
                .tooltip(tip(hint))
                .when(enabled, |d| {
                    d.hover(|s| s.bg(theme::white(0.06))).on_click(cx.listener(|this, _, _, cx| this.draft_checkout_message(cx)))
                })
        });
    let actions = div()
        .flex()
        .flex_none()
        .items_center()
        .gap(px(10.))
        .child(
            action_if("ask-discard", !disabled)
                .h(px(28.))
                .px(px(9.))
                .flex()
                .items_center()
                .rounded(px(7.))
                .text_size(px(12.5))
                .font_weight(FontWeight::MEDIUM)
                .text_color(if disabled { theme::muted() } else { theme::danger() })
                .child("Discard…")
                .when(!disabled, |d| {
                    d.hover(|s| s.bg(theme::alpha(theme::danger(), 0.1))).on_click(cx.listener(|this, _, _, cx| {
                        if let Some(r) = &this.checkout {
                            this.confirm_checkout_discard(r.checked.clone(), cx);
                        }
                    }))
                }),
        )
        .child(if disabled || empty {
            idle_button("checkout-commit", "Commit", "Select files or hunks and enter a message.")
        } else {
            button("checkout-commit", "Commit", true)
                .tooltip(tip("Commit only the selected files and hunks."))
                .on_click(cx.listener(|this, _, _, cx| this.write_checkout(false, cx)))
        });
    super::super::tasks::compose_card(r.message.clone(), Some(tools), actions, 8.).flex_none()
}
