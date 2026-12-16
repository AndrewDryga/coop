//! Review local changes without changing the fork or its review draft.
use std::collections::{BTreeSet, HashMap};
use std::sync::{Arc, atomic::Ordering};
use std::time::Duration;

use gpui::{Context, Div, Entity, FontWeight, SharedString, div, prelude::*, px, uniform_list};

use crate::git::checkout::{
    self, Change, Snapshot,
    hunks::{self, Pick, Selection},
};
use crate::input::TextInput;
use crate::model::{Diff, MERGE_CHECKOUT_CHANGED, OpKind, RunKind, World, parse_checkout_diff};
use crate::theme::{self, MONO};
use crate::ui::*;

mod composer;
mod selection;

// Dropping the foreground task also drops the native subscription. There is
// only one per window, even when the project picker shows every project.
pub struct Watch {
    project: String,
    dir: String,
    open: bool,
    pub(super) count: Option<Result<usize, ()>>,
    pub(super) undo: Option<checkout::undo::Undo>,
    _task: gpui::Task<()>,
}

impl Watch {
    pub(super) fn for_project(&self, name: &str) -> bool {
        self.project == name
    }
}

pub struct Review {
    project: String,
    dir: String,
    filter: Entity<TextInput>,
    message: Entity<TextInput>,
    snapshot: Arc<Snapshot>,
    checked: Selection,
    pending: Option<Selection>,
    anchor: Option<usize>,
    hunk_digest: Option<[u8; 32]>,
    menu: Option<(usize, gpui::Point<gpui::Pixels>)>,
    demo_hunks: HashMap<String, Vec<&'static str>>,
    drafting: bool,
    generated: Option<String>,
    current: Option<usize>,
    diff: Arc<Diff>,
    preview_failed: bool,
    loading: bool,
    read_error: Option<String>,
    error: Option<String>,
}

impl Review {
    pub fn heading(&self) -> Div {
        let branch = self.snapshot.branch.strip_prefix("refs/heads/").unwrap_or_default();
        div()
            .ml(px(12.))
            .flex()
            .items_baseline()
            .min_w_0()
            .gap(px(8.))
            .text_size(px(13.))
            .text_color(theme::muted())
            .child(div().min_w_0().font_weight(FontWeight::MEDIUM).clipped(self.project.clone()))
            .when(!branch.is_empty(), |d| {
                d.child(icon("branch", 14., theme::muted()))
                    .child(div().min_w_0().font_family(MONO).text_size(px(12.)).clipped(branch.to_owned()))
            })
    }

    fn selection_changed(&mut self, cx: &mut Context<Shell>) {
        if let Some(generated) = self.generated.take()
            && self.message.read(cx).text() == generated
        {
            self.message.update(cx, |field, cx| field.set_text("", cx));
        }
        self.error = None;
    }

    fn reset_confirmation(&mut self) {
        self.pending = None;
        self.menu = None;
        self.anchor = None;
    }

    fn selection(&self) -> &Selection {
        self.pending.as_ref().unwrap_or(&self.checked)
    }

    fn visible(&self, q: &str) -> Vec<usize> {
        (0..self.snapshot.files.len()).filter(|&i| self.matches(i, q)).collect()
    }

    fn matches(&self, i: usize, q: &str) -> bool {
        if self.pending.is_some() {
            self.selection().contains_key(&i)
        } else {
            q.is_empty() || self.snapshot.files[i].path.to_lowercase().contains(q)
        }
    }
}

// An edit can reorder the entire list. Keep a checked path only if the
// exact bytes, staging and base that the person reviewed still match.
fn reconcile(old: &Snapshot, new: &Snapshot, checked: &mut Selection, current: Option<usize>) -> Option<usize> {
    let positions: HashMap<_, _> = new.files.iter().enumerate().map(|(i, f)| (f.path.as_str(), i)).collect();
    let position = |f: &Change| positions.get(f.path.as_str()).copied();
    let selected = std::mem::take(checked);
    if old.same_base(new) {
        for (i, pick) in selected {
            let file = &old.files[i];
            if let Some(j) = position(file)
                && new.files[j] == *file
            {
                checked.insert(j, pick);
            }
        }
    }
    current.and_then(|i| position(&old.files[i]))
}

