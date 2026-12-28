//! A single virtual list for all matching checkout files.
//! Compute every file height before publishing a snapshot, then draw visible lines only.
use super::super::review::{self, FILE_GAP, FILE_ROW, ROW};
use super::*;
use gpui::{AnyElement, ListAlignment, ListOffset, ListState, list};
use sha2::{Digest, Sha256};
use std::{cell::Cell, collections::HashSet, rc::Rc};

pub(super) struct Preview {
    pub diff: Diff,
    pub hunks: Vec<Hunk>,
    pub digest: Option<[u8; 32]>,
    pub revision: [u8; 32],
    signatures: Arc<[[u8; 32]]>,
    failed: bool,
    bytes: usize,
    /// A line holds a hidden or reordering character, found once when the preview is read.
    pub hidden: bool,
}

pub(super) struct Hunk {
    pub start: usize,
    row: usize,
    pub range: String,
}

// Keep the ordinal of every Git header across both staging sections. One
// hunk may include leading context and several runs of changed lines.
fn hunk_anchors(diff: &mut Diff) -> Option<Vec<Hunk>> {
    use crate::model::RowKind;
    let mut hunks = Vec::new();
    let mut header = None;
    for (i, row) in diff.rows.iter().enumerate() {
        match row.kind {
            RowKind::Hunk if header.is_some() => return None,
            RowKind::Hunk => header = Some((i - hunks.len(), &row.text)),
            RowKind::Add | RowKind::Del => {
                if let Some((start, range)) = header.take() {
                    hunks.push(Hunk { start, row: i - hunks.len() - 1, range: range.clone() });
                }
            }
            _ => {}
        }
    }
    if header.is_some() || hunks.is_empty() {
        return None;
    }
    Arc::make_mut(&mut diff.rows).retain(|r| r.kind != RowKind::Hunk);
    Some(hunks)
}

// Hash edits in their original layer and order. Discard can shift line
// numbers or context, but must never silently split or merge staged blocks.
fn signatures(text: &str) -> Arc<[[u8; 32]]> {
    let mut hashes = Vec::new();
    let mut staged = false;
    let mut active = false;
    for line in text.split_inclusive('\n') {
        if line == "Working tree\n" || line == "Staged\n" {
            staged = line.starts_with("Staged");
            active = false;
        } else if line.starts_with("@@ ") {
            hashes.push(Sha256::new().chain_update([u8::from(staged)]));
            active = true;
        } else if active && line.starts_with(['+', '-', '\\']) {
            hashes.last_mut().unwrap().update(line.as_bytes());
        }
    }
    hashes.into_iter().map(|h| <[u8; 32]>::from(h.finalize())).collect()
}

impl Preview {
    pub fn new(file: &Change, result: anyhow::Result<String>) -> Arc<Self> {
        let failed = result.is_err() && file.selectable();
        let text = result.unwrap_or_else(|e| format!("{e:#}"));
        let mut diff = parse_checkout_diff(text.strip_prefix("Working tree\n").unwrap_or(&text));
        // Before the hunk headers leave the rows: the function a header names is drawn too.
        let hidden = diff.rows.iter().any(|r| r.kind != crate::model::RowKind::Note && crate::model::has_hidden(&r.text));
        let digest =
            if failed || diff.rows.last().is_some_and(|r| r.kind == crate::model::RowKind::Note && r.text == "Preview truncated") { None } else { hunks::digest(file, &text) };
        let hunks = digest.and_then(|_| hunk_anchors(&mut diff)).unwrap_or_default();
        // New and deleted files also support comments, even without selectable hunks.
        let revision = digest.unwrap_or_else(|| Sha256::digest(text.as_bytes()).into());
        let signatures = if hunks.is_empty() { Arc::default() } else { signatures(&text) };
        Arc::new(Self { diff, hunks, digest, revision, signatures, failed, bytes: text.len(), hidden })
    }

    // Multiple runs of additions and removals may share one Git hunk.
    // Only its first change gets controls, but all its edits get the tint.
    fn line_state(&self, row: usize, pick: Option<&Pick>) -> (Option<usize>, bool) {
        use crate::model::RowKind;
        if !matches!(self.diff.rows[row].kind, RowKind::Add | RowKind::Del) {
            return (None, false);
        }
        let hunk = self.hunks.partition_point(|h| h.row <= row).checked_sub(1);
        let staged = match pick {
            Some(Pick::File) => true,
            Some(Pick::Hunks { ids, digest }) => self.digest.as_ref() == Some(digest) && hunk.is_some_and(|k| ids.contains(&k)),
            None => false,
        };
        (hunk.filter(|&k| self.hunks[k].row == row), staged)
    }
}

const CACHE_ROWS: usize = 100_000;
const CACHE_BYTES: usize = 24 << 20;

#[derive(Clone)]
pub(super) struct Slot {
    preview: Option<Arc<Preview>>,
    revision: [u8; 32],
    rows: usize,
    folded: bool,
    can_jump: bool,
    signatures: Arc<[[u8; 32]]>,
    /// The preview had a hidden or reordering character: kept when the preview is evicted.
    hidden: bool,
    /// The file is shown as the page it renders to, in one row, in place of its diff rows.
    rendered: bool,
}

impl Slot {
    pub fn new(preview: Arc<Preview>) -> Self {
        let rows = preview.diff.rows.len();
        let hidden = preview.hidden;
        let can_jump = preview.digest.is_some() && !preview.hunks.is_empty();
        Self {
            revision: preview.revision,
            signatures: preview.signatures.clone(),
            preview: Some(preview),
            rows,
            can_jump,
            folded: false,
            hidden,
            rendered: false,
        }
    }

    fn height(&self) -> usize {
        if self.folded {
            0
        } else if self.rendered {
            1
        } else {
            self.rows.max(1)
        }
    }
}

// A watch delivers a complete set of row counts in one update. Reuse
// unchanged files across filesystem events, including measurements for
// files whose text was evicted. Badge-only watches never read patches.
#[derive(Default)]
pub(super) struct Previews {
    snapshot: Arc<Snapshot>,
    slots: Vec<Slot>,
}

impl Previews {
    pub fn read(&mut self, dir: &str, snapshot: Arc<Snapshot>, cancelled: impl Fn() -> bool) -> Option<Vec<Slot>> {
        if cancelled() {
            return None;
        }
        if self.snapshot == snapshot && !self.slots.iter().any(|slot| slot.preview.as_ref().is_some_and(|p| p.failed)) {
            return Some(self.slots.clone());
        }
        let mut kept = HashMap::new();
        if self.snapshot.same_base(&snapshot) {
            for (f, slot) in self.snapshot.files.iter().zip(self.slots.drain(..)) {
                if !slot.preview.as_ref().is_some_and(|p| p.failed) {
                    kept.insert(&f.path, (f, slot));
                }
            }
        }
        let mut slots = Vec::with_capacity(snapshot.files.len());
        let (mut rows, mut bytes) = (0, 0);
        for chunk in snapshot.files.chunks(64) {
            if cancelled() {
                return None;
            }
            let missing: Vec<_> = chunk.iter().filter(|f| kept.get(&f.path).is_none_or(|(old, _)| old != f)).collect();
            let mut patches = if missing.is_empty() { HashMap::new() } else { checkout::previews(dir, &missing).unwrap_or_default() };
            for file in chunk {
                let mut slot = match kept.remove(&file.path) {
                    Some((old, slot)) if old == file => slot,
                    _ => {
                        if cancelled() {
                            return None;
                        }
                        let text = patches.remove(&file.path).map_or_else(|| checkout::preview(dir, file), Ok);
                        Slot::new(Preview::new(file, text))
                    }
                };
                if let Some(p) = &slot.preview {
                    if !p.failed && (rows >= CACHE_ROWS || bytes >= CACHE_BYTES) {
                        slot.preview = None;
                    } else {
                        rows += slot.rows;
                        bytes += p.bytes;
                    }
                }
                slots.push(slot);
            }
        }
        drop(kept);
        self.snapshot = snapshot;
        self.slots = slots;
        Some(self.slots.clone())
    }
}

#[derive(Clone, Copy)]
enum Jump {
    File(usize),
    Comment(usize, usize),
    Earlier(usize),
    PendingHunk(usize, usize),
}

pub(super) struct Feed {
    pub(super) pairs: HashMap<usize, usize>, // new path to old path in this snapshot
    state: ListState,
    slots: Vec<Slot>,
    files: Vec<usize>,
    headers: Arc<Vec<usize>>,
    loading: HashSet<usize>,
    jump: Rc<Cell<Option<Jump>>>,
    restore: Option<(usize, usize)>,
    /// The pictures kept for changed files, each by its version and path (`Review::kept_key`):
    /// a picture's earlier version, and both versions of an SVG, rendered. An error is why
    /// there is no picture; with no reason, that version is no picture or does not exist.
    kept: HashMap<KeptKey, Result<Kept, Option<crate::picture::Refused>>>,
    kept_loading: HashSet<KeptKey>,
    /// The file and version (true: the new one) a row asked for while it was drawn.
    kept_wanted: Rc<Cell<Option<(usize, bool)>>>,
    /// The text of each rendered file, by its version and path, or why there is none.
    pages: HashMap<KeptKey, Result<Rc<str>, &'static str>>,
    pages_loading: HashSet<KeptKey>,
    /// The file a rendered row asked to be read while it was drawn.
    page_wanted: Rc<Cell<Option<usize>>>,
}

