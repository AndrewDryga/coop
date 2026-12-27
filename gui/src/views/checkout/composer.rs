use super::*;
use draft::Purpose;
use std::sync::Weak;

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

fn generate(
    dir: &str,
    project: &str,
    target: String,
    snapshot: &Snapshot,
    selection: &Selection,
    request: &Weak<()>,
) -> anyhow::Result<String> {
    anyhow::ensure!(request.strong_count() > 0, "Cancelled");
    let patch = checkout::draft_patch(dir, snapshot, selection)?;
    let paths: Vec<_> = selection.keys().map(|&i| &snapshot.files[i].path).collect();
    let payload = serde_json::json!({"target":target,"paths":paths,"patch":patch});
    draft::run_draft(project, payload, request)
}

impl Shell {
    pub(in crate::views) fn cancel_commit_draft(&mut self) {
        if let Some(r) = &mut self.checkout {
            r.drafting = None;
        }
    }

    pub(in crate::views) fn draft_checkout_message(&mut self, target: String, cx: &mut Context<Self>) {
        let requested = target.clone();
        let Some(r) = &mut self.checkout else { return };
        if r.drafting.is_some()
            || r.checked.is_empty()
            || r.loading
            || self.checkout_writing
            || !r.message.read(cx).content.trim().is_empty()
        {
            return;
        }
        let selection = r.checked.clone();
        let snapshot = r.snapshot.clone();
        let field = r.message.clone();
        let dir = r.dir.clone();
        let project = r.fork.as_ref().map_or_else(|| dir.clone(), |f| f.parent.clone());
        let request = Arc::downgrade(r.drafting.insert(Arc::new(())));
        r.error = None;
        let demo = self.mode == Mode::Demo;
        cx.spawn(async move |this, cx| {
            let (ticket, chosen) = (snapshot.clone(), selection.clone());
            let worker = request.clone();
            let result = if demo {
                cx.background_executor().timer(Duration::from_millis(1800)).await;
                Ok("Increase the request limit to ten per minute".to_string())
            } else {
                cx.background_executor().spawn(async move { generate(&dir, &project, target, &snapshot, &selection, &worker) }).await
            };
            let _ = this.update(cx, |this, cx| {
                // An old reply must not end a replacement request.
                if request.strong_count() == 0 {
                    return;
                }
                let same_model = {
                    let w = this.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                    Purpose::Commit.target(this, &w).as_ref() == Some(&requested)
                };
                let Some(r) = this.checkout.as_mut().filter(|r| r.message == field) else { return };
                r.drafting = None;
                if same_model
                    && !this.checkout_writing
                    && r.checked == chosen
                    && Arc::ptr_eq(&ticket, &r.snapshot)
                    && field.read(cx).content.trim().is_empty()
                {
                    match result {
                        Ok(text) => {
                            field.update(cx, |f, cx| f.set_text(&text, cx));
                            r.generated = Some(text);
                        }
                        Err(e) => r.error = Some((super::Failed::Draft, format!("{e:#}"))),
                    }
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }
}

/// Why Commit cannot be pressed now, the first cause that holds, or `None` when it can.
fn commit_held(git_busy: bool, nothing_staged: bool, drafting: bool, no_message: bool) -> Option<&'static str> {
    if git_busy {
        Some("Wait for Git to finish.")
    } else if nothing_staged {
        Some("Stage a file or a hunk first.")
    } else if drafting {
        Some("Wait for the message draft.")
    } else if no_message {
        Some("Enter a message.")
    } else {
        None
    }
}

pub(super) fn card(shell: &Shell, r: &Review, w: &World, disabled: bool, cx: &mut Context<Shell>) -> Div {
    let empty = r.message.read(cx).content.trim().is_empty();
    let label = if !r.discarding.is_empty() {
        "Discarding…".into()
    } else if r.checked.is_empty() {
        "Nothing staged".into()
    } else {
        // Not "staged": Git's index is left as it is, and may hold other files.
        // A rename with both of its paths in the commit counts as one file, as its row does.
        let mut counted = std::borrow::Cow::Borrowed(&r.checked);
        for (new, old) in &r.feed.pairs {
            if counted.contains_key(new) && counted.contains_key(old) {
                counted.to_mut().remove(old);
            }
        }
        format!("{} in this commit", summary(&counted))
    };
    let held = if r.checked.is_empty() {
        Some("Stage a file or a hunk first.")
    } else if disabled {
        Some("Wait for Git to finish.")
    } else if !empty {
        Some("Clear the message to generate a new draft.")
    } else {
        None
    };
    let tools = Purpose::Commit
        .tools(shell, w, held, r.drafting.as_ref(), cx)
        .child(num(label).ml(px(theme::SPACE_4)).type_sm().text_color(if disabled { theme::muted() } else { theme::body() }))
        // While a message is drafted, the field says so beside what it is drafted from.
        .when(r.drafting.is_some(), |d| {
            d.child(
                div()
                    .flex()
                    .flex_none()
                    .items_center()
                    .gap(px(theme::SPACE_6))
                    .ml(px(theme::SPACE_8))
                    .type_sm()
                    .text_color(theme::working())
                    .child(crate::charts::working(Glyph::Ai, theme::ICON_SM, theme::working()))
                    .child("Writing a message…"),
            )
        });
    let actions = if let Some(why) = commit_held(disabled, r.checked.is_empty(), r.drafting.is_some(), empty) {
        idle_button("checkout-commit", "Commit", why)
    } else {
        button("checkout-commit", "Commit", true)
            .tipped("Signs and commits only the selected files and hunks.\nRuns git commit.")
            .on_click(cx.listener(|this, _, _, cx| this.write_checkout(Edit::Commit, cx)))
    };
    crate::pieces::compose_card(r.message.clone(), Some(tools.children(crate::voice::tools(shell, 9, cx))), actions, 8.).flex_none()
}

#[cfg(test)]
mod tests {
    use super::commit_held;

    #[test]
    fn commit_says_the_cause_that_holds_it() {
        assert_eq!(commit_held(true, true, true, true), Some("Wait for Git to finish."));
        assert_eq!(commit_held(false, true, false, true), Some("Stage a file or a hunk first."));
        assert_eq!(commit_held(false, false, true, true), Some("Wait for the message draft."));
        assert_eq!(commit_held(false, false, false, true), Some("Enter a message."));
        assert_eq!(commit_held(false, false, false, false), None);
    }
}
