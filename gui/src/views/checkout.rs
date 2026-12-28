//! Shared working tree review for a project or its selected fork.
use std::collections::{BTreeSet, HashMap};
use std::sync::{Arc, atomic::Ordering};
use std::time::Duration;

use gpui::{Context, Div, Entity, FontWeight, SharedString, div, prelude::*, px, uniform_list};

use crate::git::checkout::{
    self, Change, Snapshot,
    hunks::{self, Pick, Selection},
};
use crate::input::TextInput;
use crate::model::{Diff, MERGE_CHECKOUT_CHANGED, OpKind, RunKind, World, parse_checkout_diff, path_line};
use crate::theme::{self, MONO};
use crate::ui::*;

mod comments;
pub(crate) use comments::Comments;
mod composer;
use super::draft;
mod feed;
pub(crate) use feed::Pictures;
mod history;
mod selection;

pub(crate) const TITLE: &str = "Uncommitted changes";
pub(super) const DISCARDED: &str = "Discarded changes";
pub(super) const RECOVERY_HINT: &str = "Shows what you discarded in the last 7 days, to restore it";

#[derive(Clone, PartialEq)]
struct ForkTarget {
    parent: String,
    name: String,
    branch: String,
    isolated: bool,
}

impl ForkTarget {
    fn resolve(p: &crate::model::Project, name: &str) -> Option<(Self, String)> {
        let f = p.forks.iter().find(|f| f.name == name && !f.path.is_empty() && f.path != p.path)?;
        Some((Self { parent: p.path.clone(), name: f.name.clone(), branch: f.branch.clone(), isolated: f.isolated }, f.path.clone()))
    }
}

// Dropping the foreground task also drops the native subscription.
pub struct Watch {
    fork: Option<ForkTarget>,
    project: String,
    dir: String,
    open: bool,
    pub(super) count: Option<Result<usize, ()>>,
    pub(super) history: Vec<checkout::undo::Undo>,
    full_history: bool,
    pub(super) history_loaded: bool,
    _task: gpui::Task<()>,
}

impl Watch {
    pub(super) fn for_checkout(&self, project: &str, fork: Option<&str>) -> bool {
        self.project == project && self.fork.as_ref().map(|f| f.name.as_str()) == fork
    }
}

enum Edit {
    Commit,
    Discard(Selection),
    DiscardFiles(Selection),
    Restore(history::Target),
}

enum Refresh {
    Discard(Selection, Option<checkout::Discard>),
    Undo,
}

// Reconcile staged neighbors when restoring the most recent hunk from history.
struct RemovedHunk {
    target: history::Target,
    before: Arc<Snapshot>,
    file: usize,
    remaining: Option<usize>,
    n: usize,
    digest: [u8; 32],
    staged: bool,
}

type DemoHunks = HashMap<String, Vec<&'static str>>;

const RETURN_SECONDS: u8 = 5;

pub struct Review {
    return_in: Option<u8>,
    fork: Option<ForkTarget>,
    showing_edits: bool,
    project: String,
    dir: String,
    filter: Entity<TextInput>,
    message: Entity<TextInput>,
    comments: Comments,
    snapshot: Arc<Snapshot>,
    checked: Selection,
    discarding: BTreeSet<usize>,
    highlights: selection::Highlights,
    /// The file menu's place, and the files its discard question names while it asks.
    menu: Option<(gpui::Point<gpui::Pixels>, Option<Selection>)>,
    refresh: Option<Refresh>,
    removed: Option<RemovedHunk>,
    demo_hunks: DemoHunks,
    history: Option<history::History>,
    demo_undo: Vec<history::Demo>,
    drafting: Option<Arc<()>>,
    generated: Option<String>,
    feed: feed::Feed,
    /// The file list's place, so Tab can show a file row its edge cuts.
    files: gpui::UniformListScrollHandle,
    loading: bool,
    read_error: Option<String>,
    /// The action that failed and what it said: the title of the notice and its cause.
    error: Option<(Failed, String)>,
}

impl Review {
    pub fn heading(&self) -> Div {
        let branch = self.snapshot.branch.strip_prefix("refs/heads/").unwrap_or_default();
        super::review::project_branch(&self.project, branch).ml(px(theme::SPACE_12)).text_color(theme::muted())
    }

    /// The listed files' paths, the file filter and the message field, for the window self-test.
    pub fn paths(&self) -> Vec<String> {
        self.snapshot.files.iter().map(|f| f.path.clone()).collect()
    }

    /// For a picture: a commit message is being written.
    /// How many files have a part picked for the commit.
    pub fn picked(&self) -> usize {
        self.checked.len()
    }

    pub fn show_drafting(&mut self) {
        self.drafting = Some(Arc::new(()));
    }

    pub fn filter(&self) -> &Entity<TextInput> {
        &self.filter
    }

    pub fn message(&self) -> &Entity<TextInput> {
        &self.message
    }

    fn can_return(&self, cx: &gpui::App) -> bool {
        !self.loading
            && self.history.is_none()
            && self.error.is_none()
            && self.read_error.is_none()
            && self.message.read(cx).content.is_empty()
            && self.comments.is_empty(cx)
    }

    fn selection_changed(&mut self, cx: &mut Context<Shell>) {
        self.drafting = None;
        if let Some(generated) = self.generated.take()
            && self.message.read(cx).text() == generated
        {
            self.message.update(cx, |field, cx| field.set_text("", cx));
        }
        self.error = None;
    }

    fn redisplay(&mut self, cx: &gpui::App) {
        let q = self.filter.read(cx).content.trim().to_lowercase();
        self.feed.redisplay(self.visible(&q));
    }

    // A staged rename is one row, at its new path: the path it left has no row of its own, and
    // the filter finds the row by either name.
    fn visible(&self, q: &str) -> Vec<usize> {
        let pairs = &self.feed.pairs;
        let old: BTreeSet<usize> = pairs.values().copied().collect();
        let named = |i: usize| self.snapshot.files[i].shown().to_lowercase().contains(q);
        (0..self.snapshot.files.len())
            .filter(|i| !old.contains(i))
            .filter(|&i| !self.discarding.contains(&i) && (q.is_empty() || named(i) || pairs.get(&i).is_some_and(|&o| named(o))))
            .collect()
    }