type KeptKey = (String, String);

/// A picture the app keeps as a file of its own for a changed file.
#[derive(Clone)]
struct Kept {
    path: String,
    /// The size an SVG declares: its caption names that, not the size it was rendered at.
    declared: Option<(u32, u32)>,
}

impl Default for Feed {
    fn default() -> Self {
        Self {
            pairs: HashMap::new(),
            state: ListState::new(0, ListAlignment::Top, px(480.)),
            slots: Vec::new(),
            files: Vec::new(),
            headers: Arc::default(),
            loading: HashSet::new(),
            jump: Rc::default(),
            restore: None,
            kept: HashMap::new(),
            kept_loading: HashSet::new(),
            kept_wanted: Rc::default(),
            pages: HashMap::new(),
            pages_loading: HashSet::new(),
            page_wanted: Rc::default(),
        }
    }
}

impl Feed {
    // Remap by path after an edit. A slot and its hunk offsets belong to the
    // exact index and working copy from which the preview was read.
    pub fn refresh(&mut self, before: &Snapshot, after: &Snapshot, mut slots: Vec<Slot>) {
        self.restore = self.locate(self.state.logical_scroll_top().item_ix).and_then(|(i, row)| {
            let path = &before.files.get(i)?.path;
            after.files.iter().position(|f| &f.path == path).map(|j| (j, row)).or_else(|| {
                // Discarding the last hunk removes the file. Stay by its neighbor.
                Some((i.min(after.files.len().checked_sub(1)?), 0))
            })
        });
        // A file shown rendered stays so while it is edited or committed around.
        let rendered: HashSet<&String> = before.files.iter().zip(&self.slots).filter(|(_, slot)| slot.rendered).map(|(f, _)| &f.path).collect();
        let mut previous: HashMap<_, _> = if before.same_base(after) {
            before.files.iter().zip(self.slots.drain(..)).map(|(f, s)| (&f.path, (f, s))).collect()
        } else {
            HashMap::new()
        };
        for (f, slot) in after.files.iter().zip(&mut slots) {
            // The watcher's cache can predate a fold or unfold.
            slot.folded = false;
            if let Some((_, prior)) = previous.remove(&f.path).filter(|(old, prior)| *old == f && prior.revision == slot.revision) {
                slot.folded = prior.folded;
                if prior.preview.as_ref().is_some_and(|p| !p.failed) && prior.rows == slot.rows {
                    *slot = prior;
                }
            }
        }
        // One that can no longer be read as a page, such as a deleted file, goes back to its diff.
        for (f, slot) in after.files.iter().zip(&mut slots) {
            slot.rendered = rendered.contains(&f.path) && can_render(f);
        }
        self.pairs = after.rename_pairs();
        self.slots = slots;
        self.loading.clear();
        self.jump.set(None);
    }

    pub fn fully_staged(&self, i: usize, pick: Option<&Pick>) -> bool {
        match pick {
            Some(Pick::File) => true,
            Some(Pick::Hunks { digest, ids }) => {
                self.slots.get(i).is_some_and(|s| *digest == s.revision && ids.len() == s.signatures.len())
            }
            None => false,
        }
    }

    // The receipt already verified the entire working file and index. Require
    // the same hunk boundaries as well before shifting the remaining ordinals.
    pub fn survivors(&self, i: usize, fresh: &Slot, digest: &[u8; 32], n: usize, pick: &Pick) -> Option<Pick> {
        let old = self.slots.get(i)?;
        if !fresh.can_jump
            || old.revision != *digest
            || n >= old.signatures.len()
            || !old.signatures[..n].iter().chain(&old.signatures[n + 1..]).eq(fresh.signatures.iter())
        {
            return None;
        }
        match pick {
            Pick::File => Some(Pick::File),
            Pick::Hunks { digest: original, ids } if original == digest => {
                let ids: BTreeSet<_> = ids.iter().copied().filter(|&k| k != n).map(|k| k - usize::from(k > n)).collect();
                (!ids.is_empty()).then_some(Pick::Hunks { digest: fresh.revision, ids })
            }
            _ => None,
        }
    }

    pub fn restored(&self, h: &RemovedHunk, restored: &Slot, checked: &Selection) -> Option<Pick> {
        if !restored.can_jump || restored.revision != h.digest || h.n >= restored.signatures.len() {
            return None;
        }
        let mut ids = BTreeSet::new();
        if let Some(i) = h.remaining
            && let Some(pick) = checked.get(&i)
        {
            let current = self.slots.get(i)?;
            if !restored.signatures[..h.n].iter().chain(&restored.signatures[h.n + 1..]).eq(current.signatures.iter()) {
                return None;
            }
            match pick {
                Pick::File => ids.extend((0..restored.signatures.len()).filter(|&n| n != h.n)),
                Pick::Hunks { digest, ids: kept } if *digest == current.revision => {
                    ids.extend(kept.iter().map(|&k| k + usize::from(k >= h.n)))
                }
                _ => return None,
            }
        }
        if h.staged {
            ids.insert(h.n);
        }
        (!ids.is_empty()).then_some(Pick::Hunks { digest: h.digest, ids })
    }

    // A renewed watcher can reuse unchanged, already measured files. Its
    // normal base and fingerprint checks still apply to every cached slot.
    pub fn cache(&self, snapshot: Arc<Snapshot>) -> Previews {
        Previews { snapshot, slots: self.slots.clone() }
    }

    pub fn redisplay(&mut self, files: Vec<usize>) {
        if self.files == files {
            return;
        }
        self.restore = self.locate(self.state.logical_scroll_top().item_ix).and_then(|(i, n)| match files.binary_search(&i) {
            Ok(_) => Some((i, n)),
            Err(p) => files.get(p).or_else(|| files.last()).map(|&j| (j, 0)),
        });
        self.display(files, true);
    }

    pub fn failed(&self) -> bool {
        self.slots.iter().any(|s| s.preview.as_ref().is_some_and(|p| p.failed))
    }

    fn offsets(&mut self) -> usize {
        let mut next = 0;
        self.headers = Arc::new(
            self.files
                .iter()
                .map(|&i| {
                    let start = next;
                    next += self.slots[i].height() + 2; // pinned title and gap
                    start
                })
                .collect(),
        );
        next.saturating_sub(1)
    }

    fn locate(&self, row: usize) -> Option<(usize, usize)> {
        let p = self.headers.partition_point(|&h| h <= row).checked_sub(1)?;
        Some((self.files[p], row - self.headers[p]))
    }

    pub fn display(&mut self, files: Vec<usize>, refresh: bool) {
        if !refresh && self.files == files {
            return;
        }
        let top = self.state.logical_scroll_top();
        let old = self.restore.take();
        self.files = files;
        self.jump.set(None);
        let len = self.offsets();
        review::reset_diff(&self.state, len, self.headers.len());
        if refresh
            && let Some((i, local)) = old
            && let Ok(p) = self.files.binary_search(&i)
        {
            self.state
                .scroll_to(ListOffset { item_ix: self.headers[p] + local.min(self.slots[i].height()), offset_in_item: top.offset_in_item });
        }
    }

    fn resize(&mut self, i: usize, old: usize) {
        let Ok(p) = self.files.binary_search(&i) else { return };
        let height = self.slots[i].height();
        if old == height {
            return;
        }
        let header = self.headers[p];
        let mut top = self.state.logical_scroll_top();
        if top.item_ix > header + old {
            top.item_ix = top.item_ix - old + height;
        } else if top.item_ix > header + height {
            top = ListOffset { item_ix: header, offset_in_item: px(0.) };
        }
        let len = self.offsets();
        review::reset_diff(&self.state, len, self.headers.len());
        self.state.scroll_to(top);
    }

    // The last few files may share a viewport. Keep the clicked file highlighted
    // until the user scrolls, even if its header cannot reach the top.
    pub fn current_file(&self) -> Option<usize> {
        match self.jump.get() {
            Some(Jump::File(i) | Jump::Comment(i, _) | Jump::PendingHunk(i, _)) => Some(i),
            None | Some(Jump::Earlier(_)) => self.locate(self.state.logical_scroll_top().item_ix).map(|(i, _)| i),
        }
    }

    pub fn shows(&self, i: usize) -> bool {
        self.files.binary_search(&i).is_ok()
    }

    /// Whether file `i`'s preview, once read, had a line with a hidden or reordering character.
    pub fn hidden(&self, i: usize) -> bool {
        self.slots.get(i).is_some_and(|s| s.hidden)
    }

    pub(super) fn files(&self) -> &[usize] {
        &self.files
    }

    pub fn adjacent_file(&self, back: bool) -> Option<usize> {
        let current = self.current_file()?;
        let start = self.files.binary_search(&current).ok()?;
        let len = self.files.len();
        (len > 1).then(|| self.files[(start + if back { len - 1 } else { 1 }) % len])
    }

