//! The final click is the only action that can send a branch or pictures.
use std::sync::{Arc, atomic::Ordering};
use std::time::Duration;

use gpui::{Context, Div, Entity, FontWeight, ObjectFit, div, img, prelude::*, px};

use crate::git::pull_request::{Draft, ExistingPr, Incoming, PrState, PreviewIssue, Source, check_incoming};
use crate::input::TextInput;
use crate::model::{Fork, ForkReview, Project, World};
use crate::theme::{self, DISPLAY};
use crate::ui::*;

pub(super) fn source(p: &Project, f: &Fork, review: Option<&ForkReview>) -> Source {
    Source {
        project: p.name.clone(),
        dir: p.path.clone(),
        workspace: f.path.clone(),
        fork: f.name.clone(),
        head: review.and_then(|r| r.commits.first()).map(|c| c.0.clone()).unwrap_or_default(),
        base: review
            .map(|r| r.into.clone())
            .filter(|s| !s.is_empty())
            .unwrap_or_else(|| p.branch.as_ref().map(|b| b.name.clone()).unwrap_or_else(|| "your branch".into())),
        isolated: f.isolated,
        done: f.done,
    }
}

pub struct Watch {
    source: Source,
    incoming: Option<Incoming>,
    pub(super) failed: bool,
    _task: gpui::Task<()>,
}

impl Shell {
    fn selected_pr(&self, w: &World) -> Option<Source> {
        if self.mode != Mode::Live || self.page != Page::Review || self.standalone_checkout().is_some() {
            return None;
        }
        let Landing::Fork { project, name } = self.landing.as_ref()? else { return None };
        let p = w.project(project)?;
        let f = p.forks.iter().find(|f| f.name == *name)?;
        let review = self.review.as_deref()?;
        let target = source(p, f, Some(review));
        (review.failed.is_empty() && target.head.len() == 40).then_some(target)
    }

    // Only the visible fork can poll. For a fork without a saved PR the
    // worker finishes after one local file check, without invoking gh.
    pub fn sync_pr_watch(&mut self, w: &World, cx: &mut Context<Self>) {
        let Some(source) = self.selected_pr(w) else {
            self.pr_watch = None;
            return;
        };
        if self.pr_watch.as_ref().is_some_and(|watch| watch.source == source) {
            return;
        }
        self.watch_pr(source, None, cx);
    }

    fn watch_pr(&mut self, source: Source, incoming: Option<Incoming>, cx: &mut Context<Self>) {
        let target = source.clone();
        let task = cx.spawn(async move |this, cx| {
            loop {
                let current = target.clone();
                let result = cx.background_executor().spawn(async move { check_incoming(&current) }).await;
                let stop = matches!(result, Ok(None));
                let failed = result.is_err();
                let incoming = result.ok().flatten();
                if this
                    .update(cx, |shell, cx| {
                        if let Some(watch) = &mut shell.pr_watch
                            && watch.source == target
                            && (watch.failed != failed || (!failed && watch.incoming != incoming))
                        {
                            watch.failed = failed;
                            // A transient failure mustn't turn a known Pull back into Merge.
                            if !failed {
                                watch.incoming = incoming;
                            }
                            if watch.incoming.as_ref().is_some_and(|pr| pr.count > 0 || pr.diverged) {
                                shell.confirm_merge = false;
                            }
                            cx.notify();
                        }
                    })
                    .is_err()
                    || stop
                {
                    return;
                }
                cx.background_executor().timer(Duration::from_secs(60)).await;
            }
        });
        self.pr_watch = Some(Watch { source, incoming, failed: false, _task: task });
    }

    fn watched_pr(&self, source: &Source) -> Option<&Incoming> {
        self.pr_watch.as_ref().filter(|w| w.source == *source)?.incoming.as_ref()
    }

    pub(super) fn linked_pr(&self, source: &Source) -> Option<&Incoming> {
        self.watched_pr(source).filter(|pr| pr.state == PrState::Open)
    }