impl Shell {
    pub fn sync_checkout_watch(&mut self, w: &World, cx: &mut Context<Self>) {
        if self.mode != Mode::Live || self.page != Page::Review {
            self.checkout_watch = None;
            return;
        }
        let target = self.checkout.as_ref().map(|r| (&r.project, &r.dir)).or_else(|| {
            let name = self.landing.as_ref().map(Landing::project).or(self.scope.project.as_deref())?;
            w.project(name).map(|p| (&p.name, &p.path))
        });
        let Some((project, dir)) = target else {
            self.checkout_watch = None;
            return;
        };
        let open = self.checkout.is_some();
        let previous = self.checkout_watch.as_ref().filter(|watch| &watch.project == project && &watch.dir == dir);
        if previous.is_some_and(|watch| watch.open == open) {
            return;
        }
        let count = previous.and_then(|watch| watch.count);
        let path = dir.clone();
        let task = cx.spawn(async move |this, cx| {
            let executor = cx.background_executor().clone();
            let (updates, results) = async_channel::bounded(1);
            // Installing and dropping an FSEvents stream can both block. Keep
            // the entire lifetime on the worker, including on navigation.
            let _reader = cx.background_executor().spawn(async move {
                let mut first = true;
                loop {
                    let (tx, events) = async_channel::bounded(1);
                    let watcher = checkout::watch(&path, tx);
                    loop {
                        // Subscribe before reading. An edit during a read queues
                        // one more pass, even for a burst of writes and renames.
                        let result = if open { checkout::inspect(&path) } else { checkout::list(&path).map(Snapshot::listing) };
                        let retry = watcher.is_err() || result.is_err();
                        let undo = first.then(|| checkout::undo::latest(&path));
                        first = false;
                        if updates.send((result, undo)).await.is_err() {
                            return;
                        }
                        if retry {
                            executor.timer(Duration::from_secs(3)).await;
                            break;
                        }
                        if events.recv().await.is_err() {
                            break;
                        }
                        executor.timer(Duration::from_millis(150)).await;
                        let _ = events.try_recv();
                        if events.is_closed() {
                            break;
                        }
                    }
                }
            });
            while let Ok((result, undo)) = results.recv().await {
                if this
                    .update(cx, |shell, cx| {
                        if let Some(watch) = &mut shell.checkout_watch
                            && !shell.checkout_writing
                            && watch.open == shell.checkout.is_some()
                        {
                            if let Some(undo) = undo {
                                watch.undo = undo;
                            }
                            shell.update_checkout(result, cx);
                        }
                    })
                    .is_err()
                {
                    break;
                }
            }
        });
        self.checkout_watch = Some(Watch { project: project.clone(), dir: dir.clone(), open, count, undo: None, _task: task });
    }

    fn update_checkout(&mut self, result: anyhow::Result<Snapshot>, cx: &mut Context<Self>) {
        let Some(watch) = &mut self.checkout_watch else { return };
        watch.count = Some(result.as_ref().map(|data| data.files.len()).map_err(|_| ()));
        if let Ok(data) = &result {
            for op in self.check_runs.values().filter(|op| op.kind == OpKind::Merge && op.project == watch.project) {
                if let Ok(mut state) = op.state.lock()
                    && state.exit == Some(MERGE_CHECKOUT_CHANGED)
                {
                    state.checkout = data.files.iter().filter(|f| f.status != "??").map(|f| f.path.clone()).collect();
                    state.checkout_reviewed = true;
                }
            }
        }
        cx.notify();
        let Some(r) = self.checkout.as_mut() else { return };
        if self.run_menu == Some(selection::MENU) && !result.as_ref().is_ok_and(|data| r.snapshot.as_ref() == data) {
            self.run_menu = None;
        }
        r.loading = false;
        r.read_error = None;
        let data = match result {
            Ok(data) if *r.snapshot == data => {
                // A file can change and change back while its diff is being read.
                if r.preview_failed
                    && let Some(i) = r.current
                {
                    self.preview_checkout(i, cx);
                }
                return;
            }
            Ok(data) => data,
            Err(e) => {
                r.reset_confirmation();
                r.checked.clear();
                r.selection_changed(cx);
                r.read_error = Some(format!("{e:#}"));
                return;
            }
        };
        let previous = r.checked.len();
        let current = reconcile(&r.snapshot, &data, &mut r.checked, r.current);
        if previous != r.checked.len() {
            r.selection_changed(cx);
        }
        let same = current.zip(r.current).is_some_and(|(new, old)| r.snapshot.same_base(&data) && r.snapshot.files[old] == data.files[new]);
        r.reset_confirmation();
        r.snapshot = Arc::new(data);
        r.current = current;
        let refresh = !same || r.preview_failed;
        self.follow_checkout_filter(refresh, cx);
    }

