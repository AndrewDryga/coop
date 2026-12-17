//! The final click is the only action that can send a branch or pictures.
use std::sync::{Arc, atomic::Ordering};
use std::time::Duration;

use gpui::{Context, Div, Entity, FontWeight, ObjectFit, div, img, prelude::*, px};

use crate::git::pull_request::{Draft, Incoming, PreviewIssue, Published, Source, check_incoming};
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
        self.pr_watch = Some(Watch { source, incoming: None, failed: false, _task: task });
    }

    pub(super) fn linked_pr(&self, source: &Source) -> Option<&Incoming> {
        self.pr_watch.as_ref().filter(|w| w.source == *source)?.incoming.as_ref()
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
    images: bool,
    error: Option<anyhow::Error>,
    result: Option<Published>,
}

impl Form {
    pub fn matches(&self, target: &Source) -> bool {
        self.source.project == target.project && self.source.fork == target.fork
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
        self.pull_request = Some(Form { source: source.clone(), title: title.clone(), draft: None, images, error: None, result: None });
        cx.spawn(async move |this, cx| {
            let result = cx.background_executor().spawn(async move { Draft::prepare(source) }).await;
            let _ = this.update(cx, |this, cx| {
                let Some(form) = this.pull_request.as_mut().filter(|f| f.title == title) else { return };
                match result {
                    Ok(draft) => {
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

    fn publish_pr(&mut self, cx: &mut Context<Self>) {
        if self.mode != Mode::Live || self.op_running() {
            return;
        }
        let Some(form) = &mut self.pull_request else { return };
        if form.issue().is_some() {
            return;
        }
        let Some(draft) = form.draft.clone() else { return };
        let title = form.title.read(cx).text();
        let images = form.images;
        form.error = None;
        self.publishing_pr = true;
        cx.spawn(async move |this, cx| {
            let copy = draft.clone();
            let result = cx.background_executor().spawn(async move { copy.publish(&title, images) }).await;
            let _ = this.update(cx, |this, cx| {
                this.publishing_pr = false;
                if result.is_ok() {
                    this.pr_watch = None;
                }
                let active = this.pull_request.as_mut().filter(|form| form.draft.as_ref().is_some_and(|d| Arc::ptr_eq(d, &draft)));
                match (active, result) {
                    (Some(form), Ok(pr)) => form.result = Some(pr),
                    (Some(form), Err(e)) => {
                        form.error = Some(e);
                        this.refresh_pr_source(cx);
                    }
                    (None, Ok(pr)) => {
                        let link = format!("{}/pull/{}", draft.repository, pr.number);
                        if pr.tracking_failed {
                            this.warn(format!("Pull request {link} is open. Could not save its link for updates."), cx);
                        } else if pr.check_images {
                            this.warn(format!("Pull request {link} is open. Check the screenshots on GitHub."), cx);
                        } else {
                            this.say(format!("Pull request {link} is on GitHub."), cx);
                        }
                    }
                    (None, Err(e)) => this.warn(format!("{e:#}"), cx),
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }
}

pub fn render(shell: &Shell, form: &Form, source: &Source, held: Option<String>, cx: &mut Context<Shell>) -> Div {
    let close = |label, cx: &mut Context<Shell>| {
        button("close-pr", label, false).on_click(cx.listener(|this, _, _, cx| {
            this.pull_request = None;
            cx.notify();
        }))
    };
    let pane = div().flex_1().min_w_0().min_h_0().flex().flex_col().px(px(20.)).pb(px(16.)).gap(px(14.));
    let heading = div()
        .flex_none()
        .flex()
        .items_center()
        .gap(px(10.))
        .child(div().font_family(DISPLAY).font_weight(FontWeight::SEMIBOLD).text_size(px(19.)).child("New pull request"))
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
            None => div().text_color(theme::muted()).child("Reading tasks and preparing screenshots…"),
        });
    };
    if let Some(pr) = &form.result {
        let number = pr.number;
        let url = format!("https://github.com/{}/pull/{number}", draft.repository);
        return pane.child(
            div()
                .flex_1()
                .flex()
                .flex_col()
                .items_center()
                .justify_center()
                .gap(px(16.))
                .child(empty_state(
                    "check-circle",
                    &format!("{} #{number}", draft.repository),
                    if pr.tracking_failed {
                        "The pull request is open. Could not save its link for updates."
                    } else if pr.check_images {
                        "The pull request is open. Check GitHub for missing screenshots."
                    } else {
                        "The pull request is on GitHub. Your local fork is still here."
                    },
                ))
                .child(
                    div()
                        .flex()
                        .gap(px(8.))
                        .child(close("Done", cx))
                        .child(button("visit-pr", "Open on GitHub", true).on_click(cx.listener(move |_, _, _, cx| cx.open_url(&url)))),
                ),
        );
    }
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
    let mut body = div()
        .id("pr-preview")
        .flex_1()
        .min_h_0()
        .overflow_y_scroll()
        .flex()
        .flex_col()
        .gap(px(14.))
        .child(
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
        )
        .child(div().flex_none().child(form.title.clone()));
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
    if gallery.skipped > 0 {
        body = body.child(notice(
            Tone::Warn,
            "Some pictures are unavailable",
            format!("{} skipped. Only the pictures shown here can be published.", gallery.skipped),
        ));
    }
    if draft.tasks().is_empty() {
        body = body
            .child(div().flex_none().font_weight(FontWeight::SEMIBOLD).child("Changes"))
            .children(draft.commits().map(|c| div().flex_none().child(c.to_string())));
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
                .children(task.completed.iter().map(|line| div().child(format!("•  {line}"))))
                .child(div().min_w_0().text_size(px(11.5)).text_color(theme::muted()).clipped(format!("Task · {}", task.task_id)))
                .children(draft.commits_for(task).iter().map(|c| div().text_size(px(12.)).text_color(theme::muted()).child(c.clone())));
        if form.images {
            for group in &gallery.tasks[i] {
                let mut row = div().flex().gap(px(10.));
                let pictures: Vec<_> =
                    group.pictures.iter().map(|pic| pic.thumbnail.with_file_name(&pic.name).to_string_lossy().into_owned()).collect();
                for (index, picture) in group.pictures.iter().enumerate() {
                    let paths = pictures.clone();
                    shell.drawn_thumbs.borrow_mut().draw(&picture.thumbnail);
                    row = row.child(
                        action(gpui::SharedString::from(format!("pr-shot-{}", picture.name)))
                            .flex_1()
                            .min_w_0()
                            .flex()
                            .flex_col()
                            .gap(px(5.))
                            .child(img(picture.thumbnail.clone()).w_full().h(px(118.)).rounded(px(6.)).object_fit(ObjectFit::Contain))
                            .child(div().text_center().text_size(px(12.)).text_color(theme::muted()).child(picture.label))
                            .on_click(cx.listener(move |this, _, _, cx| this.open_lightbox(paths.clone(), index, cx))),
                    );
                }
                card = card
                    .when(!group.view.is_empty(), |d| d.child(div().min_w_0().text_color(theme::muted()).clipped(group.view.clone())))
                    .child(row);
            }
        }
        body = body.child(card);
    }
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
        } else {
            div().child("Keeps your local fork open.")
        }))
        .child(close(if shell.publishing_pr { "Hide" } else { "Cancel" }, cx))
        .child(if shell.publishing_pr {
            busy_button("pr-busy", "Publishing")
        } else if stale.is_some() {
            reload(cx)
        } else if branch.is_some() {
            let project = source.project.clone();
            button("pr-review-base", "Review branch", true).on_click(cx.listener(move |this, _, _, cx| this.open_branch(&project, cx)))
        } else if let Some(why) = &held {
            idle_button("publish-pr", "Create pull request", why.clone())
        } else if form.title.read(cx).text().trim().is_empty() {
            idle_button("publish-pr", "Create pull request", "Enter a title.")
        } else {
            button("publish-pr", "Create pull request", true).on_click(cx.listener(|this, _, _, cx| this.publish_pr(cx)))
        });
    pane.child(heading)
        .child(body)
        .when_some(form.error.as_ref().filter(|_| stale.is_none() && branch.is_none()), |d, error| {
            d.child(notice(Tone::Fail, "Could not confirm the pull request", format!("{error:#}")))
        })
        .child(footer)
}