    pub fn all_folded(&self) -> bool {
        self.files.iter().all(|&i| self.slots[i].folded)
    }

    pub fn fold_all(&mut self) {
        let current = self.current_file();
        let folded = !self.all_folded();
        for &i in &self.files {
            self.slots[i].folded = folded;
        }
        self.restore = current.map(|i| (i, 0));
        self.display(self.files.clone(), true);
        self.jump.set(current.map(Jump::File));
    }

    pub fn comment_cursor(&self) -> Option<usize> {
        match self.jump.get() {
            Some(Jump::Comment(_, ix) | Jump::Earlier(ix)) => Some(ix),
            _ => None,
        }
    }

    pub fn show_comment(&mut self, i: usize, n: usize, ix: usize) {
        self.show_file(i);
        // A comment is on a line of the diff.
        self.unrender(i);
        if let Some(row) = self.visible_row(i, n) {
            self.jump.set(Some(Jump::Comment(i, ix)));
            self.state.scroll_to(ListOffset { item_ix: row, offset_in_item: -px(FILE_ROW + ROW) });
        }
    }

    pub fn earlier_comment(&self, ix: usize) {
        self.jump.set(Some(Jump::Earlier(ix)));
    }

    pub fn clear_comment_cursor(&self) {
        if self.comment_cursor().is_some() {
            self.jump.set(self.current_file().map(Jump::File));
        }
    }

    pub fn show_file(&mut self, i: usize) {
        let Ok(p) = self.files.binary_search(&i) else { return };
        if self.slots[i].folded {
            self.fold(i);
        }
        self.jump.set(Some(Jump::File(i)));
        self.state.scroll_to(ListOffset { item_ix: self.headers[p], offset_in_item: px(0.) });
    }

    /// Whether file `i` is shown as its rendered page.
    pub fn rendered(&self, i: usize) -> bool {
        self.slots.get(i).is_some_and(|slot| slot.rendered)
    }

    /// Shows file `i` as its rendered page, or as its diff again.
    fn render(&mut self, i: usize, on: bool) {
        let Some(slot) = self.slots.get_mut(i).filter(|slot| slot.rendered != on) else { return };
        let old = slot.height();
        slot.rendered = on;
        self.jump.set(None);
        self.resize(i, old);
    }

    /// The diff of file `i` again, for what points at one of its lines.
    fn unrender(&mut self, i: usize) {
        if self.rendered(i) {
            let old = self.slots[i].height();
            self.slots[i].rendered = false;
            self.resize(i, old);
        }
    }

    fn fold(&mut self, i: usize) {
        let old = self.slots[i].height();
        self.jump.set(None);
        self.slots[i].folded = !self.slots[i].folded;
        self.resize(i, old);
    }

    pub fn valid(&self, i: usize, preview: &Arc<Preview>) -> bool {
        self.slots.get(i).and_then(|s| s.preview.as_ref()).is_some_and(|p| Arc::ptr_eq(p, preview))
    }

    pub fn revision(&self, i: usize) -> Option<[u8; 32]> {
        self.slots.get(i).map(|slot| slot.revision)
    }

    pub fn visible_row(&self, i: usize, n: usize) -> Option<usize> {
        let p = self.files.binary_search(&i).ok()?;
        // A rendered file shows none of its diff lines: what is anchored to one, such as a comment
        // being written, is drawn apart from the list, as for a folded file.
        (!self.slots[i].rendered && n < self.slots[i].height()).then(|| self.headers[p] + 1 + n)
    }

    pub fn reveal_comment(&self, row: usize) {
        // The list still measures the clicked item as one code line. Leave
        // space for the editor before the next layout measures its full height.
        let view = self.state.viewport_bounds();
        if self.state.bounds_for_item(row).is_none_or(|b| b.top() < view.top() + px(FILE_ROW) || b.bottom() + px(162.) > view.bottom()) {
            self.state.scroll_to(ListOffset { item_ix: row, offset_in_item: -px(FILE_ROW + ROW) });
        }
    }

    fn ready(&mut self, i: usize, preview: Arc<Preview>) {
        self.loading.remove(&i);
        let slot = &mut self.slots[i];
        let old = slot.height();
        slot.revision = preview.revision;
        slot.signatures = preview.signatures.clone();
        slot.rows = preview.diff.rows.len();
        slot.can_jump = preview.digest.is_some() && !preview.hunks.is_empty();
        slot.hidden = preview.hidden;
        slot.preview = Some(preview);
        self.resize(i, old);
        if let Some(Jump::PendingHunk(at, n)) = self.jump.get()
            && at == i
        {
            self.jump.set(None);
            if self.slots[i].can_jump {
                self.scroll(i, n);
            } else if let Some((other, k)) = self.adjacent(i, n == usize::MAX) {
                self.scroll(other, k);
            }
        }
        // Keep measured heights after eviction so scrolling back doesn't
        // move the visible rows. Bound both code rows and very long lines.
        let mut bytes = 0;
        let mut rows = 0;
        for distance in 0..self.slots.len() {
            for j in [Some(i + distance), i.checked_sub(distance).filter(|_| distance > 0)].into_iter().flatten() {
                let Some(s) = self.slots.get_mut(j) else { continue };
                let Some(p) = &s.preview else { continue };
                if !p.failed && distance > 8 && (rows >= CACHE_ROWS || bytes >= CACHE_BYTES) {
                    s.preview = None;
                } else {
                    rows += s.rows;
                    bytes += p.bytes;
                }
            }
        }
    }

    fn scroll(&mut self, i: usize, n: usize) {
        let Ok(p) = self.files.binary_search(&i) else { return };
        // A hunk is a place in the diff.
        self.unrender(i);
        let mut row = self.headers[p];
        let mut offset = 0.;
        if let Some(preview) = &self.slots[i].preview {
            self.jump.set(Some(Jump::File(i)));
            if let Some(h) = preview.hunks.get(n.min(preview.hunks.len().saturating_sub(1))) {
                // The line above the hunk's first change, where its buttons stand, stays in view.
                row += 1 + h.row.saturating_sub(1).max(h.start);
                offset = -FILE_ROW;
            }
        } else {
            self.jump.set(Some(Jump::PendingHunk(i, n)));
        }
        self.state.scroll_to(ListOffset { item_ix: row, offset_in_item: px(offset) });
    }

    pub fn neighbor(&self, i: usize, n: usize, back: bool) -> Option<(usize, usize)> {
        let count = self.slots[i].preview.as_ref()?.hunks.len();
        if back && n > 0 {
            return Some((i, n - 1));
        }
        if !back && n + 1 < count {
            return Some((i, n + 1));
        }
        self.adjacent(i, back)
    }

    fn adjacent(&self, i: usize, back: bool) -> Option<(usize, usize)> {
        let p = self.files.binary_search(&i).ok()?;
        let available = |&&j: &&usize| !self.slots[j].folded && self.slots[j].can_jump;
        if back {
            self.files[..p].iter().rev().find(available).map(|&j| (j, usize::MAX))
        } else {
            self.files[p + 1..].iter().find(available).map(|&j| (j, 0))
        }
    }

    pub fn jump(&mut self, to: (usize, usize)) {
        self.jump.set(None);
        self.scroll(to.0, to.1);
    }
}

impl Shell {
    fn load_preview(&mut self, i: usize, cx: &mut Context<Self>) {
        let Some(r) = self.checkout.as_mut() else { return };
        if r.feed.loading.len() >= 2 || !r.feed.loading.insert(i) {
            return;
        }
        let snapshot = r.snapshot.clone();
        let file = snapshot.files[i].clone();
        let dir = r.dir.clone();
        cx.spawn(async move |this, cx| {
            let preview = cx.background_executor().spawn(async move { Preview::new(&file, checkout::preview(&dir, &file)) }).await;
            let _ = this.update(cx, |this, cx| {
                if let Some(r) = this.checkout.as_mut().filter(|r| Arc::ptr_eq(&r.snapshot, &snapshot)) {
                    r.feed.ready(i, preview);
                    cx.notify();
                }
            });
        })
        .detach();
    }
}

impl Review {
    pub(in crate::views) fn remeasure(&self) {
        self.feed.state.remeasure();
    }
}

impl Shell {
    pub(in crate::views) fn next_checkout_file(&mut self, back: bool, cx: &mut Context<Self>) {
        if let Some(r) = &mut self.checkout
            && r.history.is_none()
            && r.read_error.is_none()
            && !r.comments.composing()
            && let Some(i) = r.feed.adjacent_file(back)
        {
            r.feed.show_file(i);
            cx.notify();
        }
    }
}

