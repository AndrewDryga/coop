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

mod comments;
pub(crate) use comments::Comments;
mod composer;
mod feed;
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

enum Edit {
    Commit,
    Discard(Selection),
    DiscardFiles(Selection),
    Undo,
}

enum Refresh {
    Discard(Selection, Option<checkout::Discard>),
    Undo,
}

// Keep one previous snapshot for the inline Undo. The Git receipt remains
// authoritative even after leaving Review or restarting the app.
struct RemovedHunk {
    before: Arc<Snapshot>,
    file: usize,
    remaining: Option<usize>,
    n: usize,
    digest: [u8; 32],
    staged: bool,
}

type DemoHunks = HashMap<String, Vec<&'static str>>;

pub struct Review {
    project: String,
    dir: String,
    filter: Entity<TextInput>,
    message: Entity<TextInput>,
    comments: Comments,
    snapshot: Arc<Snapshot>,
    checked: Selection,
    pending: Option<Selection>,
    highlights: selection::Highlights,
    menu: Option<(gpui::Point<gpui::Pixels>, bool)>,
    refresh: Option<Refresh>,
    removed: Option<RemovedHunk>,
    demo_hunks: DemoHunks,
    demo_undo: Vec<(Vec<String>, DemoHunks)>,
    drafting: bool,
    generated: Option<String>,
    feed: feed::Feed,
    loading: bool,
    read_error: Option<String>,
    error: Option<String>,
}

