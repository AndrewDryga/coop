//! Discard history uses the existing checkout and its watcher. Opening it
//! leaves the diff scroll position, checked changes and draft in place.
use super::super::review;
use super::*;
use checkout::undo::Undo;
use gpui::{AnyElement, ListAlignment, ListState, list};
use std::time::SystemTime;

pub(super) struct Demo {
    pub files: DemoHunks,
    hunk: Option<&'static str>,
    at: SystemTime,
}

impl Demo {
    pub fn capture(r: &Review, selected: &Selection) -> Self {
        let mut files = HashMap::new();
        let mut hunk = None;
        for (&i, pick) in selected {
            let path = &r.snapshot.files[i].path;
            let hunks = &r.demo_hunks[path];
            if let Pick::Hunks { ids, .. } = pick {
                hunk = Some(hunks[*ids.first().unwrap()]);
            }
            files.insert(path.clone(), hunks.clone());
        }
        Self { files, hunk, at: SystemTime::now() }
    }
}

#[derive(Clone, PartialEq)]
pub(super) enum Target {
    Saved(Undo),
    Demo(usize),
}

impl Target {
    pub fn available(&self, shell: &Shell, r: &Review) -> bool {
        match self {
            Self::Saved(entry) => {
                shell.checkout_watch.as_ref().is_some_and(|w| w.dir == r.dir && w.history.iter().any(|u| u == entry && u.blocked.is_none()))
            }
            Self::Demo(i) => r
                .demo_undo
                .get(*i)
                .is_some_and(|entry| !r.demo_undo[i + 1..].iter().any(|later| later.files.keys().any(|p| entry.files.contains_key(p)))),
        }
    }
}

pub(super) fn latest(shell: &Shell, r: &Review) -> Option<Target> {
    match shell.mode {
        Mode::Live => shell.checkout_watch.as_ref()?.history.first().filter(|u| u.blocked.is_none()).cloned().map(Target::Saved),
        Mode::Demo => r.demo_undo.len().checked_sub(1).map(Target::Demo),
    }
}

impl Shell {
    pub fn open_discard_history(&mut self, name: &str, cx: &mut Context<Self>) {
        self.open_checkout(name, cx);
        if let Some(r) = &mut self.checkout
            && r.project == name
        {
            r.history = Some(History::new());
        }
    }

    pub fn open_fork_history(&mut self, cx: &mut Context<Self>) {
        self.show_fork_edits(true, cx);
        if let Some(r) = self.checkout.as_mut().filter(|r| r.fork.is_some()) {
            r.history = Some(History::new());
        }
    }

    pub fn close_discard_history(&mut self, cx: &mut Context<Self>) -> bool {
        if let Some(r) = &mut self.checkout
            && r.history.is_some()
        {
            r.history = None;
            if r.fork.is_some() && r.snapshot.files.is_empty() {
                r.showing_edits = false;
            }
            cx.notify();
            return true;
        }
        false
    }
}

pub(super) fn link(shell: &Shell, r: &Review, cx: &mut Context<Shell>) -> Option<gpui::Stateful<Div>> {
    if r.history.is_none() && r.demo_undo.is_empty() && shell.checkout_watch.as_ref().is_none_or(|w| w.history.is_empty()) {
        return None;
    }
    let color = if r.history.is_some() { theme::cyan() } else { theme::muted() };
    Some(
        action("discard-history")
            .h(px(38.))
            .flex_none()
            .flex()
            .items_center()
            .gap(px(theme::SPACE_8))
            .px(px(theme::SPACE_12))
            .text_color(color)
            .text_size(px(theme::TEXT_SM))
            .font_weight(FontWeight::MEDIUM)
            .when(!r.snapshot.files.is_empty(), |d| d.border_t_1().border_color(theme::rule()))
            .hover(|s| s.text_color(theme::text()).bg(theme::wash_hover()))
            .child(icon(Glyph::Undo, theme::ICON_SM, color))
            .child(super::DISCARDED)
            .tooltip(tip(super::RECOVERY_HINT))
            .on_click(cx.listener(|shell, _, _, cx| {
                if let Some(r) = &mut shell.checkout {
                    r.history = r.history.is_none().then(History::new);
                    cx.notify();
                }
            })),
    )
}

