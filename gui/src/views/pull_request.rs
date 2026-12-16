//! The final click is the only action that can send a branch or pictures.
use std::sync::Arc;

use gpui::{Context, Div, Entity, FontWeight, ObjectFit, div, img, prelude::*, px};

use crate::git::pull_request::{Draft, Source};
use crate::input::TextInput;
use crate::theme::{self, DISPLAY};
use crate::ui::*;

pub struct Form {
    source: Source,
    title: Entity<TextInput>,
    draft: Option<Arc<Draft>>,
    images: bool,
    error: Option<String>,
    result: Option<u64>,
}

impl Form {
    pub fn matches(&self, target: &Source) -> bool {
        self.source.project == target.project && self.source.fork == target.fork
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
        let title = cx.new(|cx| TextInput::new("Pull request title", cx));
        cx.observe(&title, |_, _, cx| cx.notify()).detach();
        self.pull_request =
            Some(Form { source: source.clone(), title: title.clone(), draft: None, images: true, error: None, result: None });
        cx.spawn(async move |this, cx| {
            let result = cx.background_executor().spawn(async move { Draft::prepare(source) }).await;
            let _ = this.update(cx, |this, cx| {
                let Some(form) = this.pull_request.as_mut().filter(|f| f.title == title) else { return };
                match result {
                    Ok(draft) => {
                        title.update(cx, |input, cx| input.set_text(&draft.title, cx));
                        form.draft = Some(Arc::new(draft));
                    }
                    Err(e) => form.error = Some(format!("{e:#}")),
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
                let active = this.pull_request.as_mut().filter(|form| form.draft.as_ref().is_some_and(|d| Arc::ptr_eq(d, &draft)));
                match (active, result) {
                    (Some(form), Ok(number)) => form.result = Some(number),
                    (Some(form), Err(e)) => form.error = Some(format!("{e:#}")),
                    (None, Ok(number)) => this.say(format!("Pull request {}/pull/{number} is on GitHub.", draft.repository), cx),
                    (None, Err(e)) => this.warn(format!("{e:#}"), cx),
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }
}

pub fn render(shell: &Shell, form: &Form, source: &Source, held: bool, cx: &mut Context<Shell>) -> Div {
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
    let Some(draft) = &form.draft else {
        return pane.child(heading.child(close("Cancel", cx))).child(match &form.error {
            Some(e) => notice(Tone::Fail, "Could not prepare the pull request", e.clone()),
            None => div().text_color(theme::muted()).child("Reading tasks and preparing screenshots…"),
        });
    };
    if let Some(number) = form.result {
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
                    "The pull request is on GitHub. Your local fork is still here.",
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
    let stale = form.source != *source;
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
                    format!("Images go to {} in this repository, outside the code diff.", draft.image_branch().unwrap_or_default())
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
        .child(div().flex_1().min_w_0().text_color(theme::muted()).text_size(px(12.)).child("Keeps your local fork open."))
        .child(close(if shell.publishing_pr { "Hide" } else { "Cancel" }, cx))
        .child(if shell.publishing_pr {
            busy_button("pr-busy", "Publishing")
        } else if stale || held || form.title.read(cx).text().trim().is_empty() {
            idle_button("publish-pr", "Create pull request", "Wait for an up-to-date review and enter a title.")
        } else {
            button("publish-pr", "Create pull request", true).on_click(cx.listener(|this, _, _, cx| this.publish_pr(cx)))
        });
    pane.child(heading)
        .child(body)
        .when_some(form.error.as_ref(), |d, error| d.child(notice(Tone::Fail, "Could not confirm the pull request", error.clone())))
        .when(stale, |d| d.child(notice(Tone::Warn, "The fork changed", "Cancel and open a new preview before sharing.")))
        .child(footer)
}
