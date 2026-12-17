use super::*;
use crate::live;
use std::process::{Child, Command, Output, Stdio};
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

// Only the composer owns the strong reference. Closing it or pressing Stop
// cancels the child even while a provider is starting. Drain both pipes so
// neither can block shutdown. Only this worker reaps the process.
fn wait_for_draft(mut child: Child, request: &Weak<()>) -> std::io::Result<Output> {
    use std::io::Read;
    let mut stdout = child.stdout.take().unwrap();
    let mut stderr = child.stderr.take().unwrap();
    let mut out = Vec::new();
    let mut err = Vec::new();
    let status = std::thread::scope(|scope| {
        scope.spawn(|| stdout.read_to_end(&mut out));
        scope.spawn(|| stderr.read_to_end(&mut err));
        loop {
            if let Some(status) = child.try_wait()? {
                return Ok::<_, std::io::Error>(status);
            }
            if request.strong_count() == 0 {
                // SAFETY: this child has not been reaped. Signal the CLI
                // alone so it can stop the box and remove its temporary files.
                unsafe { libc::kill(child.id() as i32, libc::SIGTERM) };
                return child.wait();
            }
            std::thread::sleep(Duration::from_millis(40));
        }
    })?;
    Ok(Output { status, stdout: out, stderr: err })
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
    run_draft(project, payload, request)
}