pub(super) fn pane(shell: &Shell, r: &Review, history: &History, cx: &mut Context<Shell>) -> Div {
    let watch = shell.checkout_watch.as_ref().filter(|w| w.full_history && w.history_loaded);
    let waiting = shell.mode == Mode::Live && watch.is_none();
    let count = watch.map_or(r.demo_undo.len(), |w| w.history.len());
    let header = div()
        .h(px(44.))
        .px(px(theme::SPACE_12))
        .flex_none()
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        .border_b_1()
        .border_color(theme::rule())
        .text_size(px(theme::TEXT_LG))
        .font_weight(FontWeight::SEMIBOLD)
        .child(super::DISCARDED)
        .when(!waiting, |d| d.child(count_num(count.to_string())))
        .child(div().flex_1())
        .child(div().text_color(theme::muted()).text_size(px(theme::TEXT_SM)).font_weight(FontWeight::NORMAL).child("Kept for 7 days"))
        .child(icon_button("close-discards", Glyph::Close, "Closes discarded changes").on_click(cx.listener(|shell, _, _, cx| {
            shell.close_discard_history(cx);
        })));
    let pane = div().flex_1().min_w_0().flex().flex_col().child(header);
    if count == 0 {
        return pane.child(if waiting {
            shell.loading_state("Reading discards…")
        } else {
            empty_state(Glyph::Undo, "No recent discards", "")
        });
    }
    let list_state = &history.list;
    let extra = history.expanded.as_ref().map_or(0, Expanded::height);
    if list_state.item_count() != count + extra {
        let mut top = list_state.logical_scroll_top();
        top.item_ix = top.item_ix.min(count + extra - 1);
        let height = (60. * count as f32 + review::ROW * extra as f32) / (count + extra) as f32;
        list_state.reset_with_uniform_height(count + extra, px(height));
        list_state.scroll_to(top);
    }
    pane.child(
        div()
            .relative()
            .flex_1()
            .min_h_0()
            .overflow_hidden()
            .child(list(list_state.clone(), cx.processor(|shell: &mut Shell, i, _, cx| row(shell, i, cx))).size_full())
            .reveals_list(list_state)
            .child(shell.scroll("discard-list").list_bar(list_state, || {})),
    )
}

pub(super) struct History {
    list: ListState,
    expanded: Option<Expanded>,
}

impl History {
    fn new() -> Self {
        Self { list: ListState::new(0, ListAlignment::Top, px(480.)), expanded: None }
    }

    pub fn collapse(&mut self) {
        self.expanded = None;
    }
}

// One open receipt and one visible patch, even for a large group. The
// names and lines share the history scroll area with the other receipts.
struct Expanded {
    row: usize,
    paths: Vec<String>,
    target: Target,
    preview: Option<Preview>,
}

struct Preview {
    file: usize,
    result: Option<Result<Diff, String>>,
    ticket: Arc<()>,
}

impl Expanded {
    fn counts(&self) -> Option<Div> {
        let diff = self.preview.as_ref()?.result.as_ref()?.as_ref().ok()?;
        if (diff.added, diff.removed) == (0, 0)
            || diff.rows.iter().any(|row| row.kind == crate::model::RowKind::Note && row.text == "Preview truncated")
        {
            return None;
        }
        Some(review::row_counts(diff.added, diff.removed))
    }

    fn lines(&self) -> std::ops::Range<usize> {
        let Some(preview) = &self.preview else { return 0..0 };
        let start = if self.paths.len() > 1 { preview.file + 1 } else { 0 };
        let len = match &preview.result {
            Some(Ok(diff)) => diff.rows.len().max(1),
            _ => 1,
        };
        start..start + len
    }

    fn height(&self) -> usize {
        self.lines().len() + if self.paths.len() > 1 { self.paths.len() } else { 0 }
    }
}

impl Shell {
    fn expand_discard(&mut self, row: usize, target: Target, cx: &mut Context<Self>) {
        let Some(r) = &mut self.checkout else { return };
        let Some(history) = &mut r.history else { return };
        cx.notify();
        if history.expanded.as_ref().is_some_and(|e| e.row == row) {
            history.collapse();
            return;
        }
        let paths = match &target {
            Target::Saved(u) => u.paths().map(str::to_owned).collect::<Vec<_>>(),
            Target::Demo(n) => {
                let Some(saved) = r.demo_undo.get(*n) else { return };
                let mut paths = saved.files.keys().cloned().collect::<Vec<_>>();
                paths.sort();
                paths
            }
        };
        let single = paths.len() == 1;
        history.expanded = Some(Expanded { row, paths, target, preview: None });
        history.list.scroll_to(gpui::ListOffset { item_ix: row, offset_in_item: px(0.) });
        if single {
            self.inspect_discard(0, cx);
        }
    }