fn heading(shell: &Shell, p: usize, cx: &mut Context<Shell>) -> AnyElement {
    let Some(r) = &shell.checkout else { return div().into_any_element() };
    let Some(&i) = r.feed.files.get(p) else { return div().into_any_element() };
    let file = &r.snapshot.files[i];
    let slot = &r.feed.slots[i];
    // A renamed file's heading names both paths, and its box goes by both, as its row does.
    let (any, partial) = r.row_staged(i);
    let (pick, full) = (any.then_some(()), any && !partial);
    let shown = match r.feed.pairs.get(&i).and_then(|&o| r.snapshot.files.get(o)) {
        Some(old) => format!("{} → {}", crate::model::path_line(old.shown()), crate::model::path_line(file.shown())),
        None => crate::model::path_line(file.shown()).to_string(),
    };
    let enabled = file.selectable() && !r.loading && !shell.checkout_writing;
    let stats = r.snapshot.stats.get(&file.path).copied().or_else(|| slot.preview.as_ref().map(|p| (p.diff.added, p.diff.removed)));
    let ticket = r.snapshot.clone();
    let fold = ticket.clone();
    let expanded = !slot.folded;
    review::file_heading(("checkout-heading", i), slot.folded)
        .on_click(cx.listener(move |this, _, _, cx| {
            if let Some(r) = this.checkout.as_mut().filter(|r| Arc::ptr_eq(&r.snapshot, &fold)) {
                r.feed.fold(i);
                cx.notify();
            }
        }))
        .child(icon(if expanded { Glyph::OpensBelow } else { Glyph::Right }, theme::ICON_SM, theme::muted()))
        .child(div().min_w_0().flex_1().font_family(MONO).type_base().clipped_path(shown))
        .when(r.feed.hidden(i), |d| d.child(review::hidden_mark(("checkout-hidden", i))))
        .when_some(stats.filter(|s| *s != (0, 0)), |d, (a, b)| d.child(review::counts(a, b)))
        .when(can_render(file), |d| {
            let (ticket, on) = (r.snapshot.clone(), slot.rendered);
            d.child(
                header_toggle(("checkout-file-rendered", i), check_mark(CheckState::of(on, false), true), "Rendered", on, true, "").on_click(cx.listener(
                    move |this, _, _, cx| {
                        cx.stop_propagation();
                        if let Some(path) = this.checkout.as_ref().filter(|r| Arc::ptr_eq(&r.snapshot, &ticket)).and_then(|r| r.snapshot.files.get(i)).map(|f| f.path.clone()) {
                            this.render_checkout_file(&path, !on, cx);
                        }
                    },
                )),
            )
        })
        .when(file.selectable(), |d| {
            d.child(
                header_toggle(
                    ("checkout-file-select", i),
                    check_mark(CheckState::of(pick.is_some(), pick.is_some() && !full), enabled),
                    match pick {
                        Some(_) if full => "Staged",
                        Some(_) => "Partial",
                        None => "Stage file",
                    },
                    false,
                    enabled,
                    selection::stage_why(true, r.loading),
                )
                    .on_click(cx.listener(move |this, _, _, cx| {
                        cx.stop_propagation();
                        if enabled {
                            this.stage_file(&ticket, i, cx);
                        }
                    })),
            )
        })
        .into_any_element()
}

fn line(
    shell: &mut Shell,
    row: usize,
    first: usize,
    positions: &review::FilePositions,
    window: &gpui::Window,
    cx: &mut Context<Shell>,
) -> AnyElement {
    let Some(r) = &shell.checkout else { return div().into_any_element() };
    let Some((i, local)) = r.feed.locate(row) else { return div().into_any_element() };
    if local == 0 {
        return positions.placeholder(row);
    }
    let slot = &r.feed.slots[i];
    if local > slot.height() {
        return div().h(px(FILE_GAP)).into_any_element();
    }
    if slot.rendered {
        let wanted = r.feed.page_wanted.clone();
        let page = rendered_page(shell, r, i, cx);
        if let Some(i) = wanted.take() {
            shell.load_page(i, cx);
        }
        return page;
    }
    let Some(preview) = slot.preview.as_ref() else {
        // An evicted file keeps its old height. Show one hint even when
        // scrolling back into the middle of thousands of placeholder rows.
        let hint = local == 1 || row == first.saturating_add(1) && local > 2;
        shell.load_preview(i, cx);
        return div().h(px(ROW)).px(px(theme::SPACE_12)).text_color(theme::muted()).flex().items_center().when(hint, |d| d.child(scramble(18, i))).into_any_element();
    };
    let n = local - 1;
    if n >= preview.diff.rows.len() {
        return div().h(px(ROW)).px(px(theme::SPACE_12)).text_color(theme::muted()).child("No text changes").into_any_element();
    }
    let staged = preview.line_state(n, r.checked.get(&i)).1;
    let can_comment = r.fork.is_none() && !r.loading && !shell.checkout_writing && !preview.failed;
    let line = review::CheckoutLine { staged, can_comment };
    let marked = r.comments.marked(i, &r.snapshot.files[i].path, preview, n);
    let path = &r.snapshot.files[i].path;
    let rows = &preview.diff.rows;
    let shift = shell.diff_sideways.shift("checkout", path, rows, 0..rows.len(), n, window);
    let content = review::diff_row(n, rows, marked, false, shell.wrap_diff, None, Some(line), Some(shift));
    // The hunk's header rows were taken out of the rows, which selection and comments count by;
    // the header is drawn above the hunk's first row instead.
    let owner = preview.hunks.partition_point(|h| h.start <= n).checked_sub(1);
    let header = owner.filter(|&k| preview.hunks[k].start == n);
    // Put the tools just above the first change, or in the header when there is no context.
    let above = |k: usize| {
        let h = &preview.hunks[k];
        (h.row > h.start).then(|| h.row - 1)
    };
    let tools_of = |k: usize, shell: &Shell, cx: &mut Context<Shell>| {
        let staged = preview.line_state(preview.hunks[k].row, r.checked.get(&i)).1;
        selection::hunk(shell, i, preview, k, staged, cx).map(|tools| crate::controls::probe(div().flex_none(), || format!("checkout hunk {i}:{k}")).child(tools))
    };
    let content = match owner.filter(|k| above(*k) == Some(n)) {
        Some(k) => div().w_full().relative().child(content).children(tools_of(k, shell, cx).map(|t| t.absolute().right_0().bottom_0())).into_any_element(),
        None => content,
    };
    let content = match header {
        Some(k) => {
            let h = &preview.hunks[k];
            let tools = if above(k).is_none() { tools_of(k, shell, cx) } else { None };
            let header = review::hunk_row(review::row_frame(("checkout-hunk", n), shell.wrap_diff), &h.range, shell.wrap_diff)
                .children(tools.map(|t| t.ml_auto()));
            div().w_full().flex().flex_col().child(header).child(content).into_any_element()
        }
        None => content,
    };
    let content = match binary_picture(shell, r, i, n, preview, cx) {
        Some(picture) => div().w_full().flex().flex_col().child(content).child(picture).into_any_element(),
        None => content,
    };
    let content = match svg_pictures(shell, r, i, n, cx) {
        Some(pictures) => div().w_full().flex().flex_col().child(pictures.pt(px(theme::SPACE_8))).child(content).into_any_element(),
        None => content,
    };
    let wanted = r.feed.kept_wanted.clone();
    let line = comments::line(r, i, n, preview, can_comment, content, cx);
    if let Some((i, new)) = wanted.take() {
        shell.load_kept(i, new, cx);
    }
    line
}

/// The most room the pictures of one file take in the diff, in the window's points.
const PICTURE_MOST: (f32, f32) = (560., 320.);

/// How large a picture of `size` pixels is drawn in a room of `most`: whole, with its shape
/// kept, never enlarged.
fn picture_box((w, h): (u32, u32), most: (f32, f32)) -> (f32, f32) {
    let (w, h) = (w.max(1) as f32, h.max(1) as f32);
    let scale = (most.0 / w).min(most.1 / h).min(1.);
    ((w * scale).clamp(1., most.0), (h * scale).clamp(1., most.1))
}

/// One version of a changed picture, ready to draw: the file it is drawn from, and the size its
/// caption names.
struct Side {
    path: String,
    picture: crate::picture::Picture,
    size: (u32, u32),
}

impl Side {
    /// A picture the app keeps as a file of its own.
    fn kept(kept: &Kept) -> Option<Side> {
        let picture = crate::picture::picture(std::path::Path::new(&kept.path)).ok()?;
        Some(Side { path: kept.path.clone(), size: kept.declared.unwrap_or(picture.measured.size), picture })
    }
}

