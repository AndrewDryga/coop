//! The PR summary and commit message share one composer toolbar and cancellation path.
use std::process::{Child, Command, Output, Stdio};
use std::sync::{Arc, Weak};
use std::time::Duration;

use crate::live;
use crate::model::{RunKind, World};
use crate::theme;
use crate::ui::*;
use gpui::{Context, Div, div, prelude::*, px};
use crate::acp::Speed;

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
            crate::model::command_failure(&out.stdout, &out.stderr).unwrap_or_else(|| "The agent could not write the text. Check the selected agent and try again.".into())
        );
    }
    sent?;
    let message: String = serde_json::from_slice(&out.stdout)?;
    anyhow::ensure!(!message.trim().is_empty(), "The agent returned an empty message.");
    Ok(message)
}

pub(super) const MENU: &str = "commit-message-model";
pub(super) const SUMMARY_MENU: &str = "pr-summary-model";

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

#[derive(Clone, Copy, PartialEq)]
pub(super) enum Purpose {
    Commit,
    Summary,
}

impl Purpose {
    fn key(self) -> &'static str {
        match self {
            Self::Commit => COMMIT_MODEL,
            Self::Summary => SUMMARY_MODEL,
        }
    }

    fn cancel(self, shell: &mut Shell) {
        match self {
            Self::Commit => shell.cancel_commit_draft(),
            Self::Summary => shell.cancel_pr_draft(),
        }
    }

    pub(super) fn target(self, shell: &Shell, w: &World) -> Option<String> {
        choice(shell.draft_model(self.key()), &w.providers).target
    }

    pub(super) fn tools(
        self,
        shell: &Shell,
        w: &World,
        held: Option<&'static str>,
        drafting: Option<&Arc<()>>,
        cx: &mut Context<Shell>,
    ) -> Div {
        let chosen = choice(shell.draft_model(self.key()), &w.providers);
        let picker = model_picker(self, shell, w, &chosen, cx);
        let generate = if let Some(token) = drafting {
            let request = Arc::downgrade(token);
            crate::pieces::compose_stop("cancel-draft", "Stop generating").on_click(cx.listener(move |shell, _, _, cx| {
                if request.strong_count() > 0 {
                    self.cancel(shell);
                    cx.notify();
                }
            }))
        } else {
            let hint = match (&chosen.target, self) {
                (None, _) => String::new(),
                (Some(agent), Self::Commit) => format!("Writes a commit message with {agent} from the selected changes only."),
                (Some(agent), Self::Summary) => format!("Sends task titles, finished steps and commit subjects to {agent} to write a summary."),
            };
            let why = held.unwrap_or("Choose a signed-in provider first.");
            let target = chosen.target.filter(|_| held.is_none());
            icon_button_if("generate-draft", Glyph::Ai, hint, target.is_some(), why).when_some(target, |d, target| {
                d.on_click(cx.listener(move |this, _, _, cx| match self {
                    Self::Commit => this.draft_checkout_message(target.clone(), cx),
                    Self::Summary => this.draft_pr_summary(target.clone(), cx),
                }))
            })
        };
        div()
            .flex()
            .items_center()
            .min_w_0()
            .gap(px(theme::SPACE_2))
            .child(generate)
            .child(div().flex_none().w(px(1.)).h(px(14.)).bg(theme::border_control()))
            .child(picker)
    }
}

fn model_picker(purpose: Purpose, shell: &Shell, w: &World, chosen: &Choice, cx: &mut Context<Shell>) -> Div {
    use crate::pieces::{menu_card, menu_head, model_row, picker};
    let menu = if purpose == Purpose::Summary { SUMMARY_MENU } else { MENU };
    let open = shell.run_menu == Some(menu);
    let provider = &chosen.provider;
    let empty = crate::model::ModelList::default();
    let models = shell.models.get(provider).unwrap_or(&empty);
    let hint = if provider.is_empty() {
        "Choose a signed-in provider.".into()
    } else {
        let name = crate::setup::agent_name(provider);
        let model = models.label(chosen.model.as_deref());
        if chosen.target.is_none() {
            format!("{name} · {model} is signed out. Sign in or choose another provider.")
        } else {
            let label = if purpose == Purpose::Summary { "PR summary" } else { "Commit message" };
            format!("{label} model · {name} · {model}")
        }
    };
    div()
        .relative()
        .flex_none()
        .child(
            picker("commit-model", open)
                .gap(px(theme::SPACE_4))
                .child(if theme::mark(provider).is_some() {
                    agent_icon(provider, RunKind::Run, theme::ICON_MD, theme::body())
                } else {
                    icon(Glyph::Agent, theme::ICON_MD, theme::muted())
                })
                .child(icon(Glyph::OpensBelow, theme::ICON_SM, theme::muted()))
                .when(!open, |d| d.tooltip(tip(hint)))
                .on_click(cx.listener(move |this, _, window, cx| this.toggle_filter_menu(menu, window, cx))),
        )
        .when(open, |d| {
            let query = shell.menu_filter.read(cx).content.trim().to_lowercase();
            let mut results = crate::pieces::menu_rows("commit-model-list");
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
                            Some(agent_icon(&name, RunKind::Run, theme::ICON_SM, theme::body()).into_any_element()),
                            &name,
                            models,
                            model,
                            selected,
                        )
                        .on_click(cx.listener(move |this, _, _, cx| {
                            if !selected {
                                purpose.cancel(this);
                            }
                            this.save_draft_model(purpose.key(), value.0.clone(), value.1.clone(), cx);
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
            let card = menu_card("draft-model-menu", theme::MENU_LIST, cx)
                .relative()
                .overflow_hidden()
                .child(div().flex_none().p(px(theme::SPACE_4)).child(search_field("draft-model-clear", &shell.menu_filter, cx)))
                .child(results);
            use gpui::{Anchor, AnchoredPositionMode, Bounds, anchored, point, size};
            let (anchor, corner, y) = match purpose {
                Purpose::Commit => (Anchor::BottomLeft, Anchor::TopLeft, -6.),
                Purpose::Summary => (Anchor::TopLeft, Anchor::BottomLeft, 6.),
            };
            let menu = anchored()
                .position_mode(AnchoredPositionMode::Local)
                .attach(Bounds::new(point(px(0.), px(0.)), size(px(0.), px(28.))), corner)
                .anchor(anchor)
                .offset(point(px(0.), px(y)))
                .child(card);
            d.child(gpui::deferred(menu).with_priority(2))
        })
}

impl Shell {
    // A commit draft has one preference across projects. Keep it out of
    // use_picks/pick_run, which also update the active conversation and run defaults.
    pub fn draft_model(&self, key: &str) -> Option<(String, Option<String>)> {
        self.picks.get(key).or_else(|| self.picks.get(COMMIT_MODEL)).map(|(provider, choices)| (provider.clone(), choices.1.clone()))
    }

    pub fn save_draft_model(&mut self, key: &str, provider: String, model: Option<String>, cx: &mut Context<Self>) {
        self.picks.insert(key.into(), (provider, (None, model, None, Speed::Standard)));
        if self.mode == Mode::Live && !self.pick_forced {
            write_picks(&self.picks);
        }
        self.shut_run_menu(cx);
    }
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