    fn follow_checkout_filter(&mut self, changed: bool, cx: &mut Context<Self>) {
        let Some(r) = self.checkout.as_mut() else { return };
        let q = r.filter.read(cx).text().trim().to_lowercase();
        let next = r.current.filter(|&i| r.matches(i, &q)).or_else(|| (0..r.snapshot.files.len()).find(|&i| r.matches(i, &q)));
        if changed || next != r.current {
            if let Some(i) = next {
                self.preview_checkout(i, cx);
            } else {
                r.current = None;
                r.diff = Arc::default();
                r.preview_failed = false;
            }
        }
        cx.notify();
    }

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
        let message = cx.new(|cx| TextInput::new("Describe what changed and why", cx).area().bare().low());
        cx.observe(&filter, |this, _, cx| this.follow_checkout_filter(false, cx)).detach();
        cx.observe(&message, |_, _, cx| cx.notify()).detach();
        self.checkout = Some(Review {
            project: project.to_owned(),
            dir,
            filter,
            message,
            snapshot: Arc::default(),
            checked: Selection::new(),
            pending: None,
            anchor: None,
            hunk_digest: None,
            menu: None,
            demo_hunks: HashMap::new(),
            drafting: false,
            generated: None,
            current: None,
            diff: Arc::default(),
            preview_failed: false,
            loading: false,
            read_error: None,
            error: None,
        });
        self.reload_checkout(cx);
    }

    pub fn leave_checkout(&mut self, cx: &mut Context<Self>) {
        if self.run_menu == Some(selection::MENU) {
            self.shut_run_menu(cx);
        }
        if self.checkout_writing {
            return;
        }
        if let Some(r) = self.checkout.as_mut().filter(|r| r.pending.is_some()) {
            r.reset_confirmation();
            self.follow_checkout_filter(false, cx);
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
        r.selection_changed(cx);
        r.reset_confirmation();
        if self.mode == Mode::Demo {
            if let Some(Landing::Fork { project, name }) = &self.landing
                && let Some(op) = self.check_runs.get(&(true, project.clone(), name.clone()))
                && let Ok(state) = op.state.lock()
            {
                let mut snapshot = checkout::simulated(&state.checkout);
                for path in &state.checkout {
                    let hunks = r.demo_hunks.entry(path.clone()).or_insert_with(|| match path.as_str() {
                        "src/quota.rs" => vec![
                            "@@ -1 +1 @@\n-const LIMIT: u32 = 5;\n+const LIMIT: u32 = 10;\n",
                            "@@ -27 +27 @@\n-    assert_eq!(limit(), 5);\n+    assert_eq!(limit(), 10);\n",
                        ],
                        "README.md" => vec!["@@ -1 +1 @@\n-Five requests per minute.\n+Ten requests per minute.\n"],
                        _ => vec!["@@ -1 +1 @@\n-  port: 3000\n+  port: 3001\n"],
                    });
                    let n = hunks.len() as u32;
                    snapshot.stats.insert(path.clone(), (n, n));
                }
                r.snapshot = Arc::new(snapshot);
            }
            if !r.snapshot.files.is_empty() {
                self.preview_checkout(0, cx);
            }
            cx.notify();
            return;
        }
        r.loading = true;
        r.snapshot = Arc::default();
        r.read_error = None;
        r.error = None;
        r.diff = Arc::default();
        self.checkout_watch = None;
        cx.notify();
    }

    fn preview_checkout(&mut self, i: usize, cx: &mut Context<Self>) {
        let Some(r) = self.checkout.as_mut() else { return };
        let Some(file) = r.snapshot.files.get(i).cloned() else { return };
        r.current = Some(i);
        r.hunk_digest = None;
        r.preview_failed = false;
        if self.mode == Mode::Demo {
            let text = format!("Working tree\ndiff --git a/demo b/demo\n{}", r.demo_hunks[&file.path].concat());
            r.hunk_digest = hunks::digest(&file, &text);
            r.diff = Arc::new(parse_checkout_diff(&text));
            cx.notify();
            return;
        }
        r.diff = Arc::default();
        let ticket = r.diff.clone();
        let dir = r.dir.clone();
        cx.spawn(async move |this, cx| {
            let (lines, failed, digest) = cx
                .background_executor()
                .spawn(async move {
                    let result = checkout::preview(&dir, &file);
                    let failed = result.is_err() && file.selectable();
                    let text = result.unwrap_or_else(|e| format!("{e:#}"));
                    let diff = parse_checkout_diff(&text);
                    let digest = if failed || diff.rows.last().is_some_and(|r| r.text == "Preview truncated") {
                        None
                    } else {
                        hunks::digest(&file, &text)
                    };
                    (diff, failed, digest)
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                if let Some(r) = this.checkout.as_mut().filter(|r| Arc::ptr_eq(&r.diff, &ticket)) {
                    r.preview_failed = failed;
                    r.hunk_digest = digest;
                    r.diff = Arc::new(lines);
                    cx.notify();
                }
            });
        })
        .detach();
        cx.notify();
    }

    pub fn checkout_undo_button(&self, cx: &mut Context<Self>) -> Option<gpui::Stateful<Div>> {
        let r = self.checkout.as_ref()?;
        let undo = self.checkout_watch.as_ref()?.undo.as_ref()?;
        let caption = if undo.count == 1 { "Undo discard" } else { "Undo discards" };
        (r.pending.is_none() && !self.checkout_writing && !r.loading)
            .then(|| button("undo-discard", caption, false).on_click(cx.listener(|this, _, _, cx| this.undo_discard(cx))))
    }

    fn undo_discard(&mut self, cx: &mut Context<Self>) {
        let Some(r) = &self.checkout else { return };
        let Some(undo) = self.checkout_watch.as_ref().and_then(|w| w.undo.clone()) else { return };
        if self.mode != Mode::Live
            || r.loading
            || self.checkout_writing
            || r.pending.is_some()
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
                this.checkout_watch = None;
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
        if self.mode == Mode::Demo {
            let Some(r) = &mut self.checkout else { return };
            if let Some(Landing::Fork { project, name }) = &self.landing
                && let Some(op) = self.check_runs.get(&(true, project.clone(), name.clone()))
                && let Ok(mut state) = op.state.lock()
            {
                for (i, pick) in r.selection().clone() {
                    let path = &r.snapshot.files[i].path;
                    if let Some(hunks) = r.demo_hunks.get_mut(path) {
                        match pick {
                            Pick::File => hunks.clear(),
                            Pick::Hunks { ids, .. } => {
                                for n in ids.into_iter().rev() {
                                    hunks.remove(n);
                                }
                            }
                        }
                    }
                }
                state.checkout.retain(|path| r.demo_hunks.get(path).is_none_or(|h| !h.is_empty()));
                state.checkout_reviewed = true;
            }
            self.reload_checkout(cx);
            return;
        }
        let Some(r) = &self.checkout else { return };
        if r.loading
            || r.read_error.is_some()
            || r.pending.is_some() != discard
            || r.selection().is_empty()
            || self.pulling.contains(&r.project)
            || self.project_path(&r.project).as_deref() != Some(r.dir.as_str())
        {
            return;
        }
        let message = (!discard).then(|| r.message.read(cx).text().trim().to_owned());
        if message.as_ref().is_some_and(String::is_empty) {
            return;
        }
        let selected = r.selection().clone();
        let (dir, ticket) = (r.dir.clone(), r.snapshot.clone());
        self.checkout_writing = true;
        cx.spawn(async move |this, cx| {
            let snapshot = ticket.clone();
            let result =
                cx.background_executor().spawn(async move { checkout::apply(&dir, &snapshot, &selected, message.as_deref()) }).await;
            let _ = this.update(cx, |this, cx| {
                this.checkout_writing = false;
                this.checkout_watch = None;
                this.live.poke.store(true, Ordering::Relaxed);
                let same = this.checkout.as_ref().is_some_and(|r| Arc::ptr_eq(&r.snapshot, &ticket));
                match result {
                    Ok(()) => {
                        this.say(if discard { "Discarded selected changes." } else { "Committed selected changes." }, cx);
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
                            r.reset_confirmation();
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
    let selectable: BTreeSet<_> = rows.iter().copied().filter(|&i| r.snapshot.files[i].selectable()).collect();
    let all = !selectable.is_empty() && selectable.iter().all(|i| r.checked.get(i) == Some(&Pick::File));
    let ticket = r.snapshot.clone();
    let mut list = div()
        .w(px(310.))
        .h_full()
        .flex_none()
        .flex()
        .flex_col()
        .border_r_1()
        .border_color(theme::rule())
        .child(
            div()
                .flex_none()
                .h(px(44.))
                .flex()
                .items_center()
                .px(px(14.))
                .gap(px(7.))
                .border_b_1()
                .border_color(theme::rule())
                .text_size(px(13.))
                .font_weight(FontWeight::SEMIBOLD)
                .child(if r.pending.is_some() { "Selected files" } else { "Changed files" })
                .child(num(rows.len().to_string()).text_color(theme::muted()))
                .child(div().flex_1())
                .when(r.pending.is_none() && !selectable.is_empty(), |d| {
                    d.child(
                        action("checkout-all")
                            .text_size(px(12.))
                            .font_weight(FontWeight::MEDIUM)
                            .text_color(theme::muted())
                            .hover(|s| s.text_color(theme::text()))
                            .child(if all {
                                "Clear selection"
                            } else if q.is_empty() {
                                "Select all"
                            } else {
                                "Select matches"
                            })
                            .on_click(cx.listener(move |this, _, _, cx| {
                                if let Some(r) = this.checkout.as_mut().filter(|r| Arc::ptr_eq(&r.snapshot, &ticket)) {
                                    r.selection_changed(cx);
                                    if all {
                                        r.checked.retain(|i, _| !selectable.contains(i));
                                    } else {
                                        r.checked.extend(selectable.iter().map(|&i| (i, Pick::File)));
                                    }
                                    cx.notify();
                                }
                            })),
                    )
                }),
        )
        .when(r.pending.is_none(), |d| d.child(div().flex_none().p(px(10.)).child(search_field("checkout-clear", &r.filter, cx))));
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
                        let checked = r.selection().contains_key(&i);
                        let partial = matches!(r.selection().get(&i), Some(Pick::Hunks { .. }));
                        let stats = matches!(f.status.as_str(), " M" | "M " | "MM")
                            .then(|| r.snapshot.stats.get(&f.path))
                            .flatten()
                            .filter(|_| f.selectable());
                        let enabled = f.selectable() && r.pending.is_none() && !this.checkout_writing;
                        let (name, parent) = f.path.rsplit_once('/').map_or((f.path.as_str(), ""), |(dir, file)| (file, dir));
                        let (status, color) = match f.status.trim() {
                            _ if !f.selectable() => ("Read only", theme::muted()),
                            "??" => ("New", theme::success()),
                            "A" | "AM" => ("Added", theme::success()),
                            "D" | "MD" => ("Deleted", theme::danger()),
                            _ => ("Modified", theme::amber()),
                        };
                        let ticket = r.snapshot.clone();
                        let preview = ticket.clone();
                        let context = ticket.clone();
                        let active = r.current == Some(i);
                        Some(
                            div()
                                .w_full()
                                .h(px(46.))
                                .flex()
                                .items_center()
                                .pl(px(2.))
                                .pr(px(10.))
                                .gap(px(4.))
                                .rounded(px(7.))
                                .when(active, |d| d.bg(theme::white(0.08)))
                                .when(enabled, |d| {
                                    d.on_mouse_down(
                                        gpui::MouseButton::Right,
                                        cx.listener(move |this, ev, _, cx| this.checkout_context(&context, i, ev, cx)),
                                    )
                                })
                                .when(!active, |d| d.hover(|s| s.bg(theme::white(0.04))))
                                .child(
                                    action_if(("checkout-check", i), enabled)
                                        .size(px(26.))
                                        .flex()
                                        .items_center()
                                        .justify_center()
                                        .child(selection::check(checked, partial))
                                        .when(enabled, |d| {
                                            d.on_click(cx.listener(move |this, ev: &gpui::ClickEvent, _, cx| {
                                                this.checkout_click(&ticket, i, true, ev.modifiers().shift, cx);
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
                                        .gap(px(8.))
                                        .child(
                                            div()
                                                .flex_1()
                                                .min_w_0()
                                                .flex()
                                                .flex_col()
                                                .child(
                                                    div()
                                                        .text_size(px(13.))
                                                        .font_weight(FontWeight::MEDIUM)
                                                        .text_color(if active { theme::text() } else { theme::body() })
                                                        .clipped_as(name.to_owned(), f.path.clone()),
                                                )
                                                .when(!parent.is_empty(), |d| {
                                                    d.child(
                                                        div()
                                                            .text_color(theme::muted())
                                                            .text_size(px(11.5))
                                                            .clipped_path(parent.to_owned()),
                                                    )
                                                }),
                                        )
                                        .child(match stats {
                                            Some(&(added, removed)) => super::review::row_counts(added, removed),
                                            None => div().flex_none().text_size(px(11.5)).text_color(color).child(status),
                                        })
                                        .on_click(cx.listener(move |this, ev: &gpui::ClickEvent, _, cx| {
                                            let m = ev.modifiers();
                                            this.checkout_click(&preview, i, m.platform || m.control, m.shift, cx);
                                        })),
                                ),
                        )
                    })
                    .collect::<Vec<_>>()
            }),
        )
        .px(px(6.))
        .flex_1()
        .min_h_0(),
    );
    list
}

fn diff(r: &Review, cx: &mut Context<Shell>) -> Div {
    let pane = div().flex_1().min_w_0().h_full().flex().flex_col();
    let Some(i) = r.current else { return pane };
    let file = &r.snapshot.files[i];
    let diff = &r.diff;
    let pane = pane.child(
        div()
            .h(px(44.))
            .flex_none()
            .flex()
            .items_center()
            .gap(px(12.))
            .px(px(16.))
            .border_b_1()
            .border_color(theme::rule())
            .child(div().flex_1().min_w_0().font_family(MONO).text_size(px(12.5)).clipped_path(file.path.clone()))
            .when(diff.added + diff.removed > 0, |d| d.child(super::review::counts(diff.added, diff.removed))),
    );
    if diff.rows.is_empty() {
        return pane.child(div().p(px(16.)).text_color(theme::muted()).child("Reading changes…"));
    }
    let diff = diff.clone();
    let rows = diff.rows.clone();
    let headers = selection::hunk_rows(&diff);
    pane.child(
        uniform_list(
            ("checkout-diff", i),
            rows.len(),
            cx.processor(move |shell: &mut Shell, range: std::ops::Range<usize>, _, cx| {
                range
                    .map(|n| {
                        if let Ok(idx) = headers.binary_search(&n)
                            && let Some(header) = selection::hunk(shell, i, &diff, &headers, idx, cx)
                        {
                            return header;
                        }
                        super::review::diff_row(n, &rows, false, false, false, None)
                    })
                    .collect::<Vec<_>>()
            }),
        )
        .flex_1()
        .min_h_0(),
    )
}

fn actions(shell: &Shell, r: &Review, w: &World, cx: &mut Context<Shell>) -> Div {
    let row = div().flex_none().flex().items_center().gap(px(12.));
    if shell.checkout_writing {
        return row.child(busy_button("checkout-writing", if r.pending.is_some() { "Discarding" } else { "Updating checkout" }));
    }
    if w.project(&r.project).is_some_and(|p| p.background_loop == Some(true))
        || w.runs.iter().any(|run| run.project == r.project && run.kind == RunKind::Loop)
    {
        return row
            .child(notice(Tone::Warn, "Loop running", "You can review files while it finishes.").flex_1())
            .when(r.pending.is_some(), |d| {
                d.child(button("cancel-pending", "Cancel", false).on_click(cx.listener(|this, _, _, cx| this.leave_checkout(cx))))
            });
    }
    let disabled = r.selection().is_empty() || shell.op_running() || shell.pulling.contains(&r.project);
    if r.pending.is_some() {
        let what = composer::summary(r.selection());
        return row
            .child(
                notice(Tone::Warn, format!("Discard {what}?"), "Undo is available here for seven days if these files stay unchanged.")
                    .flex_1(),
            )
            .child(button("checkout-cancel", "Cancel", false).on_click(cx.listener(|this, _, _, cx| this.leave_checkout(cx))))
            .child(if disabled {
                idle_button("checkout-discard", "Discard", "Wait for Git to finish.")
            } else {
                danger_button("checkout-discard", "Discard").on_click(cx.listener(|this, _, _, cx| this.write_checkout(true, cx)))
            });
    }
    composer::card(shell, r, disabled, cx)
}

pub fn render(shell: &Shell, r: &Review, w: &World, cx: &mut Context<Shell>) -> Div {
    let mut page = div().flex_1().min_h_0().px(px(28.)).pb(px(16.)).flex().flex_col().gap(px(12.));
    if let Some(e) = &r.read_error {
        return page.child(notice(Tone::Fail, "Could not read changes", SharedString::from(e.clone())));
    }
    if let Some(e) = &r.error {
        page = page.child(notice(Tone::Fail, "Could not finish the request", SharedString::from(e.clone())));
    }
    if r.loading || r.snapshot.files.is_empty() {
        return page.child(div().flex_1().flex().items_center().justify_center().child(if r.loading {
            empty_state("", "Reading changes…", "")
        } else {
            empty_state("check-circle", "No uncommitted changes", "New edits will appear here automatically.")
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
    .when(shell.run_menu == Some(selection::MENU), |d| d.children(selection::menu(r, cx)))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::model::RowKind;

    #[test]
    fn selection_follows_reviewed_paths_and_drops_changed_files() {
        let before = checkout::simulated(&["b".into(), "c".into()]);
        let mut after = checkout::simulated(&["a".into(), "b".into(), "c".into()]);
        let mut checked = Selection::from([(0, Pick::File), (1, Pick::File)]);
        after.files[2].status = "M ".into();
        assert_eq!(reconcile(&before, &after, &mut checked, Some(1)), Some(2));
        assert_eq!(checked, Selection::from([(1, Pick::File)]));
        let mut other = checkout::simulated(&["b".into()]);
        other.branch = "refs/heads/other".into();
        assert_eq!(reconcile(&after, &other, &mut checked, Some(0)), None);
        assert!(checked.is_empty());
    }

    #[test]
    fn checkout_diff_keeps_both_stages_and_numbers_new_files() {
        let patch = "diff --git a/f b/f\nindex a..b\n--- a/f\n+++ b/f\n@@ -3 +3 @@\n--- old\n+++ new\n";
        let diff = parse_checkout_diff(&format!("Staged\n{patch}Working tree\n{patch}"));
        assert_eq!((diff.added, diff.removed), (2, 2));
        assert_eq!(diff.rows[0].text, "Staged");
        assert_eq!(diff.rows[2].old, Some(3));
        assert_eq!(diff.rows[3].text, "++ new");
        assert_eq!(diff.rows[4].text, "Working tree");
        let diff = parse_checkout_diff("New file\n+one\n+two\nPreview truncated");
        assert_eq!(diff.rows[2].new, Some(2));
        assert!(diff.rows[3].kind == RowKind::Note);
        assert_eq!(parse_checkout_diff("Binary file · 12 bytes").rows[0].text, "Binary file · 12 bytes");
    }
}