    /// Whether row `i` is in the commit, and whether only a part of it is: some hunks, or one
    /// path of a rename.
    fn row_staged(&self, i: usize) -> (bool, bool) {
        let old = self.feed.pairs.get(&i).copied();
        let any = self.checked.contains_key(&i) || old.is_some_and(|o| self.checked.contains_key(&o));
        let full = self.feed.fully_staged(i, self.checked.get(&i)) && old.is_none_or(|o| self.checked.contains_key(&o));
        (any, any && !full)
    }

    /// `rows` with the path each renamed row left, so an action on the row takes both paths.
    fn with_old_paths(&self, mut rows: Selection) -> Selection {
        let pairs = &self.feed.pairs;
        let old: Vec<usize> = rows.iter().filter(|(_, p)| matches!(p, Pick::File)).filter_map(|(i, _)| pairs.get(i).copied()).collect();
        rows.extend(old.into_iter().map(|o| (o, Pick::File)));
        rows
    }
}

// An edit can reorder the entire list. Keep a checked path only if the
// exact bytes, staging and base that the person reviewed still match.
fn reconcile(old: &Snapshot, new: &Snapshot, checked: &mut Selection, highlights: &mut selection::Highlights, verified: bool) {
    if checked.is_empty() && highlights.files.is_empty() && highlights.anchor.is_none() {
        return;
    }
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

// Time spent queued behind a slow scan already counts toward the debounce.
fn checkout_delay(queued: Duration) -> Duration {
    Duration::from_millis(150).saturating_sub(queued)
}

impl Shell {
    pub fn standalone_checkout(&self) -> Option<&Review> {
        self.checkout.as_ref().filter(|r| r.fork.is_none())
    }

    pub(crate) fn fork_edits(&self) -> Option<&Review> {
        self.checkout.as_ref().filter(|r| r.fork.is_some() && r.showing_edits && self.tab == Tab::Files)
    }

    pub(super) fn fork_count(&self) -> Option<Result<usize, ()>> {
        self.checkout_watch.as_ref().filter(|w| w.fork.is_some()).and_then(|w| w.count)
    }

    pub fn show_committed_files(&mut self) {
        self.tab = Tab::Files;
        if let Some(r) = &mut self.checkout {
            r.showing_edits = false;
        }
    }

    pub fn show_fork_edits(&mut self, show: bool, cx: &mut Context<Self>) {
        self.tab = Tab::Files;
        self.selecting = None;
        if let Some(r) = self.checkout.as_mut().filter(|r| r.fork.is_some()) {
            r.showing_edits = show;
            if show {
                r.history = None;
            }
        } else if show
            && let Some(Landing::Fork { project, name }) = self.landing.clone()
        {
            let target = {
                let w = self.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                w.project(&project).and_then(|p| ForkTarget::resolve(p, &name))
            };
            if let Some((target, path)) = target {
                self.open_checkout_at(&project, path, Some(target), cx);
            }
        }
        cx.notify();
    }

    pub fn sync_checkout_watch(&mut self, w: &World, cx: &mut Context<Self>) {
        let name = self
            .standalone_checkout()
            .map(|r| r.project.as_str())
            .or_else(|| self.landing.as_ref().map(Landing::project))
            .or(self.scope.project.as_deref());
        let Some(p) = name.and_then(|name| w.project(name)).filter(|_| self.mode == Mode::Live && self.page == Page::Review) else {
            self.checkout_watch = None;
            self.parent_watch = None;
            return;
        };
        let fork = match &self.landing {
            Some(Landing::Fork { name, .. }) if self.standalone_checkout().is_none() => {
                let Some(resolved) = ForkTarget::resolve(p, name) else {
                    self.stash_checkout_notes(cx);
                    self.checkout_watch = None;
                    self.parent_watch = None;
                    return;
                };
                Some(resolved)
            }
            _ => None,
        };
        let (target, dir) = fork.unzip();
        let dir = dir.as_ref().unwrap_or(&p.path);
        if self.checkout.as_ref().is_some_and(|r| r.fork != target || &r.dir != dir || r.project != p.name) {
            self.stash_checkout_notes(cx);
        }
        // Only a merge refused for tracked edits needs a second subscription to the parent.
        if let Some(fork) = &target
            && let Some(op) = self.check_run(&p.name, &fork.name)
            && op.kind == OpKind::Merge
            && op.state.lock().is_ok_and(|s| s.exit == Some(MERGE_CHECKOUT_CHANGED))
        {
            self.watch_tree(&p.name, &p.path, None, true, cx);
        } else {
            self.parent_watch = None;
        }
        self.watch_tree(&p.name, dir, target, false, cx);
    }

    fn watch_tree(&mut self, project: &str, dir: &str, fork: Option<ForkTarget>, parent: bool, cx: &mut Context<Self>) {
        let open = !parent && self.checkout.is_some();
        let full_history = open && self.checkout.as_ref().is_some_and(|r| r.history.is_some());
        let slot = if parent { &self.parent_watch } else { &self.checkout_watch };
        let previous = slot.as_ref().filter(|watch| watch.project == project && watch.dir == dir && watch.fork == fork);
        if previous.is_some_and(|watch| watch.open == open && watch.full_history == full_history) {
            return;
        }
        let count = previous.and_then(|watch| watch.count);
        let path = dir.to_owned();
        let mut previews = self.checkout.as_ref().filter(|_| open).map(|r| r.feed.cache(r.snapshot.clone())).unwrap_or_default();
        let task = cx.spawn(async move |this, cx| {
            let executor = cx.background_executor().clone();
            let (updates, results) = async_channel::bounded(1);
            // Installing and dropping an FSEvents stream can both block. Keep
            // the entire lifetime on the worker, including on navigation.
            let _reader = cx.background_executor().spawn(async move {
                let mut history = checkout::undo::history(&path, full_history);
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
                        if open && let Ok(data) = &result {
                            checkout::undo::assess(&path, data, &mut history);
                        }
                        if updates.send((result, slots, history.clone())).await.is_err() {
                            return;
                        }
                        if retry {
                            executor.timer(Duration::from_secs(3)).await;
                            break;
                        }
                        let Ok(first) = events.recv().await else { break };
                        let delay = checkout_delay(first.elapsed());
                        if !delay.is_zero() {
                            executor.timer(delay).await;
                        }
                        let _ = events.try_recv();
                        if events.is_closed() {
                            break;
                        }
                    }
                }
            });
            while let Ok((result, slots, history)) = results.recv().await {
                if this
                    .update(cx, |shell, cx| {
                        let slot = if parent { &mut shell.parent_watch } else { &mut shell.checkout_watch };
                        // Keep header counts live across Uncommit. Only an open
                        // diff needs to wait for a writer to reconcile its picks.
                        if let Some(watch) = slot
                            && (parent || (watch.open == shell.checkout.is_some() && (!open || !shell.checkout_writing)))
                        {
                            if open
                                && !watch.history_loaded
                                && let Some(history) = shell.checkout.as_mut().and_then(|r| r.history.as_mut())
                            {
                                // A new watch can put a different receipt at the same position.
                                history.collapse();
                            }
                            watch.history = history;
                            watch.history_loaded = true;
                            shell.update_checkout(parent, result, slots, cx);
                        }
                    })
                    .is_err()
                {
                    break;
                }
            }
        });
        let slot = if parent { &mut self.parent_watch } else { &mut self.checkout_watch };
        *slot = Some(Watch {
            fork,
            project: project.to_owned(),
            dir: dir.to_owned(),
            open,
            count,
            history: Vec::new(),
            full_history,
            history_loaded: false,
            _task: task,
        });
    }

    fn update_checkout(&mut self, parent: bool, result: anyhow::Result<Arc<Snapshot>>, slots: Vec<feed::Slot>, cx: &mut Context<Self>) {
        let slot = if parent { &mut self.parent_watch } else { &mut self.checkout_watch };
        let Some(watch) = slot else { return };
        watch.count = Some(result.as_ref().map(|data| data.changed()).map_err(|_| ()));
        if watch.fork.is_none()
            && let Ok(data) = &result
        {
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
        if !watch.open {
            return;
        }
        let Some(r) = self.checkout.as_mut() else { return };
        if (self.run_menu == Some(selection::MENU) && !result.as_ref().is_ok_and(|data| &r.snapshot == data))
            || (self.run_menu == Some(draft::MENU) && !result.as_ref().is_ok_and(|data| !data.files.is_empty()))
        {
            self.run_menu = None;
        }
        if r.fork.is_some() && r.history.is_none() && result.as_ref().is_ok_and(|data| data.files.is_empty()) {
            if r.message.read(cx).content.is_empty() {
                self.checkout = None;
                return;
            }
            r.showing_edits = false;
        }
        r.discarding.clear();
        r.loading = false;
        r.read_error = None;
        let data = match result {
            Ok(data) if r.snapshot == data && !r.feed.failed() && r.refresh.is_none() => return,
            Ok(data) => data,
            Err(e) => {
                r.menu = None;
                r.refresh = None;
                r.removed = None;
                r.checked.clear();
                r.selection_changed(cx);
                r.redisplay(cx);
                r.read_error = Some(format!("{e:#}"));
                return;
            }
        };
        self.reconcile_checkout(data, slots, cx);
    }

    fn reconcile_checkout(&mut self, data: Arc<Snapshot>, slots: Vec<feed::Slot>, cx: &mut Context<Self>) {
        let latest = self.checkout.as_ref().and_then(|r| history::latest(self, r));
        let Some(r) = &mut self.checkout else { return };
        if !data.files.is_empty() {
            r.return_in = Some(RETURN_SECONDS);
        }
        let previous = r.checked.len();
        let undo = self.checkout_watch.as_ref().and_then(|w| w.history.first());
        let recent = r.removed.take().filter(|h| h.before.same_base(&data));
        let mut keep = None;
        let mut staged_changed = false;
        let verified = match r.refresh.take() {
            Some(Refresh::Discard(targets, receipt))
                if receipt.as_ref().map_or(self.mode == Mode::Demo, |d| d.matches(&r.snapshot, &data, undo)) =>
            {
                if selection::single_hunk(&targets)
                    && let Some(target) = latest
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
                    r.removed = Some(RemovedHunk {
                        target,
                        before: r.snapshot.clone(),
                        file: i,
                        remaining,
                        n,
                        digest: *digest,
                        staged: staged_changed,
                    });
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
        r.drafting = None;
        r.feed.refresh(&r.snapshot, &data, slots);
        r.comments.drag = None;
        r.menu = None;
        r.snapshot = data;
        self.follow_checkout_filter(true, cx);
    }

    fn follow_checkout_filter(&mut self, changed: bool, cx: &mut Context<Self>) {
        let Some(r) = self.checkout.as_mut() else { return };
        let q = r.filter.read(cx).content.trim().to_lowercase();
        let files = r.visible(&q);
        r.highlights.filter(&files);
        r.feed.display(files, changed);
        cx.notify();
    }

    pub fn stash_checkout_notes(&mut self, cx: &gpui::App) {
        if let Some(mut r) = self.checkout.take()
            && !r.comments.is_empty(cx)
        {
            r.comments.drag = None;
            self.checkout_notes.insert((r.project, r.dir), r.comments);
        }
    }

    /// For a picture: the open page as it is after a draft or a commit failed.
    #[cfg(feature = "shots")]
    pub fn stage_checkout_error(&mut self, draft: bool) {
        if let Some(r) = &mut self.checkout {
            r.error = Some(if draft {
                // text: what a crashed program prints, kept as it prints it
                (Failed::Draft, "panic: runtime error: invalid memory address or nil pointer dereference [signal SIGSEGV: segmentation violation code=0x2 addr=0x0 pc=0x1050a95d8]".into())
            } else {
                (Failed::Commit, "Could not sign the commit. Check this Mac’s Git name, email and signing key.: error: cannot run gpg: No such file or directory\nerror: gpg failed to sign the data".into())
            });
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
                None => return self.warn(crate::ui::PROJECT_GONE, cx),
            },
        };
        self.open_checkout_at(project, dir, None, cx);
    }

    fn open_checkout_at(&mut self, project: &str, dir: String, fork: Option<ForkTarget>, cx: &mut Context<Self>) {
        self.dismiss_transient_controls();
        let filter = cx.new(|cx| TextInput::new("Find files", cx).bare());
        let message = cx.new(|cx| TextInput::new("Describe what changed and why", cx).area().bare().low());
        self.stash_checkout_notes(cx);
        let comments = self.checkout_notes.remove(&(project.to_string(), dir.clone())).unwrap_or_else(|| Comments::new(cx));
        cx.observe(&filter, |this, _, cx| this.follow_checkout_filter(false, cx)).detach();
        cx.observe(&message, |_, _, cx| cx.notify()).detach();
        self.checkout = Some(Review {
            return_in: Some(RETURN_SECONDS),
            fork,
            showing_edits: true,
            project: project.to_owned(),
            dir,
            filter,
            message,
            comments,
            snapshot: Arc::default(),
            checked: Selection::new(),
            discarding: BTreeSet::new(),
            highlights: selection::Highlights::default(),
            refresh: None,
            removed: None,
            menu: None,
            demo_hunks: HashMap::new(),
            history: None,
            demo_undo: Vec::new(),
            drafting: None,
            generated: None,
            feed: feed::Feed::default(),
            files: gpui::UniformListScrollHandle::new(),
            loading: false,
            read_error: None,
            error: None,
        });
        self.reload_checkout(cx);
    }

    // Use the window's maintenance tick. The countdown belongs to this checkout only.
    pub(crate) fn tick_checkout_return(&mut self, focused: bool, cx: &mut Context<Self>) {
        let Some(r) = self.checkout.as_mut().filter(|r| r.fork.is_none()) else { return };
        if !r.snapshot.files.is_empty()
            || !focused
            || self.page != Page::Review
            || self.sheet.is_some()
            || self.lightbox.is_some()
            || self.run_menu.is_some()
            || self.checkout_writing
            || !r.can_return(cx)
        {
            return;
        }
        if let Some(left) = r.return_in {
            if left <= 1 {
                self.leave_checkout(cx);
            } else {
                r.return_in = Some(left - 1);
                cx.notify();
            }
        }
    }

    pub fn leave_checkout(&mut self, cx: &mut Context<Self>) {
        if matches!(self.run_menu, Some(selection::MENU | draft::MENU | comments::MENU)) {
            self.shut_run_menu(cx);
        }
        if self.checkout_writing {
            return;
        }
        self.stash_checkout_notes(cx);
        cx.notify();
    }

    fn reload_checkout(&mut self, cx: &mut Context<Self>) {
        let Some(r) = self.checkout.as_mut() else { return };
        if r.loading || self.checkout_writing {
            return;
        }
        if self.mode == Mode::Demo {
            let Some(Landing::Fork { project, name }) = &self.landing else { return };
            // A merge coop refused names the files in the way; a fork's own edits are simulated.
            let paths = match self.check_runs.get(&(true, project.clone(), name.clone())) {
                Some(op) => {
                    let Ok(paths) = op.state.lock().map(|state| state.checkout.clone()) else { return };
                    paths
                }
                None if r.fork.is_some() => {
                    let mut paths = vec!["src/quota.rs".to_string(), "README.md".to_string()];
                    // `COOP_GUI_DIFF=kinds` adds a mode-only change, a lost final newline and hidden characters.
                    if std::env::var("COOP_GUI_DIFF").as_deref() == Ok("kinds") {
                        paths.extend(["scripts/release.sh".to_string(), "docs/limits.md".to_string(), "src/access.rs".to_string()]);
                    }
                    paths
                }
                None => return,
            };
            let mut snapshot = checkout::simulated(&paths);
            // `COOP_GUI_DIFF=kinds` also stages a rename, as `git mv` leaves it.
            if r.fork.is_some() && std::env::var("COOP_GUI_DIFF").as_deref() == Ok("kinds") {
                snapshot.simulate_rename("docs/quota.md", "docs/rate-limits.md");
                // Names that fail the check: a newline, and two that are not valid UTF-8.
                snapshot.simulate_unsafe(&[b"notes/to\ndo.txt", b"notes/caf\xe9.txt", b"notes/caf\xe8.txt"]);
            }
            if let Some(fork) = &r.fork {
                snapshot.branch = format!("refs/heads/{}", fork.branch);
            }
            let mut slots = Vec::new();
            for file in &mut snapshot.files {
                if let Some(why) = file.read_only_why() {
                    slots.push(feed::Slot::new(feed::Preview::new(file, Err(anyhow::anyhow!(why)))));
                    continue;
                }
                let hunks = r.demo_hunks.entry(file.path.clone()).or_insert_with(|| match file.path.as_str() {
                    "src/quota.rs" => vec![
                        "@@ -1 +1 @@\n-const LIMIT: u32 = 5;\n+const LIMIT: u32 = 10;\n",
                        "@@ -27 +27 @@\n-    assert_eq!(limit(), 5);\n+    assert_eq!(limit(), 10);\n",
                    ],
                    "README.md" => vec!["@@ -1 +1 @@\n-Five requests per minute.\n+Ten requests per minute.\n"],
                    "scripts/release.sh" => vec!["old mode 100644\nnew mode 100755\n"],
                    "docs/limits.md" => vec!["@@ -2 +2 @@\n-Five requests per minute.\n+Ten requests per minute.\n\\ No newline at end of file\n"],
                    // text: a diff sample
                    "src/access.rs" => vec!["@@ -2 +2,2 @@\n-    role == \"admin\"\n+    role == \"admin\u{202e} \u{2066}// owner only\u{2069}\u{2066}\" && role\u{200b} != \"\"\n+    // Reviewed by the \u{1f468}\u{200d}\u{1f469}\u{200d}\u{1f467} team \u{2764}\u{fe0f}\n"],
                    "docs/quota.md" => vec!["deleted file mode 100644\n@@ -1,2 +0,0 @@\n-# Rate limits\n-Ten requests per minute.\n"],
                    "docs/rate-limits.md" => vec!["new file mode 100644\n@@ -0,0 +1,2 @@\n+# Rate limits\n+Ten requests per minute.\n"],
                    _ => vec!["@@ -1 +1 @@\n-  port: 3000\n+  port: 3001\n"],
                });
                file.set_demo_content(&hunks.concat());
                let layer = if file.status.ends_with(' ') { "Staged" } else { "Working tree" };
                let patch = format!("{layer}\ndiff --git a/demo b/demo\n{}", hunks.concat());
                slots.push(feed::Slot::new(feed::Preview::new(file, Ok(patch))));
                let lines = |sign: char| hunks.iter().flat_map(|h| h.lines()).filter(|l| l.starts_with(sign)).count() as u32;
                snapshot.stats.insert(file.path.clone(), (lines('+'), lines('-')));
            }
            self.reconcile_checkout(Arc::new(snapshot), slots, cx);
            return;
        }
        r.checked.clear();
        r.selection_changed(cx);
        r.menu = None;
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

    fn write_checkout(&mut self, edit: Edit, cx: &mut Context<Self>) {
        if self.op_running() {
            return;
        }
        let Some(r) = &self.checkout else { return };
        if r.loading
            || self.pulling.contains(&r.project)
            || (self.mode == Mode::Live && self.project_path(&r.project).as_ref() != Some(r.fork.as_ref().map_or(&r.dir, |f| &f.parent)))
        {
            return;
        }
        // A row action owns its one reviewed hunk, never the composer's checks.
        // A file action must match the exact paths its question named, still highlighted.
        let commit = matches!(edit, Edit::Commit);
        let failed = match &edit {
            Edit::Commit => Failed::Commit,
            Edit::Restore(_) => Failed::Restore,
            _ => Failed::Discard,
        };
        let discard_files = matches!(edit, Edit::DiscardFiles(_));
        let restore = match &edit {
            Edit::Restore(target) if target.available(self, r) => Some(target.clone()),
            Edit::Restore(_) => return,
            _ => None,
        };
        let (selected, success) = match edit {
            Edit::DiscardFiles(targets) if r.discard_named() == Some(&targets) => (Some(targets), "Changes discarded."),
            Edit::Discard(targets) if selection::single_hunk(&targets) => (Some(targets), "Hunk discarded."),
            Edit::Commit if !r.checked.is_empty() => (Some(r.checked.clone()), "Committed."),
            Edit::Restore(_) => (None, "Changes restored."),
            _ => return,
        };
        let message = commit.then(|| r.message.read(cx).text().trim().to_owned());
        if (selected.is_some() && r.read_error.is_some()) || message.as_ref().is_some_and(String::is_empty) {
            return;
        }
        if self.mode == Mode::Demo {
            self.edit_demo_checkout(selected, commit, restore, cx);
            return;
        }
        if let Some(f) = &r.fork
            && (self.fork_agent_alive(&r.project, &f.name)
                || !matches!(&self.landing, Some(Landing::Fork { project, name }) if *project == r.project && *name == f.name))
        {
            return self.warn("Wait for the fork to be idle and review its changes again.", cx);
        }
        let fork = r.fork.clone();
        let (dir, ticket) = (r.dir.clone(), r.snapshot.clone());
        let restoring_hunk = r.removed.as_ref().is_some_and(|h| Some(&h.target) == restore.as_ref());
        let in_place = !commit;
        self.checkout_writing = true;
        if let Some(r) = &mut self.checkout {
            r.loading = in_place;
            r.drafting = None;
            r.error = None;
            // Hide confirmed paths immediately, keeping the reviewed snapshot
            // intact for the writer, rollback and watcher reconciliation.
            if discard_files && let Some(files) = &selected {
                r.discarding.extend(files.keys().copied());
                r.menu = None;
                r.redisplay(cx);
            }
        }
        cx.spawn(async move |this, cx| {
            let snapshot = ticket.clone();
            let result = cx
                .background_executor()
                .spawn(async move {
                    let _lock = if let Some(f) = &fork {
                        anyhow::ensure!(snapshot.branch.strip_prefix("refs/heads/") == Some(&f.name), "The fork branch changed.");
                        Some(checkout::ForkWrite::lock(&f.parent, &f.name, &dir, f.isolated, "edit")?)
                    } else {
                        None
                    };
                    if let Some(selected) = selected {
                        checkout::apply(&dir, &snapshot, &selected, message.as_deref())
                            .map(|receipt| receipt.map(|receipt| (selected, Some(receipt))))
                    } else if let Some(history::Target::Saved(undo)) = restore {
                        checkout::undo::restore(&dir, &undo).map(|_| None)
                    } else {
                        anyhow::bail!("There is nothing to restore.")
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
                            if discard.is_none() && !restoring_hunk {
                                r.removed = None;
                            }
                            r.refresh = Some(discard.map_or(Refresh::Undo, |(targets, receipt)| Refresh::Discard(targets, receipt)));
                            r.menu = None;
                        }
                    }
                    Ok(_) => {
                        this.say(success, cx);
                        if same {
                            if let Some(r) = &this.checkout
                                && commit
                            {
                                r.message.update(cx, |field, cx| field.set_text("", cx));
                                if let Some(f) = &r.fork {
                                    this.load_review(&r.project.clone(), &f.name.clone(), cx);
                                }
                            }
                            this.reload_checkout(cx);
                        }
                    }
                    Err(e) => {
                        if let Some(r) = this.checkout.as_mut().filter(|_| same) {
                            r.menu = None;
                            r.removed = None;
                            r.error = Some((failed, format!("{e:#}")));
                            r.discarding.clear();
                            r.redisplay(cx);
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

    fn edit_demo_checkout(&mut self, selected: Option<Selection>, commit: bool, restore: Option<history::Target>, cx: &mut Context<Self>) {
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
                r.demo_undo.push(history::Demo::capture(r, &selected));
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
        } else if let Some(history::Target::Demo(i)) = restore {
            r.refresh = Some(Refresh::Undo);
            if let Some(history) = &mut r.history {
                history.collapse();
            }
            let saved = r.demo_undo.remove(i);
            if i != r.demo_undo.len() {
                r.removed = None;
            }
            for (path, hunks) in saved.files {
                if !state.checkout.contains(&path) {
                    state.checkout.push(path.clone());
                }
                r.demo_hunks.insert(path, hunks);
            }
        }
        state.checkout_reviewed = true;
        drop(state);
        self.reload_checkout(cx);
    }
}

fn file_list(shell: &Shell, r: &Review, cx: &mut Context<Shell>) -> Div {
    let unfiltered = r.filter.read(cx).content.trim().is_empty();
    // On scroll, reuse the feed's filter. Materialize a bulk selection only on click.
    let rows = r.feed.files();
    let mut selectable = rows.iter().copied().filter(|&i| r.snapshot.files[i].selectable()).peekable();
    let any = selectable.peek().is_some();
    let all = any && selectable.all(|i| r.row_staged(i) == (true, false));
    let ticket = r.snapshot.clone();
    let mut list = div()
        .w(px(310.))
        .max_w(gpui::relative(0.42))
        .h_full()
        .flex_none()
        .flex()
        .flex_col()
        .border_r_1()
        .border_color(theme::rule())
        .child(
            div()
                .flex_none()
                .min_h(px(44.))
                .py(px(theme::SPACE_4))
                .flex()
                .flex_wrap()
                .items_center()
                .px(px(theme::SPACE_12))
                .gap(px(theme::SPACE_8))
                .border_b_1()
                .border_color(theme::rule())
                .type_lg()
                .font_weight(FontWeight::SEMIBOLD)
                .child("Changed files")
                .child(count_num(rows.len().to_string()))
                .child(div().flex_1())
                .when(any, |d| {
                    let label = match (all, unfiltered) {
                        (true, true) => "Unstage all",
                        (true, false) => "Unstage matches",
                        (false, true) => "Stage all",
                        (false, false) => "Stage matches",
                    };
                    let why = if r.loading {
                        Some("Wait for the changed files to load")
                    } else if shell.checkout_writing {
                        Some("Wait for the change in progress to finish")
                    } else {
                        None
                    };
                    d.child(match why {
                        Some(why) => ButtonSize::SMALL.idle("checkout-all", label, why),
                        None => ButtonSize::SMALL
                            .button("checkout-all", label, false)
                            .on_click(cx.listener(move |this, _, _, cx| {
                                if this.checkout_writing {
                                    return;
                                }
                                if let Some(r) = this.checkout.as_mut().filter(|r| !r.loading && Arc::ptr_eq(&r.snapshot, &ticket)) {
                                    let rows: Selection =
                                        r.feed.files().iter().copied().filter(|&i| r.snapshot.files[i].selectable()).map(|i| (i, Pick::File)).collect();
                                    let selectable = r.with_old_paths(rows);
                                    r.selection_changed(cx);
                                    if all {
                                        r.checked.retain(|i, _| !selectable.contains_key(i));
                                    } else {
                                        r.checked.extend(selectable);
                                    }
                                    cx.notify();
                                }
                            })),
                    })
                }),
        )
        .child(div().flex_none().p(px(theme::SPACE_8)).child(search_field("checkout-clear", &r.filter, cx)));
    let footer = history::link(shell, r, cx);
    if rows.is_empty() {
        return list
            .child(div().flex_1().p(px(theme::SPACE_12)).text_color(theme::muted()).when(r.discarding.is_empty(), |d| {
                d.child(if r.snapshot.files.is_empty() { "No uncommitted changes" } else { "No matching files" })
            }))
            .children(footer);
    }
    list = list.child(
        uniform_list(
            "checkout-files",
            rows.len(),
            cx.processor(move |this: &mut Shell, range: std::ops::Range<usize>, _, cx| {
                let Some(r) = &this.checkout else { return Vec::new() };
                let current = r.feed.current_file();
                let pairs = &r.feed.pairs;
                range
                    .filter_map(|n| {
                        let &i = r.feed.files().get(n)?;
                        let f = r.snapshot.files.get(i)?;
                        let (checked, partial) = r.row_staged(i);
                        // The path it left, by its name alone when the folder is the same.
                        let renamed_from = pairs.get(&i).and_then(|&o| r.snapshot.files.get(o)).map(|o| {
                            let old = o.shown();
                            match (old.rsplit_once('/'), f.shown().rsplit_once('/')) {
                                (Some((dir, name)), Some((same, _))) if dir == same => name,
                                _ => old,
                            }
                        });
                        let stats = matches!(f.status.as_str(), " M" | "M " | "MM")
                            .then(|| r.snapshot.stats.get(&f.path))
                            .flatten()
                            .filter(|_| f.selectable());
                        let enabled = f.selectable() && !r.loading && !this.checkout_writing;
                        let shown = f.shown();
                        // A folder row's path ends with its slash, which stays on the name.
                        let (name, parent) = match shown.trim_end_matches('/').rfind('/') {
                            Some(at) => (&shown[at + 1..], &shown[..at]),
                            None => (shown, ""),
                        };
                        let folder = f.folder.map(|files| (f.path.clone(), files));
                        let (state, color) = match f.status.trim() {
                            _ if f.folder.is_some() => ("New folder", theme::success()),
                            _ if !f.selectable() => ("Read only", theme::muted()),
                            _ if renamed_from.is_some() => ("Renamed", theme::body()),
                            "??" | "A" | "AM" => ("New", theme::success()),
                            "D" | "MD" => ("Deleted", theme::danger()),
                            _ => ("Modified", theme::body()),
                        };
                        let ticket = r.snapshot.clone();
                        let preview = ticket.clone();
                        let context = ticket.clone();
                        let more = ticket.clone();
                        let highlighted = r.highlights.files.contains(&i);
                        let active = highlighted || current == Some(i);
                        Some(
                            div()
                                .w_full()
                                .h(px(46.))
                                .flex()
                                .items_center()
                                .pl(px(theme::SPACE_2))
                                .when(folder.is_some(), |d| d.pr(px(theme::SPACE_12)))
                                .gap(px(theme::SPACE_4))
                                .group("checkout-row")
                                .when(active, |d| d.bg(if highlighted { theme::alpha(theme::cyan(), 0.14) } else { theme::wash_selected() }))
                                .when(enabled, |d| {
                                    d.on_mouse_down(
                                        gpui::MouseButton::Right,
                                        cx.listener(move |this, ev, _, cx| this.checkout_context(&context, i, ev, cx)),
                                    )
                                })
                                .when(!active, |d| d.hover(|s| s.bg(theme::wash_hover())))
                                // Where Control-Return opens this row's menu: under its name.
                                .when(enabled && current == Some(i), |d| {
                                    let at = this.row_menu_at.clone();
                                    d.child(gpui::canvas(move |row, _, _| at.set(Some(gpui::point(row.left() + px(40.), row.bottom()))), |_, _, _, _| {}).absolute().size_full())
                                })
                                .child(
                                    action_if(("checkout-check", i), enabled)
                                        .size(px(26.))
                                        .flex()
                                        .items_center()
                                        .justify_center()
                                        .child(check_mark(CheckState::of(checked, partial), enabled))
                                        .map(|d| if enabled { d } else { disabled(d, selection::stage_why(f.selectable(), r.loading)) })
                                        .when(enabled, |d| {
                                            d.on_click(cx.listener(move |this, _, _, cx| {
                                                this.stage_file(&ticket, i, cx);
                                            }))
                                        }),
                                )
                                .child(
                                    // To the row's end, so its focus ring goes round all of it.
                                    action(("checkout-file", i))
                                        .h_full()
                                        .px(px(theme::SPACE_6))
                                        .when(folder.is_none(), |d| d.pr(px(theme::SPACE_12)))
                                        .rounded(px(theme::RADIUS_6))
                                        .flex_1()
                                        .min_w_0()
                                        .flex()
                                        .items_center()
                                        .gap(px(theme::SPACE_8))
                                        .child(
                                            div()
                                                .flex_1()
                                                .min_w_0()
                                                .flex()
                                                .flex_col()
                                                .child(
                                                    div()
                                                        .type_md()
                                                        .font_weight(FontWeight::MEDIUM)
                                                        .text_color(if active { theme::text() } else { theme::body() })
                                                        .clipped_as(path_line(name), path_line(shown)),
                                                )
                                                // A staged rename names the path it left in place of the folder,
                                                // which the name shows on hover.
                                                .map(|d| match renamed_from {
                                                    Some(other) => d.child(
                                                        div()
                                                            .flex()
                                                            .gap(px(theme::SPACE_4))
                                                            .text_color(theme::muted())
                                                            .type_xs()
                                                            .child(div().flex_none().child("from"))
                                                            .child(div().min_w_0().clipped_path(path_line(other))),
                                                    ),
                                                    None if !parent.is_empty() => d.child(
                                                        div()
                                                            .text_color(theme::muted())
                                                            .type_xs()
                                                            .clipped_path(path_line(parent)),
                                                    ),
                                                    None => d,
                                                }),
                                        )
                                        .when(r.feed.hidden(i), |d| d.child(super::review::hidden_mark(("checkout-file-hidden", i))))
                                        .child(match stats {
                                            Some(&(added, removed)) => super::review::row_counts(added, removed),
                                            // A dot and the word, never a colored word alone.
                                            None => status(state, color),
                                        })
                                        .on_click(cx.listener(move |this, ev: &gpui::ClickEvent, _, cx| {
                                            let m = ev.modifiers();
                                            this.checkout_click(&preview, i, m.platform || m.control, m.shift, cx);
                                        })),
                                )
                                // A folder kept as one row: its files are listed, and can be acted on, once opened.
                                .when_some(folder.filter(|_| !r.loading && !this.checkout_writing), |d, (path, files)| {
                                    d.child(
                                        ghost_button(("checkout-folder", i), format!("List {}", crate::setup::count(files, "file")), false)
                                            .flex_none()
                                            .tipped("Lists every file in this folder, so you can review, stage or discard them")
                                            .on_click(cx.listener(move |this, _, _, cx| {
                                                cx.stop_propagation();
                                                let Some(dir) = this.checkout.as_ref().map(|r| r.dir.clone()) else { return };
                                                checkout::open_folder(&dir, &path);
                                                this.reload_checkout(cx);
                                            })),
                                    )
                                })
                                // The right click's menu for the keyboard: a Tab stop that takes no room and
                                // shows only while the keyboard is on it.
                                .when(enabled, |d| {
                                    d.child(
                                        small_icon_button(("checkout-more", i))
                                            .w(px(0.))
                                            .overflow_hidden()
                                            .ringed(|s| s.w(px(theme::HEIGHT_INLINE)))
                                            .child(icon(Glyph::More, theme::ICON_SM, theme::body()))
                                            .on_click(cx.listener(move |this, ev: &gpui::ClickEvent, _, cx| {
                                                this.checkout_menu(&more, i, ev.position(), cx)
                                            })),
                                    )
                                }),
                        )
                    })
                    .collect::<Vec<_>>()
            }),
        )
        .track_scroll(&r.files)
        .reveals_uniform(&r.files)
        .px(px(theme::SPACE_6))
        .flex_1()
        .min_h_0(),
    );
    list.children(footer)
}

fn actions(shell: &Shell, r: &Review, w: &World, cx: &mut Context<Shell>) -> Div {
    let row = div().flex_none().flex().items_center().gap(px(theme::SPACE_12));
    if shell.checkout_writing && !r.loading {
        return row.child(busy_button("checkout-writing", "Updating checkout"));
    }
    if let Some(fork) = &r.fork {
        if !r.loading && r.snapshot.branch.strip_prefix("refs/heads/") != Some(&fork.name) {
            return row.child(
                notice(Tone::Warn, "Different branch checked out", format!("Switch the fork back to {} to commit.", fork.name)).flex_1(),
            );
        }
        if shell.fork_agent_alive(&r.project, &fork.name)
            || !w.project(&r.project).is_some_and(|p| p.forks.iter().any(|f| f.path == r.dir && f.name == fork.name && !f.in_use()))
        {
            return row.child(notice(Tone::Warn, "Fork in use", "Wait for the agent to finish before committing.").flex_1());
        }
    } else if w.project(&r.project).is_some_and(|p| p.background_loop == Some(true))
        || w.runs.iter().any(|run| run.project == r.project && run.kind == RunKind::Loop)
    {
        return row.child(notice(Tone::Warn, "Loop running", "Wait for the loop to finish before committing.").flex_1());
    }
    let disabled = r.loading || r.checked.is_empty() || shell.op_running() || shell.pulling.contains(&r.project);
    composer::card(shell, r, w, disabled, cx)
}

/// The action a checkout notice is about. The notice names it, so the person knows what did not happen.
#[derive(Clone, Copy, PartialEq, Debug)]
pub(in crate::views) enum Failed {
    Draft,
    Commit,
    Discard,
    Restore,
}

impl Failed {
    fn title(self) -> &'static str {
        match self {
            Failed::Draft => "Could not write the commit message",
            Failed::Commit => "Could not commit",
            Failed::Discard => "Could not discard the changes",
            Failed::Restore => "Could not restore the changes",
        }
    }
}

pub fn render(shell: &Shell, r: &Review, w: &World, cx: &mut Context<Shell>) -> Div {
    let mut page = div().flex_1().min_h_0().px(px(if r.fork.is_some() { 20. } else { 28. })).pb(px(theme::SPACE_16)).flex().flex_col().gap(px(theme::SPACE_12));
    if let Some(e) = &r.read_error {
        return page
            .when(!r.comments.is_empty(cx) || shell.run_menu == Some(comments::MENU), |d| d.child(comments::toolbar(shell, r, cx)))
            .child(if r.fork.is_some() && e.ends_with(crate::git::checkout::NO_BRANCH) {
                // A fork whose agent is rebasing is on no branch for a while: not a failure.
                notice(Tone::Info, "The fork is in the middle of a rebase", "Its uncommitted changes show here when the rebase ends.")
            } else {
                notice(Tone::Fail, "Could not read changes", SharedString::from(e.clone()))
            });
    }
    if let Some((failed, e)) = &r.error {
        let close = crate::controls::remove_x("checkout-error-close").tipped("Hide this message").on_click(cx.listener(|this, _, _, cx| {
            if let Some(r) = &mut this.checkout {
                r.error = None;
            }
            cx.notify();
        }));
        let again = (*failed == Failed::Draft).then(|| {
            ButtonSize::SMALL.ghost("checkout-error-again", "Try again", true).on_click(cx.listener(|this, _, _, cx| {
                let target = {
                    let w = this.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                    crate::views::draft::Purpose::Commit.target(this, &w)
                };
                if let Some(target) = target {
                    this.draft_checkout_message(target, cx);
                }
            }))
        });
        let refresh = (e.as_str() == crate::git::checkout::FORK_MOVED).then(|| {
            ButtonSize::SMALL.ghost("checkout-error-refresh", "Refresh", true).on_click(cx.listener(|this, _, _, cx| {
                if let Some((project, fork)) = this.checkout.as_ref().and_then(|r| r.fork.as_ref().map(|f| (r.project.clone(), f.name.clone()))) {
                    this.load_review(&project, &fork, cx);
                }
                this.reload_checkout(cx);
            }))
        });
        page = page.child(notice(Tone::Fail, failed.title(), SharedString::from(e.clone())).children(again).children(refresh).child(close));
    }
    if r.snapshot.files.is_empty() && r.history.is_none() {
        return page
            .when(!r.comments.is_empty(cx) || shell.run_menu == Some(comments::MENU), |d| d.child(comments::toolbar(shell, r, cx)))
            .child(
                div()
                    .flex_1()
                    .flex()
                    .flex_col()
                    .items_center()
                    .justify_center()
                    .child(if r.loading {
                        shell.loading_state("Reading changes…")
                    } else {
                        let seconds = r.return_in.filter(|_| r.can_return(cx) && shell.run_menu.is_none());
                        empty_state(Glyph::File, "No uncommitted changes", "").pb(px(theme::SPACE_8)).when(
                            r.fork.is_none() && !shell.checkout_writing,
                            |d| {
                                d.child(
                                    div()
                                        .mt(px(theme::SPACE_12))
                                        .flex()
                                        .items_center()
                                        .gap(px(theme::SPACE_8))
                                        .child(
                                            button("checkout-back", "Back to Review", false)
                                                .when_some(seconds, |d, left| {
                                                    d.gap(px(theme::SPACE_8)).child(num(crate::model::fmt_dur(u64::from(left))).text_color(theme::muted()))
                                                })
                                                .on_click(cx.listener(|this, _, _, cx| this.leave_checkout(cx))),
                                        )
                                        .when(seconds.is_some(), |d| {
                                            let stay = button("checkout-stay", "Stay", false).on_click(cx.listener(|this, _, _, cx| {
                                                if let Some(r) = &mut this.checkout {
                                                    r.return_in = None;
                                                    cx.notify();
                                                }
                                            }));
                                            d.child(crate::controls::probe(stay, || "checkout stay"))
                                        }),
                                )
                            },
                        )
                    })
                    .children(history::link(shell, r, cx).filter(|_| !r.loading)),
            );
    }
    page.child(
        div()
            .flex_1()
            .min_h_0()
            .flex()
            .rounded(px(theme::RADIUS_10))
            .border_1()
            .border_color(theme::rule())
            .overflow_hidden()
            .when(!r.snapshot.files.is_empty(), |d| d.child(file_list(shell, r, cx)))
            .child(if let Some(history) = &r.history {
                history::pane(shell, r, history, cx)
            } else {
                div().flex_1().min_w_0().min_h_0().flex().flex_col().child(comments::toolbar(shell, r, cx)).child(feed::pane(shell, r, cx))
            }),
    )
    .when(r.history.is_none(), |d| d.child(actions(shell, r, w, cx)))
    .when(shell.run_menu == Some(selection::MENU), |d| {
        d.children(selection::menu(r, shell.op_running() || shell.pulling.contains(&r.project) || r.loading, &shell.confirm_focus, cx))
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::model::RowKind;

    #[test]
    fn events_wait_only_for_the_remainder_of_the_debounce() {
        assert_eq!(checkout_delay(Duration::ZERO), Duration::from_millis(150));
        assert_eq!(checkout_delay(Duration::from_millis(100)), Duration::from_millis(50));
        assert_eq!(checkout_delay(Duration::from_secs(1)), Duration::ZERO);
    }

    #[test]
    fn a_fork_never_uses_the_project_or_another_forks_changes() {
        let mut watch = Watch {
            project: "app".into(),
            dir: "/app".into(),
            fork: None,
            count: Some(Ok(41)),
            history: Vec::new(),
            history_loaded: true,
            open: false,
            full_history: false,
            _task: gpui::Task::ready(()),
        };
        assert!(watch.for_checkout("app", None));
        assert!(!watch.for_checkout("app", Some("quota")));
        watch.dir = "/fork".into();
        watch.fork = Some(ForkTarget { parent: "/app".into(), name: "quota".into(), branch: "work".into(), isolated: true });
        for count in [None, Some(Ok(0)), Some(Ok(3)), Some(Err(()))] {
            watch.count = count;
            assert!(watch.for_checkout("app", Some("quota")));
            assert!(!watch.for_checkout("app", None));
            assert!(!watch.for_checkout("app", Some("other")));
            assert!(!watch.for_checkout("other", Some("quota")));
        }
    }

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
        let mut anchor_only = selection::Highlights { anchor: Some(0), ..Default::default() };
        reconcile(&before, &after, &mut Selection::new(), &mut anchor_only, false);
        assert_eq!(anchor_only.anchor, Some(1));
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

    // `git diff --no-renames` of a working tree (git 2.50): a line added after a last line that
    // had no newline, and a script that is no longer executable. Words, never Git's header lines.
    #[test]
    fn checkout_diff_says_a_mode_change_and_a_missing_newline_in_words() {
        let patch = "Working tree\ndiff --git a/lose.txt b/lose.txt\nindex 1b32298..66455a1 100644\n--- a/lose.txt\n+++ b/lose.txt\n@@ -1,2 +1,3 @@\n x\n-y\n\\ No newline at end of file\n+y\n+z\n\\ No newline at end of file\ndiff --git a/run.sh b/run.sh\nold mode 100755\nnew mode 100644\n";
        let diff = parse_checkout_diff(patch);
        let notes: Vec<_> = diff.rows.iter().filter(|r| r.kind == RowKind::Note).map(|r| (r.text.as_str(), r.detail.as_deref())).collect();
        assert_eq!(
            notes,
            [
                ("Working tree", None),
                (crate::model::NO_NEWLINE, Some("The old file ends without a newline")),
                (crate::model::NO_NEWLINE, Some("The new file ends without a newline")),
                ("No longer executable", Some("Mode 100755 → 100644")),
            ]
        );
        assert_eq!((diff.added, diff.removed), (2, 1));
    }
}