/// A changed file's pictures in one row: the earlier version and the new one side by side, or
/// the one there is, each with its size under it, then the reasons a version is not drawn. A
/// click opens what is drawn in the viewer, a pair compared.
fn picture_row(i: usize, before: Option<Side>, after: Option<Side>, reasons: &[crate::picture::Refused], cx: &mut Context<Shell>) -> Option<Div> {
    if before.is_none() && after.is_none() && reasons.is_empty() {
        return None;
    }
    let pair = before.is_some() && after.is_some();
    let most = if pair { ((PICTURE_MOST.0 - theme::SPACE_12) / 2., PICTURE_MOST.1) } else { PICTURE_MOST };
    let shots: Vec<String> = before.iter().chain(&after).map(|side| side.path.clone()).collect();
    let labelled = before.is_some();
    let tiles = before.into_iter().map(|side| ("Before", side)).chain(after.map(|side| (if labelled { "After" } else { "" }, side)));
    let mut frame = div().w_full().px(px(theme::SPACE_12)).pb(px(theme::SPACE_8)).flex().flex_wrap().items_end().gap(px(theme::SPACE_12));
    for (at, (what, side)) in tiles.enumerate() {
        let (w, h) = picture_box(side.picture.measured.size, most);
        let (pw, ph) = side.size;
        let shots = shots.clone();
        let caption = if what.is_empty() { format!("{pw} × {ph}") } else { format!("{what} · {pw} × {ph}") };
        frame = frame.child(
            div()
                .flex_none()
                .max_w_full()
                .flex()
                .flex_col()
                .gap(px(theme::SPACE_4))
                .child(
                    super::super::tasks::picture_tile(format!("checkout-picture-{i}-{at}"), Some(side.picture.source()), h, false)
                        .w(px(w))
                        .max_w_full()
                        .on_click(cx.listener(move |this, _, _, cx| this.open_checkout_pictures(shots.clone(), at, cx))),
                )
                .child(num(caption).type_xs().text_color(theme::muted())),
        );
    }
    for why in reasons {
        frame = frame.child(div().type_xs().text_color(theme::muted()).child(why.reason()));
    }
    Some(frame)
}

/// What the app keeps of one version of file `i`, asking for it to be read when it is not
/// there yet: the row is drawn again once it is.
fn kept_side(shell: &Shell, r: &Review, i: usize, new: bool) -> Option<Result<Kept, Option<crate::picture::Refused>>> {
    let key = r.kept_key(i, new)?;
    let found = r.feed.kept.get(&key).cloned();
    if found.is_none() && shell.mode == Mode::Live && r.feed.kept_wanted.get().is_none() {
        r.feed.kept_wanted.set(Some((i, new)));
    }
    found
}

/// The pictures under a changed file's "Binary file" note: the file in the working tree, checked
/// as any picture a box wrote and held to this checkout's folder, and beside it the version the
/// last commit has, when the file was modified or deleted. Nothing for a binary file that is no
/// picture; the reason for a picture the app does not decode.
fn binary_picture(shell: &Shell, r: &Review, i: usize, n: usize, preview: &Preview, cx: &mut Context<Shell>) -> Option<Div> {
    use crate::picture::Refused;
    // A file staged and then changed again has the note twice: the pictures go under the last.
    let note = |row: &crate::model::DiffRow| row.kind == crate::model::RowKind::Note && row.text.starts_with("Binary file");
    let rows = &preview.diff.rows;
    if !note(&rows[n]) || rows[n + 1..].iter().any(note) {
        return None;
    }
    let change = &r.snapshot.files[i];
    // An SVG has its pictures above its first row already, also when Git calls it binary.
    if is_svg(&change.path) {
        return None;
    }
    let file = std::path::Path::new(&r.dir).join(&change.path);
    let at = file.to_str()?.to_string();
    let (after, reasons) = match shell.agent_picture(&r.dir, &at) {
        Ok(picture) => (Some(Side { path: at, size: picture.measured.size, picture }), Vec::new()),
        Err(Refused::Missing | Refused::NotAFile | Refused::Unreadable) => (None, Vec::new()),
        Err(why) => (None, vec![why]),
    };
    // The earlier version is read once for a commit and a path. Until it is, the new one shows alone.
    let before = if change.selectable() { kept_side(shell, r, i, false).and_then(|kept| kept.ok()).and_then(|kept| Side::kept(&kept)) } else { None };
    picture_row(i, before, after, &reasons, cx)
}

/// Whether a changed file can be shown as a rendered page: a Markdown file, by its name, that
/// the app reads and that is still there.
fn can_render(file: &Change) -> bool {
    file.selectable() && file.folder.is_none() && file.version().is_some() && super::super::document::is_markdown(&file.path)
}

/// The largest Markdown file shown rendered, as the document reader's.
const PAGE_MOST: u64 = 512 * 1024;

/// A changed Markdown file as the page it renders to: the working file the review read, drawn
/// by the document reader. Links lead from the file's own folder.
fn rendered_page(shell: &Shell, r: &Review, i: usize, cx: &mut Context<Shell>) -> AnyElement {
    let frame = || div().w_full().px(px(theme::SPACE_24)).py(px(theme::SPACE_16));
    let note = |text: &'static str| frame().type_base().text_color(theme::muted()).child(text).into_any_element();
    let Some(key) = r.kept_key(i, true) else { return note("This file is gone") };
    match r.feed.pages.get(&key) {
        Some(Ok(text)) if text.trim().is_empty() => note("This file is empty"),
        Some(Ok(text)) => {
            let from = std::path::Path::new(&r.dir).join(&key.1);
            let dir = from.parent().and_then(|dir| dir.to_str()).unwrap_or(&r.dir).to_string();
            let place = super::super::document::CHANGED + i * super::super::document::CHANGED_APART;
            frame().child(super::super::document::page(shell, place, text, &dir, Some(&r.dir), cx)).into_any_element()
        }
        Some(Err(why)) => note(why),
        None => {
            if shell.mode == Mode::Live {
                r.feed.page_wanted.set(Some(i));
            }
            frame().h(px(ROW)).into_any_element()
        }
    }
}

/// Whether a changed file is drawn as an SVG, by its name: its content is checked when it is
/// rendered.
fn is_svg(path: &str) -> bool {
    path.len() > 4 && path.is_char_boundary(path.len() - 4) && path[path.len() - 4..].eq_ignore_ascii_case(".svg")
}

/// A changed SVG as pictures, above its text diff: the working file and the last commit's
/// version, each rendered by `svg_picture` and kept as a PNG of the app's own. A version that
/// could not be rendered says why.
fn svg_pictures(shell: &Shell, r: &Review, i: usize, n: usize, cx: &mut Context<Shell>) -> Option<Div> {
    let change = &r.snapshot.files[i];
    if n != 0 || !change.selectable() || !is_svg(&change.path) {
        return None;
    }
    let mut reasons = Vec::new();
    let mut side = |new: bool| match kept_side(shell, r, i, new)? {
        Ok(kept) => Side::kept(&kept),
        Err(why) => {
            reasons.extend(why);
            None
        }
    };
    let (after, before) = (side(true), side(false));
    reasons.dedup();
    picture_row(i, before, after, &reasons, cx)
}

fn keep_version(bytes: Option<Vec<u8>>, name: &str, new: bool) -> Result<Kept, Option<crate::picture::Refused>> {
    use crate::picture::{Refused, keep};
    let (Some(bytes), Some(home)) = (bytes, std::env::var("HOME").ok().filter(|home| !home.is_empty())) else { return Err(None) };
    let folder = std::path::PathBuf::from(home).join(".cache/coop-gui/diff");
    let path = |at: std::path::PathBuf| at.to_str().map(String::from).ok_or(Some(Refused::Unreadable));
    if is_svg(name) {
        let drawn = crate::svg_picture::render_apart(&folder, &bytes).map_err(Some)?;
        let at = keep(&folder, &drawn.png, &format!("{}.png", name), !new).map_err(Some)?;
        Ok(Kept { path: path(at)?, declared: Some(drawn.declared) })
    } else {
        // A binary file that is no picture has nothing to show, and no reason to give.
        let at = keep(&folder, &bytes, name, !new).map_err(|_| None)?;
        Ok(Kept { path: path(at)?, declared: None })
    }
}

#[derive(Clone, Eq, Hash, PartialEq)]
struct Versions {
    dir: String,
    fork: Option<String>,
    paths: [String; 2],
    blobs: [String; 2],
}

/// Read both sides together so a click on the first tile always opens the complete pair.
/// Cache misses too: most binary files have no picture.
#[derive(Default)]
pub(crate) struct Pictures {
    loading: HashSet<Versions>,
    ready: HashMap<Versions, [Option<Kept>; 2]>,
}

impl Shell {
    pub(crate) fn commit_pictures(
        &mut self,
        row: usize,
        dir: &str,
        paths: [&str; 2],
        blobs: [String; 2],
        cx: &mut Context<Self>,
    ) -> Option<Div> {
        if self.mode != Mode::Live || dir.is_empty() {
            return None;
        }
        let fork = match &self.landing {
            Some(Landing::Fork { name, .. }) => Some(name.clone()),
            _ => None,
        };
        let key = Versions { dir: dir.into(), fork, paths: paths.map(String::from), blobs };
        let cache = &mut self.review_pictures;
        if let Some([a, b]) = cache.ready.get(&key) {
            return picture_row(row, a.as_ref().and_then(Side::kept), b.as_ref().and_then(Side::kept), &[], cx);
        }
        if cache.loading.len() >= 2 || !cache.loading.insert(key.clone()) {
            return None;
        }
        cx.spawn(async move |this, cx| {
            let (key, sides) = cx
                .background_executor()
                .spawn(async move {
                    let sides = [0, 1].map(|i| {
                        let bytes = checkout::review_bytes(&key.dir, key.fork.as_deref(), &key.blobs[i], crate::picture::MAX_FILE);
                        keep_version(bytes, &key.paths[i], i == 1).ok()
                    });
                    (key, sides)
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                let cache = &mut this.review_pictures;
                if !cache.loading.remove(&key) {
                    return;
                }
                if cache.ready.len() >= 512 {
                    cache.ready.clear();
                }
                cache.ready.insert(key, sides);
                cx.notify();
            });
        })
        .detach();
        None
    }
}

