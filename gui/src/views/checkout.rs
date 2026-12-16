//! Review local changes without changing the fork or its review draft.
use std::collections::BTreeSet;
use std::sync::{Arc, atomic::Ordering};

use gpui::{Context, Div, Entity, FontWeight, SharedString, div, prelude::*, px, uniform_list};

use crate::git::checkout::{self, Snapshot};
use crate::input::TextInput;
use crate::model::{MERGE_CHECKOUT_CHANGED, OpKind, RunKind, World};
use crate::theme::{self, MONO, alpha};
use crate::ui::*;

pub struct Review {
    project: String,
    dir: String,
    filter: Entity<TextInput>,
    message: Entity<TextInput>,
    snapshot: Arc<Snapshot>,
    checked: BTreeSet<usize>,
    current: Option<usize>,
    diff: Arc<Vec<String>>,
    loading: bool,
    confirm: bool,
    undo: Option<checkout::undo::Undo>,
    error: Option<String>,
}

impl Review {
    fn visible(&self, q: &str) -> Vec<usize> {
        self.snapshot
            .files
            .iter()
            .enumerate()
            .filter_map(|(i, f)| {
                let show = if self.confirm { self.checked.contains(&i) } else { q.is_empty() || f.path.to_lowercase().contains(q) };
                show.then_some(i)
            })
            .collect()
    }
}

impl Shell {
    pub fn open_checkout(&mut self, project: &str, cx: &mut Context<Self>) {
        if self.checkout_writing {
            return;
        }
        let dir = match self.mode {
            Mode::Demo => String::new(),
            Mode::Live => match self.project_path(project) {
                Some(path) => path,
                None => return self.warn("Checkout unavailable.", cx),
            },
        };
        self.dismiss_transient_controls();
        let filter = cx.new(|cx| TextInput::new("Filter files", cx).bare());
        let message = cx.new(|cx| TextInput::new("Commit message", cx));
        cx.observe(&filter, |_, _, cx| cx.notify()).detach();
        cx.observe(&message, |_, _, cx| cx.notify()).detach();
        self.checkout = Some(Review {
            project: project.to_owned(),
            dir,
            filter,
            message,
            snapshot: Arc::default(),
            checked: BTreeSet::new(),
            current: None,
            diff: Arc::default(),
            loading: false,
            confirm: false,
            undo: None,
            error: None,
        });
        self.reload_checkout(cx);
    }

    pub fn leave_checkout(&mut self, cx: &mut Context<Self>) {
        if self.checkout_writing {
            return;
        }
        if let Some(r) = self.checkout.as_mut().filter(|r| r.confirm) {
            r.confirm = false;
        } else {
            self.checkout = None;
        }
        cx.notify();
    }