pub(in crate::views) fn run_draft(project: &str, payload: serde_json::Value, request: &Weak<()>) -> anyhow::Result<String> {
    anyhow::ensure!(request.strong_count() > 0, "Cancelled");
    let mut child = Command::new(live::find("coop"))
        .arg("__desktop-commit-message")
        .current_dir(project)
        .env("PATH", live::child_path())
        .env("NO_COLOR", "1")
        .env("COOP_NO_UPDATE_CHECK", "1")
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()?;
    let sent = serde_json::to_writer(child.stdin.take().unwrap(), &payload);
    let out = wait_for_draft(child, request)?;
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

pub(super) const MENU: &str = "commit-message-model";

struct Choice {
    provider: String,
    model: Option<String>,
    target: Option<String>,
}

fn choice(saved: Option<(String, Option<String>)>, providers: &[crate::model::Provider]) -> Choice {
    let (provider, model) = saved.unwrap_or_else(|| {
        let first = providers.iter().find(|p| p.accounts.iter().any(|a| a.ok));
        (first.map(|p| p.name.to_lowercase()).unwrap_or_default(), None)
    });
    // A signed-out choice stays visible. Never redirect a patch to another provider.
    let target = providers
        .iter()
        .find(|p| p.name.eq_ignore_ascii_case(&provider))
        .and_then(|p| p.accounts.iter().filter(|a| a.ok).max_by_key(|a| a.default))
        .map(|a| crate::model::run_spec(&provider, model.as_deref(), None, (!a.default && !a.name.is_empty()).then_some(a.name.as_str())));
    Choice { provider, model, target }
}

pub(in crate::views) fn draft_target(shell: &Shell, w: &World) -> Option<String> {
    choice(shell.commit_model(), &w.providers).target
}

fn model_picker(shell: &Shell, w: &World, chosen: &Choice, cx: &mut Context<Shell>) -> Div {
    use super::super::tasks::{menu_card, menu_head, model_row, picker};
    let open = shell.run_menu == Some(MENU);
    let provider = &chosen.provider;
    let empty = crate::model::ModelList::default();
    let models = shell.models.get(provider).unwrap_or(&empty);
    let hint = if provider.is_empty() {
        "Choose a signed-in provider for commit messages.".into()
    } else {
        let name = crate::setup::agent_name(provider);
        let model = models.label(chosen.model.as_deref());
        if chosen.target.is_none() {
            format!("{name} · {model} is signed out. Sign in or choose another provider.")
        } else {
            format!("Commit message model · {name} · {model}")
        }
    };
    div()
        .relative()
        .flex_none()
        .child(
            picker("commit-model", open)
                .gap(px(4.))
                .child(if theme::mark(provider).is_some() {
                    agent_icon(provider, RunKind::Run, 15., theme::body())
                } else {
                    icon("bot", 15., theme::muted())
                })
                .child(icon("chevron-down", 12., theme::muted()))
                .tooltip(tip(hint))
                .on_click(cx.listener(|this, _, window, cx| this.toggle_filter_menu(MENU, window, cx))),
        )
        .when(open, |d| {
            let query = shell.menu_filter.read(cx).content.trim().to_lowercase();
            let mut results = div().id("commit-model-list").min_h_0().overflow_y_scroll().flex().flex_col();
            let mut n = 0usize;
            let mut accounts = false;
            for pr in w.providers.iter().filter(|pr| pr.accounts.iter().any(|a| a.ok)) {
                accounts = true;
                let name = pr.name.to_lowercase();
                let mut heading = false;
                let models = shell.models.get(&name).unwrap_or(&empty);
                for model in models.choices() {
                    let label = models.label(model);
                    let searchable = format!("{name} {}", label.to_lowercase());
                    if !query.split_whitespace().all(|q| searchable.contains(q)) {
                        continue;
                    }
                    if !heading {
                        results = results.child(menu_head(crate::setup::agent_name(&name)));
                        heading = true;
                    }
                    let selected = provider == &name && models.selected(chosen.model.as_deref(), model);
                    let value = (name.clone(), model.map(str::to_owned));
                    results = results.child(
                        model_row(
                            ("draft-model", n),
                            Some(agent_icon(&name, RunKind::Run, 14., theme::body()).into_any_element()),
                            &name,
                            models,
                            model,
                            selected,
                        )
                        .on_click(cx.listener(move |this, _, _, cx| {
                            if !selected && let Some(r) = &mut this.checkout {
                                r.drafting = None;
                            }
                            this.save_commit_model(value.0.clone(), value.1.clone(), cx);
                        })),
                    );
                    n += 1;
                }
            }
            if !accounts {
                results = results.child(menu_row("draft-sign-in", None, "Sign in to an account".into(), None, false).on_click(
                    cx.listener(|this, _, _, cx| {
                        this.shut_run_menu(cx);
                        this.go(Page::Accounts, cx);
                    }),
                ));
            } else if n == 0 {
                results = results.child(menu_head("No models match"));
            }
            let card = menu_card("draft-model-menu", 294., cx)
                .bottom(gpui::relative(1.))
                .left_0()
                .mb(px(6.))
                .overflow_hidden()
                .child(div().flex_none().p(px(5.)).child(search_field("draft-model-clear", &shell.menu_filter, cx)))
                .child(results);
            d.child(gpui::deferred(card).with_priority(2))
        })
}

impl Shell {
    fn draft_checkout_message(&mut self, target: String, cx: &mut Context<Self>) {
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
                    choice(this.commit_model(), &w.providers).target.as_ref() == Some(&requested)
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

pub(super) fn card(shell: &Shell, r: &Review, w: &World, disabled: bool, cx: &mut Context<Shell>) -> Div {
    let empty = r.message.read(cx).content.trim().is_empty();
    let chosen = choice(shell.commit_model(), &w.providers);
    let label = if !r.discarding.is_empty() {
        "Discarding…".into()
    } else if r.checked.is_empty() {
        "Stage files or hunks".into()
    } else {
        format!("{} staged", summary(&r.checked))
    };
    let picker = model_picker(shell, w, &chosen, cx);
    let generate = if let Some(token) = &r.drafting {
        let request = Arc::downgrade(token);
        super::super::tasks::compose_stop("cancel-commit-draft", "Stop generating commit message").on_click(cx.listener(
            move |shell, _, _, cx| {
                if request.strong_count() > 0
                    && let Some(r) = &mut shell.checkout
                {
                    r.drafting = None;
                    cx.notify();
                }
            },
        ))
    } else {
        let hint = if r.checked.is_empty() {
            "Stage files or hunks to generate a commit message.".into()
        } else if disabled {
            "Wait for Git to finish.".into()
        } else if !empty {
            "Clear the message to generate a new draft.".into()
        } else if let Some(target) = &chosen.target {
            format!("Generate a commit message with {target} using only the selected changes.")
        } else {
            "Choose a signed-in provider first.".into()
        };
        let target = chosen.target.filter(|_| !disabled && empty);
        icon_button_if("generate-commit", "wand", hint, target.is_some())
            .when_some(target, |d, target| d.on_click(cx.listener(move |this, _, _, cx| this.draft_checkout_message(target.clone(), cx))))
    };
    let tools = div()
        .flex()
        .items_center()
        .min_w_0()
        .gap(px(3.))
        .child(generate)
        .child(div().flex_none().w(px(1.)).h(px(14.)).bg(theme::white(0.14)))
        .child(picker)
        .child(num(label).ml(px(5.)).text_size(px(12.)).text_color(if disabled { theme::muted() } else { theme::body() }));
    let actions = if disabled || empty {
        idle_button("checkout-commit", "Commit", "Stage files or hunks and enter a message.")
    } else {
        button("checkout-commit", "Commit", true)
            .tooltip(tip("Commit only the selected files and hunks."))
            .on_click(cx.listener(|this, _, _, cx| this.write_checkout(Edit::Commit, cx)))
    };
    super::super::tasks::compose_card(r.message.clone(), Some(tools), actions, 8.).flex_none()
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::model::{Account, Provider};

    #[test]
    fn cancelling_a_draft_signals_the_child_and_waits_for_cleanup() {
        use std::io::Read;
        let mut child = Command::new("/bin/sh")
            .args(["-c", "trap 'echo stopped; exit 77' TERM; echo ready; for i in 1 2 3 4 5; do sleep 0.1; done"])
            .stdout(Stdio::piped())
            .stderr(Stdio::piped())
            .spawn()
            .unwrap();
        let mut ready = [0; 6];
        child.stdout.as_mut().unwrap().read_exact(&mut ready).unwrap();
        assert_eq!(&ready, b"ready\n");
        let active = Arc::new(());
        let old = Arc::downgrade(&active);
        drop(active);
        let next = Arc::new(());
        let out = wait_for_draft(child, &old).unwrap();
        assert_eq!(out.status.code(), Some(77));
        assert_eq!(out.stdout, b"stopped\n");
        assert_eq!(old.strong_count(), 0);
        assert_eq!(Arc::strong_count(&next), 1);
    }

    #[test]
    fn checkout_model_uses_the_saved_provider_or_stays_unavailable() {
        let mut providers = vec![
            Provider {
                name: "Claude".into(),
                accounts: vec![Account { ok: true, default: true, ..Default::default() }],
                ..Default::default()
            },
            Provider {
                name: "Codex".into(),
                accounts: vec![Account { ok: true, name: "work".into(), ..Default::default() }],
                ..Default::default()
            },
        ];
        let saved = Some(("codex".to_owned(), Some("chosen".to_owned())));
        assert_eq!(choice(None, &providers).target.as_deref(), Some("claude"));
        assert_eq!(choice(saved.clone(), &providers).target.as_deref(), Some("codex:chosen@work"));
        providers[1].accounts[0].ok = false;
        assert!(choice(saved, &providers).target.is_none());
    }
}