impl Review {
    /// What a kept picture of file `i` is known by: the commit the changes are measured from for
    /// the earlier version, the working file's content for the new one, and the path.
    fn kept_key(&self, i: usize, new: bool) -> Option<KeptKey> {
        let file = self.snapshot.files.get(i)?;
        let version = if new { format!("work:{}", file.version()?) } else { self.snapshot.base().to_string() };
        Some((version, file.path.clone()))
    }
}

impl Shell {
    /// How many changed pictures a screenshot still waits for: versions being read or rendered,
    /// and pictures not decoded yet. Asking for a picture starts its decoding.
    pub(crate) fn checkout_pictures_late(&self, cx: &mut gpui::App) -> usize {
        #[cfg(feature = "shots")]
        let pending = crate::picture::pending(cx);
        #[cfg(not(feature = "shots"))]
        let pending = 0;
        let pending = pending + self.review_pictures.loading.len();
        let Some(r) = self.checkout.as_ref().filter(|r| r.history.is_none()) else { return pending };
        let files = r.feed.files.iter().filter_map(|&i| std::path::Path::new(&r.dir).join(&r.snapshot.files[i].path).to_str().map(String::from));
        let new = files.filter_map(|at| self.agent_picture(&r.dir, &at).ok());
        let kept = r.feed.kept.values().flatten().filter_map(|kept| crate::picture::picture(std::path::Path::new(&kept.path)).ok());
        let loading = r.feed.kept_loading.len() + r.feed.pages_loading.len() + usize::from(r.feed.kept_wanted.get().is_some());
        loading + pending.max(new.chain(kept).filter(|p| p.decoded(cx).is_none()).count())
    }

    /// Reads one version of a changed file off the window's thread and keeps it as a picture of
    /// the app's own: at most a picture file's size, from Git or from the working file the review
    /// read. An SVG is rendered by `svg_picture`; anything else is checked by `picture::keep`.
    fn load_kept(&mut self, i: usize, new: bool, cx: &mut Context<Self>) {
        let Some(r) = self.checkout.as_mut() else { return };
        let (Some(file), Some(key)) = (r.snapshot.files.get(i).cloned(), r.kept_key(i, new)) else { return };
        if r.feed.kept.contains_key(&key) || r.feed.kept_loading.len() >= 2 || !r.feed.kept_loading.insert(key.clone()) {
            return;
        }
        let (snapshot, dir) = (r.snapshot.clone(), r.dir.clone());
        cx.spawn(async move |this, cx| {
            let from = dir.clone();
            let read = cx.background_executor().spawn(async move {
                use crate::picture::MAX_FILE;
                let bytes = if new { checkout::working_bytes(&from, &file, MAX_FILE) } else { snapshot.old_bytes(&from, &file, MAX_FILE) };
                keep_version(bytes, &file.path, new)
            });
            let kept = read.await;
            let _ = this.update(cx, |this, cx| {
                if let Some(r) = this.checkout.as_mut().filter(|r| r.dir == dir) {
                    r.feed.kept_loading.remove(&key);
                    // A window open for days sees many versions: the record starts over.
                    if r.feed.kept.len() >= 512 {
                        r.feed.kept.clear();
                    }
                    r.feed.kept.insert(key, kept);
                    cx.notify();
                }
            });
        })
        .detach();
    }

    /// Shows the changed Markdown file at `path` as its rendered page, or as its diff again.
    fn render_checkout_file(&mut self, path: &str, on: bool, cx: &mut Context<Self>) {
        let Some(r) = self.checkout.as_mut() else { return };
        if let Some(i) = r.snapshot.files.iter().position(|f| f.path == path && can_render(f)) {
            r.feed.render(i, on);
            cx.notify();
        }
    }

    /// Reads a rendered file's text off the window's thread: the working file the review read,
    /// up to the document reader's size.
    fn load_page(&mut self, i: usize, cx: &mut Context<Self>) {
        let Some(r) = self.checkout.as_mut() else { return };
        let (Some(file), Some(key)) = (r.snapshot.files.get(i).cloned(), r.kept_key(i, true)) else { return };
        if r.feed.pages.contains_key(&key) || !r.feed.pages_loading.insert(key.clone()) {
            return;
        }
        let dir = r.dir.clone();
        cx.spawn(async move |this, cx| {
            let from = dir.clone();
            let read = cx.background_executor().spawn(async move {
                // Read past the page's limit, to tell a long file from one that changed.
                match checkout::working_bytes(&from, &file, crate::picture::MAX_FILE) {
                    Some(bytes) if bytes.len() as u64 > PAGE_MOST => Err("This file is too long to show rendered"),
                    Some(bytes) => String::from_utf8(bytes).map_err(|_| "This file is not text"),
                    None => Err("This file changed while it was read"),
                }
            });
            let text = read.await;
            let _ = this.update(cx, |this, cx| {
                if let Some(r) = this.checkout.as_mut().filter(|r| r.dir == dir) {
                    r.feed.pages_loading.remove(&key);
                    r.feed.pages.insert(key, text.map(Rc::from));
                    // Only the files shown rendered now, as they are now, are worth their text.
                    let shown: HashSet<KeptKey> = (0..r.snapshot.files.len()).filter(|&i| r.feed.rendered(i)).filter_map(|i| r.kept_key(i, true)).collect();
                    r.feed.pages.retain(|key, _| shown.contains(key));
                    r.remeasure();
                    cx.notify();
                }
            });
        })
        .detach();
    }

    /// Opens changed pictures in the viewer: the earlier and the new version compared, or one
    /// alone. They belong to no task and no fork, so the viewer offers no note to an agent.
    fn open_checkout_pictures(&mut self, shots: Vec<String>, at: usize, cx: &mut Context<Self>) {
        let pair = shots.len() == 2;
        self.open_lightbox(shots, at, cx);
        if let Some(view) = self.lightbox.as_mut() {
            view.about = None;
            if pair {
                view.compare_pair(0, 1);
            }
        }
    }
}