    fn reload_checkout(&mut self, cx: &mut Context<Self>) {
        let Some(r) = self.checkout.as_mut() else { return };
        if r.loading || self.checkout_writing {
            return;
        }
        r.current = None;
        r.checked.clear();
        r.confirm = false;
        if self.mode == Mode::Demo {
            if let Some(Landing::Fork { project, name }) = &self.landing
                && let Some(op) = self.check_runs.get(&(true, project.clone(), name.clone()))
                && let Ok(state) = op.state.lock()
            {
                r.snapshot = Arc::new(checkout::simulated(&state.checkout));
            }
            if !r.snapshot.files.is_empty() {
                self.preview_checkout(0, cx);
            }
            cx.notify();
            return;
        }
        r.loading = true;
        r.error = None;
        r.snapshot = Arc::default();
        let ticket = r.snapshot.clone();
        let dir = r.dir.clone();
        cx.spawn(async move |this, cx| {
            let (result, undo) =
                cx.background_executor().spawn(async move { (checkout::inspect(&dir), checkout::undo::latest(&dir)) }).await;
            let _ = this.update(cx, |this, cx| {
                let Some(r) = this.checkout.as_mut().filter(|r| Arc::ptr_eq(&r.snapshot, &ticket)) else { return };
                r.loading = false;
                r.undo = undo;
                match result {
                    Ok(data) => {
                        for op in this.check_runs.values().filter(|op| op.kind == OpKind::Merge && op.project == r.project) {
                            if let Ok(mut state) = op.state.lock()
                                && state.exit == Some(MERGE_CHECKOUT_CHANGED)
                            {
                                state.checkout = data.files.iter().filter(|f| f.status != "??").map(|f| f.path.clone()).collect();
                                state.checkout_reviewed = true;
                            }
                        }
                        r.snapshot = Arc::new(data);
                        if let Some(&i) = r.visible(&r.filter.read(cx).text().trim().to_lowercase()).first() {
                            this.preview_checkout(i, cx);
                        }
                    }
                    Err(e) => r.error = Some(format!("{e:#}")),
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }

    fn preview_checkout(&mut self, i: usize, cx: &mut Context<Self>) {
        let Some(r) = self.checkout.as_mut() else { return };
        let Some(file) = r.snapshot.files.get(i).cloned() else { return };
        r.current = Some(i);
        if self.mode == Mode::Demo {
            let example = match file.path.as_str() {
                "src/quota.rs" => ["-const LIMIT: u32 = 5;", "+const LIMIT: u32 = 10;"],
                "README.md" => ["-Five requests per minute.", "+Ten requests per minute."],
                _ => ["-  port: 3000", "+  port: 3001"],
            };
            r.diff = Arc::new(example.map(String::from).to_vec());
            cx.notify();
            return;
        }
        r.diff = Arc::default();
        let ticket = r.diff.clone();
        let dir = r.dir.clone();
        cx.spawn(async move |this, cx| {
            let lines = cx
                .background_executor()
                .spawn(async move {
                    let text = checkout::preview(&dir, &file).unwrap_or_else(|e| format!("{e:#}"));
                    text.lines().map(str::to_owned).collect::<Vec<_>>()
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                if let Some(r) = this.checkout.as_mut().filter(|r| Arc::ptr_eq(&r.diff, &ticket)) {
                    r.diff = Arc::new(lines);
                    cx.notify();
                }
            });
        })
        .detach();
        cx.notify();
    }

    fn undo_discard(&mut self, cx: &mut Context<Self>) {
        let Some(r) = &self.checkout else { return };
        let Some(undo) = r.undo.clone() else { return };
        if self.mode != Mode::Live
            || r.loading
            || self.checkout_writing
            || r.confirm
            || self.op_running()
            || self.pulling.contains(&r.project)
            || self.project_path(&r.project).as_deref() != Some(&r.dir)
        {
            return;
        }
        let dir = r.dir.clone();
        self.checkout_writing = true;
        cx.spawn(async move |this, cx| {
            let result = cx.background_executor().spawn(async move { checkout::undo::restore(&dir, &undo) }).await;
            let _ = this.update(cx, |this, cx| {
                this.checkout_writing = false;
                this.live.poke.store(true, Ordering::Relaxed);
                match result {
                    Ok(()) => {
                        this.say("Restored discarded files and staging.", cx);
                        this.reload_checkout(cx);
                    }
                    Err(e) => this.warn(format!("{e:#}"), cx),
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }

    fn write_checkout(&mut self, discard: bool, cx: &mut Context<Self>) {
        if self.op_running() {
            return;
        }
        let Some(r) = &self.checkout else { return };
        if self.mode == Mode::Demo {
            if let Some(Landing::Fork { project, name }) = &self.landing
                && let Some(op) = self.check_runs.get(&(true, project.clone(), name.clone()))
                && let Ok(mut state) = op.state.lock()
            {
                state.checkout.retain(|path| !r.checked.iter().any(|&i| r.snapshot.files[i].path == *path));
                state.checkout_reviewed = true;
            }
            self.reload_checkout(cx);
            return;
        }
        if r.loading
            || r.confirm != discard
            || r.checked.is_empty()
            || self.pulling.contains(&r.project)
            || self.project_path(&r.project).as_deref() != Some(r.dir.as_str())
        {
            return;
        }
        let message = (!discard).then(|| r.message.read(cx).text().trim().to_owned());
        if message.as_ref().is_some_and(String::is_empty) {
            return;
        }
        let selected: Vec<_> = r.checked.iter().copied().collect();
        let (dir, ticket) = (r.dir.clone(), r.snapshot.clone());
        self.checkout_writing = true;
        cx.spawn(async move |this, cx| {
            let snapshot = ticket.clone();
            let result =
                cx.background_executor().spawn(async move { checkout::apply(&dir, &snapshot, &selected, message.as_deref()) }).await;
            let _ = this.update(cx, |this, cx| {
                this.checkout_writing = false;
                this.live.poke.store(true, Ordering::Relaxed);
                let same = this.checkout.as_ref().is_some_and(|r| Arc::ptr_eq(&r.snapshot, &ticket));
                match result {
                    Ok(()) => {
                        this.say(if discard { "Discarded selected changes." } else { "Committed selected files." }, cx);
                        if same {
                            if let Some(r) = &this.checkout
                                && !discard
                            {
                                r.message.update(cx, |field, cx| field.set_text("", cx));
                            }
                            this.reload_checkout(cx);
                        }
                    }
                    Err(e) => {
                        if let Some(r) = this.checkout.as_mut().filter(|_| same) {
                            r.confirm = false;
                            r.error = Some(format!("{e:#}"));
                        } else {
                            this.warn(format!("{e:#}"), cx);
                        }
                    }
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }
}

fn file_list(r: &Review, cx: &mut Context<Shell>) -> Div {
    let q = r.filter.read(cx).text().trim().to_lowercase();
    let rows = r.visible(&q);
    let selectable: Vec<_> = rows.iter().copied().filter(|&i| r.snapshot.files[i].selectable()).collect();
    let all = !selectable.is_empty() && selectable.iter().all(|i| r.checked.contains(i));
    let mut list = div().w(px(300.)).h_full().flex_none().flex().flex_col().border_r_1().border_color(theme::rule()).child(
        div().flex_none().p(px(10.)).when(!r.confirm, |d| d.child(search_field("checkout-clear", &r.filter, cx))).child(
            div()
                .flex()
                .items_center()
                .gap(px(8.))
                .mt(px(6.))
                .text_size(px(12.))
                .text_color(theme::muted())
                .child(format!("{} selected", r.checked.len()))
                .child(div().flex_1())
                .when(!r.confirm && !selectable.is_empty(), |d| {
                    d.child(
                        button(
                            "checkout-all",
                            if all {
                                "Clear selection"
                            } else if q.is_empty() {
                                "Select all"
                            } else {
                                "Select matches"
                            },
                            false,
                        )
                        .on_click(cx.listener(move |this, _, _, cx| {
                            if let Some(r) = &mut this.checkout {
                                if all {
                                    r.checked.clear()
                                } else {
                                    r.checked.extend(selectable.iter().copied())
                                }
                                cx.notify();
                            }
                        })),
                    )
                }),
        ),
    );
    if rows.is_empty() {
        return list.child(div().p(px(12.)).text_color(theme::muted()).child("No matching files"));
    }
    list = list.child(
        uniform_list(
            "checkout-files",
            rows.len(),
            cx.processor(move |this: &mut Shell, range: std::ops::Range<usize>, _, cx| {
                let Some(r) = &this.checkout else { return Vec::new() };
                range
                    .filter_map(|n| {
                        let i = rows[n];
                        let f = r.snapshot.files.get(i)?;
                        let checked = r.checked.contains(&i);
                        let enabled = f.selectable() && !r.confirm && !this.checkout_writing;
                        let color = match f.status.trim() {
                            "??" | "A" => theme::success(),
                            "D" => theme::danger(),
                            _ => theme::amber(),
                        };
                        let active = r.current == Some(i);
                        Some(
                            div()
                                .h(px(31.))
                                .flex()
                                .items_center()
                                .px(px(5.))
                                .rounded(px(6.))
                                .when(active, |d| d.bg(theme::white(0.07)))
                                .hover(|s| s.bg(theme::white(0.05)))
                                .child(
                                    action_if(("checkout-check", i), enabled)
                                        .size(px(26.))
                                        .flex()
                                        .items_center()
                                        .justify_center()
                                        .child(
                                            div()
                                                .size(px(14.))
                                                .rounded(px(4.))
                                                .border_1()
                                                .border_color(if checked { theme::amber() } else { theme::white(0.25) })
                                                .when(checked, |d| d.bg(theme::amber()).child(icon("check", 12., theme::on_accent()))),
                                        )
                                        .when(enabled, |d| {
                                            d.on_click(cx.listener(move |this, _, _, cx| {
                                                if let Some(r) = &mut this.checkout {
                                                    if !r.checked.remove(&i) {
                                                        r.checked.insert(i);
                                                    }
                                                    this.preview_checkout(i, cx);
                                                }
                                            }))
                                        }),
                                )
                                .child(
                                    action(("checkout-file", i))
                                        .h_full()
                                        .flex_1()
                                        .min_w_0()
                                        .flex()
                                        .items_center()
                                        .gap(px(6.))
                                        .child(
                                            div()
                                                .flex_1()
                                                .min_w_0()
                                                .text_size(px(12.5))
                                                .text_color(if active { theme::text() } else { theme::body() })
                                                .clipped_path(f.path.clone()),
                                        )
                                        .child(
                                            mono(if f.selectable() { f.status.trim().to_owned() } else { "Read only".into() })
                                                .text_size(px(11.))
                                                .text_color(color),
                                        )
                                        .on_click(cx.listener(move |this, _, _, cx| this.preview_checkout(i, cx))),
                                ),
                        )
                    })
                    .collect::<Vec<_>>()
            }),
        )
        .flex_1()
        .min_h_0(),
    );
    list
}

fn diff(r: &Review, cx: &mut Context<Shell>) -> Div {
    let pane = div().flex_1().min_w_0().h_full().flex().flex_col();
    let Some(i) = r.current else { return pane };
    let lines = r.diff.clone();
    let pane = pane.child(
        div()
            .h(px(36.))
            .flex_none()
            .flex()
            .items_center()
            .px(px(14.))
            .border_b_1()
            .border_color(theme::rule())
            .child(div().min_w_0().font_family(MONO).text_size(px(12.)).clipped_path(r.snapshot.files[i].path.clone())),
    );
    if lines.is_empty() {
        return pane.child(div().p(px(12.)).text_color(theme::muted()).child("Reading changes…"));
    }
    pane.child(
        uniform_list(
            ("checkout-diff", i),
            lines.len(),
            cx.processor(move |_: &mut Shell, range: std::ops::Range<usize>, _, _| {
                range
                    .map(|n| {
                        let line = &lines[n];
                        let row = div()
                            .h(px(22.))
                            .line_height(px(22.))
                            .px(px(12.))
                            .font_family(MONO)
                            .text_size(px(12.))
                            .text_color(theme::body());
                        let row = match line.as_bytes().first() {
                            Some(b'+') => row.bg(alpha(theme::success(), 0.10)).text_color(theme::success()),
                            Some(b'-') => row.bg(alpha(theme::danger(), 0.10)).text_color(theme::danger()),
                            Some(b'@') => row.bg(alpha(theme::cyan(), 0.08)).text_color(theme::cyan()),
                            _ if matches!(line.as_str(), "Staged" | "Working tree" | "New file") => {
                                row.bg(theme::surface()).font_weight(FontWeight::SEMIBOLD)
                            }
                            _ => row,
                        };
                        row.clipped(line.clone())
                    })
                    .collect::<Vec<_>>()
            }),
        )
        .flex_1()
        .min_h_0(),
    )
}

fn actions(shell: &Shell, r: &Review, w: &World, cx: &mut Context<Shell>) -> Div {
    let row = div().flex_none().flex().items_center().gap(px(10.)).py(px(12.));
    if shell.checkout_writing {
        return row.child(busy_button("checkout-writing", if r.confirm { "Discarding" } else { "Updating checkout" }));
    }
    if w.project(&r.project).is_some_and(|p| p.background_loop == Some(true))
        || w.runs.iter().any(|run| run.project == r.project && run.kind == RunKind::Loop)
    {
        return row.child(notice(Tone::Warn, "Loop running", "You can review files while it finishes.").flex_1());
    }
    let disabled = r.checked.is_empty() || shell.op_running() || shell.pulling.contains(&r.project);
    if r.confirm {
        let n = r.checked.len();
        let what = if n == 1 { "1 file".to_string() } else { format!("{n} files") };
        return row
            .child(
                notice(
                    Tone::Warn,
                    format!("Discard changes to {what}?"),
                    "Undo is available here for seven days if these files stay unchanged.",
                )
                .flex_1(),
            )
            .child(button("checkout-cancel", "Cancel", false).on_click(cx.listener(|this, _, _, cx| this.leave_checkout(cx))))
            .child(if disabled {
                idle_button("checkout-discard", "Discard", "Wait for Git to finish.")
            } else {
                danger_button("checkout-discard", "Discard").on_click(cx.listener(|this, _, _, cx| this.write_checkout(true, cx)))
            });
    }
    row.child(div().flex_1().min_w_0().child(r.message.clone()))
        .child(if disabled || r.message.read(cx).text().trim().is_empty() {
            idle_button("checkout-commit", "Commit", "Select files and enter a message.")
        } else {
            button("checkout-commit", "Commit", true)
                .tooltip(tip("Commit the complete working copy of each selected file."))
                .on_click(cx.listener(|this, _, _, cx| this.write_checkout(false, cx)))
        })
        .child(if disabled {
            idle_button("ask-discard", "Discard…", "Select files first.")
        } else {
            button("ask-discard", "Discard…", false).text_color(theme::danger()).on_click(cx.listener(|this, _, _, cx| {
                if let Some(r) = &mut this.checkout
                    && let Some(&first) = r.checked.first()
                {
                    r.confirm = true;
                    this.preview_checkout(first, cx);
                }
            }))
        })
}

pub fn render(shell: &Shell, r: &Review, w: &World, cx: &mut Context<Shell>) -> Div {
    let data = &r.snapshot;
    let branch = data.branch.strip_prefix("refs/heads/").unwrap_or_default();
    let mut page = div().flex_1().min_h_0().px(px(20.)).pb(px(8.)).flex().flex_col().gap(px(10.)).child(
        div()
            .flex_none()
            .flex()
            .items_center()
            .gap(px(10.))
            .when(!r.confirm && !shell.checkout_writing, |d| {
                d.child(button("close-checkout", "Back to review", false).on_click(cx.listener(|this, _, _, cx| this.leave_checkout(cx))))
            })
            .child(div().min_w_0().font_weight(FontWeight::SEMIBOLD).clipped(format!("Uncommitted changes · {}", r.project)))
            .child(div().min_w_0().text_color(theme::muted()).clipped(branch.to_string()))
            .child(div().flex_1())
            .child(num(data.files.len().to_string()).text_color(theme::muted()))
            .when(!r.confirm && !shell.checkout_writing && !r.loading, |d| {
                d.when_some(r.undo.as_ref(), |d, undo| {
                    let caption = if undo.count == 1 { "Undo discard" } else { "Undo discards" };
                    d.child(button("undo-discard", caption, false).on_click(cx.listener(|this, _, _, cx| this.undo_discard(cx))))
                })
                .child(button("refresh-checkout", "Refresh", false).on_click(cx.listener(|this, _, _, cx| this.reload_checkout(cx))))
            }),
    );
    if let Some(e) = &r.error {
        page = page.child(notice(Tone::Fail, "Could not finish the request", SharedString::from(e.clone())));
    }
    if r.loading || data.files.is_empty() {
        if r.error.is_some() {
            return page;
        }
        return page.child(div().p(px(20.)).text_color(theme::muted()).child(if r.loading {
            "Reading changes…"
        } else {
            "Checkout clean"
        }));
    }
    page.child(
        div()
            .flex_1()
            .min_h_0()
            .flex()
            .rounded(px(10.))
            .border_1()
            .border_color(theme::rule())
            .overflow_hidden()
            .child(file_list(r, cx))
            .child(diff(r, cx)),
    )
    .child(actions(shell, r, w, cx))
}