    pub(super) fn pr_action(&self, source: &Source) -> &'static str {
        match self.watched_pr(source).map(|pr| pr.state) {
            Some(PrState::Merged) => "View merged pull request…",
            Some(PrState::Closed) => "Reopen pull request…",
            _ => "Create pull request…",
        }
    }

    pub(super) fn pull_pr(&mut self, source: Source, incoming: Incoming, cx: &mut Context<Self>) {
        if self.op_running()
            || self.pulling.contains(&source.project)
            || self.fork_agent_alive(&source.project, &source.fork)
            || self.fork_count() != Some(Ok(0))
            || self.linked_pr(&source) != Some(&incoming)
        {
            return;
        }
        self.pulling_pr = Some(source.clone());
        self.run_menu = None;
        self.confirm_merge = false;
        self.confirm_discard = false;
        cx.spawn(async move |this, cx| {
            let target = source.clone();
            let result = cx.background_executor().spawn(async move { incoming.pull(&target) }).await;
            let _ = this.update(cx, |shell, cx| {
                shell.pulling_pr = None;
                shell.pr_watch = None;
                shell.live.poke.store(true, Ordering::Relaxed);
                if matches!(&shell.landing, Some(Landing::Fork { project, name }) if *project == source.project && *name == source.fork) {
                    shell.round = None;
                    shell.round_on = false;
                    shell.load_review(&source.project, &source.fork, cx);
                }
                match result {
                    Ok(()) => shell.say(format!("Updated {} from GitHub.", source.fork), cx),
                    Err(e) => shell.warn(format!("{e:#}"), cx),
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }
}

pub struct Form {
    source: Source,
    title: Entity<TextInput>,
    draft: Option<Arc<Draft>>,
    existing: Option<ExistingPr>,
    images: bool,
    error: Option<anyhow::Error>,
    summary: Entity<TextInput>,
    drafting: Option<Arc<()>>,
    generated: Option<String>,
    draft_error: Option<String>,
}

impl Form {
    pub fn matches(&self, target: &Source) -> bool {
        self.source.project == target.project && self.source.fork == target.fork
    }

    fn can_generate(&self, text: &str) -> bool {
        text.trim().is_empty() || self.draft.as_ref().is_some_and(|draft| text == draft.parts().0.trim_end())
    }

    fn issue(&self) -> Option<&PreviewIssue> {
        self.error.as_ref()?.downcast_ref()
    }
}

impl Shell {
    pub fn preview_pr(&mut self, source: Source, cx: &mut Context<Self>) {
        if self.mode != Mode::Live || self.op_running() {
            return;
        }
        self.run_menu = None;
        self.confirm_discard = false;
        self.confirm_merge = false;
        let previous = self.pull_request.as_ref().filter(|f| f.matches(&source));
        let images = previous.is_none_or(|f| f.images);
        let existing = previous
            .and_then(|f| f.existing.clone().filter(|pr| pr.state == PrState::Closed || f.draft.as_ref().is_none_or(|d| d.edit_body)));
        let resume = existing.as_ref().map(|pr| pr.number);
        let keep_summary = previous.and_then(|f| {
            let text = f.summary.read(cx).text();
            let original = f.draft.as_ref().map_or("", |draft| draft.parts().0.trim_end());
            (text != original && f.generated.as_ref() != Some(&text)).then_some(text)
        });
        let edited = previous.and_then(|f| {
            let text = f.title.read(cx).text();
            f.draft.as_ref().map_or(!text.is_empty(), |d| d.title != text).then_some(text)
        });
        // A fresh input also identifies the request if an earlier read finishes late.
        let title = cx.new(|cx| TextInput::new("Pull request title", cx));
        if let Some(text) = &edited {
            title.update(cx, |input, cx| input.set_text(text, cx));
        }
        cx.observe(&title, |_, _, cx| cx.notify()).detach();
        let summary = cx.new(|cx| TextInput::new("Describe what changed and why…", cx).area());
        if let Some(text) = &keep_summary {
            summary.update(cx, |input, cx| input.set_text(text, cx));
        }
        cx.observe(&summary, |_, _, cx| cx.notify()).detach();
        self.pull_request = Some(Form {
            source: source.clone(),
            title: title.clone(),
            draft: None,
            existing,
            images,
            error: None,
            summary,
            drafting: None,
            generated: None,
            draft_error: None,
        });
        cx.spawn(async move |this, cx| {
            let result = cx.background_executor().spawn(async move { Draft::prepare(source, resume) }).await;
            let _ = this.update(cx, |this, cx| {
                let Some(form) = this.pull_request.as_mut().filter(|f| f.title == title) else { return };
                match result {
                    Ok(draft) => {
                        if let Some(pr) = &draft.existing
                            && draft.outgoing.is_empty()
                            && let Some(watch) = this.pr_watch.as_mut().filter(|w| w.source == draft.source)
                        {
                            let mut found = Incoming::published(&draft, pr.number);
                            found.state = pr.state;
                            watch.incoming = Some(found);
                            if pr.state == PrState::Open && !draft.edit_body {
                                this.pull_request = None;
                                this.say(format!("PR #{} is already open on GitHub.", pr.number), cx);
                                return;
                            }
                        }
                        form.existing = draft.existing.clone();
                        if keep_summary.is_none() && draft.edit_body {
                            form.summary.update(cx, |input, cx| input.set_text(draft.parts().0.trim_end(), cx));
                        }
                        if edited.is_none() {
                            title.update(cx, |input, cx| input.set_text(&draft.title, cx));
                        }
                        form.draft = Some(Arc::new(draft));
                    }
                    Err(e) => form.error = Some(e),
                }
                this.refresh_pr_source(cx);
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }

    fn refresh_pr_source(&mut self, cx: &mut Context<Self>) {
        if let Some(form) = &self.pull_request
            && matches!(form.issue(), Some(PreviewIssue::Changed(_)))
        {
            let source = form.source.clone();
            self.load_review(&source.project, &source.fork, cx);
        }
    }

    fn draft_pr_summary(&mut self, target: String, cx: &mut Context<Self>) {
        if self.publishing_pr {
            return;
        }
        let Some(form) = &mut self.pull_request else { return };
        let Some(draft) = form.draft.clone() else { return };
        let original = form.summary.read(cx).text();
        if form.drafting.is_some() || !form.can_generate(&original) || form.issue().is_some() {
            return;
        }
        let field = form.summary.clone();
        let ticket = Arc::downgrade(form.drafting.insert(Arc::new(())));
        form.draft_error = None;
        cx.spawn(async move |this, cx| {
            let worker = ticket.clone();
            let requested = target.clone();
            let result = cx
                .background_executor()
                .spawn(async move { super::checkout::run_draft(&draft.source.dir, draft.summary_input(&requested), &worker) })
                .await;
            let _ = this.update(cx, |shell, cx| {
                let same_target = {
                    let w = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                    super::checkout::draft_target(shell, &w).as_ref() == Some(&target)
                };
                let Some(form) = shell.pull_request.as_mut().filter(|f| f.summary == field && ticket.strong_count() > 0) else { return };
                form.drafting = None;
                if same_target && field.read(cx).text() == original {
                    match result {
                        Ok(text) => {
                            field.update(cx, |input, cx| input.set_text(&text, cx));
                            form.generated = Some(text);
                        }
                        Err(error) => form.draft_error = Some(format!("{error:#}")),
                    }
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }

    fn publish_pr(&mut self, cx: &mut Context<Self>) {
        if self.mode != Mode::Live || self.op_running() {
            return;
        }
        let Some(form) = &mut self.pull_request else { return };
        if form.issue().is_some() || form.drafting.is_some() {
            return;
        }
        let Some(draft) = form.draft.clone() else { return };
        let title = form.title.read(cx).text();
        let summary = form.summary.read(cx).text();
        let images = form.images;
        if form.existing.as_ref().is_some_and(|pr| pr.state == PrState::Merged || (!draft.edit_body && draft.outgoing.is_empty())) {
            return;
        }
        form.error = None;
        self.publishing_pr = true;
        cx.spawn(async move |this, cx| {
            let copy = draft.clone();
            let result = cx.background_executor().spawn(async move { copy.publish(&title, &summary, images) }).await;
            let _ = this.update(cx, |this, cx| {
                this.publishing_pr = false;
                let active = this.pull_request.as_ref().is_some_and(|form| form.draft.as_ref().is_some_and(|d| Arc::ptr_eq(d, &draft)));
                match result {
                    Ok(pr) => {
                        // Return to the same fork and tab without stealing focus if
                        // the user hid the preview or switched forks during upload.
                        if active {
                            this.pull_request = None;
                        }
                        if let Some(watch) = this.pr_watch.as_mut().filter(|w| w.source == draft.source) {
                            let linked = Incoming::published(&draft, pr.number);
                            if pr.tracking_failed {
                                // There's no saved record to poll. Keep the verified
                                // link usable while the person is still on this fork.
                                watch.incoming = Some(linked);
                            } else {
                                this.watch_pr(draft.source.clone(), Some(linked), cx);
                            }
                        }
                        let link = format!("{} #{}", draft.repository, pr.number);
                        if pr.tracking_failed {
                            this.warn(format!("{link} is open. Could not save its link for updates."), cx);
                        } else if pr.check_images {
                            this.warn(format!("{link} is open. Check GitHub for missing screenshots."), cx);
                        } else if !draft.outgoing.is_empty() {
                            let n = draft.outgoing.len();
                            this.say(format!("Pushed {n} {} to PR #{}.", if n == 1 { "commit" } else { "commits" }, pr.number), cx);
                        } else {
                            this.say(format!("{link} is open on GitHub."), cx);
                        }
                    }
                    Err(e) if active => {
                        if let Some(form) = &mut this.pull_request {
                            match e.downcast::<PreviewIssue>() {
                                Ok(PreviewIssue::Existing(pr)) => {
                                    form.existing = Some(pr.clone());
                                    if pr.state == PrState::Closed && draft.existing.is_none() {
                                        this.preview_pr(draft.source.clone(), cx);
                                        return;
                                    }
                                    if draft.outgoing.is_empty() && this.pr_watch.as_ref().is_some_and(|w| w.source == draft.source) {
                                        let mut found = Incoming::published(&draft, pr.number);
                                        found.state = pr.state;
                                        this.watch_pr(draft.source.clone(), Some(found), cx);
                                    }
                                }
                                Ok(issue) => form.error = Some(issue.into()),
                                Err(e) => form.error = Some(e),
                            }
                        }
                        this.refresh_pr_source(cx);
                    }
                    Err(e) => this.warn(format!("{e:#}"), cx),
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }
}

pub fn render(shell: &Shell, w: &World, form: &Form, source: &Source, held: Option<String>, cx: &mut Context<Shell>) -> Div {
    let close = |label, cx: &mut Context<Shell>| {
        button("close-pr", label, false).on_click(cx.listener(|this, _, _, cx| {
            this.pull_request = None;
            cx.notify();
        }))
    };
    let pane = div().flex_1().min_w_0().min_h_0().flex().flex_col().px(px(20.)).pb(px(16.)).gap(px(14.));
    let heading_text = match &form.existing {
        Some(pr) if pr.state == PrState::Merged => "Merged pull request",
        Some(pr) if pr.state == PrState::Open && form.draft.as_ref().is_some_and(|draft| draft.edit_body || !draft.outgoing.is_empty()) => {
            "Update pull request"
        }
        Some(pr) if pr.state == PrState::Open => "Pull request",
        Some(_) => "Reopen pull request",
        None if form.draft.is_none() => "Pull request",
        None => "New pull request",
    };
    let heading = div()
        .flex_none()
        .flex()
        .items_center()
        .gap(px(10.))
        .child(div().font_family(DISPLAY).font_weight(FontWeight::SEMIBOLD).text_size(px(19.)).child(heading_text))
        .child(div().flex_1().min_w_0().text_color(theme::muted()).clipped(source.fork.clone()));
    let reload = |cx: &mut Context<Shell>| {
        let source = source.clone();
        if let Some(why) = &held {
            idle_button("reload-pr", "Reload preview", why.clone())
        } else {
            button("reload-pr", "Reload preview", true).on_click(cx.listener(move |this, _, _, cx| this.preview_pr(source.clone(), cx)))
        }
    };
    let Some(draft) = &form.draft else {
        return pane.child(heading.child(close("Cancel", cx))).child(match &form.error {
            Some(e) => notice(Tone::Warn, "Preview unavailable", format!("{e:#}")).items_center().child(reload(cx)),
            None => div().text_color(theme::muted()).child("Preparing preview…"),
        });
    };
    // The review temporarily has no head during its background refresh.
    let stale = match form.issue() {
        Some(PreviewIssue::Changed(why)) => Some(*why),
        _ if !source.head.is_empty() && form.source != *source => Some("The fork changed."),
        _ => None,
    };
    let branch = match form.issue() {
        Some(PreviewIssue::Branch(why)) => Some(*why),
        _ => None,
    };
    let body = div().id("pr-preview").flex_1().min_h_0().overflow_y_scroll().flex().flex_col().gap(px(14.)).child(
        div()
            .flex_none()
            .flex()
            .flex_wrap()
            .items_center()
            .gap(px(8.))
            .text_size(px(13.))
            .text_color(theme::body())
            .child(div().min_w_0().font_weight(FontWeight::SEMIBOLD).clipped(draft.repository.clone()))
            .child(
                div()
                    .min_w_0()
                    .max_w_full()
                    .font_family(theme::MONO)
                    .text_size(px(12.))
                    .text_color(theme::cyan())
                    .clipped(draft.branch.clone()),
            )
            .child(icon("arrow", 14., theme::muted()))
            .child(div().min_w_0().max_w_full().font_family(theme::MONO).text_size(px(12.)).clipped(draft.source.base.clone())),
    );
    let push = !draft.outgoing.is_empty() && form.existing.as_ref().is_some_and(|pr| pr.state != PrState::Merged);
    let body = if let Some(pr) = &form.existing {
        let url = format!("https://github.com/{}/pull/{}", draft.repository, pr.number);
        body.child(
            panel()
                .flex()
                .items_center()
                .gap(px(12.))
                .p(px(14.))
                .child(
                    div()
                        .flex_1()
                        .min_w_0()
                        .flex()
                        .flex_col()
                        .gap(px(4.))
                        .child(div().font_weight(FontWeight::SEMIBOLD).child(pr.title.clone()))
                        .child(div().text_color(theme::muted()).text_size(px(12.)).child(format!(
                            "{} #{} · {}",
                            draft.repository,
                            pr.number,
                            match pr.state {
                                PrState::Merged => "Merged",
                                PrState::Closed => "Closed",
                                PrState::Open => "Open",
                            }
                        ))),
                )
                .child(button("visit-closed-pr", "Open on GitHub", false).on_click(cx.listener(move |_, _, _, cx| cx.open_url(&url)))),
        )
        .when(push && (!draft.edit_body || !draft.tasks().is_empty()), |d| {
            d.child(commit_rows(draft.outgoing.iter().map(|id| (id.as_str(), draft.subject(id), false))))
        })
    } else {
        body
    };
    let body = if draft.edit_body && !form.existing.as_ref().is_some_and(|pr| pr.state == PrState::Merged) {
        compose(body, shell, w, form, draft, stale.is_none() && branch.is_none(), cx)
    } else {
        body
    };
    let unavailable = match form.issue() {
        Some(PreviewIssue::Unavailable(reason)) => Some(*reason),
        _ => None,
    };
    let view_only =
        unavailable.is_some() || (!push && !draft.edit_body) || form.existing.as_ref().is_some_and(|pr| pr.state == PrState::Merged);
    let footer = div()
        .flex_none()
        .flex()
        .items_center()
        .gap(px(8.))
        .pt(px(12.))
        .border_t_1()
        .border_color(theme::rule())
        .child(div().flex_1().min_w_0().text_color(theme::muted()).text_size(px(12.)).child(if let Some(reason) = stale {
            status(reason, theme::warning())
        } else if let Some(reason) = branch {
            div().text_color(theme::body()).child(reason)
        } else if let Some(reason) = unavailable {
            div().child(reason)
        } else if form.existing.is_some() {
            div().when(!view_only, |d| {
                d.child(if draft.edit_body {
                    "Updates the description. Keeps the discussion."
                } else {
                    "Keeps the description and discussion."
                })
            })
        } else {
            div().child("Keeps your local fork open.")
        }))
        .when(stale.is_some() || !view_only, |d| d.child(close(if shell.publishing_pr { "Hide" } else { "Cancel" }, cx)))
        .child(if shell.publishing_pr {
            busy_button(
                "pr-busy",
                if push {
                    "Updating…"
                } else if form.existing.as_ref().is_some_and(|pr| pr.state == PrState::Closed) {
                    "Reopening…"
                } else if form.existing.is_some() {
                    "Updating…"
                } else {
                    "Publishing"
                },
            )
        } else if stale.is_some() {
            reload(cx)
        } else if branch.is_some() {
            let project = source.project.clone();
            button("pr-review-base", "Review branch", true).on_click(cx.listener(move |this, _, _, cx| this.open_branch(&project, cx)))
        } else if let Some(pr) = &form.existing {
            if view_only {
                close("Done", cx)
            } else {
                let label = if push {
                    if pr.state == PrState::Closed { "Reopen and push" } else { "Push" }
                } else if pr.state == PrState::Closed {
                    "Reopen PR"
                } else {
                    "Update PR"
                };
                let action = match &held {
                    Some(why) => idle_button("reopen-pr", label, why.clone()),
                    None if form.drafting.is_some() => idle_button("reopen-pr", label, "Review the summary before publishing."),
                    None => button("reopen-pr", label, true).on_click(cx.listener(|this, _, _, cx| this.publish_pr(cx))),
                };
                let suffix = match draft.outgoing.len() {
                    0 => format!("#{}", pr.number),
                    1 => "1 commit".to_owned(),
                    n => format!("{n} commits"),
                };
                action.gap(px(4.)).child(suffix)
            }
        } else if let Some(why) = &held {
            idle_button("publish-pr", "Create pull request", why.clone())
        } else if form.drafting.is_some() {
            idle_button("publish-pr", "Create pull request", "Review the summary before publishing.")
        } else if form.title.read(cx).content.trim().is_empty() {
            idle_button("publish-pr", "Create pull request", "Enter a title.")
        } else {
            button("publish-pr", "Create pull request", true).on_click(cx.listener(|this, _, _, cx| this.publish_pr(cx)))
        });
    pane.child(heading)
        .child(body)
        .when_some(form.error.as_ref().filter(|_| form.issue().is_none()), |d, error| {
            d.child(notice(Tone::Fail, "Could not confirm the pull request", format!("{error:#}")))
        })
        .child(footer)
}

fn commit_rows<'a>(rows: impl Iterator<Item = (&'a str, &'a str, bool)>) -> Div {
    panel().flex().flex_col().children(rows.enumerate().map(|(i, (id, subject, outgoing))| {
        div()
            .flex()
            .items_center()
            .gap(px(10.))
            .px(px(14.))
            .h(px(38.))
            .flex_none()
            .when(i > 0, |row| row.border_t_1().border_color(theme::rule()))
            .child(short_id(id, 8).text_color(theme::muted()))
            .child(div().min_w_0().flex_1().clipped(subject.to_string()))
            .when(outgoing, |row| row.child(status("To push", theme::cyan())))
    }))
}

fn compose(
    body: gpui::Stateful<Div>,
    shell: &Shell,
    w: &World,
    form: &Form,
    draft: &Draft,
    current: bool,
    cx: &mut Context<Shell>,
) -> gpui::Stateful<Div> {
    let mut body = body.when(form.existing.is_none(), |d| d.child(div().flex_none().child(form.title.clone())));
    let can_generate = form.can_generate(&form.summary.read(cx).text());
    let target = super::checkout::draft_target(shell, w);
    let summary_action = if form.drafting.is_some() {
        super::tasks::compose_stop("stop-pr-summary", "Stop writing the summary").on_click(cx.listener(|shell, _, _, cx| {
            if let Some(form) = &mut shell.pull_request {
                form.drafting = None;
                cx.notify();
            }
        }))
    } else {
        let hint = if !can_generate {
            "Clear the summary to generate another draft.".to_owned()
        } else if let Some(agent) = &target {
            format!("Send task titles, completed steps and commit subjects to {agent} for a summary.")
        } else {
            "Sign in to an agent to generate a summary.".to_owned()
        };
        let target = target.filter(|_| can_generate && !shell.publishing_pr && current);
        action("draft-pr-summary")
            .flex()
            .items_center()
            .gap(px(6.))
            .text_size(px(12.5))
            .text_color(if target.is_some() { theme::body() } else { theme::muted() })
            .child(icon("wand", 14., theme::muted()))
            .child("Generate summary")
            .tooltip(tip(hint))
            .when_some(target, |d, target| {
                d.hover(|s| s.text_color(theme::text()))
                    .on_click(cx.listener(move |this, _, _, cx| this.draft_pr_summary(target.clone(), cx)))
            })
    };
    body = body
        .child(
            div()
                .flex_none()
                .flex()
                .flex_col()
                .gap(px(7.))
                .child(
                    div()
                        .h(px(23.))
                        .flex()
                        .items_center()
                        .justify_between()
                        .child(div().font_weight(FontWeight::SEMIBOLD).text_size(px(13.)).child("Summary"))
                        .child(summary_action),
                )
                .child(form.summary.clone()),
        )
        .when_some(form.draft_error.as_ref().filter(|_| can_generate), |d, e| {
            d.child(notice(Tone::Warn, "Couldn’t draft a summary", e.clone()))
        });
    let gallery = &draft.gallery;
    if gallery.count > 0 {
        body = body.child(
            div()
                .flex_none()
                .flex()
                .items_center()
                .gap(px(12.))
                .child(toggle_chip("pr-images", "Include screenshots", Some(gallery.count), form.images, theme::amber()).on_click(
                    cx.listener(|this, _, _, cx| {
                        if !this.publishing_pr
                            && let Some(form) = &mut this.pull_request
                        {
                            form.images = !form.images;
                            cx.notify();
                        }
                    }),
                ))
                .child(div().flex_1().min_w_0().text_size(px(12.)).text_color(theme::muted()).child(if form.images {
                    match draft.image_branch() {
                        Some(branch) => format!("Images go to {branch} in this repository, outside the code diff."),
                        None => "Attached to the pull request description.".to_string(),
                    }
                } else {
                    "No images will be uploaded.".to_string()
                })),
        );
    }
    let previous = draft.previous_images();
    let included = if form.images { gallery.count } else { 0 };
    if previous > included {
        let message = if included == 0 {
            "The updated description will have no screenshots.".to_string()
        } else {
            format!("The {included} screenshots below will replace the {previous} on GitHub.")
        };
        body = body.child(status(message, theme::warning()));
    } else if gallery.skipped > 0 {
        body = body.child(notice(
            Tone::Warn,
            "Some pictures are unavailable",
            format!("{} skipped. Only the pictures shown here can be published.", gallery.skipped),
        ));
    }
    if draft.tasks().is_empty() {
        body = body
            .child(div().flex_none().font_weight(FontWeight::SEMIBOLD).child("Changes"))
            .child(commit_rows(draft.changes().map(|(id, subject)| (id, subject, draft.outgoing.iter().any(|s| s == id)))));
    } else {
        body = body.child(
            div()
                .flex_none()
                .flex()
                .items_center()
                .gap(px(8.))
                .font_weight(FontWeight::SEMIBOLD)
                .child("Completed tasks")
                .child(num(draft.tasks().len().to_string()).text_color(theme::muted()))
                .child(div().flex_1())
                .child(div().min_w_0().text_color(theme::muted()).text_size(px(12.)).clipped("Details collapse on GitHub")),
        );
    }
    for (i, task) in draft.tasks().iter().enumerate() {
        let mut card =
            div()
                .flex_none()
                .flex()
                .flex_col()
                .gap(px(8.))
                .p(px(14.))
                .bg(theme::surface())
                .border_1()
                .border_color(theme::rule())
                .rounded(px(10.))
                .text_size(px(13.))
                .text_color(theme::body())
                .child(
                    div().flex().items_center().gap(px(8.)).child(icon("check-circle", 15., theme::success())).child(
                        div().flex_1().min_w_0().font_weight(FontWeight::SEMIBOLD).text_color(theme::text()).child(task.title.clone()),
                    ),
                )
                .children(task.completed.iter().map(|line| {
                    div()
                        .flex()
                        .gap(px(8.))
                        .pl(px(23.))
                        .child(icon("check", 13., theme::muted()).mt(px(2.)))
                        .child(div().flex_1().min_w_0().child(line.clone()))
                }));
        if form.images {
            for group in &gallery.tasks[i] {
                let pictures: Vec<_> =
                    group.pictures.iter().map(|pic| pic.thumbnail.with_file_name(&pic.name).to_string_lossy().into_owned()).collect();
                let pair = group.comparison().is_some();
                let mut heading = div()
                    .flex()
                    .items_center()
                    .gap(px(12.))
                    .mt(px(4.))
                    .text_size(px(12.))
                    .text_color(theme::muted())
                    .child(div().flex_1().min_w_0().clipped(group.caption()));
                for (index, picture) in group.pictures.iter().enumerate() {
                    let paths = pictures.clone();
                    let open = action(gpui::SharedString::from(format!("pr-shot-{}", picture.name)))
                        .on_click(cx.listener(move |this, _, _, cx| this.open_lightbox(paths.clone(), index, cx)));
                    if index + 1 < group.pictures.len() {
                        heading = heading.child(open.text_color(theme::body()).hover(|s| s.text_color(theme::text())).child(picture.label));
                        continue;
                    }
                    if !pair && group.pictures.len() > 1 {
                        heading = heading.child(picture.label);
                    }
                    shell.drawn_thumbs.borrow_mut().draw(&picture.thumbnail);
                    card = card.child(heading).child(
                        open.w_full()
                            .h(px(if pair { 224. } else { 260. }))
                            .rounded(px(6.))
                            .overflow_hidden()
                            .bg(theme::bg())
                            .tooltip(tip(if pair { "Open side-by-side comparison" } else { "Open screenshot" }))
                            .child(img(picture.thumbnail.clone()).size_full().object_fit(ObjectFit::Contain)),
                    );
                    break;
                }
            }
        }
        if !draft.commits_for(task).is_empty() {
            card = card.child(
                div()
                    .flex()
                    .flex_wrap()
                    .items_center()
                    .gap(px(7.))
                    .text_color(theme::muted())
                    .text_size(px(11.5))
                    .child(icon("commit", 13., theme::muted()))
                    .children(draft.commits_for(task).iter().map(|sha| {
                        div()
                            .id(gpui::SharedString::from(format!("pr-commit-{i}-{sha}")))
                            .font_family(theme::MONO)
                            .child(sha[..8].to_owned())
                            .tooltip(tip(draft.subject(sha).to_owned()))
                    })),
            );
        }
        body = body.child(card);
    }
    let mut extra = draft.other_commits().peekable();
    if !draft.tasks().is_empty() && extra.peek().is_some() {
        body = body
            .child(div().flex_none().font_weight(FontWeight::SEMIBOLD).child("Other changes"))
            .children(extra.map(|c| div().flex_none().child(c.to_string())));
    }
    if form.existing.is_some() {
        let tail = draft.parts().1.trim();
        if !tail.is_empty() {
            body = body.child(div().flex_none().text_color(theme::body()).child(tail.to_string()));
        }
    }
    body
}