pub(super) fn pane(shell: &Shell, r: &Review, cx: &mut Context<Shell>) -> Div {
    let pane = div().flex_1().min_w_0().min_h_0().relative().overflow_hidden();
    if r.feed.files.is_empty() {
        if !r.discarding.is_empty() {
            return pane;
        }
        return pane.flex().items_center().justify_center().child(empty_state(Glyph::Search, "No matching files", ""));
    }
    let state = r.feed.state.clone();
    let wheel = r.feed.jump.clone();
    state.set_scroll_handler(move |_, _, _| wheel.set(None));
    let drag = r.feed.jump.clone();
    let positions = review::FilePositions::default();
    let pinned = review::pinned_files(positions.clone(), state.clone(), r.feed.headers.clone(), heading, cx);
    let first = state.logical_scroll_top().item_ix;
    pane.child(
        list(state.clone(), cx.processor(move |this: &mut Shell, row: usize, window, cx| line(this, row, first, &positions, window, cx))).size_full(),
    )
    .child(pinned)
    .reveals_list(&state)
    .child(shell.scroll("checkout-diff").list_bar(&state, move || drag.set(None)))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn preview(file: &Change) -> Arc<Preview> {
        Preview::new(file, Ok("Working tree\ndiff --git a/x b/x\n@@ -1 +1 @@\n-a\n+b\n".to_owned()))
    }

    // A picture in the diff is drawn whole and never enlarged; a large one fits the room it is
    // given with its shape kept.
    #[test]
    fn a_diff_picture_fits_its_room_and_keeps_its_shape() {
        let room = |size| picture_box(size, PICTURE_MOST);
        assert_eq!(room((200, 100)), (200., 100.));
        assert_eq!(room((2240, 1280)), (560., 320.));
        assert_eq!(room((1120, 1280)), (280., 320.));
        assert_eq!(room((5600, 320)), (560., 32.));
        assert_eq!(room((1, 1)), (1., 1.));
        let (w, h) = room((40_000, 2));
        assert!(w == 560. && h >= 1.);
        assert_eq!(room((0, 0)), (1., 1.));
        // Beside an earlier version, each has half the room.
        assert_eq!(picture_box((2240, 1280), (274., 320.)).0, 274.);
        assert!(is_svg("art/Logo.SVG") && is_svg("a.svg") && !is_svg(".svg") && !is_svg("a.svgz") && !is_svg("svg") && !is_svg("é.sv"));
    }

    #[test]
    fn checkout_tools_anchor_to_the_first_change_and_keep_git_order() {
        let files = checkout::simulated(&["x".into()]);
        let text = "Staged\ndiff --git a/x b/x\n@@ -1,4 +1,4 @@ fn one\n first\n-old\n+new\n context\n-x\n+y\n\
                    Working tree\ndiff --git a/x b/x\n@@ -9,1 +9,2 @@ fn two\n more\n+last\n@@ -21 +22,0 @@\n-gone\n";
        let p = Preview::new(&files.files[0], Ok(text.into()));
        assert_eq!(p.digest, hunks::digest(&files.files[0], text));
        let anchors: Vec<_> = p.hunks.iter().map(|h| (h.row, p.diff.rows[h.row].text.as_str())).collect();
        assert_eq!(anchors, [(2, "old"), (9, "last"), (10, "gone")]);
        assert!(p.hunks[1].range.ends_with("fn two"));
        assert_eq!(p.diff.rows[7].text, "Working tree");
        let truncated = Preview::new(&files.files[0], Ok(format!("{text}Preview truncated")));
        assert!(truncated.hunks.is_empty());
        // A file's own last line may read the same as the notice: it is an added row, not the notice.
        let literal = Preview::new(&files.files[0], Ok(format!("{text}@@ -30 +31,1 @@\n+Preview truncated\n")));
        assert_eq!(literal.hunks.len(), 4);
        let malformed = Preview::new(&files.files[0], Ok(text.replace(" first\n", " first\n@@ -2 +2 @@\n")));
        assert!(malformed.hunks.is_empty());
    }

    // A hidden or reordering character marks the file once, and changes neither the rows' text, the
    // hunks Stage and Discard count, nor the digest of the exact text staging is checked against.
    #[test]
    fn a_hidden_character_marks_the_file_and_keeps_its_hunks_and_bytes() {
        let files = checkout::simulated(&["x".into()]);
        let plain = "Working tree\ndiff --git a/x b/x\n@@ -1,2 +1,2 @@\n first\n-old\n+new\n";
        let tricky = plain.replace("+new", "+n\u{202e}ew\u{200b}");
        let (a, b) = (Preview::new(&files.files[0], Ok(plain.into())), Preview::new(&files.files[0], Ok(tricky.clone())));
        assert!(!a.hidden && b.hidden);
        assert_eq!(b.diff.rows[b.hunks[0].row + 1].text, "n\u{202e}ew\u{200b}");
        assert_eq!(a.hunks.iter().map(|h| (h.start, h.row)).collect::<Vec<_>>(), b.hunks.iter().map(|h| (h.start, h.row)).collect::<Vec<_>>());
        assert_eq!(b.digest, hunks::digest(&files.files[0], &tricky));
        assert_ne!(a.digest, b.digest);
        // The mark outlives the preview when it is evicted to save memory.
        let mut slot = Slot::new(b);
        slot.preview = None;
        assert!(slot.hidden);
    }

    #[test]
    fn checkout_staging_marks_every_selected_edit_and_only_its_first_toolbar() {
        let files = checkout::simulated(&["x".into()]);
        let patch = "Staged\ndiff --git a/x b/x\n@@ -1,4 +1,4 @@\n first\n-old\n+new\n context\n-x\n+y\n\
                     Working tree\ndiff --git a/x b/x\n@@ -9 +9 @@\n-next\n+last\n";
        let p = Preview::new(&files.files[0], Ok(patch.into()));
        let first = Pick::Hunks { digest: p.digest.unwrap(), ids: [0].into() };
        let marked = |pick| (0..p.diff.rows.len()).filter(|&n| p.line_state(n, pick).1).collect::<Vec<_>>();
        assert_eq!(marked(Some(&first)), [2, 3, 5, 6]);
        assert_eq!(marked(Some(&Pick::File)), [2, 3, 5, 6, 8, 9]);
        assert!(marked(None).is_empty());
        assert!(marked(Some(&Pick::Hunks { digest: [0; 32], ids: [0].into() })).is_empty());
        assert_eq!(p.line_state(2, Some(&first)), (Some(0), true));
        assert_eq!(p.line_state(5, Some(&first)), (None, true));
        assert_eq!(p.line_state(8, Some(&first)), (Some(1), false));
        let new = Preview::new(&files.files[0], Ok("New file\n+one\n+two\n".into()));
        assert_eq!(new.line_state(1, Some(&Pick::File)), (None, true));
    }

    fn slots(files: &Snapshot) -> Vec<Slot> {
        files.files.iter().map(|f| Slot::new(preview(f))).collect()
    }

    // A Markdown file shown rendered is one row in place of its diff rows; it stays rendered
    // across a refresh, and goes back to its diff for what points at one of its lines.
    #[test]
    fn a_rendered_file_is_one_row_until_a_line_of_it_is_wanted() {
        let files = checkout::simulated_read(&["notes.md".into(), "code.rs".into()]);
        assert!(can_render(&files.files[0]) && !can_render(&files.files[1]));
        // A file with nothing to read, as a deleted one, has no page.
        assert!(!can_render(&checkout::simulated(&["notes.md".into()]).files[0]));
        let mut feed = Feed::default();
        feed.refresh(&Snapshot::default(), &files, slots(&files));
        feed.display(vec![0, 1], true);
        let plain = feed.slots[0].height();
        assert!(plain > 1 && feed.visible_row(0, plain - 1).is_some());
        feed.render(0, true);
        assert!(feed.rendered(0) && feed.slots[0].height() == 1);
        assert!(feed.visible_row(0, 0).is_none() && feed.visible_row(0, 1).is_none());
        assert_eq!(*feed.headers, vec![0, 3]);
        // Folded, it takes no row; unfolded, it is still the page.
        feed.fold(0);
        assert_eq!(feed.slots[0].height(), 0);
        feed.fold(0);
        assert_eq!(feed.slots[0].height(), 1);
        feed.refresh(&files, &files, slots(&files));
        assert!(feed.rendered(0) && !feed.rendered(1));
        feed.display(vec![0, 1], true);
        feed.show_comment(0, plain - 1, 0);
        assert!(!feed.rendered(0) && feed.visible_row(0, plain - 1).is_some());
        feed.render(0, true);
        feed.jump((0, 0));
        assert!(!feed.rendered(0));
    }

    #[test]
    fn rename_pairs_follow_the_displayed_snapshot() {
        let empty = Snapshot::default();
        let mut moved = Snapshot::default();
        moved.simulate_rename("before", "after");
        let mut feed = Feed::default();
        feed.refresh(&empty, &moved, slots(&moved));
        assert_eq!(feed.pairs.get(&1), Some(&0));
        feed.refresh(&moved, &empty, Vec::new());
        assert!(feed.pairs.is_empty());
    }

    #[test]
    fn checkout_review_visits_each_filtered_file_even_when_folded() {
        let files = checkout::simulated(&["a".into(), "b".into(), "c".into()]);
        let mut feed = Feed::default();
        feed.refresh(&Snapshot::default(), &files, slots(&files));
        feed.display(vec![0, 1, 2], true);
        feed.show_file(0);
        assert_eq!(feed.adjacent_file(false), Some(1));
        assert_eq!(feed.adjacent_file(true), Some(2));

        feed.fold(1);
        assert!(feed.visible_row(1, 1).is_none());
        feed.show_comment(1, 1, 4);
        assert_eq!(feed.comment_cursor(), Some(4));
        assert!(feed.visible_row(1, 1).is_some());
        feed.show_file(0);
        assert_eq!(feed.comment_cursor(), None);
        assert_eq!(feed.adjacent_file(false), Some(1));
        feed.fold_all();
        assert!(feed.all_folded());
        feed.fold_all();
        assert!(!feed.all_folded());

        feed.redisplay(vec![0, 2]);
        feed.show_file(0);
        feed.fold_all();
        assert_eq!(feed.adjacent_file(true), Some(2));
        feed.show_file(2);
        assert!(feed.visible_row(2, 1).is_some());
        assert_eq!(feed.adjacent_file(false), Some(0));
        feed.redisplay(vec![2]);
        assert_eq!(feed.adjacent_file(false), None);
        feed.redisplay(vec![]);
        assert_eq!(feed.adjacent_file(false), None);
        for ix in [2, 3] {
            feed.earlier_comment(ix);
            assert_eq!(feed.comment_cursor(), Some(ix));
            assert_eq!(feed.current_file(), None);
        }
        feed.clear_comment_cursor();
        assert_eq!(feed.comment_cursor(), None);
    }

    #[test]
    fn checkout_folding_requires_the_same_preview_and_ignores_stale_watcher_flags() {
        let paths = ["a".into(), "b".into(), "c".into()];
        let files = checkout::simulated(&paths);
        let mut feed = Feed::default();
        feed.refresh(&Snapshot::default(), &files, slots(&files));
        feed.display(vec![0, 1, 2], true);
        feed.fold(0);
        let mut stale = feed.slots.clone();
        feed.fold(0);
        feed.fold(1);
        feed.fold(2);
        stale[1].revision[0] ^= 1;
        feed.slots[2].preview = None;
        feed.refresh(&files, &files, stale);
        feed.display(vec![0, 1, 2], true);
        assert!(feed.slots[2].folded);
        assert!(!feed.slots[0].folded && !feed.slots[1].folded);
        let mut changed = checkout::simulated(&paths);
        changed.branch = "refs/heads/other".into();
        feed.refresh(&files, &changed, slots(&changed));
        assert!(feed.slots.iter().all(|slot| !slot.folded));
    }

    #[test]
    fn discard_rebinds_only_surviving_staged_hunks() {
        let files = checkout::simulated(&["x".into()]);
        let slot = |body: &str| Slot::new(Preview::new(&files.files[0], Ok(format!("Working tree\ndiff --git a/x b/x\n{body}"))));
        let a = "@@ -1 +1 @@\n-a\n+b\n";
        let b = "@@ -12 +12 @@\n-c\n+d\n";
        let c = "@@ -27 +27 @@\n-e\n+f\n";
        let old = slot(&format!("{a}{b}{c}"));
        let digest = old.revision;
        let feed = Feed { slots: vec![old], ..Feed::default() };
        let fresh = slot(&format!("{a}{c}"));
        let pick = |ids| Pick::Hunks { digest, ids };
        for ids in [[0, 1, 2].into(), [0, 2].into()] {
            assert_eq!(feed.survivors(0, &fresh, &digest, 1, &pick(ids)), Some(Pick::Hunks { digest: fresh.revision, ids: [0, 1].into() }));
        }
        assert_eq!(feed.survivors(0, &fresh, &digest, 1, &pick([1].into())), None);
        assert_eq!(feed.survivors(0, &fresh, &digest, 1, &Pick::File), Some(Pick::File));
        assert_eq!(feed.survivors(0, &fresh, &[0; 32], 1, &Pick::File), None);
        assert_eq!(feed.survivors(0, &slot(a), &digest, 1, &Pick::File), None);
        assert_eq!(feed.survivors(0, &slot(&format!("{a}{b}")), &digest, 1, &Pick::File), None);
        assert!(feed.fully_staged(0, Some(&pick([0, 1, 2].into()))));
        assert!(!feed.fully_staged(0, Some(&pick([0, 2].into()))));
    }

    #[test]
    fn checkout_preloads_offscreen_files_and_retries_failed_reads() {
        let files = Arc::new(checkout::simulated(&(0..130).map(|i| format!("file-{i}")).collect::<Vec<_>>()));
        let mut cache = Previews::default();
        // No repository here. Every missing file must still get a readable
        // error and a measured row, including the last file of the last batch.
        let first = cache.read("", files.clone(), || false).unwrap();
        assert_eq!(first.len(), files.files.len());
        assert!(first.iter().all(|s| s.height() > 0 && s.preview.as_ref().unwrap().failed));
        let last = first.last().unwrap().preview.as_ref().unwrap();
        let next = cache.read("", files.clone(), || false).unwrap();
        assert!(!Arc::ptr_eq(last, next.last().unwrap().preview.as_ref().unwrap()));
        assert!(cache.read("", files, || true).is_none());
    }

    #[test]
    fn checkout_feed_measures_all_files_before_scroll_and_keeps_heights_after_eviction() {
        let files = checkout::simulated(&(0..500).map(|i| format!("src/{i}")).collect::<Vec<_>>());
        let mut feed = Feed::default();
        let mut measured = slots(&files);
        measured[490].preview = None;
        feed.refresh(&Snapshot::default(), &files, measured);
        feed.display((0..500).collect(), true);
        assert_eq!(feed.headers[499], 499 * 4);
        let height = feed.state.max_offset_for_scrollbar().y;
        let expected = 500. * (FILE_ROW + 2. * ROW) + 499. * FILE_GAP;
        assert!((f32::from(height) - expected).abs() < 1.);
        feed.ready(490, preview(&files.files[490]));
        assert_eq!(feed.state.max_offset_for_scrollbar().y, height);
        feed.show_file(499);
        assert_eq!(feed.locate(feed.state.logical_scroll_top().item_ix), Some((499, 0)));
    }

    #[test]
    fn checkout_feed_folds_and_navigates_only_selectable_hunks() {
        let mut files = checkout::simulated(&["a".into(), "b".into(), "c".into(), "d".into()]);
        files.files[1].status = "??".to_owned();
        let mut feed = Feed::default();
        let mut measured = slots(&files);
        measured[2] = Slot::new(Preview::new(&files.files[2], Ok("Working tree\nBinary files a and b differ".into())));
        feed.refresh(&Snapshot::default(), &files, measured);
        feed.display(vec![0, 1, 2, 3], true);
        assert_eq!(feed.headers.as_slice(), [0, 4, 9, 12]);
        assert_eq!(feed.neighbor(0, 0, false), Some((3, 0)));
        assert_eq!(feed.neighbor(3, 0, true), Some((0, usize::MAX)));
        feed.jump((3, 0));
        feed.fold(0);
        assert_eq!(feed.neighbor(3, 0, true), None);
        feed.display(vec![3], false);
        assert_eq!(feed.locate(1), Some((3, 1)));
        feed.display(vec![0, 1, 2, 3], false);
        feed.show_file(0);
        assert_eq!(feed.locate(4), Some((1, 0)));
    }

    #[test]
    fn filename_jumps_keep_neighbors_and_override_delayed_hunk_navigation() {
        let files = checkout::simulated(&["a".into(), "b".into(), "c".into(), "d".into()]);
        let mut feed = Feed::default();
        let mut measured = slots(&files);
        measured[3].preview = None;
        feed.refresh(&Snapshot::default(), &files, measured);
        feed.display(vec![0, 2, 3], true);
        feed.fold(2);
        feed.show_file(2);
        assert!(!feed.slots[2].folded);
        assert_eq!(feed.locate(feed.state.logical_scroll_top().item_ix), Some((2, 0)));
        assert_eq!(feed.neighbor(2, 0, true), Some((0, usize::MAX)));
        assert_eq!(feed.neighbor(2, 0, false), Some((3, 0)));
        feed.jump((3, 0));
        feed.show_file(0);
        feed.ready(3, preview(&files.files[3]));
        assert_eq!(feed.current_file(), Some(0));
        assert_eq!(feed.state.logical_scroll_top().item_ix, 0);
        feed.show_file(3);
        feed.state.scroll_to(ListOffset { item_ix: feed.headers[1], offset_in_item: px(0.) });
        assert_eq!(feed.current_file(), Some(3));
        feed.jump.set(None);
        assert_eq!(feed.current_file(), Some(2));
    }

    #[test]
    fn file_discard_is_reversible_before_the_next_watch_snapshot() {
        let before = Arc::new(checkout::simulated(&["a".into(), "b".into(), "c".into()]));
        let mut feed = Feed::default();
        feed.refresh(&Snapshot::default(), &before, slots(&before));
        feed.display(vec![0, 1, 2], true);
        feed.show_file(1);
        feed.redisplay(vec![0, 2]);
        assert_eq!(feed.current_file(), Some(2));
        assert!(feed.visible_row(1, 0).is_none());
        feed.redisplay(vec![0, 1, 2]);
        assert_eq!(feed.current_file(), Some(2));
        assert!(feed.visible_row(1, 0).is_some());
        feed.redisplay(vec![]);
        assert!(feed.current_file().is_none());
        feed.redisplay(vec![0, 1, 2]);
        let mut cache = feed.cache(before);
        let after = Arc::new(checkout::simulated(&["a".into(), "c".into()]));
        let kept = cache.read("", after, || false).unwrap();
        assert!(feed.valid(2, kept[1].preview.as_ref().unwrap()));
    }

    #[test]
    fn checkout_feed_keeps_position_when_discard_reloads_or_removes_a_file() {
        let before = checkout::simulated(&["a".into(), "b".into(), "c".into()]);
        let mut after = checkout::simulated(&["a".into(), "b".into(), "c".into()]);
        after.files[1].set_demo_content("changed");
        let mut feed = Feed::default();
        feed.refresh(&Snapshot::default(), &before, slots(&before));
        feed.display(vec![0, 1, 2], true);
        feed.state.scroll_to(ListOffset { item_ix: feed.headers[1] + 2, offset_in_item: px(0.) });
        feed.refresh(&before, &after, slots(&after));
        feed.display(vec![0, 1, 2], true);
        assert_eq!(feed.state.logical_scroll_top().item_ix, feed.headers[1] + 2);
        let removed = checkout::simulated(&["a".into(), "c".into()]);
        feed.refresh(&after, &removed, slots(&removed));
        feed.display(vec![0, 1], true);
        assert_eq!(feed.state.logical_scroll_top().item_ix, feed.headers[1]);
    }

    #[test]
    fn checkout_feed_reuses_exact_previews_by_path_and_rejects_old_actions() {
        let before = checkout::simulated(&["b".into(), "c".into()]);
        let mut after = checkout::simulated(&["a".into(), "b".into(), "c".into()]);
        after.files[2].status = " D".into();
        let mut feed = Feed::default();
        feed.refresh(&Snapshot::default(), &before, slots(&before));
        feed.display(vec![0, 1], true);
        let b = preview(&before.files[0]);
        let c = preview(&before.files[1]);
        feed.ready(0, b.clone());
        feed.ready(1, c.clone());
        feed.show_file(1);
        feed.refresh(&before, &after, slots(&after));
        assert_eq!(feed.restore, Some((2, 0)));
        feed.display(vec![0, 1, 2], true);
        assert!(feed.valid(1, &b));
        assert!(!feed.valid(0, &b));
        assert!(!feed.valid(2, &c));
        assert_eq!(feed.state.logical_scroll_top().item_ix, feed.headers[2]);
    }
}