    fn inspect_discard(&mut self, file: usize, cx: &mut Context<Self>) {
        let Some(r) = &mut self.checkout else { return };
        let Some(history) = &mut r.history else { return };
        let Some(open) = &mut history.expanded else { return };
        let Some(path) = open.paths.get(file) else { return };
        cx.notify();
        if open.preview.as_ref().is_some_and(|p| p.file == file) {
            open.preview = None;
            return;
        }
        let ticket = Arc::new(());
        let result = match &open.target {
            Target::Demo(n) => {
                let saved = &r.demo_undo[*n];
                let patch = saved.hunk.map(str::to_owned).unwrap_or_else(|| saved.files[path].concat());
                Some(Ok(parse_checkout_diff(&format!("Working tree\ndiff --git a/demo b/demo\n{patch}"))))
            }
            Target::Saved(u) => {
                let u = u.clone();
                let dir = r.dir.clone();
                let token = ticket.clone();
                cx.spawn(async move |this, cx| {
                    let result = cx
                        .background_executor()
                        .spawn(async move { u.preview(&dir, file).map(|text| parse_checkout_diff(&text)).map_err(|e| e.to_string()) })
                        .await;
                    let _ = this.update(cx, |this, cx| {
                        if let Some(r) = &mut this.checkout
                            && let Some(history) = &mut r.history
                            && let Some(open) = &mut history.expanded
                            && let Some(preview) = &mut open.preview
                            && Arc::ptr_eq(&preview.ticket, &token)
                        {
                            preview.result = Some(result);
                            cx.notify();
                        }
                    });
                })
                .detach();
                None
            }
        };
        open.preview = Some(Preview { file, result, ticket });
        history.list.scroll_to(gpui::ListOffset { item_ix: open.row + file, offset_in_item: px(0.) });
    }
}

fn row(shell: &Shell, mut i: usize, cx: &mut Context<Shell>) -> AnyElement {
    let Some(r) = &shell.checkout else { return div().into_any_element() };
    let mut expanded = None;
    if let Some(open) = r.history.as_ref().and_then(|h| h.expanded.as_ref()) {
        expanded = (i == open.row).then_some(open);
        if i > open.row {
            if i <= open.row + open.height() {
                return detail(open, i - open.row - 1, cx);
            }
            i -= open.height();
        }
    }
    let target = match shell.mode {
        Mode::Live => shell.checkout_watch.as_ref().and_then(|w| w.history.get(i)).cloned().map(Target::Saved),
        Mode::Demo => r.demo_undo.len().checked_sub(i + 1).map(Target::Demo),
    };
    let Some(target) = target else { return div().into_any_element() };
    let inspect = target.clone();
    let (title, count, line, time, reason) = match &target {
        Target::Saved(u) => (u.paths().next().unwrap_or_default().to_owned(), u.paths().len(), u.hunk(), u.time(), u.blocked.clone()),
        Target::Demo(n) => {
            let u = &r.demo_undo[*n];
            let line = u.hunk.and_then(|s| s.split_whitespace().nth(1)?.get(1..)?.parse().ok());
            let reason = (!target.available(shell, r)).then(|| "Restore the newer discard first".to_owned());
            (u.files.keys().min().cloned().unwrap_or_default(), u.files.len(), line, u.at, reason)
        }
    };
    let (title, detail) = match line {
        Some(0) => (title, "Hunk".into()),
        Some(n) => (title, format!("Hunk · Line {n}")),
        None if count == 1 => (title, "File".into()),
        None => (format!("{count} files"), format!("{title} +{}", count - 1)),
    };
    let mut row = div()
        .w_full()
        .h(px(60.))
        .pr(px(theme::SPACE_16))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_12))
        .border_b_1()
        .border_color(theme::rule())
        .when(expanded.is_some(), |d| d.bg(theme::wash_selected()))
        .child(
            action(("discard", i))
                .h_full()
                .pl(px(theme::SPACE_12))
                .min_w_0()
                .flex_1()
                .flex()
                .items_center()
                .gap(px(theme::SPACE_8))
                .hover(|s| s.bg(theme::wash_hover()))
                .child(icon(if expanded.is_some() { Glyph::OpensBelow } else { Glyph::Right }, theme::ICON_SM, theme::muted()))
                .when(count > 1, |d| d.child(icon(Glyph::AllProjects, theme::ICON_MD, theme::muted())))
                .child(
                    div()
                        .min_w_0()
                        .flex_1()
                        .flex()
                        .flex_col()
                        .gap(px(theme::SPACE_2))
                        .child(div().text_size(px(theme::TEXT_MD)).font_weight(FontWeight::MEDIUM).clipped(title))
                        .child(
                            div()
                                .id(("discard-when", i))
                                .text_size(px(theme::TEXT_SM))
                                .text_color(theme::muted())
                                .truncate()
                                .child(discard_line(&detail, time, SystemTime::now()))
                                .tooltip(tip(crate::model::weekday_time(time))),
                        ),
                )
                .on_click(cx.listener(move |shell, _, _, cx| shell.expand_discard(i, inspect.clone(), cx))),
        );
    if count == 1 {
        row = row.children(expanded.and_then(Expanded::counts));
    }
    if let Some(text) = reason {
        if let Target::Saved(u) = target {
            row = row.child(
                icon_button(("show-discard", i), Glyph::Folder, "Show backup in Finder")
                    .on_click(cx.listener(move |_, _, _, cx| cx.reveal_path(u.backup()))),
            );
        }
        row = row.child(idle_button(("restore", i), "Restore", text));
    } else {
        let restore = if r.loading || shell.op_running() || shell.pulling.contains(&r.project) {
            idle_button(("restore", i), "Restore", "Wait for Git to finish.")
        } else {
            button(("restore", i), "Restore", false)
                .on_click(cx.listener(move |shell, _, _, cx| shell.write_checkout(Edit::Restore(target.clone()), cx)))
        };
        row = row.child(restore.when(count > 1, |d| d.gap(px(theme::SPACE_4)).child(format!("{count} files"))));
    }
    row.into_any_element()
}