impl Review {
    pub fn heading(&self, cx: &gpui::App) -> Div {
        let branch = self.snapshot.branch.strip_prefix("refs/heads/").unwrap_or_default();
        div()
            .ml(px(12.))
            .flex()
            .items_end()
            .min_w_0()
            .gap(px(8.))
            .text_color(theme::muted())
            .child(header_text(div(), theme::SANS, 13., FontWeight::MEDIUM, cx).min_w_0().clipped(self.project.clone()))
            .when(!branch.is_empty(), |d| {
                d.child(icon("branch", 14., theme::muted()).self_center())
                    .child(header_text(div(), MONO, 12., FontWeight::NORMAL, cx).min_w_0().clipped(branch.to_owned()))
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
fn reconcile(old: &Snapshot, new: &Snapshot, checked: &mut Selection, highlights: &mut selection::Highlights, verified: bool) {
    let positions: HashMap<_, _> = new.files.iter().enumerate().map(|(i, f)| (f.path.as_str(), i)).collect();
    let position = |f: &Change| positions.get(f.path.as_str()).copied();
    let selected = std::mem::take(checked);
    if verified || old.same_base(new) {
        for (i, pick) in selected {
            let file = &old.files[i];
            if let Some(j) = position(file)
                && new.files[j] == *file
            {
                checked.insert(j, pick);
            }
        }
    }
    highlights.anchor = highlights.anchor.and_then(|i| position(&old.files[i]));
    highlights.files = highlights.files.iter().filter_map(|&i| position(&old.files[i])).filter(|&j| new.files[j].selectable()).collect();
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
                let mut previews = feed::Previews::default();
                loop {
                    let (tx, events) = async_channel::bounded(1);
                    let watcher = checkout::watch(&path, tx);
                    loop {
                        // Subscribe before reading. An edit during a read queues
                        // one more pass, even for a burst of writes and renames.
                        let result =
                            if open { checkout::inspect(&path) } else { checkout::list(&path).map(Snapshot::listing) }.map(Arc::new);
                        let slots = if open && let Ok(data) = &result {
                            let Some(slots) = previews.read(&path, data.clone(), || updates.is_closed()) else { return };
                            slots
                        } else {
                            Vec::new()
                        };
                        let retry = watcher.is_err() || result.is_err();
                        let undo = first.then(|| checkout::undo::latest(&path));
                        first = false;
                        if updates.send((result, slots, undo)).await.is_err() {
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
            while let Ok((result, slots, undo)) = results.recv().await {
                if this
                    .update(cx, |shell, cx| {
                        if let Some(watch) = &mut shell.checkout_watch
                            && !shell.checkout_writing
                            && watch.open == shell.checkout.is_some()
                        {
                            if let Some(undo) = undo {
                                watch.undo = undo;
                            }
                            shell.update_checkout(result, slots, cx);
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

    fn update_checkout(&mut self, result: anyhow::Result<Arc<Snapshot>>, slots: Vec<feed::Slot>, cx: &mut Context<Self>) {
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
        if (self.run_menu == Some(selection::MENU) && !result.as_ref().is_ok_and(|data| &r.snapshot == data))
            || (self.run_menu == Some(composer::MENU) && !result.as_ref().is_ok_and(|data| !data.files.is_empty()))
        {
            self.run_menu = None;
        }
        r.loading = false;
        r.read_error = None;
        let data = match result {
            Ok(data) if r.snapshot == data && !r.feed.failed() && r.refresh.is_none() => return,
            Ok(data) => data,
            Err(e) => {
                r.reset_confirmation();
                r.refresh = None;
                r.removed = None;
                r.checked.clear();
                r.selection_changed(cx);
                r.read_error = Some(format!("{e:#}"));
                return;
            }
        };
        self.reconcile_checkout(data, slots, cx);
    }

    fn reconcile_checkout(&mut self, data: Arc<Snapshot>, slots: Vec<feed::Slot>, cx: &mut Context<Self>) {
        let Some(r) = &mut self.checkout else { return };
        let previous = r.checked.len();
        let undo = self.checkout_watch.as_ref().and_then(|w| w.undo.as_ref());
        let recent = r.removed.take().filter(|h| h.before.same_base(&data));
        let mut keep = None;
        let mut staged_changed = false;
        let verified = match r.refresh.take() {
            Some(Refresh::Discard(targets, receipt))
                if receipt.as_ref().map_or(self.mode == Mode::Demo, |d| d.matches(&r.snapshot, &data, undo)) =>
            {
                if selection::single_hunk(&targets)
                    && let Some((&i, Pick::Hunks { digest, ids })) = targets.first_key_value()
                    && let Some(&n) = ids.first()
                {
                    let path = &r.snapshot.files[i].path;
                    let remaining = data.files.iter().position(|f| &f.path == path);
                    if let Some(pick) = r.checked.get(&i) {
                        staged_changed = match pick {
                            Pick::File => true,
                            Pick::Hunks { ids, .. } => ids.contains(&n),
                        };
                        if let Some(j) = remaining {
                            keep = r.feed.survivors(i, &slots[j], digest, n, pick).map(|p| (j, p));
                        }
                    }
                    r.removed =
                        Some(RemovedHunk { before: r.snapshot.clone(), file: i, remaining, n, digest: *digest, staged: staged_changed });
                }
                true
            }
            Some(Refresh::Undo) if recent.is_some() => {
                if let Some(h) = recent
                    && let Some(j) = data.files.iter().position(|f| *f == h.before.files[h.file])
                {
                    staged_changed = h.staged;
                    keep = r.feed.restored(&h, &slots[j], &r.checked).map(|p| (j, p));
                }
                true
            }
            _ => false,
        };
        reconcile(&r.snapshot, &data, &mut r.checked, &mut r.highlights, verified);
        r.checked.extend(keep);
        if staged_changed || previous != r.checked.len() {
            r.selection_changed(cx);
        }
        r.feed.refresh(&r.snapshot, &data, slots);
        r.comments.drag = None;
        r.reset_confirmation();
        r.snapshot = data;
        self.follow_checkout_filter(true, cx);
    }

    fn follow_checkout_filter(&mut self, changed: bool, cx: &mut Context<Self>) {
        let Some(r) = self.checkout.as_mut() else { return };
        let q = r.filter.read(cx).text().trim().to_lowercase();
        let files = r.visible(&q);
        r.highlights.filter(&files);
        r.feed.display(files, changed);
        cx.notify();
    }

    pub fn stash_checkout_notes(&mut self) {
        if let Some(mut r) = self.checkout.take()
            && !r.comments.is_empty()
        {
            r.comments.drag = None;
            self.checkout_notes.insert((r.project, r.dir), r.comments);
        }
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
        self.stash_checkout_notes();
        let comments = self.checkout_notes.remove(&(project.to_string(), dir.clone())).unwrap_or_else(|| Comments::new(cx));
        cx.observe(&filter, |this, _, cx| this.follow_checkout_filter(false, cx)).detach();
        cx.observe(&message, |_, _, cx| cx.notify()).detach();
        self.checkout = Some(Review {
            project: project.to_owned(),
            dir,
            filter,
            message,
            comments,
            snapshot: Arc::default(),
            checked: Selection::new(),
            pending: None,
            highlights: selection::Highlights::default(),
            refresh: None,
            removed: None,
            menu: None,
            demo_hunks: HashMap::new(),
            demo_undo: Vec::new(),
            drafting: false,
            generated: None,
            feed: feed::Feed::default(),
            loading: false,
            read_error: None,
            error: None,
        });
        self.reload_checkout(cx);
    }

    pub fn leave_checkout(&mut self, cx: &mut Context<Self>) {
        if matches!(self.run_menu, Some(selection::MENU | composer::MENU)) {
            self.shut_run_menu(cx);
        }
        if self.checkout_writing {
            return;
        }
        if let Some(r) = self.checkout.as_mut().filter(|r| r.pending.is_some()) {
            r.reset_confirmation();
            self.follow_checkout_filter(false, cx);
        } else {
            self.stash_checkout_notes();
        }
        cx.notify();
    }

    fn reload_checkout(&mut self, cx: &mut Context<Self>) {
        let Some(r) = self.checkout.as_mut() else { return };
        if r.loading || self.checkout_writing {
            return;
        }
        if self.mode == Mode::Demo {
            let Some(Landing::Fork { project, name }) = &self.landing else { return };
            let Some(op) = self.check_runs.get(&(true, project.clone(), name.clone())) else { return };
            let Ok(paths) = op.state.lock().map(|state| state.checkout.clone()) else { return };
            let mut snapshot = checkout::simulated(&paths);
            let mut slots = Vec::new();
            for file in &mut snapshot.files {
                let hunks = r.demo_hunks.entry(file.path.clone()).or_insert_with(|| match file.path.as_str() {
                    "src/quota.rs" => vec![
                        "@@ -1 +1 @@\n-const LIMIT: u32 = 5;\n+const LIMIT: u32 = 10;\n",
                        "@@ -27 +27 @@\n-    assert_eq!(limit(), 5);\n+    assert_eq!(limit(), 10);\n",
                    ],
                    "README.md" => vec!["@@ -1 +1 @@\n-Five requests per minute.\n+Ten requests per minute.\n"],
                    _ => vec!["@@ -1 +1 @@\n-  port: 3000\n+  port: 3001\n"],
                });
                file.set_demo_content(&hunks.concat());
                let patch = format!("Working tree\ndiff --git a/demo b/demo\n{}", hunks.concat());
                slots.push(feed::Slot::new(feed::Preview::new(file, Ok(patch))));
                let n = hunks.len() as u32;
                snapshot.stats.insert(file.path.clone(), (n, n));
            }
            self.reconcile_checkout(Arc::new(snapshot), slots, cx);
            return;
        }
        r.checked.clear();
        r.selection_changed(cx);
        r.reset_confirmation();
        r.loading = true;
        r.highlights = selection::Highlights::default();
        r.refresh = None;
        r.removed = None;
        r.snapshot = Arc::default();
        r.read_error = None;
        r.error = None;
        r.feed = feed::Feed::default();
        self.checkout_watch = None;
        cx.notify();
    }

    pub fn checkout_undo_button(&self, cx: &mut Context<Self>) -> Option<gpui::Stateful<Div>> {
        let r = self.checkout.as_ref()?;
        let count = match self.mode {
            Mode::Live => self.checkout_watch.as_ref()?.undo.as_ref()?.count,
            Mode::Demo => r.demo_undo.last().map(|_| 1)?,
        };
        let caption = if r.removed.as_ref().is_some_and(|h| h.remaining.is_none()) {
            "Hunk discarded · Undo"
        } else if count == 1 {
            "Undo discard"
        } else {
            "Undo discards"
        };
        (r.pending.is_none() && !self.checkout_writing && !r.loading).then(|| {
            button("undo-discard", caption, false)
                .tooltip(tip("Restore the last discard. Available for seven days if the files and staging stay unchanged."))
                .on_click(cx.listener(|this, _, _, cx| this.write_checkout(Edit::Undo, cx)))
        })
    }

    fn write_checkout(&mut self, edit: Edit, cx: &mut Context<Self>) {
        if self.op_running() {
            return;
        }
        let Some(r) = &self.checkout else { return };
        if r.loading
            || self.pulling.contains(&r.project)
            || (self.mode == Mode::Live && self.project_path(&r.project).as_deref() != Some(&r.dir))
        {
            return;
        }
        // A row action owns its one reviewed hunk, never the composer's checks.
        // Larger discards must still match the exact pending confirmation.
        let commit = matches!(edit, Edit::Commit);
        let (selected, success) = match edit {
            Edit::DiscardFiles(targets)
                if r.pending.is_none()
                    && r.menu.is_some_and(|(_, confirm)| confirm)
                    && !targets.is_empty()
                    && targets == r.highlighted_files() =>
            {
                (Some(targets), "Discarded file changes.")
            }
            Edit::Discard(targets) => {
                let allowed = match &r.pending {
                    Some(pending) => !targets.is_empty() && *pending == targets,
                    None => selection::single_hunk(&targets),
                };
                if !allowed {
                    return;
                }
                (Some(targets), "Discarded selected changes.")
            }
            Edit::Commit if r.pending.is_none() && !r.checked.is_empty() => (Some(r.checked.clone()), "Committed selected changes."),
            Edit::Undo if r.pending.is_none() => (None, "Restored discarded changes."),
            _ => return,
        };
        let message = commit.then(|| r.message.read(cx).text().trim().to_owned());
        if (selected.is_some() && r.read_error.is_some()) || message.as_ref().is_some_and(String::is_empty) {
            return;
        }
        if self.mode == Mode::Demo {
            self.edit_demo_checkout(selected, commit, cx);
            return;
        }
        let (dir, ticket) = (r.dir.clone(), r.snapshot.clone());
        let undo = self.checkout_watch.as_ref().and_then(|w| w.undo.clone());
        let in_place = !commit;
        self.checkout_writing = true;
        if let Some(r) = &mut self.checkout {
            r.loading = in_place;
            r.error = None;
        }
        cx.spawn(async move |this, cx| {
            let snapshot = ticket.clone();
            let result = cx
                .background_executor()
                .spawn(async move {
                    if let Some(selected) = selected {
                        checkout::apply(&dir, &snapshot, &selected, message.as_deref())
                            .map(|receipt| receipt.map(|receipt| (selected, Some(receipt))))
                    } else if let Some(undo) = undo {
                        checkout::undo::restore(&dir, &undo).map(|_| None)
                    } else {
                        anyhow::bail!("There is no discard to undo.")
                    }
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                this.checkout_writing = false;
                // Re-subscribe before reading the new snapshot and its Undo receipt.
                // Keep the old feed mounted until reconciliation so the scroll anchor,
                // draft and still-valid picks survive repeated hunk actions.
                this.checkout_watch = None;
                this.live.poke.store(true, Ordering::Relaxed);
                let same = this.checkout.as_ref().is_some_and(|r| Arc::ptr_eq(&r.snapshot, &ticket));
                match result {
                    Ok(discard) if in_place && same => {
                        if let Some(r) = &mut this.checkout {
                            r.refresh = Some(discard.map_or(Refresh::Undo, |(targets, receipt)| Refresh::Discard(targets, receipt)));
                            r.reset_confirmation();
                        }
                    }
                    Ok(_) => {
                        this.say(success, cx);
                        if same {
                            if let Some(r) = &this.checkout
                                && commit
                            {
                                r.message.update(cx, |field, cx| field.set_text("", cx));
                            }
                            this.reload_checkout(cx);
                        }
                    }
                    Err(e) => {
                        if let Some(r) = this.checkout.as_mut().filter(|_| same) {
                            r.reset_confirmation();
                            r.removed = None;
                            r.error = Some(format!("{e:#}"));
                            this.follow_checkout_filter(false, cx);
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

    fn edit_demo_checkout(&mut self, selected: Option<Selection>, commit: bool, cx: &mut Context<Self>) {
        let Some(r) = &mut self.checkout else { return };
        let Some(Landing::Fork { project, name }) = &self.landing else { return };
        let Some(op) = self.check_runs.get(&(true, project.clone(), name.clone())) else { return };
        let Ok(mut state) = op.state.lock() else { return };
        if let Some(selected) = selected {
            if commit {
                r.demo_undo.clear();
                r.message.update(cx, |field, cx| field.set_text("", cx));
            } else {
                r.refresh = Some(Refresh::Discard(selected.clone(), None));
                r.demo_undo.push((state.checkout.clone(), r.demo_hunks.clone()));
            }
            for (i, pick) in selected {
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
        } else if let Some((paths, hunks)) = r.demo_undo.pop() {
            r.refresh = Some(Refresh::Undo);
            state.checkout = paths;
            r.demo_hunks = hunks;
        }
        state.checkout_reviewed = true;
        drop(state);
        self.reload_checkout(cx);
    }
}

fn file_list(r: &Review, cx: &mut Context<Shell>) -> Div {
    let q = r.filter.read(cx).text().trim().to_lowercase();
    let rows = r.visible(&q);
    let selectable: BTreeSet<_> = rows.iter().copied().filter(|&i| r.snapshot.files[i].selectable()).collect();
    let all = !selectable.is_empty() && selectable.iter().all(|i| r.feed.fully_staged(*i, r.checked.get(i)));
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
                                "Unstage all"
                            } else if q.is_empty() {
                                "Stage all"
                            } else {
                                "Stage matches"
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
                let current = r.feed.current_file();
                range
                    .filter_map(|n| {
                        let i = rows[n];
                        let f = r.snapshot.files.get(i)?;
                        let checked = r.checked.contains_key(&i);
                        let partial = checked && !r.feed.fully_staged(i, r.checked.get(&i));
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
                        let highlighted = r.highlights.files.contains(&i);
                        let active = highlighted || current == Some(i);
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
                                .when(active, |d| d.bg(if highlighted { theme::alpha(theme::cyan(), 0.14) } else { theme::white(0.08) }))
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
                                            d.on_click(cx.listener(move |this, _, _, cx| {
                                                this.stage_file(&ticket, i, cx);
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

fn actions(shell: &Shell, r: &Review, w: &World, cx: &mut Context<Shell>) -> Div {
    let row = div().flex_none().flex().items_center().gap(px(12.));
    if shell.checkout_writing && !r.loading {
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
    let disabled = r.loading || r.selection().is_empty() || shell.op_running() || shell.pulling.contains(&r.project);
    if let Some(targets) = &r.pending {
        let what = composer::summary(targets);
        return row
            .justify_end()
            .child(div().text_size(px(13.)).font_weight(FontWeight::MEDIUM).child(format!("Discard {what}?")))
            .child(button("checkout-cancel", "Cancel", false).on_click(cx.listener(|this, _, _, cx| this.leave_checkout(cx))))
            .child(if disabled {
                idle_button("checkout-discard", "Discard", "Wait for Git to finish.")
            } else {
                let targets = targets.clone();
                let ticket = r.snapshot.clone();
                danger_button("checkout-discard", "Discard")
                    .tooltip(tip("Undo is available for seven days if the files and staging stay unchanged."))
                    .on_click(cx.listener(move |this, _, _, cx| {
                        if this.checkout.as_ref().is_some_and(|r| Arc::ptr_eq(&r.snapshot, &ticket) && r.pending.as_ref() == Some(&targets))
                        {
                            this.write_checkout(Edit::Discard(targets.clone()), cx);
                        }
                    }))
            });
    }
    composer::card(shell, r, w, disabled, cx)
}

pub fn render(shell: &Shell, r: &Review, w: &World, cx: &mut Context<Shell>) -> Div {
    let mut page = div().flex_1().min_h_0().px(px(28.)).pb(px(16.)).flex().flex_col().gap(px(12.));
    if let Some(e) = &r.read_error {
        return page.child(notice(Tone::Fail, "Could not read changes", SharedString::from(e.clone()))).children(comments::tray(r, cx));
    }
    if let Some(e) = &r.error {
        page = page.child(notice(Tone::Fail, "Could not finish the request", SharedString::from(e.clone())));
    }
    if r.snapshot.files.is_empty() {
        return page
            .child(div().flex_1().flex().items_center().justify_center().child(if r.loading {
                empty_state("", "Reading changes…", "")
            } else {
                empty_state("check-circle", "No uncommitted changes", "New edits will appear here automatically.")
            }))
            .children(comments::tray(r, cx));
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
            .child(div().flex_1().min_w_0().flex().flex_col().child(feed::pane(shell, r, cx)).children(comments::tray(r, cx))),
    )
    .child(actions(shell, r, w, cx))
    .when(shell.run_menu == Some(selection::MENU), |d| {
        d.children(selection::menu(r, shell.op_running() || shell.pulling.contains(&r.project) || r.loading, cx))
    })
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
        let mut highlights = selection::Highlights { files: [0, 1].into(), anchor: Some(1) };
        reconcile(&before, &after, &mut checked, &mut highlights, false);
        assert_eq!(highlights.anchor, Some(2));
        assert_eq!(highlights.files, [1, 2].into());
        assert_eq!(checked, Selection::from([(1, Pick::File)]));
        let mut other = checkout::simulated(&["b".into()]);
        other.branch = "refs/heads/other".into();
        reconcile(&after, &other, &mut checked, &mut highlights, false);
        assert_eq!(highlights.anchor, None);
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