/// A discarded change's second line: what was discarded and how long ago, as every card says it;
/// the row's tooltip has the full date and time.
fn discard_line(kind: &str, at: SystemTime, now: SystemTime) -> String {
    format!("{kind}  ·  {}", crate::model::fmt_ago_from(at, now))
}

fn detail(open: &Expanded, i: usize, cx: &mut Context<Shell>) -> AnyElement {
    let lines = open.lines();
    if !lines.contains(&i) {
        let file = if i < lines.start { i } else { i - lines.len() };
        let selected = open.preview.as_ref().is_some_and(|p| p.file == file);
        return action(("discard-path", file))
            .w_full()
            .h(px(34.))
            .pl(px(theme::SPACE_32))
            .pr(px(theme::SPACE_12))
            .flex()
            .items_center()
            .gap(px(theme::SPACE_8))
            .child(icon(if selected { Glyph::OpensBelow } else { Glyph::Right }, theme::ICON_SM, theme::muted()))
            .child(div().flex_1().min_w_0().text_size(px(theme::TEXT_SM)).font_family(MONO).clipped(open.paths[file].clone()))
            .when(selected, |d| d.children(open.counts()))
            .hover(|s| s.bg(theme::wash_hover()))
            .on_click(cx.listener(move |shell, _, _, cx| shell.inspect_discard(file, cx)))
            .into_any_element();
    }
    let note = match open.preview.as_ref().and_then(|p| p.result.as_ref()) {
        None => return div().w_full().px(px(theme::SPACE_32)).py(px(theme::SPACE_8)).text_size(px(theme::TEXT_SM)).child(scramble(24, i)).into_any_element(),
        Some(Err(reason)) => {
            let failed = notice(Tone::Fail, "co:op could not read this file", reason.clone());
            return div().w_full().px(px(theme::SPACE_32)).py(px(theme::SPACE_8)).flex().flex_col().child(failed).into_any_element();
        }
        Some(Ok(diff)) if diff.rows.is_empty() => "No text changes",
        Some(Ok(diff)) => {
            let line = review::CheckoutLine { staged: false, can_comment: false };
            return review::diff_row(i - lines.start, &diff.rows, false, false, true, None, Some(line), None);
        }
    };
    div().w_full().px(px(theme::SPACE_32)).py(px(theme::SPACE_8)).text_color(theme::muted()).text_size(px(theme::TEXT_SM)).child(note.to_owned()).into_any_element()
}

#[cfg(test)]
mod tests {
    use super::discard_line;
    use std::time::{Duration, SystemTime};

    #[test]
    fn a_discarded_change_says_how_long_ago() {
        let now = SystemTime::UNIX_EPOCH + Duration::from_secs(1_800_000_000);
        assert_eq!(discard_line("File", now - Duration::from_secs(20), now), "File  ·  now");
        assert_eq!(discard_line("Hunk · Line 12", now - Duration::from_secs(5 * 60), now), "Hunk · Line 12  ·  5m ago");
        assert_eq!(discard_line("3 files", now - Duration::from_secs(3 * 86_400), now), "3 files  ·  3d ago");
    }
}
