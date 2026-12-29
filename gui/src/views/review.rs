//! Landing work: a fork is reviewed and merged like a pull request, the
//! commits it leaves on the branch are signed and pushed, and what already
//! shipped stays readable below.

pub(crate) mod actions;
mod uncommit;
pub(in crate::views) mod undo;

use std::cell::{Cell, RefCell};
use std::collections::HashMap;
use std::hash::{DefaultHasher, Hash, Hasher};
use std::rc::Rc;
use std::sync::Arc;
use std::sync::atomic::Ordering;
use std::time::SystemTime;

use gpui::{
    AnyElement, Context, Div, Focusable, FontWeight, Hsla, IntoElement, ListOffset, Pixels, SharedString, Stateful, div, list, prelude::*, px,
    relative, uniform_list,
};

use super::pull_request;
use crate::charts;
use crate::demo;
use crate::git::pull_request::{Incoming, PrState};
use crate::live;
use crate::model::*;
use crate::theme::{self, DISPLAY, MONO, alpha};
use crate::ui::*;
use std::time::Duration;
use gpui::{ClipboardItem, Window};
use crate::views;

/// The height of one line of a diff.
pub(super) const ROW: f32 = 22.0;

/// The size of a change: lines added in green, removed in red, then the squares.
pub(super) fn counts(added: u32, removed: u32) -> Div {
    numbers(added, removed).child(diff_squares(added.into(), removed.into()))
}

/// Lines added in green and removed in red.
fn numbers(added: u32, removed: u32) -> Div {
    div()
        .flex()
        .flex_none()
        .items_center()
        .gap(px(theme::SPACE_6))
        .type_sm()
        .font_weight(FontWeight::MEDIUM)
        .font_features(theme::tnum())
        .child(big_num("lines-added", "+", added.into()).text_color(theme::success()))
        .child(big_num("lines-removed", "−", removed.into()).text_color(theme::danger()))
}

/// The widths of a commit table's columns in the detail pane: a time such as "12h ago" or
/// "Dec 12", "Unsigned" with its dot, and two counts of up to five figures with their squares.
const COMMIT_TIME_W: f32 = 50.;
const COMMIT_SIGN_W: f32 = 76.;
const COMMIT_COUNT_W: f32 = 150.;

/// A commit's size in a table: the counts and the squares as one column, right-aligned, as
/// wide in every row.
fn column_counts(added: u32, removed: u32) -> Div {
    div().w(px(COMMIT_COUNT_W)).flex_none().flex().justify_end().child(counts(added, removed))
}

/// The most characters both counts of a list row may show and still keep their squares.
const ROW_DIGITS: usize = 7;

/// A commit row's size. Past `ROW_DIGITS` the squares are dropped: with the mark, sha and a dated
/// age they would reach past the list column, and a cut square would misstate the split.
pub(super) fn row_counts(added: u32, removed: u32) -> Div {
    if row_squares(added, removed) { counts(added, removed) } else { numbers(added, removed) }
}

fn row_squares(added: u32, removed: u32) -> bool {
    // A thousands comma is narrow: the digits are what take the room.
    let digits = |n: u32| fmt_big(n.into()).chars().filter(|&c| c != ',').count();
    digits(added) + digits(removed) <= ROW_DIGITS
}

/// Shows a row of the open diff at the top of the Files tab.
pub fn show_row(shell: &mut Shell, row: usize) {
    shell.show_committed_files();
    let files = shell.open_files();
    if let Some(file) = file_of(&files, row).filter(|f| row < f.end) {
        shell.folded.insert(file.path.clone(), false);
        // The fold changes the virtual list. Scroll only after it has been reset.
        shell.diff_jump.set(Some(row));
    }
}

fn has_diff(shell: &Shell, w: &World) -> bool {
    if shell.page != Page::Review || shell.standalone_checkout().is_some() || shell.fork_edits().is_some() {
        return false;
    }
    (match &shell.landing {
        Some(Landing::Fork { project, name }) => {
            shell.tab == Tab::Files
                && shell.review.as_ref().is_some_and(|r| r.failed.is_empty())
                && w.project(project).is_some_and(|p| p.forks.iter().any(|f| f.name == *name))
        }
        Some(Landing::Commit { .. }) => true,
        _ => false,
    }) && !shell.open_files().is_empty()
}

/// The list of forks, commits and pushes is hidden: what is open takes the whole width, whichever tab it is on.
pub fn wide(shell: &Shell, _: &World) -> bool {
    shell.wide_diff
}

/// Navigation never marks a file viewed or submits a review. The step after the file in view, or
/// with `back` the one before it: the nearest unviewed file, then the nearest open comment.
fn next_step(shell: &Shell, files: &[FileSpan], current: usize, back: bool) -> Option<(&'static str, usize)> {
    if shell.composing.is_some() || shell.replying.is_some() || shell.note_replying.is_some() {
        return None;
    }
    if let Some(i) =
        nearest_unviewed(files.len(), current, back, |i| (shell.is_viewed(&files[i]), i == current && shell.is_folded(&files[i])))
    {
        return Some((if back { "Previous unviewed" } else { "Next unviewed" }, files[i].row));
    }
    let at = shell.thread_at.get();
    let rows = shell
        .open_comments()
        .iter()
        .filter(|c| c.open() || c.state() == ThreadState::Draft || crate::model::stands(c))
        .filter_map(|c| c.row);
    match back {
        false => rows.min_by_key(|row| (*row <= at, *row)).map(|row| ("Next comment", row)),
        true => rows.max_by_key(|row| (*row < at, *row)).map(|row| ("Previous comment", row)),
    }
}

/// The nearest file to read from the one at `current`, after it or with `back` before it, round
/// the ends. The current file is eligible only when folded.
fn nearest_unviewed(n: usize, current: usize, back: bool, read: impl Fn(usize) -> (bool, bool)) -> Option<usize> {
    (1..=n).map(|offset| if back { (current + n - offset) % n } else { (current + offset) % n }).find(|&i| {
        let (viewed, folded) = read(i);
        !viewed && (i != current || folded)
    })
}

fn current_file(shell: &Shell, files: &[FileSpan]) -> usize {
    let top = shell.diff_anchor.get().or(shell.diff_top.get()).unwrap_or_default();
    files.partition_point(|f| f.row <= top).saturating_sub(1)
}

/// Goes to the next file to read, or with `back` the previous one: Shift Command U and the arrows
/// beside the viewed count.
pub fn advance(shell: &mut Shell, back: bool, cx: &mut Context<Shell>) {
    if shell.lightbox.is_some()
        || shell.run_menu.is_some()
        || shell.auto_review_open
        || shell.confirm_merge
        || shell.confirm_discard
        || shell.confirm_push.is_some()
        || shell.dock_full
    {
        return;
    }
    if shell.standalone_checkout().is_some() || shell.fork_edits().is_some() {
        shell.next_checkout_file(back, cx);
        return;
    }
    let shared = shell.shared().clone();
    if !has_diff(shell, &shared.world.lock().unwrap_or_else(|e| e.into_inner())) {
        return;
    }
    let files = shell.open_files();
    if let Some((_, row)) = next_step(shell, &files, current_file(shell, &files), back) {
        if files.binary_search_by_key(&row, |f| f.row).is_err() {
            shell.thread_at.set(row);
        }
        show_row(shell, row);
        cx.notify();
    }
}

/// Every fork standing the Review page shows (`Fork::standing`, `standing_of`): its tone, whether it
/// is work in progress, which pulses, and where a fork with it sorts in the list: what waits for the
/// person's decision first, then what is still at work, then the rest. `None` for a standing this
/// table does not know yet.
fn standing_look(standing: &str) -> Option<(Hsla, bool, u8)> {
    let working = theme::cyan();
    Some(match standing {
        "Ready to merge" => (theme::success(), false, 0),
        "Changes requested" | "To review" => (theme::attention(), false, 1),
        "Checks failed" => (theme::danger(), false, 2),
        "Merge conflict" => (theme::warning(), false, 3),
        "Changed after review" => (theme::warning(), false, 4),
        "Failed" => (theme::danger(), false, 5),
        "Cleanup needed" => (theme::warning(), false, 6),
        "Running" => (working, true, 7),
        "Waiting for services" => (theme::warning(), false, 7),
        "Waiting" => (theme::muted(), false, 7),
        "Merging" => (working, true, 8),
        "Reserved for a session" | "In use elsewhere" | "Partly removed" | "Older fork format" | "Status unknown" | "No changes" => {
            (theme::muted(), false, 8)
        }
        _ => return None,
    })
}

fn standing_rank(standing: &str) -> Option<u8> {
    standing_look(standing).map(|look| look.2)
}

/// A status word as this page draws it: a dot and the word in its tone, or for work in progress
/// the motion of its work (`work`), else a pulse in the working color.
pub(super) fn busy_or(word: impl Into<SharedString>, tone: Hsla, busy: bool, work: Option<Glyph>) -> Div {
    if !busy {
        return status(word, tone);
    }
    div()
        .flex()
        .flex_none()
        .items_center()
        .gap(px(theme::SPACE_6))
        .child(match work {
            Some(glyph) => charts::working(glyph, theme::ICON_XS, tone),
            None => div().size(px(theme::ICON_XS)).flex_none().child(charts::pulse(tone).size_full()),
        })
        .child(div().type_sm().font_weight(FontWeight::SEMIBOLD).text_color(tone).child(word.into()))
}

/// A fork's standing as this page draws it, from the one table.
fn standing_status(standing: &'static str) -> Div {
    let (tone, busy, _) = standing_look(standing).unwrap_or((theme::muted(), false, 0));
    busy_or(standing, tone, busy, (standing == "Merging").then_some(Glyph::Merged))
}

/// What a branch that waits to be pushed reads, in the list and in its header alike: the push at
/// work on it or waiting for it, why its last push stopped, the commits to sign, or the commits
/// to push.
/// Under a branch's row after its update stopped on a conflict: the files, and the button that
/// asks the project's agent to rebase and resolve. File names are git's, drawn as plain text.
fn branch_conflict_note(shell: &Shell, project: &str, c: &crate::ui::BranchConflict, i: usize, cx: &mut Context<Shell>) -> Div {
    const SHOWN: usize = 5;
    let working = c.asked && shell.agent_at_work(project);
    let overlap = c.kept.is_some();
    let title = match (c.asked, c.files.len()) {
        (true, _) if working && overlap => "The agent is merging your changes into the update".to_string(),
        (true, _) if working => format!("The agent is rebasing {} onto {}", c.branch, c.upstream),
        (true, _) if overlap => "The agent answered. Read its answer.".to_string(),
        (true, _) => "The agent answered. Read its answer, then update again.".to_string(),
        (false, 1) if overlap => "Your uncommitted changes overlap with the update in 1 file".to_string(),
        (false, n) if overlap => format!("Your uncommitted changes overlap with the update in {n} files"),
        (false, 0) => format!("{} conflicts with {}", c.branch, c.upstream),
        (false, 1) => format!("1 file conflicts with {}", c.upstream),
        (false, n) => format!("{n} files conflict with {}", c.upstream),
    };
    let name = project.to_string();
    let button = if c.asked {
        ButtonSize::SMALL.button(("branch-conflict-open", i), "Open the conversation", false).on_click(cx.listener(move |this, _, _, cx| {
            cx.stop_propagation();
            this.show_agent(&name, cx)
        }))
    } else {
        ButtonSize::SMALL
            .button(("branch-conflict-ask", i), "Resolve with agent", true)
            .tipped(if overlap {
                "Asks this project’s agent to merge your changes into the updated files and remove the conflict marks.\nNothing is committed or pushed."
            } else {
                "Asks this project’s agent to rebase the branch onto its remote and resolve the conflicts.\nNothing is pushed."
            })
            .on_click(cx.listener(move |this, _, _, cx| {
                cx.stop_propagation();
                this.ask_agent_to_rebase(&name, cx)
            }))
    };
    let detail = match (c.asked, working, &c.kept) {
        (false, _, Some(kept)) => {
            format!("The update is in. These files hold both versions between conflict marks. Your changes as they were are kept in Git as the commit {kept}.")
        }
        (false, _, None) => "The update was undone. Your branch and files are as they were.".to_string(),
        (true, true, Some(_)) => "It resolves the conflict marks in this checkout. Nothing is committed or pushed.".to_string(),
        (true, true, None) => "It resolves the conflicts in this checkout. Nothing is pushed.".to_string(),
        (true, false, _) => String::new(),
    };
    let files: &[String] = if c.asked { &[] } else { &c.files };
    let button = crate::controls::probe(button, || format!("branch conflict button {project}")).into_any_element();
    crate::controls::probe(conflict_card(title, detail, files, SHOWN, button), || format!("branch conflict {project}"))
        .mx(px(theme::SPACE_12))
        .mb(px(theme::SPACE_8))
}

/// A rebase conflict as the app draws it, in the Review list and in the agent's conversation: the
/// warning mark, what happened, one line of detail, then the files in conflict, at most `shown`.
/// Its one button is last, under what it acts on: the list it sits in is too narrow for a button beside the title.
fn conflict_card(title: String, detail: String, files: &[String], shown: usize, action: gpui::AnyElement) -> Div {
    let color = theme::warning();
    div()
        .px(px(theme::SPACE_12))
        .py(px(theme::SPACE_8))
        .flex()
        .items_start()
        .gap(px(theme::SPACE_8))
        .rounded(px(theme::RADIUS_10))
        .bg(theme::tint_bg(color))
        .border_1()
        .border_color(theme::tint_border(color))
        .child(first_line_mark(theme::LINE_BASE, icon(Glyph::Warning, theme::ICON_SM, color)))
        .child(
            div()
                .flex_1()
                .min_w_0()
                .flex()
                .flex_col()
                .gap(px(theme::SPACE_2))
                .child(div().type_base().font_weight(FontWeight::MEDIUM).text_color(theme::text()).child(title))
                .when(!detail.is_empty(), |d| d.child(div().type_sm().text_color(theme::body()).child(detail)))
                .when(!files.is_empty(), |d| {
                    d.child(
                        div()
                            .mt(px(theme::SPACE_6))
                            .flex()
                            .flex_col()
                            .gap(px(theme::SPACE_2))
                            .children(files.iter().take(shown).map(|path| {
                                div()
                                    .flex()
                                    .items_center()
                                    .gap(px(theme::SPACE_6))
                                    .child(icon(Glyph::File, theme::ICON_SM, theme::muted()))
                                    .child(div().min_w_0().font_family(MONO).type_sm().text_color(theme::body()).clipped_path(path.clone()))
                            }))
                            .children((files.len() > shown).then(|| {
                                div().type_sm().text_color(theme::muted()).child(format!("and {} more", files.len() - shown))
                            })),
                    )
                })
                .child(div().mt(px(theme::SPACE_8)).flex().child(action)),
        )
}

/// None when the branch has nothing to say, so its row leaves no room for it.
fn branch_word(shell: &Shell, project: &str, b: &Branch, counts: bool) -> Option<Div> {
    if shell.branch_conflicts.get(project).is_some_and(|c| c.asked) && shell.agent_at_work(project) {
        return Some(status("Update waits on the agent", theme::warning()));
    }
    if let Some(at) = shell.op.as_ref().filter(|op| shell.running_on(OpKind::Push, project) && op.covers(project)).map(|op| op.push_at()) {
        return Some(match at {
            // A list row's push icon moves instead: no word beside the branch name.
            Some((now, _)) if now == project && !counts => return None,
            Some((now, signing)) if now == project => busy_or(if signing { "Signing…" } else { "Pushing…" }, theme::cyan(), true, Some(if signing { Glyph::Loading } else { Glyph::Push })),
            _ => status("Waiting to push", theme::muted()),
        });
    }
    if let Some(reason) = push_error(shell, project, b) {
        return Some(status(reason, theme::danger()));
    }
    // Two quiet counts, as a Git client writes them: what to pull, then what to push. Unsigned
    // commits keep their word, since a push signs them first.
    let count = |what: &'static str, glyph: Glyph, n: usize, hint: String| {
        div()
            .id(gpui::ElementId::Name(format!("{what}-{project}").into()))
            .flex()
            .flex_none()
            .items_center()
            .gap(px(theme::SPACE_2))
            .child(icon(glyph, theme::ICON_SM, theme::muted()))
            .child(num(crate::model::fmt_count(n as u64)).type_sm().text_color(theme::body()))
            .tipped(hint)
    };
    let commits = |n: usize| if n == 1 { "1 commit".to_string() } else { format!("{} commits", crate::model::fmt_count(n as u64)) };
    // A list row's own pull and push icons carry the counts.
    let pull = (counts && b.behind > 0).then(|| count("to-pull", Glyph::Fetch, b.behind, format!("{} to pull from {}, as of the last fetch", commits(b.behind), b.upstream)));
    let push = (counts && !b.ahead.is_empty()).then(|| count("to-push", Glyph::Push, b.ahead.len(), format!("{} to push", commits(b.ahead.len()))));
    let unsigned = (b.unsigned() > 0).then(|| status(format!("{} unsigned", b.unsigned()), theme::attention()));
    (pull.is_some() || push.is_some() || unsigned.is_some())
        .then(|| div().flex().flex_none().items_center().gap(px(theme::SPACE_8)).children(pull).children(push).children(unsigned))
}

/// What a merge that just finished left on the branch: on this Mac only, and the push that sends
/// it out, or only that it is merged when the branch has no remote.
pub(super) fn merged_line(branch: &str, push: bool) -> String {
    match push {
        true => format!("Merged into {branch} on this Mac. Push it so others and CI get it."),
        false => format!("Merged into {branch} on this Mac."),
    }
}

/// The note under a branch's heading after a merge into it, with the push and Later.
fn merged_note(shell: &Shell, project: &Project, b: &Branch, push: bool, held: Option<&'static str>, cx: &mut Context<Shell>) -> Div {
    let label = if b.unsigned() > 0 { "Sign and push" } else { "Push" };
    let name = project.name.clone();
    let face = if shell.running_on(OpKind::Push, &project.name) {
        busy_button_as("merged-push", Glyph::Push, push_busy(shell))
    } else if let Some(why) = held {
        idle_button("merged-push", label, why)
    } else {
        button("merged-push", label, true).on_click(cx.listener(move |this, _, _, cx| this.ask_push(vec![name.clone()], false, cx)))
    };
    div()
        .flex()
        .items_center()
        .gap(px(theme::SPACE_12))
        .px(px(theme::SPACE_12))
        .py(px(theme::SPACE_8))
        .rounded(px(theme::RADIUS_10))
        .bg(theme::raised())
        .border_1()
        .border_color(theme::rule())
        .child(icon(Glyph::Merged, theme::ICON_MD, theme::success()))
        .child(div().flex_1().min_w_0().type_base().text_color(theme::text()).child(merged_line(&b.name, push)))
        .when(push, |d| {
            d.child(
                button("merged-later", "Later", false)
                    .tipped("Hides this note. The branch stays under Not pushed.")
                    .on_click(cx.listener(|this, _, _, cx| {
                        this.just_merged = None;
                        cx.notify();
                    })),
            )
            .child(face)
        })
}

fn to_push(n: usize) -> String {
    format!("{n} to push")
}

/// The busy label of a push button, from the one push that runs: what it does at this moment.
fn push_busy(shell: &Shell) -> &'static str {
    match shell.op.as_ref().and_then(|op| op.push_at()) {
        Some((_, true)) => "Signing…",
        _ => "Pushing…",
    }
}

pub(super) fn file_heading(id: impl Into<gpui::ElementId>, folded: bool) -> Stateful<Div> {
    file_heading_frame(action(id), folded).hover(|s| s.bg(theme::raised()))
}

fn file_heading_frame(base: Stateful<Div>, folded: bool) -> Stateful<Div> {
    base.h(px(FILE_ROW))
        .w_full()
        .pl(px(theme::SPACE_8))
        .pr(px(theme::SPACE_12))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        .block_mouse_except_scroll()
        .bg(theme::surface())
        .border_t_1()
        .when(!folded, |d| d.border_b_1())
        .border_color(theme::rule())
}

pub(super) fn review_button(open: bool, count: usize) -> Stateful<Div> {
    // Neutral even with comments waiting: the page header holds the one filled button. The count
    // sits between the word and the chevron, so the chevron is added here. It is the size of
    // the other buttons of the diff's bar.
    ButtonSize::SMALL
        .button("review-open", "Comment", false)
        .gap(px(theme::SPACE_6))
        .when(open, |d| d.bg(theme::wash_control_hover()))
        .when(count > 0, |d| d.child(count_badge(count, false)))
        .child(icon(Glyph::OpensBelow, theme::ICON_SM, theme::muted()))
}

/// The width of "N / N viewed" at its widest, in 12-point tabular figures.
fn viewed_w(files: usize) -> f32 {
    let digits = files.to_string().len() as f32;
    // Each figure is about 7 points; " /  viewed" about 52.
    52. + 14. * digits
}

/// The Auto review button's one width in all of its states, the widest being "Reviewing…" with
/// its spinner and chevron. The faces stay short so the bar keeps one row at the smallest window.
const AUTO_REVIEW_W: f32 = 124.;

/// The diff toolbar's button that folds every file, or unfolds them all.
pub(super) fn fold_all_button(folded: bool, enabled: bool, why: &'static str) -> Stateful<Div> {
    icon_button_if(
        "diff-fold-all",
        Glyph::FoldAll.at(if folded { State::Off } else { State::Rest }),
        if folded { "Expand all files" } else { "Collapse all files" },
        enabled,
        why,
    )
}

pub(super) fn wrap_button(shell: &Shell, cx: &mut Context<Shell>) -> Stateful<Div> {
    icon_button("diff-wrap", Glyph::Wrap.at(if shell.wrap_diff { State::Rest } else { State::Off }), if shell.wrap_diff { "Shows long lines on one row" } else { "Wraps long lines" })
        .when(shell.wrap_diff, |d| d.bg(theme::wash_selected()))
        .on_click(cx.listener(|this, _, _, cx| {
            this.wrap_diff = !this.wrap_diff;
            if let Some(r) = &this.checkout {
                r.remeasure();
            }
            cx.notify();
        }))
}

pub(super) fn viewed_button(ix: usize, viewed: bool) -> Stateful<Div> {
    let mark = check_mark(if viewed { CheckState::On } else { CheckState::Off }, true);
    crate::controls::probe(header_toggle(("viewed", ix), mark, "Viewed", viewed, true, ""), || format!("viewed {ix}")).ml(px(theme::SPACE_6))
}

/// The header of one file of a diff: fold it, open it in the editor, mark
/// it as viewed.
fn file_row(
    ix: usize,
    rows: &[DiffRow],
    project: &str,
    editor: Option<&str>,
    folded: bool,
    viewed: bool,
    hidden: bool,
    cx: &mut Context<Shell>,
) -> AnyElement {
    let row = &rows[ix];
    // The first changed line of the file is where the editor opens.
    let line = rows[ix + 1..].iter().take_while(|r| r.kind != RowKind::File).find_map(|r| r.new).unwrap_or(1);
    let (project, path, fold, mark) = (project.to_string(), row.text.clone(), row.text.clone(), row.text.clone());
    // The path stays the key; what is drawn is one line.
    let shown = path_line(&row.text);
    file_heading(("file", ix), folded)
        .on_click(cx.listener(move |this, _, _, cx| this.toggle_fold(&fold, cx)))
        .child(
            div()
                .id(("file-fold", ix))
                .flex_none()
                .tipped(format!("{} {shown}", if folded { "Expand" } else { "Collapse" }))
                .child(icon(if folded { Glyph::Right } else { Glyph::OpensBelow }, theme::ICON_SM, theme::muted())),
        )
        // A renamed file: its old path, muted, then an arrow to the new one.
        .when_some(row.detail.as_deref().map(path_line), |d, from| {
            d.child(div().min_w_0().font_family(MONO).type_base().text_color(theme::muted()).clipped_path(from.clone()))
                .child(
                    div()
                        .id(("renamed", ix))
                        .flex_none()
                        .text_color(theme::muted())
                        .tipped(format!("Renamed from {from}"))
                        .child("→"),
                )
        })
        .child(
            div()
                .min_w_0()
                .font_family(MONO)
                .type_base()
                .text_color(if viewed { theme::muted() } else { theme::text() })
                .clipped_path(shown.clone()),
        )
        .when(hidden, |d| d.child(hidden_mark(("file-hidden", ix))))
        .when_some(editor, |d, editor| {
            d.child(
                action(("open", ix))
                    .size(px(22.))
                    .flex()
                    .flex_none()
                    .items_center()
                    .justify_center()
                    .rounded(px(theme::RADIUS_6))
                    .hover(|s| s.bg(theme::wash_control_hover()))
                    .tipped(format!("Opens {shown} at line {line} in {editor}"))
                    .on_click(cx.listener(move |this, _, _, cx| {
                        cx.stop_propagation();
                        this.open_in_editor(&project, &path, line, cx)
                    }))
                    .child(icon(Glyph::OpenOutside, theme::ICON_SM, theme::muted())),
            )
        })
        .child(div().flex_1())
        .child(counts(row.counts.0, row.counts.1))
        .child(viewed_button(ix, viewed).on_click(cx.listener(move |this, _, _, cx| {
            cx.stop_propagation();
            this.toggle_viewed(&mark, cx)
        })))
        .into_any_element()
}

/// The height of a file's header, and of the space above it.
pub(super) const FILE_ROW: f32 = 36.0;
pub(super) const FILE_GAP: f32 = 14.0;
/// The widest a column of prose gets: the conversation's turns and a fork's Summary.
const READING_W: f32 = 900.;

pub(super) struct CheckoutLine {
    pub staged: bool,
    pub can_comment: bool,
}

/// coop's line about a fork whose branch moved, without the commands it names for a terminal.
fn drift_words(line: &str) -> String {
    let line = line.strip_prefix("Changed: ").unwrap_or(line);
    let line = line.split("; coop fork").next().unwrap_or(line);
    let line = line.split(": coop fork").next().unwrap_or(line);
    let mut out = String::new();
    let mut rest = line;
    while let Some(at) = rest.find(" (coop fork") {
        out.push_str(&rest[..at]);
        rest = rest[at..].find(')').map_or("", |end| &rest[at + end + 1..]);
    }
    out.push_str(rest);
    let mut letters = out.chars();
    letters.next().map(|c| c.to_uppercase().chain(letters).collect::<String>() + ".").unwrap_or_default()
}

/// A hunk header as a row on every diff surface: the lines it covers and the function Git names.
/// `base` is the row's frame, which sets its height.
pub(super) fn hunk_row(base: Stateful<Div>, text: &str, wrap: bool) -> Stateful<Div> {
    let base = base.px(px(theme::SPACE_12)).gap(px(theme::SPACE_12)).bg(alpha(theme::cyan(), 0.06)).text_color(theme::muted());
    // The function Git names is a line of the file: its hidden characters show by their code too.
    match hunk_label(text) {
        Some((lines, function)) => base
            .child(div().flex_none().font_family(theme::SANS).text_color(theme::body()).child(lines))
            .when(!function.is_empty(), |d| d.child(div().flex_1().min_w_0().clipped_when(!wrap, shown_line(&function).into_owned()))),
        None => base.child(div().flex_1().min_w_0().clipped_when(!wrap, shown_line(text).into_owned())),
    }
}

/// What a diff line's hover says when it holds a hidden or reordering character.
const HIDDEN_LINE: &str = "This line has hidden or reordering characters, shown by their code";
/// What a file's mark says when one of its lines does.
pub(super) const HIDDEN_FILE: &str = "This file has hidden or reordering characters";

/// A diff line's text as drawn: each hidden or reordering character as its code, `<U+202E>`, in
/// the warning color (`model::marked_line`). Also the text as drawn, for the hover of a cut-off
/// line, and whether it holds one. The row's own text, which search, copy and comments use, is
/// not changed.
pub(super) fn code_text(text: &str) -> (gpui::StyledText, SharedString, bool) {
    match marked_line(text) {
        None => {
            let shown = SharedString::from(text.to_string());
            (gpui::StyledText::new(shown.clone()), shown, false)
        }
        Some((shown, marks)) => {
            let shown = SharedString::from(shown);
            let mark = gpui::HighlightStyle { color: Some(theme::warning()), background_color: Some(alpha(theme::warning(), 0.14)), ..Default::default() };
            (gpui::StyledText::new(shown.clone()).with_highlights(marks.into_iter().map(|r| (r, mark))), shown, true)
        }
    }
}

/// The shared attention mark on a file whose lines hold a hidden or reordering character.
pub(super) fn hidden_mark(id: impl Into<gpui::ElementId>) -> Stateful<Div> {
    div().id(id).flex_none().flex().items_center().tipped(HIDDEN_FILE).child(icon(Glyph::Warning, theme::ICON_XS, theme::warning()))
}

/// The frame of a diff row that is not code: full width, one line high, or taller when it wraps.
pub(super) fn row_frame(id: impl Into<gpui::ElementId>, wrap: bool) -> Stateful<Div> {
    let base = div().id(id).w_full().flex().font_family(MONO).type_sm().overflow_hidden();
    if wrap { base.min_h(px(ROW)).items_start().line_height(px(ROW)) } else { base.h(px(ROW)).items_center().whitespace_nowrap() } // scale: a wrapped diff row keeps the row's height
}

/// How far each file of a diff is scrolled sideways while long lines stay on one row, by the diff
/// it is in and its path, and each file's widest line, kept for each copy of a diff's rows.
#[derive(Clone, Default)]
pub struct Sideways(Rc<RefCell<SidewaysState>>);

#[derive(Default)]
struct SidewaysState {
    files: HashMap<String, Side>,
    /// By the rows' address and the file's first row: its widest line in letters and its last code row.
    widest: HashMap<(usize, usize), (usize, usize)>,
    /// One letter of the code font.
    em: Pixels,
}

#[derive(Default)]
struct Side {
    at: Pixels,
    /// The code column's width when it was last drawn.
    view: Pixels,
    grab: Rc<Cell<Option<(Pixels, Pixels)>>>,
}

/// One row's file in a diff whose long lines stay on one row.
pub(super) struct Shift {
    store: Sideways,
    key: String,
    /// The file's widest line.
    wide: Pixels,
    /// The file's last code row, which carries its scrollbar.
    last: bool,
}

impl Sideways {
    /// The place of the file that holds row `ix`, in `surface` (the diff it is drawn in).
    pub(super) fn shift(
        &self,
        surface: &str,
        path: &str,
        rows: &Arc<Vec<DiffRow>>,
        span: std::ops::Range<usize>,
        ix: usize,
        window: &gpui::Window,
    ) -> Shift {
        let mut s = self.0.borrow_mut();
        if s.em == px(0.) {
            let text = window.text_system();
            s.em = text.advance(text.resolve_font(&gpui::font(MONO)), px(theme::TEXT_SM), 'm').map_or(px(7.2), |size| size.width);
        }
        let em = s.em;
        if s.widest.len() > 512 {
            s.widest.clear();
        }
        let (letters, last) = *s.widest.entry((Arc::as_ptr(rows) as usize, span.start)).or_insert_with(|| {
            let code = |r: &&DiffRow| matches!(r.kind, RowKind::Add | RowKind::Del | RowKind::Context);
            let file = &rows[span.clone()];
            let widest = file.iter().filter(code).map(|r| shown_line(&r.text).chars().count()).max().unwrap_or(0);
            let last = file.iter().rposition(|r| code(&r)).map_or(usize::MAX, |k| span.start + k);
            (widest, last)
        });
        Shift { store: self.clone(), key: format!("{surface}\n{path}"), wide: em * letters as f32, last: ix == last }
    }

    /// How far the file under `key` is scrolled, and how far it can be, as it was last drawn.
    fn place(&self, key: &str, wide: Pixels) -> (Pixels, Pixels) {
        let s = self.0.borrow();
        let side = s.files.get(key);
        let max = side.map_or(px(0.), |f| if f.view > px(0.) { (wide - f.view).max(px(0.)) } else { px(0.) });
        (side.map_or(px(0.), |f| f.at).clamp(px(0.), max), max)
    }

    /// Any file scrolled sideways, for the self-test.
    pub fn moved(&self) -> bool {
        self.0.borrow().files.values().any(|f| f.at > px(0.))
    }

    /// Takes a wheel event over a file's code: a sideways turn moves that file while it can,
    /// an up-down one belongs to the list, and either keeps the gesture to its end.
    fn wheel(&self, key: &str, wide: Pixels, event: &gpui::ScrollEvent, line: Pixels) -> bool {
        let d = event.delta.pixel_delta(line);
        if d.x.abs() <= d.y.abs() {
            // The list around the files: its address, which no file's name can be.
            wheel_owner(Rc::as_ptr(&self.0) as usize, true, event.position);
            return false;
        }
        let (at, max) = self.place(key, wide);
        let can = (d.x > px(0.) && at > px(0.5)) || (d.x < px(0.) && at < max - px(0.5));
        let mut hasher = DefaultHasher::new();
        key.hash(&mut hasher);
        if !wheel_owner(hasher.finish() as usize | 1, can, event.position) {
            return false;
        }
        if let Some(side) = self.0.borrow_mut().files.get_mut(key) {
            side.at = (at - d.x).clamp(px(0.), max);
        }
        true
    }
}

/// A code cell that scrolls sideways with its file: the whole line, moved left by the file's place,
/// and on the file's last code row the shared scrollbar while a line is wider than the column.
fn shifted_code(shift: Shift, text: gpui::StyledText, color: Hsla) -> Div {
    let Shift { store, key, wide, last } = shift;
    let (at, max) = store.place(&key, wide);
    let view = Rc::new(Cell::new(gpui::Bounds::<Pixels>::default()));
    let (seen, measured) = (view.clone(), store.clone());
    let record = key.clone();
    let cell = div()
        .flex_1()
        .min_w_0()
        .h_full()
        .relative()
        .flex()
        .items_center()
        .overflow_hidden()
        .text_color(color)
        .child(div().flex_none().relative().left(-at).child(text))
        .child(
            gpui::canvas(
                move |bounds, _, _| {
                    seen.set(bounds);
                    measured.0.borrow_mut().files.entry(record).or_default().view = bounds.size.width;
                },
                |_, _, _, _| {},
            )
            .absolute()
            .top_0()
            .left_0()
            .size_full(),
        );
    if !last || max <= px(2.) {
        return cell;
    }
    let grab = store.0.borrow_mut().files.entry(key.clone()).or_default().grab.clone();
    cell.child(axis_scrollbar(
        true,
        move || Track { view: view.get(), max, at },
        move |to| {
            if let Some(side) = store.0.borrow_mut().files.get_mut(&key) {
                side.at = to;
            }
        },
        grab,
    ))
}

/// A marked line is selected for a comment. `wrap` lets a long
/// line take more rows, each as tall as a short line, so every character can be read.
pub(super) fn diff_row(
    ix: usize,
    rows: &[DiffRow],
    marked: bool,
    cursor: bool,
    wrap: bool,
    cx: Option<&mut Context<Shell>>,
    checkout: Option<CheckoutLine>,
    shift: Option<Shift>,
) -> AnyElement {
    let row = &rows[ix];
    // With wrap off, a long code line scrolls sideways with its file where the caller keeps the
    // file's place; elsewhere it ends in an ellipsis and shows in full on hover.
    let shift = shift.filter(|_| !wrap);
    let local = checkout.is_some();
    let staged = checkout.as_ref().is_some_and(|line| line.staged);
    let can_comment = cx.is_some() || checkout.as_ref().is_some_and(|line| line.can_comment);
    // Each line number's column: the old one, then the new one, then the sign's.
    const NUMBER_W: f32 = 46.;
    let line_no = |n: Option<u32>| {
        div()
            .w(px(NUMBER_W))
            .flex_none()
            .pr(px(theme::SPACE_8))
            .text_align(gpui::TextAlign::Right)
            .text_color(if staged { theme::cyan() } else if marked { theme::body() } else { theme::faint() })
            .child(n.map(|n| n.to_string()).unwrap_or_default())
    };
    // Full width, so a row's tint runs to the edge and not just to the end of its text.
    let base = div().w_full().flex().font_family(MONO).type_sm().overflow_hidden();
    let base =
        if wrap { base.min_h(px(ROW)).items_start().line_height(px(ROW)) } else { base.h(px(ROW)).items_center().whitespace_nowrap() }; // scale: a wrapped diff row keeps the row's height
    match row.kind {
        RowKind::File => div().into_any_element(),
        // With wrap off, a hunk or note wider than the pane ends in an ellipsis and shows in full on hover.
        RowKind::Hunk => hunk_row(base.id(("hunk", ix)), &row.text, wrap).into_any_element(),
        RowKind::Note => {
            // A missing final newline sits under the line it is about, with that line's sign.
            let sign = match ix.checked_sub(1).map(|p| rows[p].kind).filter(|_| row.text == NO_NEWLINE) {
                Some(RowKind::Del) => Some(("−", theme::danger())),
                Some(RowKind::Add) => Some(("+", theme::success())),
                _ => None,
            };
            base.id(("note", ix))
                .text_color(theme::muted())
                .when_some(row.detail.clone(), |d, detail| d.tipped(detail))
                .map(|d| match sign {
                    Some((sign, color)) => d
                        .child(div().w(px(2. * NUMBER_W)).flex_none())
                        .child(div().w(px(theme::SPACE_16)).flex_none().text_color(color).child(sign)),
                    None => d.px(px(theme::SPACE_12)),
                })
                // Git's own index, named apart from the files and hunks chosen here for the commit.
                .child(div().flex_1().min_w_0().font_family(theme::SANS).clipped_when(
                    !wrap,
                    match row.text.as_ref() {
                        "Staged" => "Staged in Git".to_string(),
                        "Working tree" => "Not staged in Git".to_string(),
                        text => shown_line(text).into_owned(),
                    },
                ))
                .into_any_element()
        }
        kind => {
            let (bg, sign, color) = match kind {
                RowKind::Add => (alpha(theme::success(), if staged { 0.19 } else { 0.09 }), "+", theme::text()),
                RowKind::Del => (alpha(theme::danger(), if staged { 0.20 } else { 0.10 }), "−", theme::text()),
                _ => (gpui::transparent_black(), "", theme::body()),
            };
            let (code, shown, hidden) = code_text(&row.text);
            crate::controls::probe(base.id(("line", ix)), || format!("diff line {ix}"))
                .group("line")
                .relative()
                .when_some(shift.as_ref().map(|f| (f.store.clone(), f.key.clone(), f.wide)), |d, (store, key, wide)| {
                    d.on_scroll(move |event, window, cx| {
                        if store.wheel(&key, wide, event, window.line_height()) {
                            cx.stop_propagation();
                            window.refresh();
                        }
                    })
                })
                .bg(if marked { alpha(theme::attention(), 0.12) } else { bg })
                .when(local && matches!(kind, RowKind::Add | RowKind::Del), |d| {
                    let tint = if kind == RowKind::Add { theme::success() } else { theme::danger() };
                    let stripe = if staged { theme::cyan() } else { alpha(tint, 0.65) };
                    d.child(div().absolute().left_0().top_0().bottom_0().w(px(3.)).bg(stripe))
                })
                .when_some(cx, |d, cx| {
                    d.cursor_pointer()
                        // A press starts a comment on this line. Dragging to another
                        // line, or a shift-click on one, makes it a comment on all of them.
                        .on_mouse_down(
                            gpui::MouseButton::Left,
                            cx.listener(move |this, event: &gpui::MouseDownEvent, window, cx| {
                                match this.composing.filter(|_| event.modifiers.shift) {
                                    Some(last) => {
                                        let from = this.compose_from.unwrap_or(last);
                                        // The end that is farther from the click stays.
                                        let anchor = if ix >= last { from } else { last };
                                        this.comment_span(anchor, ix, window, cx)
                                    }
                                    None => this.selecting = Some((ix, ix)),
                                }
                                cx.notify();
                            }),
                        )
                        .on_mouse_move(cx.listener(move |this, event: &gpui::MouseMoveEvent, _, cx| {
                            let Some((anchor, to)) = this.selecting else { return };
                            if event.pressed_button != Some(gpui::MouseButton::Left) {
                                this.selecting = None;
                                cx.notify();
                            } else if to != ix {
                                this.selecting = Some((anchor, ix));
                                cx.notify();
                            }
                        }))
                        .on_mouse_up(
                            gpui::MouseButton::Left,
                            cx.listener(move |this, _, window, cx| {
                                if let Some((anchor, _)) = this.selecting {
                                    this.comment_span(anchor, ix, window, cx);
                                }
                            }),
                        )
                })
                .when(marked, |d| d.child(div().absolute().left(px(if staged { 3. } else { 0. })).top_0().bottom_0().w(px(2.)).bg(theme::attention())))
                .when(can_comment, |d| {
                    d.cursor_pointer()
                        // The keyboard's line: Return comments on it.
                        .when(cursor && !marked, |d| {
                            d.child(
                                div().absolute().left_0().top_0().bottom_0().right_0().border_1().border_color(alpha(theme::cyan(), 0.7)),
                            )
                        })
                        // Shown while the pointer is on the line: a click comments on it. It
                        // takes the sign's column, so it never covers a line number.
                        .child(
                            div()
                                .absolute()
                                .left(px(2. * NUMBER_W))
                                .top(px(3.))
                                .size(px(16.))
                                .flex()
                                .items_center()
                                .justify_center()
                                .rounded(px(theme::RADIUS_4))
                                .bg(theme::amber())
                                .when(!cursor, |d| d.invisible().group_hover("line", |s| s.visible()))
                                .child(icon(Glyph::Add, theme::ICON_SM, theme::on_accent())),
                        )
                })
                .child(line_no(row.old))
                .child(line_no(row.new))
                .child(
                    div()
                        .w(px(16.))
                        .flex_none()
                        .text_color(if kind == RowKind::Add { theme::success() } else { theme::danger() })
                        .child(sign),
                )
                .when(hidden, |d| d.tipped(HIDDEN_LINE))
                .child(match shift {
                    Some(shift) => shifted_code(shift, code, color),
                    None => div().flex_1().min_w_0().text_color(color).clipped_styled_when(!wrap, code, shown),
                })
                .into_any_element()
        }
    }
}

/// What the diff list draws: a line of the diff, a comment under its line,
/// the field a comment is typed in, or the space between two files.
#[derive(Clone, Copy)]
enum Item {
    Row(usize),
    Note(usize),
    Field,
    Gap,
}

/// The diff as the list lays it out, kept between frames: the window draws many times a
/// second, and a diff can span thousands of rows. It holds the rows and the comments it was made
/// from. A change to the comments replaces their shared list, so a new pointer means new
/// comments, and holding the old list keeps its address from being reused.
pub struct DiffLayout {
    rows: Arc<Vec<DiffRow>>,
    comments: Option<Arc<Vec<Comment>>>,
    /// The folded files and the open comment field it was laid out with.
    key: u64,
    items: Arc<Vec<Item>>,
    headers: Arc<Vec<usize>>,
    /// The lines that can be commented on, in the order shown.
    pub(crate) lines: Vec<usize>,
}

impl DiffLayout {
    fn new(
        rows: &Arc<Vec<DiffRow>>,
        comments: Option<Arc<Vec<Comment>>>,
        key: u64,
        composing: Option<usize>,
        files: &[FileSpan],
        folded: impl Fn(&FileSpan) -> bool,
    ) -> Self {
        // A comment follows its line. A folded file shows only its header.
        let mut notes: Vec<(usize, usize)> =
            comments.as_deref().map_or(&[][..], Vec::as_slice).iter().enumerate().filter_map(|(i, c)| c.row.map(|r| (r, i))).collect();
        notes.sort();
        let mut next = 0;
        let mut lines = Vec::new();
        let mut headers = Vec::with_capacity(files.len());
        let mut file = 0;
        let mut items = Vec::with_capacity(rows.len() + notes.len() + files.len() + 1);
        let mut ix = 0;
        while ix < rows.len() {
            if files.get(file).is_some_and(|f| f.row == ix) {
                if file > 0 {
                    items.push(Item::Gap);
                }
                headers.push(items.len());
                items.push(Item::Row(ix));
                let span = &files[file];
                file += 1;
                if folded(span) {
                    ix = span.end;
                    while next < notes.len() && notes[next].0 < ix {
                        next += 1;
                    }
                    continue;
                }
                ix += 1;
                continue;
            }
            items.push(Item::Row(ix));
            if !matches!(rows[ix].kind, RowKind::File | RowKind::Hunk | RowKind::Note) {
                lines.push(ix);
            }
            while next < notes.len() && notes[next].0 == ix {
                items.push(Item::Note(notes[next].1));
                next += 1;
            }
            if composing == Some(ix) {
                items.push(Item::Field);
            }
            ix += 1;
        }
        DiffLayout { rows: rows.clone(), comments, key, items: Arc::new(items), headers: Arc::new(headers), lines }
    }

    fn fits(&self, rows: &Arc<Vec<DiffRow>>, comments: Option<&Arc<Vec<Comment>>>, key: u64) -> bool {
        let same = match (&self.comments, comments) {
            (Some(a), Some(b)) => Arc::ptr_eq(a, b),
            (a, b) => a.is_none() && b.is_none(),
        };
        self.key == key && same && Arc::ptr_eq(&self.rows, rows)
    }
}

/// Where a comment and the comment field start: under the code, past the two
/// columns of line numbers.
const UNDER_CODE: f32 = 108.0;

/// The band a comment or the comment field sits in, under the code: the same indent and width
/// on every diff surface.
pub(super) fn comment_band(inner: impl IntoElement) -> Div {
    div().w_full().pl(px(UNDER_CODE)).pr(px(theme::SPACE_20)).py(px(theme::SPACE_8)).bg(theme::white(0.025)).child(inner) // wash: the band under the code that holds a comment
}

/// One comment's card, its border in the color of its state. The header goes first.
pub(super) fn comment_card(border: Hsla) -> Div {
    div()
        .max_w(px(760.))
        .p(px(theme::SPACE_12))
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_8))
        .rounded(px(theme::RADIUS_8))
        .bg(theme::raised())
        .border_1()
        .border_color(border)
        .font_family(theme::SANS)
}

/// A comment card's header: its glyph, what it is, and its actions at the right.
pub(super) fn comment_header(glyph: Glyph, tint: Hsla, parts: Vec<AnyElement>, actions: Div) -> Div {
    div().flex().items_center().gap(px(theme::SPACE_8)).flex_wrap().child(icon(glyph, theme::ICON_SM, tint)).children(parts).child(div().flex_1()).child(actions)
}

/// The quiet facts in a comment's header: the lines it is about, where it is.
pub(super) fn comment_fact(text: impl Into<SharedString>) -> Div {
    div().min_w_0().type_xs().font_features(theme::tnum()).text_color(theme::muted()).clipped(text)
}

/// The row of small buttons a comment card offers. It reaches past the header's line by as much
/// as a small button is taller than the text, so the card keeps its height.
pub(super) fn comment_actions() -> Div {
    div().flex().flex_none().items_center().gap(px(theme::SPACE_6)).my(px(-theme::SPACE_4)).font_family(theme::SANS)
}

/// One of a comment card's actions: the shared small button.
pub(super) fn comment_link(id: impl Into<gpui::ElementId>, label: &'static str) -> Stateful<Div> {
    ButtonSize::SMALL.button(id, label, false)
}

/// A comment's own words.
pub(super) fn comment_text(text: impl Into<SharedString>, closed: bool) -> Div {
    div().type_md().line_height(px(theme::LINE_LG)).text_color(if closed { theme::muted() } else { theme::text() }).clipped_when(closed, text) // looser: a comment's text reads as a paragraph
}

/// The field a comment is typed in, in its band: what is above the field, the field, then the lines
/// it is about, the key that makes a new line, and the buttons.
pub(super) fn comment_field(above: Option<Div>, input: AnyElement, lines: Option<String>, buttons: Vec<AnyElement>) -> Div {
    comment_band(
        div().max_w(px(760.)).flex().flex_col().gap(px(theme::SPACE_8)).font_family(theme::SANS).children(above).child(input).child(
            div()
                .flex()
                .flex_wrap()
                .items_center()
                .gap(px(theme::SPACE_8))
                .when_some(lines, |d, lines| {
                    d.child(div().flex_none().type_sm().font_features(theme::tnum()).text_color(theme::body()).child(lines))
                })
                .child(
                    div()
                        .flex()
                        .flex_none()
                        .items_center()
                        .gap(px(theme::SPACE_6))
                        .type_xs()
                        .text_color(theme::muted())
                        .child(keycap("⇧", theme::muted()))
                        .child(keycap("↵", theme::muted()))
                        .child("new line"),
                )
                .child(div().flex_1())
                .children(buttons),
        ),
    )
}

/// Cancel in a comment field, with the key that does the same.
pub(super) fn comment_cancel(id: impl Into<gpui::ElementId>) -> Stateful<Div> {
    button(id, "Cancel", false).gap(px(theme::SPACE_6)).child(keycap("esc", theme::muted()))
}

/// The field's main button, with the key that presses it; idle while the field is empty.
pub(super) fn comment_submit(id: &'static str, label: &'static str, empty: bool, why: &'static str) -> Stateful<Div> {
    if empty { idle_button(id, label, why) } else { button(id, label, true).gap(px(theme::SPACE_6)).child(keycap("↵", theme::on_accent())) }
}

/// A comment under its line, with what was said about it since: the agent's answer, the
/// person's replies. One that was not sent can be changed or removed; a sent one can be
/// replied to and closed.
fn note_row(shell: &Shell, ix: usize, c: &Comment, cx: &mut Context<Shell>) -> AnyElement {
    let state = c.state();
    // The fork's agent has the review and is at work on it.
    let working =
        matches!(&shell.landing, Some(Landing::Fork { project, name }) if shell.fork_thread(project, name).is_some_and(|t| t.busy()));
    let fixed_in =
        c.replies.iter().rev().find(|r| !r.mine && r.kind == ReplyKind::Fixed).map(|r| r.commit.as_str()).filter(|c| !c.is_empty());
    // A comment on a landed commit became a task in the queue. Its thread says where that task is.
    let filed = c.sent.as_deref().zip(shell.landing.as_ref()).and_then(|(sent, landing)| {
        let project = landing.project().to_string();
        shell.filed_task(&project, sent).map(|state| (project, sent.to_string(), state))
    });
    let (word, tint) = match state {
        ThreadState::Waiting if filed.is_some() => match filed.as_ref().map(|f| f.2) {
            Some(TaskState::InProgress) => ("An agent is working on its task".to_string(), theme::working()),
            Some(TaskState::Blocked) => ("Its task is blocked".to_string(), theme::attention()),
            Some(TaskState::Done) => ("Its task is done".to_string(), theme::success()),
            _ => ("Filed as a task, waiting in the queue".to_string(), theme::muted()),
        },
        ThreadState::Draft => ("Not sent yet".to_string(), theme::attention()),
        ThreadState::Waiting if working => ("The agent is working on it".to_string(), theme::working()),
        ThreadState::Waiting => ("Sent, not answered yet".to_string(), theme::muted()),
        ThreadState::Fixed => (
            fixed_in.map(|sha| format!("Fixed in {}", sha.chars().take(7).collect::<String>())).unwrap_or_else(|| "Fixed".to_string()),
            theme::success(),
        ),
        ThreadState::Disagrees => ("The agent disagrees".to_string(), theme::warning()),
        ThreadState::Asks if c.noted && c.replies.is_empty() => ("A note from the agent".to_string(), theme::cyan()),
        ThreadState::Asks => ("Needs your answer".to_string(), theme::cyan()),
        ThreadState::Replying => ("Reply not sent yet".to_string(), theme::attention()),
        ThreadState::Answered => ("The agent answered".to_string(), theme::cyan()),
        ThreadState::Suggested if c.outdated => ("Found before the file changed".to_string(), theme::muted()),
        ThreadState::Suggested => ("Found by the agent’s review".to_string(), theme::cyan()),
        ThreadState::Resolved => ("Resolved".to_string(), theme::muted()),
    };
    let link = |id: (&'static str, usize), label: &'static str| comment_link(id, label);
    let replying = shell.replying == Some(ix);
    let empty = shell.comment_input.read(cx).content.trim().is_empty();
    let actions = comment_actions();
    let actions = match state {
        ThreadState::Draft => actions
            .child(
                link(("note-edit", ix), "Edit")
                    .on_click(cx.listener(move |this, _, window, cx| this.edit_comment(ix, window, cx))),
            )
            .child(
                link(("note-remove", ix), "Remove")
                    .on_click(cx.listener(move |this, _, _, cx| this.remove_comment(ix, cx))),
            ),
        ThreadState::Suggested => actions
            .child(
                link(("note-take", ix), "Keep as my comment")
                    .tipped("Makes it your comment. It goes with your next message.")
                    .on_click(cx.listener(move |this, _, _, cx| this.take_suggestion(ix, cx))),
            )
            .child(
                link(("note-dismiss", ix), "Dismiss")
                    .on_click(cx.listener(move |this, _, _, cx| this.remove_comment(ix, cx))),
            ),
        ThreadState::Resolved => actions.child(
            link(("note-reopen", ix), "Reopen").on_click(cx.listener(move |this, _, _, cx| this.resolve_comment(ix, cx))),
        ),
        _ => actions
            .child(
                link(("note-reply", ix), "Reply")
                    .on_click(cx.listener(move |this, _, window, cx| this.reply_to(ix, window, cx))),
            )
            .child(
                link(("note-resolve", ix), "Resolve")
                    .on_click(cx.listener(move |this, _, _, cx| this.resolve_comment(ix, cx))),
            ),
    };
    let actions = match filed {
        Some((project, id, _)) if !matches!(state, ThreadState::Draft | ThreadState::Suggested) => comment_actions()
            .child(
                link(("note-task", ix), "Open the task")
                    .on_click(cx.listener(move |this, _, _, cx| this.open_task(&project, &id, cx))),
            )
            .child(actions),
        _ => actions,
    };
    let closed = state == ThreadState::Resolved;
    let glyph = if c.suggested {
        Glyph::Ai
    } else if c.noted {
        Glyph::Agent
    } else {
        Glyph::Comment
    };
    let mut parts = Vec::new();
    if c.id > 0 {
        parts.push(div().flex_none().font_family(MONO).type_sm().text_color(theme::muted()).child(format!("#{}", c.id)).into_any_element());
    }
    parts.push(
        status(word, tint)
            .id(("review-comment-state", ix))
            .when_some(fixed_in.filter(|sha| state == ThreadState::Fixed && sha.len() > 7), |d, sha| d.tipped(sha.to_string()))
            .into_any_element(),
    );
    if !c.above.is_empty() {
        parts.push(comment_fact(format!("Lines {}–{}", c.first, c.line)).into_any_element());
    }
    comment_band(
            comment_card(alpha(tint, if closed { 0.18 } else { 0.4 }))
                .child(comment_header(glyph, tint, parts, actions))
                .child(comment_text(c.text.clone(), closed))
                // What was said since, oldest first. A closed thread shows only its first line.
                .when(!closed, |d| {
                    d.children(c.replies.iter().enumerate().map(|(ri, r)| {
                        let (who, color) = match (r.mine, r.kind) {
                            (true, _) => ("You", theme::text()),
                            (false, ReplyKind::Fixed) => ("Agent · fixed", theme::success()),
                            (false, ReplyKind::Disagrees) => ("Agent · disagrees", theme::warning()),
                            (false, ReplyKind::Asks) => ("Agent · asks", theme::cyan()),
                            (false, ReplyKind::Said) => ("Agent", theme::muted()),
                        };
                        let last_mine = r.mine && !r.sent && ri + 1 == c.replies.len();
                        div()
                            .pl(px(theme::SPACE_12))
                            .flex()
                            .flex_col()
                            .gap(px(theme::SPACE_2))
                            .border_l_2()
                            .border_color(alpha(color, 0.6))
                            .child(
                                div()
                                    .flex()
                                    .items_center()
                                    .gap(px(theme::SPACE_8))
                                    .type_xs()
                                    .text_color(color)
                                    .child(div().font_weight(FontWeight::MEDIUM).child(who))
                                    .when(!r.commit.is_empty(), |d| {
                                        d.child(
                                            div()
                                                .font_family(MONO)
                                                .text_color(theme::muted())
                                                .clipped_as(r.commit.chars().take(7).collect::<String>(), r.commit.clone()),
                                        )
                                    })
                                    .when(r.mine && !r.sent, |d| {
                                        d.child(div().text_color(theme::muted()).child("not sent yet"))
                                    })
                                    .when(last_mine, |d| {
                                        d.child(
                                            link(("reply-remove", ix), "Remove")
                                                .on_click(cx.listener(move |this, _, _, cx| this.remove_reply(ix, cx))),
                                        )
                                        // Sends everything that waits, this reply with it.
                                        .when(!working, |d| {
                                            d.child(
                                                link(("reply-send", ix), "Send now")
                                                    .tipped("Sends this reply and everything else not sent yet.")
                                                    .on_click(cx.listener(|this, _, _, cx| this.send_review(cx))),
                                            )
                                        })
                                    }),
                            )
                            .child(div().type_md().line_height(px(theme::LINE_LG)).text_color(theme::body()).child(r.text.clone())) // looser: a reply's text reads as a paragraph
                    }))
                })
                .when(replying, |d| {
                    d.child(crate::voice::inside(shell.comment_input.clone(), crate::voice::tools(shell, 8, cx))).child(
                        div()
                            .flex()
                            .items_center()
                            .gap(px(theme::SPACE_8))
                            .child(div().flex_1().type_sm().text_color(theme::muted()).child("Goes with your next message."))
                            .child(comment_cancel(("reply-cancel", ix)).on_click(cx.listener(|this, _, _, cx| this.cancel_comment(cx))))
                            .child(if empty {
                                idle_button(("reply-add", ix), "Add reply", "Type a reply first.")
                            } else {
                                button(("reply-add", ix), "Add reply", true)
                                    .gap(px(theme::SPACE_6))
                                    .child(keycap("↵", theme::on_accent()))
                                    .on_click(cx.listener(|this, _, _, cx| this.add_reply(cx)))
                            }),
                    )
                }),
        )
        .into_any_element()
}

/// The field a comment is typed in, under the line it is about.
fn field_row(shell: &Shell, cx: &mut Context<Shell>) -> AnyElement {
    let empty = shell.comment_input.read(cx).content.trim().is_empty();
    // The numbers of the lines a comment on several is about.
    let span = shell.open_rows().and_then(|rows| {
        let (from, last) = (shell.compose_from?, shell.composing?);
        let number = |ix: usize| rows.get(ix).and_then(|r| r.new.or(r.old));
        Some((number(from)?, number(last)?))
    });
    let mut buttons: Vec<AnyElement> = Vec::new();
    buttons.push(comment_cancel("comment-cancel").on_click(cx.listener(|this, _, _, cx| this.cancel_comment(cx))).into_any_element());
    // On a fork: a question to its agent about these lines, which changes nothing.
    if matches!(shell.landing, Some(Landing::Fork { .. })) {
        buttons.push(if empty {
            idle_button("comment-ask", "Ask", "Type a question first.").into_any_element()
        } else {
            button("comment-ask", "Ask", false)
                .tipped("Asks the fork’s agent about these lines now. It changes nothing, and its answer appears here.")
                .on_click(cx.listener(|this, _, _, cx| this.ask_comment(cx)))
                .into_any_element()
        });
    }
    buttons.push(
        comment_submit("comment-add", "Add comment", empty, "Type a comment first.")
            .when(!empty, |d| d.on_click(cx.listener(|this, _, _, cx| this.add_comment(cx))))
            .into_any_element(),
    );
    let lines = span.map(|(first, last)| format!("Lines {first}–{last}"));
    let field = crate::voice::inside(shell.comment_input.clone(), crate::voice::tools(shell, 8, cx));
    comment_field(None, field.into_any_element(), lines, buttons).into_any_element()
}

// GPUI otherwise counts unmeasured rows as zero pixels. Include each file's
// heading and separator in the estimate without laying out offscreen code.
fn row_height(count: usize, files: usize) -> gpui::Pixels {
    let gaps = files.saturating_sub(1);
    let extra = files as f32 * (FILE_ROW - ROW) + gaps as f32 * (FILE_GAP - ROW);
    px(ROW + extra / count.max(1) as f32)
}

pub(super) fn reset_diff(state: &gpui::ListState, count: usize, files: usize) {
    state.reset_with_uniform_height(count, row_height(count, files));
}

// Absolute list offsets lose a row's worth of precision in very large diffs.
// Capture only the visible placeholders, in the same coordinates as the code.
#[derive(Clone, Default)]
pub(super) struct FilePositions(std::rc::Rc<std::cell::RefCell<std::collections::BTreeMap<usize, gpui::Pixels>>>);

impl FilePositions {
    pub(super) fn placeholder(&self, row: usize) -> AnyElement {
        let positions = self.clone();
        gpui::canvas(
            move |bounds, _, _| {
                positions.0.borrow_mut().insert(row, bounds.top());
            },
            |_, _, _, _| {},
        )
        .h(px(FILE_ROW))
        .w_full()
        .into_any_element()
    }

    fn top(&self, headers: &[usize], i: usize, first: usize, top: gpui::Pixels) -> Option<gpui::Pixels> {
        let positions = self.0.borrow();
        if i == first {
            let next = headers.get(i + 1).and_then(|row| positions.get(row));
            Some(next.map_or(top, |y| top.min(*y - px(FILE_ROW))))
        } else {
            positions.get(&headers[i]).copied()
        }
    }
}

// Reserve the header rows in the list and draw their controls once, after
// GPUI measures the visible items and clamps the scroll offset.
pub(super) fn pinned_files(
    positions: FilePositions,
    header_state: gpui::ListState,
    headers: Arc<Vec<usize>>,
    render: impl Fn(&Shell, usize, &mut Context<Shell>) -> AnyElement + 'static,
    cx: &mut Context<Shell>,
) -> AnyElement {
    let previous_width = header_state.viewport_bounds().size.width;
    gpui::canvas(
        cx.processor(move |this: &mut Shell, bounds: gpui::Bounds<gpui::Pixels>, window, cx| {
            let top = header_state.logical_scroll_top().item_ix;
            let first = headers.partition_point(|ix| *ix <= top).saturating_sub(1);
            let mut visible = Vec::new();
            for i in first..headers.len() {
                let Some(y) = positions.top(&headers, i, first, bounds.top()) else { break };
                if y >= bounds.bottom() {
                    break;
                }
                if y + px(FILE_ROW) <= bounds.top() {
                    continue;
                }
                let mut header = render(this, i, cx);
                header.prepaint_as_root(
                    gpui::point(bounds.left(), y),
                    gpui::size(bounds.size.width.into(), px(FILE_ROW).into()),
                    window,
                    cx,
                );
                visible.push(header);
            }
            // First layout and width changes clear all height hints in GPUI.
            // Restore them after reading the visible header bounds.
            if header_state.viewport_bounds().size.width != previous_width {
                let height = row_height(header_state.item_count(), headers.len());
                header_state.clone().with_uniform_item_height(height);
            }
            visible
        }),
        |_, headers, window, cx| {
            for mut header in headers {
                header.paint(window, cx);
            }
        },
    ).absolute().inset_0().into_any_element()
}

/// A diff as a list that draws only what is on screen. A line of code opens
/// a comment field under it when clicked.
fn diff_list(shell: &Shell, rows: Arc<Vec<DiffRow>>, project: &str, dir: String, editor: Option<String>, cx: &mut Context<Shell>) -> Div {
    if rows.is_empty() {
        return blank("No text changed", "");
    }
    let comments = shell.open_comments_shared();
    let files = shell.open_files();
    // The list keeps each row's measured height, so it has to be told when
    // its rows change. A different diff starts at the top. A comment added
    // to the same diff, or a file folded in it, keeps the place it was scrolled to.
    let mut hasher = DefaultHasher::new();
    shell.landing.hash(&mut hasher);
    (Arc::as_ptr(&rows) as usize).hash(&mut hasher);
    let shape = hasher.finish();
    let mut hasher = DefaultHasher::new();
    for file in files.iter() {
        shell.is_folded(file).hash(&mut hasher);
    }
    (shape, shell.composing).hash(&mut hasher);
    let layout = hasher.finish();
    let (items, headers) = {
        let mut kept = shell.diff_layout.borrow_mut();
        if !kept.as_ref().is_some_and(|k| k.fits(&rows, comments.as_ref(), layout)) {
            let laid = DiffLayout::new(&rows, comments.clone(), layout, shell.composing, &files, |f| shell.is_folded(f));
            *kept = Some(laid);
        }
        let laid = kept.as_ref().expect("laid out above");
        (laid.items.clone(), laid.headers.clone())
    };
    let comments = comments.unwrap_or_default();
    let mut hasher = DefaultHasher::new();
    // Wrapping changes the height of every long line.
    (layout, items.len(), shell.replying, shell.wrap_diff).hash(&mut hasher);
    // A thread that grew, or closed, is measured again.
    for c in comments.iter() {
        (c.replies.len(), c.resolved, c.sent.is_some()).hash(&mut hasher);
    }
    let folds = hasher.finish();
    let item_at = |row: usize| {
        let n = files.partition_point(|f| f.row <= row);
        let start = if n == 0 { 0 } else { headers[n - 1] };
        let end = headers.get(n).copied().unwrap_or(items.len());
        (start..end).find(|&i| matches!(items[i], Item::Row(r) if r == row))
    };
    let state = shell.diff_rows.clone();
    let folds_changed = shell.diff_folds.replace(folds) != folds;
    if shell.diff_shape.replace(shape) != shape {
        shell.line_at.set(None);
        shell.line_from.set(None);
        reset_diff(&state, items.len(), headers.len());
        shell.diff_anchor.set(None);
        shell.thread_at.set(0);
    } else if folds_changed {
        // Keep the same row at the top when it is still there.
        let top = state.logical_scroll_top();
        let was = shell.diff_top.get();
        reset_diff(&state, items.len(), headers.len());
        let at = was.and_then(item_at);
        state.scroll_to(match at {
            Some(item_ix) => ListOffset { item_ix, offset_in_item: top.offset_in_item },
            None => {
                // Folding a pinned file removes the code at the scroll anchor.
                let file = files.partition_point(|f| f.row <= was.unwrap_or_default()).saturating_sub(1);
                ListOffset { item_ix: headers.get(file).copied().unwrap_or(0), offset_in_item: px(0.) }
            }
        });
    }
    if let Some(row) = shell.diff_jump.take()
        && let Some(item_ix) = item_at(row)
    {
        // A thread jumps to a line under the header, a file to the header itself.
        let offset = if rows[row].kind == RowKind::File { 0. } else { -FILE_ROW };
        state.scroll_to(ListOffset { item_ix, offset_in_item: px(offset) });
        shell.diff_anchor.set(Some(row));
    }
    if let Some(row) = shell.line_reveal.take()
        && let Some(item_ix) = item_at(row)
    {
        // Room above it for the file's pinned header.
        state.scroll_to_reveal_item(item_ix.saturating_sub(2));
        state.scroll_to_reveal_item((item_ix + 1).min(items.len() - 1));
    }
    let top = state.logical_scroll_top().item_ix.min(items.len() - 1);
    let row = |item: &Item| if let Item::Row(r) = item { Some(*r) } else { None };
    let first = if matches!(items[top], Item::Gap) { items[top..].iter().find_map(row) } else { items[..=top].iter().rev().find_map(row) };
    shell.diff_top.set(first);
    // The last few files can share a viewport. Keep the requested file as
    // the cursor while the list is clamped at its end.
    let wheel = shell.diff_anchor.clone();
    state.set_scroll_handler(move |_, _, _| wheel.set(None));
    let drag = shell.diff_anchor.clone();
    let project = project.to_string();
    let header_rows = rows.clone();
    let spans = files.clone();
    let positions = FilePositions::default();
    let titles = pinned_files(
        positions.clone(),
        state.clone(),
        headers,
        move |this, i, cx| {
            let file = &files[i];
            file_row(file.row, &header_rows, &project, editor.as_deref(), this.is_folded(file), this.is_viewed(file), file.hidden > 0, cx)
        },
        cx,
    );
    let focused = div()
        .id("diff")
        // One Tab stop for the whole diff: the arrows move a line, Return comments on it.
        .track_focus(&shell.diff_focus)
        .tab_index(0)
        .key_context("Diff")
        // A menu opened over the diff takes the arrows while it is open.
        .on_action(cx.listener(|this, _: &crate::LineUp, window, cx| {
            if this.run_menu.is_some() { this.arrow(-1, window, cx) } else { this.step_line(-1, false, cx) }
        }))
        .on_action(cx.listener(|this, _: &crate::LineDown, window, cx| {
            if this.run_menu.is_some() { this.arrow(1, window, cx) } else { this.step_line(1, false, cx) }
        }))
        // Shift with an arrow keeps where the selection began and moves its other end.
        .on_action(cx.listener(|this, _: &crate::LineUpMore, _, cx| this.step_line(-1, true, cx)))
        .on_action(cx.listener(|this, _: &crate::LineDownMore, _, cx| this.step_line(1, true, cx)))
        .on_action(cx.listener(|this, _: &crate::LineCopy, _, cx| this.copy_lines(cx)))
        .on_action(cx.listener(|this, _: &crate::LineComment, window, cx| this.comment_line(window, cx)))
        .flex_1()
        .min_h_0()
        .relative()
        .overflow_hidden()
        .child(
            list(
                state.clone(),
                cx.processor(move |this: &mut Shell, ix: usize, window, cx| match items.get(ix) {
                    Some(Item::Row(row)) if rows[*row].kind == RowKind::File => positions.placeholder(ix),
                    Some(Item::Row(row)) => {
                        let cursor = this.diff_focus.is_focused(window) && this.line_cursor() == Some(*row);
                        let marked = this.marked_rows().is_some_and(|(first, last)| first <= *row && *row <= last);
                        let shift = file_of(&spans, *row).map(|f| this.diff_sideways.shift("diff", &f.path, &rows, f.row..f.end, *row, window));
                        let line = diff_row(*row, &rows, marked, cursor, this.wrap_diff, Some(cx), None, shift);
                        let blobs = this.open_diff().and_then(|diff| diff.blobs.get(row)).cloned();
                        with_pictures(this, line, &dir, &spans, &rows, *row, blobs, cx)
                    }
                    Some(Item::Note(c)) => note_row(this, *c, &comments[*c], cx),
                    Some(Item::Field) => field_row(this, cx),
                    Some(Item::Gap) => div().h(px(FILE_GAP)).into_any_element(),
                    None => div().into_any_element(),
                }),
            )
            .size_full(),
        )
        .child(titles)
        .reveals_list(&state)
        .child(shell.scroll("diff").list_bar(&state, move || drag.set(None)));
    div().flex_1().min_h_0().flex().flex_col().child(focused)
}

fn with_pictures(
    shell: &mut Shell,
    line: AnyElement,
    dir: &str,
    files: &[FileSpan],
    rows: &[DiffRow],
    row: usize,
    blobs: Option<[String; 2]>,
    cx: &mut Context<Shell>,
) -> AnyElement {
    if let Some(ids) = blobs
        && let Some(file) = file_of(files, row)
        && let Some(tiles) = shell.commit_pictures(row, dir, [rows[file.row].detail.as_deref().unwrap_or(&file.path), &file.path], ids, cx)
    {
        div().w_full().flex().flex_col().child(line).child(tiles).into_any_element()
    } else {
        line
    }
}

/// The file that holds row `row` of a diff.
fn file_of(files: &[FileSpan], row: usize) -> Option<&FileSpan> {
    files.get(files.partition_point(|f| f.row <= row).checked_sub(1)?)
}

/// Where a file's header is in the diff as it is now.
fn header_row(files: &[FileSpan], path: &str) -> Option<usize> {
    files.iter().find(|f| f.path == path).map(|f| f.row)
}

/// The files whose path has the typed text in it, whatever its case, in the diff's order.
fn files_matching(files: &[FileSpan], filter: &str) -> Vec<usize> {
    let filter = filter.trim().to_lowercase();
    if filter.is_empty() {
        return (0..files.len()).collect();
    }
    files.iter().enumerate().filter(|(_, f)| f.path.to_lowercase().contains(&filter)).map(|(i, _)| i).collect()
}

/// Every file of the open diff, to jump to one: its viewed mark, its path and its size. A filter
/// narrows a long list, and only the rows in view are drawn.
fn file_menu(shell: &Shell, files: &Arc<Vec<FileSpan>>, cx: &mut Context<Shell>) -> gpui::Stateful<Div> {
    let rows = shell.open_rows().unwrap_or_default();
    let shown = files_matching(files, &shell.file_filter.read(cx).content);
    // The file at the top of the diff now, highlighted as the sidebar highlights the open file.
    let current = current_file(shell, files);
    let files = files.clone();
    let count = shown.len();
    crate::pieces::menu_card("menu-files", theme::MENU_WIDE, cx)
        .top(relative(1.))
        .left_0()
        .below_gap(theme::SPACE_6)
        .max_h(px(400.))
        .gap(px(theme::SPACE_4))
        .child(search_field("files-filter-clear", &shell.file_filter, cx))
        .when(count == 0, |d| {
            let none = div().h(px(30.)).px(px(theme::SPACE_8)).flex().items_center().type_base().text_color(theme::muted());
            d.child(none.child("No file matches"))
        })
        .when(count > 0, |d| {
            d.child(
                uniform_list(
                    "diff-files-list",
                    count,
                    cx.processor(move |shell: &mut Shell, range: std::ops::Range<usize>, _, cx| {
                        range
                            .map(|n| {
                                let i = shown[n];
                                let file = &files[i];
                                let (added, removed) = rows.get(file.row).map_or((0, 0), |r| r.counts);
                                // Viewed or not, as the column of a checklist.
                                let mark = done_mark(shell.is_viewed(file)).into_any_element();
                                let path = file.path.clone();
                                menu_row(("diff-file", i), Some(mark), path_line(&file.path), None, false)
                                    .w_full()
                                    .when(i == current, |d| d.bg(theme::wash_selected()))
                                    .when(file.hidden > 0, |d| d.child(hidden_mark(("diff-file-hidden", i))))
                                    .child(counts(added, removed))
                                    .on_click(cx.listener(move |this, _, _, cx| {
                                        this.run_menu = None;
                                        // The diff may have been read again since the list was drawn.
                                        if let Some(row) = header_row(&this.open_files(), &path) {
                                            show_row(this, row);
                                        }
                                        cx.notify();
                                    }))
                            })
                            .collect::<Vec<_>>()
                    }),
                )
                .flex_none()
                // Half a row past the tenth shows that the list goes on.
                .h(px(30. * if count > 10 { 10.5 } else { count as f32 })),
            )
        })
}

pub(crate) const REVIEW_PROMPT: &str = "Leave a comment for the agent";

/// What the Review menu asks before Discard drops `comments` unsent comments and replies, and the
/// note when there is one.
pub(crate) fn discard_question(comments: usize, note: bool) -> String {
    match (comments, note) {
        (0, _) => "Delete the unsent note?".into(),
        (1, false) => "Delete 1 unsent comment?".into(),
        (1, true) => "Delete 1 unsent comment and the note?".into(),
        (n, false) => format!("Delete {n} unsent comments?"),
        (n, true) => format!("Delete {n} unsent comments and the note?"),
    }
}

/// What a review about to be sent holds, for the Review menu's row beside its buttons: each kind
/// of comment as (count, one, many), then the typed note.
pub(crate) fn review_summary(kinds: &[(usize, &str, &str)], note: bool) -> String {
    let mut parts: Vec<String> =
        kinds.iter().filter(|(n, ..)| *n > 0).map(|(n, one, many)| if *n == 1 { format!("1 {one}") } else { format!("{n} {many}") }).collect();
    match (parts.is_empty(), note) {
        (true, true) => "Your note".into(),
        (true, false) => "Nothing to send yet".into(),
        (false, true) => {
            parts.push("1 note".into());
            parts.join(" · ")
        }
        (false, false) => parts.join(" · "),
    }
}

/// The toast after a confirmed discard.
pub(crate) fn discarded(comments: usize, note: bool) -> String {
    let what = if comments == 1 { "comment" } else { "comments" };
    match (comments, note) {
        (0, true) => "Deleted the unsent note".into(),
        (n, true) => format!("Deleted {n} unsent {what} and the note"),
        (n, false) => format!("Deleted {n} unsent {what}"),
    }
}

/// The Review menu is wider than the file list: what it sends and up to four buttons share one row.
const REVIEW_MENU_W: f32 = 640.;

/// The menu a review is sent from, on a fork or commit and on Uncommitted changes. One row under
/// the note: what will be sent, then Discard and the send buttons. Discard asks before `discard`
/// drops the unsent `drops` (comments, note); `None` when there is nothing it may drop.
pub(super) fn review_menu(
    input: &gpui::Entity<crate::input::TextInput>,
    count: String,
    drops: Option<(usize, bool)>,
    asked: bool,
    discard: fn(&mut Shell, &mut Context<Shell>),
    mic: Option<Div>,
    extra: Div,
    send: Stateful<Div>,
    cx: &mut Context<Shell>,
) -> Stateful<Div> {
    let row = div().flex().items_center().gap(px(theme::SPACE_8));
    let row = if let Some((comments, note)) = drops.filter(|_| asked) {
        row.child(
            div()
                .flex_1()
                .min_w_0()
                .type_base()
                .font_weight(FontWeight::SEMIBOLD)
                .text_color(theme::text())
                .clipped(discard_question(comments, note)),
        )
        .child(button("review-discard-cancel", "Cancel", false).on_click(cx.listener(|this, _, _, cx| {
            this.discard_asked = false;
            cx.notify();
        })))
        .child(danger_button("review-discard-go", "Delete").on_click(cx.listener(move |this, _, _, cx| {
            this.discard_asked = false;
            discard(this, cx);
        })))
    } else {
        // What will be sent at the left, the icons after it, then Discard beside the button that sends.
        row.child(div().flex_1().min_w_0().type_sm().font_features(theme::tnum()).text_color(theme::muted()).clipped(count))
            .child(extra.flex().flex_none().items_center().gap(px(theme::SPACE_8)))
            .child(if drops.is_some() {
                button("review-discard", "Discard", false)
                    .tipped("Deletes every comment in this review that was not sent")
                    .on_click(cx.listener(|this, _, _, cx| this.ask_discard_review(cx)))
            } else {
                idle_button("review-discard", "Discard", "No comments to discard")
            })
            .child(send)
    };
    crate::pieces::menu_card("menu-review", REVIEW_MENU_W, cx)
        .top(relative(1.))
        .right_0()
        .below_gap(theme::SPACE_6)
        .max_h(px(460.))
        .p(px(theme::SPACE_12))
        .gap(px(theme::SPACE_12))
        .child(crate::voice::inside(input.clone(), mic))
        .child(row)
}

/// What Auto review's button says: how the last review of this diff ended, if one did.
pub(crate) fn auto_review_label(outcome: Option<&AutoReview>) -> String {
    match outcome {
        Some(AutoReview::Found(1)) => "1 finding".into(),
        Some(AutoReview::Found(n)) => format!("{n} findings"),
        Some(AutoReview::Nothing) => "Nothing found".into(),
        Some(AutoReview::Failed(_)) | None => "Auto review".into(),
    }
}

fn toggle_auto_review(this: &mut Shell, _: &gpui::ClickEvent, window: &mut gpui::Window, cx: &mut Context<Shell>) {
    this.run_menu = None;
    // The press that just closed the card from outside is not a press to open it.
    this.auto_review_open = !this.auto_review_open && now() - this.auto_review_shut > 0.3;
    if this.auto_review_open && !this.landing.as_ref().is_some_and(|l| this.first_reads.contains_key(l)) {
        let focus = this.review_ask.read(cx).focus_handle(cx);
        window.focus(&focus, cx);
    }
    cx.notify();
}

/// Auto review's button over a fork's or commit's diff, one width in every state, and its card.
/// Idle, it opens the card that starts a review. Running, it shows the work and its card holds
/// Stop. Done, it says what was found; with findings its face goes to the first one and its arrow
/// opens the card for another review.
fn auto_review(shell: &Shell, w: &World, landing: &Landing, project: &str, cx: &mut Context<Shell>) -> AnyElement {
    let open = shell.auto_review_open;
    let running = shell.first_reads.contains_key(landing);
    // The findings still open: one kept, dismissed or written before the file changed is not counted.
    let left = shell.comments.get(landing).map_or(0, |list| list.iter().filter(|c| crate::model::stands(c)).count());
    let outcome = match shell.auto_reviews.get(landing).filter(|_| !running) {
        Some(AutoReview::Found(_)) if left == 0 => None,
        Some(AutoReview::Found(_)) => Some(AutoReview::Found(left)),
        other => other.cloned(),
    };
    let outcome = outcome.as_ref();
    let start_tip = "The agent you pick reviews this first and leaves its findings as comments on their lines. You keep or dismiss each one. It changes nothing.";
    let face: AnyElement = if running {
        ButtonSize::SMALL
            .busy_as("fork-first-read", Glyph::Ai, "Reviewing…")
            .w(px(AUTO_REVIEW_W))
            .tab_index(0)
            .cursor_pointer()
            .ringed(|s| s.shadow(crate::controls::focus_ring()))
            .hover(|s| s.bg(theme::wash_control_hover()))
            .child(icon(Glyph::OpensBelow, theme::ICON_SM, theme::muted()))
            .when(!open, |d| d.tipped("The Super Agent is reviewing this. Its findings will appear as comments on the lines. Opens the card that stops it."))
            .on_click(cx.listener(toggle_auto_review))
            .into_any_element()
    } else if let Some(AutoReview::Found(n)) = outcome {
        split_button(
            ButtonSize::SMALL
                .button("fork-first-read", auto_review_label(outcome), false)
                .flex_1()
                .min_w_0()
                .tipped(if *n == 1 { "Goes to the finding on its line." } else { "Goes to the first finding on its line." })
                .on_click(cx.listener(|this, _, _, cx| this.show_first_finding(cx))),
            ButtonSize::SMALL
                .arrow("auto-review-again", false, open)
                .when(!open, |d| d.tipped("Starts another Auto review"))
                .on_click(cx.listener(toggle_auto_review)),
        )
        .w(px(AUTO_REVIEW_W))
        .into_any_element()
    } else {
        ButtonSize::SMALL
            .chevron()
            .button("fork-first-read", auto_review_label(outcome), false)
            .w(px(AUTO_REVIEW_W))
            .when(open, |d| d.bg(theme::wash_control_hover()))
            .when(!open, |d| d.tipped(if outcome == Some(&AutoReview::Nothing) { "The last Auto review found nothing. Opens the card to start another." } else { start_tip }))
            .on_click(cx.listener(toggle_auto_review))
            .into_any_element()
    };
    let card = open.then(|| {
        let body = if running {
            // A second press stops it, as stopping any agent at work does.
            let armed = shell.delete_waits("auto-review-stop");
            let twice = |button, cx: &Context<Shell>| {
                let rest = "Stops the Super Agent’s review. Findings it has not written yet are lost.";
                crate::ui::tipped_twice(button, armed, |s| s.delete_waits("auto-review-stop"), rest, "Press again to stop the review", cx)
            };
            let stop = if armed {
                twice(danger_button("auto-review-stop", "Stop review"), cx).on_click(cx.listener(|this, _, _, cx| {
                    this.delete_armed = None;
                    this.stop_auto_review(cx);
                }))
            } else {
                twice(button("auto-review-stop", "Stop review", false), cx)
                    .on_click(cx.listener(|this, _, _, cx| this.arm("auto-review-stop".into(), cx)))
            };
            div()
                .flex()
                .items_center()
                .gap(px(theme::SPACE_8))
                .child(div().flex_1().min_w_0().type_base().text_color(theme::body()).child("The Super Agent is reviewing this. Its findings will appear as comments on the lines."))
                .child(crate::controls::probe(stop, || "auto review stop"))
        } else {
            let dir = w.project(project).map(|p| p.path.clone()).unwrap_or_default();
            div().flex().flex_col().gap(px(theme::SPACE_8)).child(crate::voice::inside(shell.review_ask.clone(), crate::voice::tools(shell, 3, cx))).child(
                div()
                    .flex()
                    .items_center()
                    .gap(px(theme::SPACE_8))
                    // Who reviews: the same pickers as under a conversation.
                    .child(crate::pieces::run_pickers(shell, w, 4, dir, cx))
                    .child(div().flex_1())
                    .child(button("auto-review-start", "Start review", true).tipped("The agent you pick reads the change and leaves its findings on the lines. It changes nothing.").on_click(cx.listener(|this, _, _, cx| this.first_read(cx)))),
            )
        };
        gpui::deferred(
            float_card()
                .id("menu-auto-review")
                .absolute()
                .w(px(440.))
                .flex()
                .flex_col()
                .occlude()
                .when_some(trap_focus(Trap::Card), |d, focus| d.track_focus(&focus))
                .on_mouse_down_out(cx.listener(|this, _, _, cx| this.shut_auto_review(cx)))
                .top(relative(1.))
                .right_0()
                .mt(px(theme::SPACE_6))
                .p(px(theme::SPACE_12))
                .font_family(theme::SANS)
                .child(body),
        )
        .with_priority(1)
    });
    div().relative().flex_none().child(face).children(card).into_any_element()
}

/// A failed Auto review: the reason coop or the agent gave, as plain text, and Retry.
fn auto_review_failed(shell: &Shell, cx: &mut Context<Shell>) -> Option<Div> {
    let landing = shell.landing.as_ref()?;
    let Some(AutoReview::Failed(reason)) = shell.auto_reviews.get(landing).filter(|_| !shell.first_reads.contains_key(landing)) else { return None };
    Some(
        div().flex_none().px(px(theme::SPACE_12)).pt(px(theme::SPACE_8)).child(
            notice(Tone::Fail, "Auto review failed", reason.clone())
                .items_center()
                .child(button("auto-review-retry", "Review again", false).flex_none().tipped("Starts the same review again").on_click(cx.listener(|this, _, _, cx| this.first_read(cx)))),
        ),
    )
}

/// The line above a diff: how many files are viewed, where the last review
/// went, and the button that sends this one.
fn review_bar(shell: &Shell, w: &World, cx: &mut Context<Shell>) -> Div {
    let files = shell.open_files();
    let viewed = files.iter().filter(|f| shell.is_viewed(f)).count();
    let has_note = !shell.review_note.read(cx).content.trim().is_empty();
    let open = shell.run_menu == Some("review");
    let pending = shell.open_comments().iter().filter(|c| c.unsent()).count();
    let count = pending + usize::from(has_note);
    let sent = shell.landing.as_ref().filter(|_| count == 0).and_then(|l| shell.review_sent.get(l)).cloned();
    let went = sent.map(|to| match &shell.landing {
        Some(Landing::Commit { project, .. }) => {
            let (project, id) = (project.clone(), to.clone());
            action("open-sent-task")
                .flex()
                .flex_none()
                .items_center()
                .gap(px(theme::SPACE_6))
                .type_sm()
                .text_color(theme::body())
                .hover(|s| s.text_color(theme::text()))
                .tipped(to)
                .on_click(cx.listener(move |this, _, _, cx| this.open_task(&project, &id, cx)))
                .child(icon(Glyph::Ticked, theme::ICON_SM, theme::success()))
                .child("Sent as a task")
                .child(icon(Glyph::GoTo, theme::ICON_SM, theme::muted()))
                .into_any_element()
        }
        _ => div()
            .flex()
            .flex_none()
            .items_center()
            .gap(px(theme::SPACE_6))
            .type_sm()
            .text_color(theme::body())
            .child(icon(Glyph::Ticked, theme::ICON_SM, theme::success()))
            .child("Sent to the fork’s agent")
            .into_any_element(),
    });
    // 44 high with its 28-point controls, as the bar over Uncommitted changes; a narrow pane wraps it.
    div()
        .relative()
        .flex_none()
        .min_h(px(44.))
        .py(px(theme::SPACE_8))
        .flex_wrap()
        .px(px(theme::SPACE_12))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        .border_b_1()
        .border_color(theme::rule())
        .font_family(theme::SANS)
        // Threads that still wait for the agent or for the person. A press goes to the next one.
        .children({
            let open: Vec<usize> = shell.open_comments().iter().filter(|c| c.open()).filter_map(|c| c.row).collect();
            (!open.is_empty()).then(|| {
                ButtonSize::REGULAR
                    .icon(icon(Glyph::Comment, theme::ICON_SM, theme::attention()))
                    .attention("threads-open", format!("{} open", open.len()))
                    .font_features(theme::tnum())
                    .tipped("Comments that still wait for the agent or for you. Goes to the next one.")
                    .on_click(cx.listener(move |this, _, _, cx| {
                        // The one after the row last gone to, and the first again after the last.
                        let at = this.thread_at.get();
                        let next = open.iter().copied().find(|r| *r > at).or(open.first().copied());
                        if let Some(row) = next {
                            this.thread_at.set(row);
                            show_row(this, row);
                        }
                        cx.notify();
                    }))
            })
        })
        // After a review was sent and the fork has new commits: those changes alone, or all of them.
        .when_some(shell.round.as_ref().map(|r| r.1), |d, newer| {
            let on = shell.round_on;
            d.child(
                segmented([
                    segment("round-new", format!("Since your review · {newer} {}", if newer == 1 { "commit" } else { "commits" }), on)
                        .tipped("Only what the fork changed after you sent your last review.")
                        .on_click(cx.listener(|this, _, _, cx| this.show_round(true, cx))),
                    segment("round-all", "All changes", !on)
                        .tipped("Everything the fork changed.")
                        .on_click(cx.listener(|this, _, _, cx| this.show_round(false, cx))),
                ]),
            )
        })
        .when(!files.is_empty(), |d| {
            let current = current_file(shell, &files);
            let steps = [true, false].map(|back| next_step(shell, &files, current, back));
            let composing = shell.composing.is_some() || shell.replying.is_some() || shell.note_replying.is_some();
            let open = shell.run_menu == Some("files");
            // The count opens the list of files; the arrow beside it goes to the next one to read.
            let progress = ButtonSize::REGULAR
                .ghost_frame("diff-files", open)
                .px(px(theme::SPACE_6))
                .min_w_0()
                .when(!open, |d| d.tipped("Shows the list of changed files"))
                // The meter always shows, and the count keeps the width of its widest value, so
                // nothing beside them moves when a file is viewed or a comment is added.
                .child(div().w(px(48.)).min_w_0().child(meter_moving(("viewed", files.len()), viewed as f32 / files.len() as f32, theme::success())))
                .child(
                    div()
                        .min_w(px(viewed_w(files.len())))
                        .font_features(theme::tnum())
                        .type_sm()
                        .text_color(theme::muted())
                        .clipped(format!("{viewed} / {} viewed", files.len())),
                )
                .child(icon(Glyph::OpensBelow, theme::ICON_SM, theme::muted()))
                .on_click(cx.listener(|this, _, window, cx| {
                    this.toggle_run_menu("files", "", cx);
                    if this.run_menu == Some("files") {
                        this.file_filter.update(cx, |i, cx| i.set_text("", cx));
                        let focus = this.file_filter.read(cx).focus_handle(cx);
                        window.focus(&focus, cx);
                    }
                }));
            // Anchor the wide menu to the bar even when other controls precede the count.
            d.child(progress)
            .when(open, |d| d.child(gpui::deferred(file_menu(shell, &files, cx)).with_priority(2)))
            // Previous and next file to read; both stay, disabled with the reason, when there is none.
            .children(steps.into_iter().zip([true, false]).map(|(step, back)| {
                let (id, glyph) = if back { ("previous-file", Glyph::Left) } else { ("next-file", Glyph::Right) };
                let label = match step {
                    Some((label, _)) if back => label.to_string(),
                    Some((label, _)) => format!("{label}  ⇧⌘U"),
                    None => String::new(),
                };
                let why = if composing { "Finish or cancel the comment first" } else { "Every file is viewed" };
                let arrow = icon_button_if(id, glyph, label, step.is_some(), why)
                    .when(step.is_some(), |d| d.on_click(cx.listener(move |this, _, _, cx| advance(this, back, cx))));
                crate::controls::probe(arrow, move || if back { "diff previous unviewed" } else { "diff next unviewed" })
            }))
        })
        .children(went)
        // A margin, not a spacer element, pushes the rest right: a spacer costs one more gap.
        .child(wrap_button(shell, cx).ml_auto())
        .when(!files.is_empty(), |d| {
            let folded = files.iter().all(|f| shell.is_folded(f));
            let fold = fold_all_button(folded, true, "").on_click(cx.listener(|this, _, _, cx| this.fold_all_files(cx)));
            d.child(crate::controls::probe(fold, || "diff fold all"))
        })
        // On a fork or a commit: the super agent reviews it first and leaves its findings on the lines.
        .children(match &shell.landing {
            Some(landing @ (Landing::Fork { project, .. } | Landing::Commit { project, .. })) => Some(auto_review(shell, w, landing, project, cx)),
            _ => None,
        })
        .child(
            div()
                .relative()
                .flex_none()
                .child(
                    review_button(open, count)
                        .on_click(cx.listener(|this, _, window, cx| {
                            this.toggle_run_menu("review", "", cx);
                            if this.run_menu == Some("review") {
                                let focus = this.review_note.read(cx).focus_handle(cx);
                                window.focus(&focus, cx);
                            }
                        })),
                )
                .when(open, |d| {
                    let fork = matches!(shell.landing, Some(Landing::Fork { .. }));
                    let draft = shell.review_draft(w, &shell.review_note.read(cx).content);
                    let drops = (shell.open_comments().iter().map(Comment::unsent_parts).sum::<usize>(), has_note);
                    // What the review about to go out holds. It asks for changes only when a comment does.
                    let (changes, asks, replies) = review_counts(shell.open_comments());
                    // Comments on a commit that closed a task reopen that task.
                    let reopens = matches!(&draft, Some(ReviewDraft::Task { argv, .. }) if argv.get(2).is_some_and(|verb| verb == "reopen"));
                    let closed_task = matches!(&shell.landing, Some(Landing::Commit { project, sha }) if w.commit(project, sha).is_some_and(|c| !c.task.is_empty()));
                    let label = if reopens {
                        "Reopen the task"
                    } else if !fork {
                        "Send as a task"
                    } else if changes > 0 || has_note {
                        "Request changes"
                    } else {
                        "Send"
                    };
                    // On a fork, changes go to its loop as the task's next round; questions alone go to its agent.
                    let reworks = fork && (changes > 0 || has_note);
                    let holds = review_summary(&[(changes, "code comment", "code comments"), (asks, "question", "questions"), (replies, "reply", "replies")], has_note);
                    // An agent takes one message at a time: not while its loop runs or it is on the last comments.
                    let fork_busy = match &shell.landing {
                        Some(Landing::Fork { project, name }) => {
                            w.project(project).and_then(|p| p.forks.iter().find(|f| &f.name == name)).is_some_and(|f| shell.fork_loop_runs(project, f))
                                || shell.fork_thread(project, name).is_some_and(|t| t.busy())
                        }
                        _ => false,
                    };
                    d.child(
                        gpui::deferred(
                            review_menu(&shell.review_note, holds, (count > 0 && !shell.sending).then_some(drops), shell.discard_asked, Shell::discard_review, crate::voice::tools(shell, 4, cx), div()
                                .when(draft.is_some(), |d| d.child(crate::controls::icon_button("review-copy", Glyph::Copy, "Copies the review").on_click(cx.listener(|this, _, _, cx| this.copy_review(cx)))))
                                // A commit that closed a task: its comments reopen that task, or make a new one.
                                .when(draft.is_some() && closed_task && !fork, |d| {
                                    let as_new = shell.review_as_new;
                                    d.child(button("review-as-new", if as_new { "Reopen instead" } else { "New task instead" }, false).tipped(if as_new { "Sends the comments to the task this commit closed and moves it back to Todo." } else { "Files a new task with the comments, and leaves the task this commit closed as it is." }).on_click(cx.listener(|this, _, _, cx| {
                                        this.review_as_new = !this.review_as_new;
                                        cx.notify();
                                    })))
                                })
                                // A fork: the same review can instead go to its agent, to talk it over first.
                                .when(draft.is_some() && reworks, |d| {
                                    d.child(if shell.sending || fork_busy {
                                        crate::controls::icon_button_if("review-ask", Glyph::SuperAgent, "", false, "The fork’s loop or its agent is working. Stop it or wait for it first.")
                                    } else {
                                        crate::controls::icon_button("review-ask", Glyph::SuperAgent, "Ask the agent first. It answers each comment before anything changes.").on_click(cx.listener(|this, _, _, cx| this.send_review(cx)))
                                    })
                                })
                                , if draft.is_none() {
                                    idle_button("review-send", label, "Comment on a line or write a comment here first.")
                                } else if shell.sending {
                                    idle_button("review-send", label, "Sending now.")
                                } else if fork_busy {
                                    idle_button("review-send", label, "The fork’s loop or its agent is working. Stop it or wait for it first.")
                                } else if reworks {
                                    button("review-send", label, true)
                                        .tipped("Adds your comments to the fork’s task and starts its loop again, with its checks and review.")
                                        .on_click(cx.listener(|this, _, _, cx| this.rework_review(cx)))
                                } else {
                                    button("review-send", label, true).on_click(cx.listener(|this, _, _, cx| this.send_review(cx)))
                                }, cx),
                        )
                        .with_priority(2),
                    )
                }),
        )
}

/// The frame the Files, Checks and Activity tabs sit in.
fn well() -> Div {
    panel().mx(px(theme::SPACE_20)).mb(px(theme::SPACE_20)).flex_1().min_h_0().flex().flex_col().overflow_hidden().bg(theme::inset())
}

/// An empty state in the middle of its pane.
fn blank(title: &str, hint: &str) -> Div {
    div().flex_1().min_h_0().flex().items_center().justify_center().child(empty(title, hint))
}

/// Command output, the newest 600 lines of it.
fn console<'a>(
    shell: &Shell,
    cx: &mut Context<Shell>,
    id: &'static str,
    scroll: &Scroll,
    lines: impl Iterator<Item = &'a String>,
    total: usize,
    source: u64,
) -> Div {
    let lines: Vec<&String> = lines.collect();
    let skip = lines.len().saturating_sub(600);
    let area = div()
        .id(id)
        .flex_1()
        .min_h_0()
        .overflow_y_scroll()
        .px(px(theme::SPACE_16))
        .py(px(theme::SPACE_8))
        .flex()
        .flex_col()
        .font_family(MONO)
        .type_sm()
        .line_height(px(theme::LINE_MD)) // looser: log output reads line by line
        .child(shell.output(id, lines.into_iter().skip(skip), total, source, cx))
        .scrolled(scroll);
    let area = scroll.keyed(area, &shell.scroll_stop(id, cx), shell.output_field(id), cx);
    div().flex_1().min_h_0().relative().flex().flex_col().child(area).children(scroll.log_arrows(1, total, cx))
}

fn tabs(shell: &Shell, compact: bool, items: Vec<(Tab, &'static str, Option<usize>, Mark)>, cx: &mut Context<Shell>) -> Div {
    tab_bar().px(px(theme::SPACE_20)).mb(px(theme::SPACE_12)).children(items.into_iter().enumerate().map(|(i, (tab_of, label, count, mark))| {
        crate::controls::probe(tab(("tab", i), label, count.filter(|n| *n > 0).map(|n| n.to_string()), mark, shell.tab == tab_of), || format!("tab {label}"))
            .when(compact, |d| d.px(px(theme::SPACE_6)).gap(px(theme::SPACE_4)).type_sm())
            .on_click(cx.listener(move |this, _, _, cx| {
                this.selecting = None;
                this.fork_commit = None;
                this.tab = tab_of;
                cx.notify();
            }))
    }))
}

/// coop's raw line for a loop that gave up, as a sentence; any other line as coop wrote it.
fn loop_error_words(error: &str) -> String {
    match error.strip_prefix("iteration failed ").and_then(|rest| rest.strip_suffix(" times since the last success")) {
        Some(n) => format!("The loop stopped after {n} failed tries in a row."),
        None => error.to_string(),
    }
}

/// What the agent says a user of the product will notice, and how to try it, first on the Summary.
/// Without it, a fork with commits offers to ask the agent, and shows its answer once it gives one;
/// the task log's lines win. The text is the agent's: plain text only.
fn for_users(shell: &Shell, project: &str, f: &Fork, r: &ForkReview, cx: &mut Context<Shell>) -> Option<Div> {
    let lines = |lines: &[String]| {
        div().flex().flex_col().gap(px(theme::SPACE_6)).children(lines.iter().map(|line| div().child(plain_line(line))))
    };
    let said = |for_users: &[String], try_it: &[String]| {
        let body = lines(for_users).type_md().text_color(theme::text()).when(!try_it.is_empty(), |d| {
            d.child(
                div()
                    .mt(px(theme::SPACE_8))
                    .flex()
                    .flex_col()
                    .gap(px(theme::SPACE_6))
                    .child(section_label("How to try it", None))
                    .child(lines(try_it).type_base().text_color(theme::body())),
            )
        });
        block("What changes for your users", None, body)
    };
    if !r.for_users.is_empty() {
        return Some(said(&r.for_users, &r.try_it));
    }
    if r.commits.is_empty() {
        return None;
    }
    // Nothing said in the fork's conversation: no notice. The pictures and the diff show the change.
    let answer = shell.users_answer(project, &f.name)?;
    let title = match &answer {
        UsersAnswer::Given { for_users, try_it } => return Some(said(for_users, try_it)),
        UsersAnswer::Writing => "The agent is writing what changes for your users",
        UsersAnswer::Missing => "The agent’s answer did not say what changes for your users",
    };
    let (label, id) = ("Ask the agent", "ask-for-users");
    let ask = match agent_held(shell, f) {
        _ if answer == UsersAnswer::Writing => ButtonSize::SMALL.idle(id, label, "The agent is writing its answer. Wait for it to finish."),
        Some(why) => ButtonSize::SMALL.idle(id, label, why),
        None => {
            let (project, name) = (project.to_owned(), f.name.clone());
            ButtonSize::SMALL
                .button(id, label, false)
                .tipped("Asks the fork’s agent, in its conversation, what a user of the product will notice and how to try it.")
                .on_click(cx.listener(move |this, _, _, cx| this.ask_for_users(&project, &name, cx)))
        }
    };
    let writing = answer == UsersAnswer::Writing;
    Some(
        notice(Tone::Info, title, "")
            .items_center()
            .when(writing, |d| d.child(charts::working(Glyph::Ai, theme::ICON_SM, theme::working())))
            .child(probe(ask.flex_none(), || "ask for users")),
    )
}

/// What coop and the agent wrote about a fork, one line each; a line that starts with "- " is a
/// bullet. Commit ids are set in the code font, and so are the bullets when they are the checks the
/// agent reported. The text is the agent's: drawn as plain text, never acted on.
fn agent_notes(lines: &[String], checks: bool) -> Div {
    div().flex().flex_col().gap(px(theme::SPACE_6)).type_base().text_color(theme::body()).children(lines.iter().map(|line| {
        let line = plain_line(line);
        match line.strip_prefix("- ") {
            Some(item) => div()
                .flex()
                .gap(px(theme::SPACE_8))
                .child(div().mt(px(theme::SPACE_8)).size(px(theme::SPACE_4)).flex_none().rounded(px(theme::RADIUS_2)).bg(theme::white(0.35))) // wash: a list bullet
                .child(if checks {
                    div().flex_1().min_w_0().font_family(MONO).type_sm().child(item.to_string())
                } else {
                    note_line(item).flex_1().min_w_0()
                }),
            None => note_line(&line),
        }
    }))
}

/// One sentence of a note, word by word so that a commit id in it can take the code font.
fn note_line(text: &str) -> Div {
    // A sentence with no id is one text, so its words take the font's own space, not the gap
    // below, which is half a point wider and read as loose next to the rest of the page.
    if !text.split_whitespace().any(|word| commit_id(word.trim_end_matches([':', ',', '.', ';', ')']))) {
        return div().child(text.to_string());
    }
    // The words are TEXT_BASE (`agent_notes`); an id's line height puts it on their baseline.
    div().flex().flex_wrap().items_start().gap_x(px(theme::SPACE_4)).children(text.split_whitespace().map(|word| {
        let core = word.trim_end_matches([':', ',', '.', ';', ')']);
        if commit_id(core) {
            let id = div().font_family(MONO).type_sm().line_height(px(theme::line_beside(MONO, theme::TEXT_SM, (theme::SANS, theme::TEXT_BASE, theme::LINE_BASE)))).text_color(theme::text()).child(core.to_string()); // shares the words' baseline
            div().flex().items_start().child(id).child(word[core.len()..].to_string())
        } else {
            div().child(word.to_string())
        }
    }))
}

/// Whether a word is a commit id: 7 to 40 small hex letters with a digit and a letter among them.
fn commit_id(word: &str) -> bool {
    (7..=40).contains(&word.len())
        && word.bytes().all(|b| matches!(b, b'0'..=b'9' | b'a'..=b'f'))
        && word.bytes().any(|b| b.is_ascii_digit())
        && word.bytes().any(|b| b.is_ascii_alphabetic())
}

/// A titled panel of the Summary tab. `count` sits beside the title.
fn block(title: &str, count: Option<String>, body: Div) -> Div {
    div()
        .flex_none()
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_8))
        .child(section_label(title.to_string(), count))
        .child(panel().bg(theme::bg()).p(px(theme::PAD_CARD)).child(body))
}

/// A fork's standing as this window knows it: `coop fork ls`, and whether a
/// person asked its agent for changes it has not answered.
pub(crate) fn standing_of(shell: &Shell, project: &str, f: &Fork) -> &'static str {
    if f.running || !matches!(f.state.as_str(), "idle" | "ready") || !f.error.is_empty() {
        return f.standing();
    }
    if shell.asked.get(&(project.to_string(), f.name.clone())).is_some_and(|a| !a.answered) {
        return "Changes requested";
    }
    // The last checks failed, and the fork is still what they ran on. A merge refused for the
    // person's checkout ran nothing on the fork.
    match run_read(shell, project, f) {
        Some(run) if run.refused => f.standing(),
        Some(run) if !run.stale && (run.read.gate == StepState::Failed || run.read.rebase == StepState::Failed) => "Checks failed",
        _ => f.standing(),
    }
}

/// The project tasks a fork was given, each with where it stands. A task
/// that is not finished lists its subtasks, ticked or not.
fn tasks_block(project: &Project, f: &Fork, cx: &mut Context<Shell>) -> Option<Div> {
    if f.tasks.is_empty() {
        return None;
    }
    let (done, total) = f.progress();
    let rows = f.tasks.iter().enumerate().map(|(i, t)| {
        let (word, finished) = t.standing();
        let ticked = t.subtasks.iter().filter(|s| s.0).count();
        // A task still in the project's queue opens on the Tasks page.
        let known = project.tasks.iter().any(|p| p.id == t.id);
        let color = match word {
            "Reviewed" | "Done" => theme::success(),
            "Blocked" => theme::attention(),
            "Todo" => theme::muted(),
            _ => theme::cyan(),
        };
        let mark = match word {
            "Reviewed" | "Done" => icon(Glyph::TaskDone, theme::ICON_MD, color).into_any_element(),
            "Blocked" => icon(Glyph::Blocked, theme::ICON_MD, color).into_any_element(),
            "In review" => icon(Glyph::Look, theme::ICON_MD, color).into_any_element(),
            "In progress" if f.running => charts::pulse(color).size(px(theme::ICON_MD)).into_any_element(),
            _ => icon(Glyph::Idle, theme::ICON_MD, color).into_any_element(),
        };
        let (name, id) = (project.name.clone(), t.id.clone());
        let head = action_if(("fork-task", i), known)
            .min_h(px(30.))
            .flex()
            .items_center()
            .gap(px(theme::SPACE_8))
            .child(div().size(px(theme::ICON_MD)).flex_none().child(mark))
            .child(
                div()
                    .flex_1()
                    .min_w_0()
                    .font_weight(FontWeight::MEDIUM)
                    .text_color(if finished { theme::body() } else { theme::text() })
                    .clipped(t.title.clone()),
            )
            .when(!t.subtasks.is_empty(), |d| {
                d.child(num(format!("{ticked} of {}", t.subtasks.len())).flex_none().type_sm().text_color(theme::muted()))
            })
            .child(div().w(px(96.)).flex_none().flex().justify_end().child(status(word, color)))
            .when(known, |d| {
                d.hover(|s| s.bg(theme::wash_hover()))
                    .tipped("Opens this task on the Tasks page")
                    .on_click(cx.listener(move |this, _, _, cx| this.open_task(&name, &id, cx)))
            });
        div().flex().flex_col().when(i > 0, |d| d.mt(px(theme::SPACE_6)).pt(px(theme::SPACE_6)).border_t_1().border_color(theme::rule())).child(head).when(
            !finished && !t.subtasks.is_empty(),
            |d| {
                d.child(div().pl(px(theme::ICON_MD + theme::SPACE_8)).pt(px(theme::SPACE_2)).pb(px(theme::SPACE_4)).flex().flex_col().gap(px(theme::SPACE_6)).children(t.subtasks.iter().map(
                    |(done, text)| {
                        div()
                            .flex()
                            .items_start()
                            .gap(px(theme::SPACE_8))
                            .child(first_line_mark(theme::LINE_MD, done_mark(*done)))
                            .child(
                                div().flex_1().min_w_0().text_color(if *done { theme::muted() } else { theme::body() }).child(text.clone()),
                            )
                    },
                )))
            },
        )
    });
    // The fork's header already counts them, "3 of 3 tasks done": the heading does not repeat it.
    let _ = (done, total);
    Some(block("Tasks", None, div().flex().flex_col().children(rows)))
}

/// The mark of one check's line, smaller than its row's.
fn line_mark(state: StepState) -> AnyElement {
    match state {
        StepState::Passed => icon(Glyph::Ticked, theme::ICON_SM, theme::success()).into_any_element(),
        StepState::Failed => icon(Glyph::Close, theme::ICON_SM, theme::danger()).into_any_element(),
        StepState::Running => charts::working(Glyph::Loading, theme::ICON_SM, theme::working()).into_any_element(),
        _ => icon(Glyph::Idle, theme::ICON_SM, theme::glyph_idle()).into_any_element(),
    }
}

fn step_mark(state: StepState) -> AnyElement {
    match state {
        StepState::NotRun => icon(Glyph::Idle, theme::ICON_MD, theme::glyph_idle()).into_any_element(),
        StepState::Running => charts::working(Glyph::Loading, theme::ICON_MD, theme::working()).into_any_element(),
        StepState::Passed => icon(Glyph::Passed, theme::ICON_MD, theme::success()).into_any_element(),
        StepState::Failed => icon(Glyph::Failed, theme::ICON_MD, theme::danger()).into_any_element(),
        StepState::Attention => icon(Glyph::Warning, theme::ICON_MD, theme::warning()).into_any_element(),
    }
}

fn step_color(state: StepState) -> Hsla {
    match state {
        StepState::NotRun => theme::muted(),
        StepState::Running => theme::cyan(),
        StepState::Passed => theme::success(),
        StepState::Failed => theme::danger(),
        StepState::Attention => theme::warning(),
    }
}

fn lasted(secs: f64) -> String {
    if secs < 1.0 { "under a second".into() } else { fmt_dur(secs as u64) }
}

/// What a check or merge that this window ran on a fork found, read from its
/// output: how it stands now, and whether the fork changed after it.
struct RunRead {
    read: Arc<CheckRead>,
    exit: Option<i32>,
    stale: bool,
    /// A merge coop refused before any step, because the person's checkout has uncommitted
    /// changes. Nothing ran, so nothing about the fork failed.
    refused: bool,
    /// The project folder's changed files a refused merge named.
    checkout_files: usize,
}

/// Whether an op is a merge coop refused for the person's checkout, not for the fork.
fn refused_for_checkout(op: &Op, exit: Option<i32>) -> bool {
    op.kind == OpKind::Merge && exit == Some(MERGE_CHECKOUT_CHANGED)
}

// co:op records full commit IDs. A review can display an abbreviated one.
fn same_commit(a: &str, b: &str) -> bool {
    !a.is_empty() && !b.is_empty() && (a.starts_with(b) || b.starts_with(a))
}

fn checks_changed(f: &Fork, head: &str, run: Option<&Op>) -> bool {
    let basis = match run {
        Some(op) if f.has_changes() && op.size != (0, 0) && op.size != (f.added, f.removed) => return true,
        Some(op) => &op.basis,
        None => match &f.last_checks {
            Some(last) => &last.commit,
            None => return false,
        },
    };
    !head.is_empty() && !same_commit(basis, head)
}

// Keep a running job and its output visible. Once it ends, a CLI check of
// the current commit supersedes the window's result for an older revision.
fn displayed_run(shell: &Shell, project: &str, f: &Fork, head: &str) -> Option<Arc<Op>> {
    let op = shell.check_run(project, &f.name)?;
    if f.last_checks.as_ref().is_some_and(|l| same_commit(&l.commit, head))
        && checks_changed(f, head, Some(&op))
        && op.state.lock().unwrap_or_else(|e| e.into_inner()).exit.is_some()
    {
        return None;
    }
    Some(op)
}

fn run_read(shell: &Shell, project: &str, f: &Fork) -> Option<RunRead> {
    // The newest commit is known for the fork that is open. The size of the
    // change is known for every fork.
    let open = matches!(&shell.landing, Some(Landing::Fork { project: p, name }) if p == project && *name == f.name);
    let head = shell.review.as_ref().filter(|_| open).and_then(|r| r.commits.first()).map(|c| c.0.clone()).unwrap_or_default();
    let op = displayed_run(shell, project, f, &head)?;
    let mut state = op.state.lock().unwrap_or_else(|e| e.into_inner());
    Some(RunRead {
        read: state.read(),
        exit: state.exit,
        stale: state.exit.is_some() && checks_changed(f, &head, Some(&op)),
        refused: refused_for_checkout(&op, state.exit),
        checkout_files: state.checkout.len(),
    })
}

/// How long a check took: coop's own figure, else the time between the output lines around it.
fn check_took(c: &Check, at: &[f64], ended: Option<f64>) -> f64 {
    match c.ms {
        Some(ms) => ms as f64 / 1000.0,
        None => {
            let from = c.lines.start.checked_sub(1).and_then(|i| at.get(i)).copied();
            let to = at.get(c.lines.end).copied().or(ended).unwrap_or_else(now);
            from.map(|from| (to - from).max(0.0)).unwrap_or(0.0)
        }
    }
}

fn failed_says(c: &Check, secs: f64) -> String {
    format!("Failed after {}{}", lasted(secs), c.exit.map(|code| format!(", exit code {code}")).unwrap_or_default())
}

/// A check that failed on what the fork is now: its name, how it failed and what it printed.
#[derive(Clone)]
struct Failed {
    name: String,
    how: String,
    output: Vec<String>,
}

/// The check that failed on what the fork is now, from this window's last run or else from the
/// fork's last review or merge.
fn failed_check(shell: &Shell, project: &str, f: &Fork, head: &str) -> Option<Failed> {
    if let Some(op) = displayed_run(shell, project, f, head) {
        let mut state = op.state.lock().unwrap_or_else(|e| e.into_inner());
        if state.exit.is_none() || refused_for_checkout(&op, state.exit) || checks_changed(f, head, Some(&op)) {
            return None;
        }
        let read = state.read();
        if read.rebase == StepState::Failed {
            let how = "The fork’s commits did not apply on the project branch".into();
            return Some(Failed { name: "rebase".into(), how, output: state.lines.clone() });
        }
        let c = read.checks.iter().find(|c| c.state == StepState::Failed)?;
        // The run's own exit code stands in for a check that did not report one.
        let c = Check { exit: c.exit.or(state.exit.filter(|code| *code != 0)), ..c.clone() };
        let output = match state.lines.get(c.lines.clone()) {
            Some(own) if !own.is_empty() => own.to_vec(),
            _ => c.output.clone(),
        };
        return Some(Failed { name: c.title(), how: failed_says(&c, check_took(&c, &state.at, state.ended)), output });
    }
    let c = last_failed(f, head)?;
    Some(Failed { name: c.title(), how: failed_says(c, check_took(c, &[], None)), output: c.output.clone() })
}

/// The Checks tab's mark: this window's run, else the fork's last review or merge. `look` says a
/// check that reads the fork asks for a look.
fn checks_mark(ran: Option<&RunRead>, f: &Fork, head: &str, look: bool) -> Mark {
    match ran {
        Some(r) if r.exit.is_none() => Mark::Busy(Glyph::Loading, "Checks are running"),
        // coop lists the fork as in conflict, or recorded its last run as one: no earlier pass stands.
        _ if f.state == "conflict" => Mark::Failed("The fork has a merge conflict"),
        None if recorded_conflict(f, head) => Mark::Failed("The fork has a merge conflict"),
        Some(r) if r.stale || r.refused => Mark::Warn("Checks out of date"),
        Some(r) if r.read.gate == StepState::Failed || r.read.rebase == StepState::Failed => Mark::Failed("Checks failed"),
        // With no run from this window, the fork's last review or merge tells.
        None if checks_changed(f, head, None) => Mark::Warn("Checks out of date"),
        None if f.last_checks.as_ref().is_some_and(|l| !l.passed) => Mark::Failed("Checks failed"),
        // A check that reads the fork asks for a look even when the run passed or never ran.
        _ if look => Mark::Warn("A check needs a look"),
        Some(r) if r.read.gate == StepState::Passed => Mark::Passed("Checks passed"),
        None if f.last_checks.as_ref().is_some_and(|l| l.passed) => Mark::Passed("Checks passed"),
        _ => Mark::None,
    }
}

/// coop recorded the fork's last check run as a conflict, and the fork is still what it ran on.
fn recorded_conflict(f: &Fork, head: &str) -> bool {
    f.last_checks.as_ref().is_some_and(|l| l.conflict) && !checks_changed(f, head, None)
}

/// Whether the Checks tab says the last recorded run's output was not kept: no run of this window
/// to show, and a recorded run whose checks ran. A run that stopped at a conflict ran no check, so
/// it has no output to name.
/// The files a fork's commits conflict in, in the output box of the conflict step: coop's paths as
/// plain text, one a line.
fn conflict_files_list(shell: &Shell, into: &str, files: &[String]) -> gpui::Stateful<Div> {
    let title = if files.len() == 1 { format!("1 file conflicts with {into}") } else { format!("{} files conflict with {into}", files.len()) };
    crate::controls::probe(div().id("conflict-files"), || "conflict files")
        .flex_1()
        .min_h_0()
        .overflow_y_scroll()
        .p(px(theme::SPACE_12))
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_4))
        .child(div().type_sm().text_color(theme::muted()).child(title))
        .children(files.iter().map(|path| div().font_family(MONO).type_sm().text_color(theme::text()).clipped_path(path.clone())))
        .scrolled(&shell.scroll("conflict-files"))
}

fn output_not_kept(ran: bool, last: Option<&LastChecks>) -> bool {
    !ran && last.is_some_and(|l| !l.conflict)
}

/// The Checks tab's first row, which tries the fork's commits on the latest `into`: its state and
/// words. `last` is the fork's last recorded run when this window shows none of its own; `conflicted`
/// says a run, this window's or the recorded one, found a conflict.
fn rebase_step(f: &Fork, last: Option<&LastChecks>, read: &CheckRead, conflicted: bool, refused: bool, into: &str) -> (StepState, String) {
    // A last run that reached the checks had rebased cleanly. A fork coop now lists as in
    // conflict no longer does, whatever an earlier run found.
    let conflict = f.state == "conflict";
    let rebase = match last {
        _ if conflict || conflicted => StepState::Failed,
        _ if refused => StepState::NotRun,
        Some(l) if l.conflict => StepState::NotRun,
        Some(_) => StepState::Passed,
        None => read.rebase,
    };
    let says = match rebase {
        StepState::Failed if conflict && !conflicted => format!("The fork now conflicts with {into}. {} to fix it.", update_to(into)),
        StepState::NotRun if refused => "Did not run: the merge stopped before it.".to_string(),
        StepState::Passed if last.is_some() => format!("The fork had no conflict with {into} when the checks last ran."),
        StepState::NotRun => format!("Not run yet. Run checks tries the fork’s work on a temporary copy of {into}."),
        StepState::Running => "Trying the work on a temporary copy".to_string(),
        StepState::Passed => format!("The fork has no conflict with {into}."),
        StepState::Failed if conflicted => format!("The fork conflicts with {into}."),
        _ => "co:op stopped here. Its output says why.".to_string(),
    };
    (rebase, says)
}

/// How a fork's checks read with no run of this window's: the Checks tab's mark and first row, and
/// the failed check Summary names, if any. The self-test reads a recorded run through it.
pub(crate) fn checks_at_rest(f: &Fork, head: &str, into: &str) -> (Mark, StepState, String, Option<String>) {
    let (rebase, says) = rebase_step(f, f.last_checks.as_ref(), &CheckRead::not_run(), recorded_conflict(f, head), false, into);
    (checks_mark(None, f, head, false), rebase, says, last_failed(f, head).map(Check::title))
}

/// The check that failed in the fork's last recorded run, while the fork is what it ran on.
fn last_failed<'a>(f: &'a Fork, head: &str) -> Option<&'a Check> {
    let last = f.last_checks.as_ref().filter(|l| !l.passed && !checks_changed(f, head, None))?;
    last.list.iter().find(|c| c.state == StepState::Failed)
}

/// Why "Fix with the agent" and "Ask why" cannot send now, when they cannot: the fork's agent is at
/// work, or this window is already sending something.
fn agent_held(shell: &Shell, f: &Fork) -> Option<&'static str> {
    if f.running || f.detached {
        Some("The fork’s agent is at work. Wait for it to stop.")
    } else if shell.sending {
        Some("Sending to the fork. Wait for it to finish.")
    } else if shell.op_running() {
        Some("Another command is running. Wait for it to finish.")
    } else {
        None
    }
}

/// "Fix with the agent": the failed check's name and the end of its output go to the fork's loop,
/// the way Request changes sends a review, and the loop starts on them. In the header it is the
/// main button; beside a check it is a small plain one.
fn fix_button(id: &'static str, shell: &Shell, project: &str, f: &Fork, failed: &Failed, header: bool, cx: &Context<Shell>) -> Stateful<Div> {
    let size = if header { ButtonSize::REGULAR } else { ButtonSize::SMALL };
    if let Some(why) = agent_held(shell, f) {
        return size.idle(id, "Fix with the agent", why);
    }
    let (project, name, failed) = (project.to_owned(), f.name.clone(), failed.clone());
    size.button(id, "Fix with the agent", header)
        .tipped(format!("Sends {} and the end of its output to the fork’s agent, which works on a fix in the background.", failed.name))
        .on_click(cx.listener(move |this, _, _, cx| {
            cx.stop_propagation();
            this.fix_check(&project, &name, &failed.name, &failed.how, &failed.output, cx)
        }))
}

/// The end of a fork's loop output as this window has it: the simulated log, or the one it follows.
fn loop_tail(shell: &Shell, w: &World, project: &str, f: &Fork) -> Option<Vec<String>> {
    if w.demo {
        return Some(demo::fork_log(w, project, &f.name));
    }
    let tail = shell.fork_tail.as_ref().filter(|t| t.container == f.name && t.role == project && t.loaded.load(Ordering::Relaxed))?;
    Some(tail.lines.lock().unwrap_or_else(|e| e.into_inner()).clone())
}

/// The checks a fork goes through before it lands, each with how it stands,
/// and the output of the one that is picked. The first two need a run: Run
/// checks, or a merge. The other two come from reading the fork.
/// Two ways to look at what a fork's folder holds: in the Finder and in the editor.
fn look_buttons(key: &'static str, project: &Project, f: &Fork, cx: &mut Context<Shell>) -> Div {
    let (folder, project, name) = (f.path.clone(), project.name.clone(), f.name.clone());
    div()
        .flex()
        .flex_none()
        .gap(px(theme::SPACE_8))
        .child(ButtonSize::SMALL.button((key, 0usize), "Show in Finder", false).on_click(cx.listener(move |this, _, _, cx| {
            cx.stop_propagation();
            this.reveal(&folder, cx)
        })))
        .child(ButtonSize::SMALL.button((key, 1usize), "Open in editor", false).on_click(cx.listener(move |this, _, _, cx| {
            cx.stop_propagation();
            this.open_fork_in_editor(&project, &name, cx)
        })))
}

/// A fork coop could not read: its reason, what coop's fork list still says about the fork, and
/// ways to look inside, since nothing here can say what discarding it loses.
fn fork_unread(project: &Project, f: &Fork, why: &str, cx: &mut Context<Shell>) -> Div {
    let fact = |label: &str, value: Div| {
        div()
            .h(px(34.))
            .px(px(theme::SPACE_16))
            .flex()
            .items_center()
            .gap(px(theme::SPACE_12))
            .border_t_1()
            .border_color(theme::rule())
            .child(div().w(px(150.)).flex_none().text_color(theme::muted()).child(label.to_string()))
            .child(value.flex_1().min_w_0().text_color(theme::text()))
    };
    div().flex_1().min_h_0().p(px(theme::SPACE_20)).flex().flex_col().gap(px(theme::SPACE_16)).child(notice(Tone::Warn, "co:op could not read this fork", why.to_string())).child(
        panel()
            .flex()
            .flex_col()
            .overflow_hidden()
            .child(fact(
                "Changed lines",
                if f.added + f.removed > 0 {
                    div()
                        .flex()
                        .gap(px(theme::SPACE_8))
                        .child(num(format!("+{}", fmt_count(f.added.into()))).text_color(theme::success()))
                        .child(num(format!("−{}", fmt_count(f.removed.into()))).text_color(theme::danger()))
                } else {
                    div().child("None reported")
                },
            ))
            .child(fact(UNSAVED_EDITS, div().child(if f.uncommitted { "Yes" } else { "No" })))
            .when_some(f.updated_at, |d, at| d.child(fact("Last change", div().child(ago("fork-last-change", at)))))
            .child(fact("Folder", div().font_family(MONO).type_sm().clipped_path(f.path.clone())))
            .child(
                div().px(px(theme::SPACE_16)).py(px(theme::SPACE_12)).flex().border_t_1().border_color(theme::rule()).child(look_buttons("unread", project, f, cx)),
            ),
    )
}

/// What a header button says while the confirm card under it waits for an answer.
pub const CONFIRM_BELOW: &str = "Confirm below or press Escape";

const FORK_EDITS: &str = "Save the edits you want to merge.";

/// A review's warnings a person should look at. That the project has no checks is a setting, not
/// a warning about this fork: the Checks tab says it once, on its own row.
fn flagged(r: &ForkReview) -> impl Iterator<Item = &(String, String)> {
    r.warnings.iter().filter(|w| !w.0.contains("No project checks"))
}

/// What stops a merge coop refused for the project folder's uncommitted edits: the title names how
/// many files, the detail names them and what to do. A loop at work there is its own reason.
fn refusal_words(project: &str, files: &[String], looping: bool) -> (String, String) {
    let title = match files.len() {
        0 => format!("Merge paused: {project} has {}", UNSAVED_EDITS.to_lowercase()),
        1 => format!("Merge paused: 1 file changed in {project}"),
        n => format!("Merge paused: {n} files changed in {project}"),
    };
    let named = match files {
        [] => "The project folder has edits that are not saved.".to_string(),
        [a] => format!("{a} has edits that are not saved."),
        [a, b] => format!("{a} and {b} have edits that are not saved."),
        [a, b, rest @ ..] => format!("{a}, {b} and {} more have edits that are not saved.", rest.len()),
    };
    let loop_edits = if looping { " A loop works in this folder, so some edits can be its own." } else { "" };
    (title, format!("{named} Save or discard them, then merge again.{loop_edits}"))
}

fn checks_tab(
    shell: &Shell,
    project: &Project,
    f: &Fork,
    review: Option<&ForkReview>,
    into: &str,
    looping: bool,
    fix_in_header: bool,
    cx: &mut Context<Shell>,
) -> Div {
    // Asked before the run's state is held below: asking takes the same lock.
    let op_running = shell.op_running();
    let head = review.and_then(|r| r.commits.first()).map(|c| c.0.as_str()).unwrap_or_default();
    let fix = (f.state != "conflict").then(|| failed_check(shell, &project.name, f, head)).flatten();
    let run = displayed_run(shell, &project.name, f, head);
    let mut guard = run.as_ref().map(|op| op.state.lock().unwrap_or_else(|e| e.into_inner()));
    let read = guard.as_mut().map_or_else(|| Arc::new(CheckRead::not_run()), |state| state.read());
    let none: Vec<String> = Vec::new();
    type Output<'a> = (&'a Vec<String>, &'a [f64], Option<i32>, Option<f64>);
    let (lines, at, exit, ended): Output<'_> = match &guard {
        Some(state) => (&state.lines, &state.at, state.exit, state.ended),
        None => (&none, &[], None, None),
    };
    let merge = run.as_ref().is_some_and(|op| op.kind == OpKind::Merge);
    let stale = (run.is_none() || exit.is_some()) && checks_changed(f, head, run.as_deref());
    // A merge coop refused for the checkout: nothing ran, and these files are why. The steps
    // still show below it, not run.
    let refused = run.as_ref().is_some_and(|op| refused_for_checkout(op, exit));
    let refusal = refused.then(|| {
        let files = guard.as_ref().map(|s| s.checkout.as_slice()).unwrap_or_default();
        let clean = files.is_empty() && guard.as_ref().is_some_and(|s| s.checkout_reviewed);
        if clean {
            return div()
                .mx(px(theme::SPACE_20))
                .mb(px(theme::SPACE_12))
                .flex()
                .items_center()
                .gap(px(theme::SPACE_8))
                .type_base()
                .child(icon(Glyph::Passed, theme::ICON_SM, theme::success()))
                .child("The project folder has no unsaved edits.");
        }
        let (title, detail) = refusal_words(&project.name, files, looping);
        div().mx(px(theme::SPACE_20)).mb(px(theme::SPACE_12)).flex().flex_col().child(
            notice(Tone::Warn, title, detail).items_center().child(checkout_button("merge-checkout", &project.name, None, cx)),
        )
    });

    // The project's checks, one row each: as this window's run read them, else as the fork's last
    // review or merge left them, else as coop lists them for a merge. A check the run has not
    // reached yet still shows, not run.
    let last = if run.is_none() { f.last_checks.as_ref() } else { None };
    let listed = if !project.checks.is_empty() {
        project.checks.clone()
    } else {
        review.and_then(|r| r.checks.as_ref()).map(|c| c.list.clone()).unwrap_or_default()
    };
    let mut checks: Vec<Check> = if run.is_some() { read.checks.clone() } else { last.map(|l| l.list.clone()).unwrap_or_default() };
    // A finished run of other checks than the project has now says nothing about these.
    let same = |ran: &[Check]| ran.len() <= listed.len() && ran.iter().zip(&listed).all(|(a, b)| a.name == b.name && a.command == b.command);
    let edited = !project.checks.is_empty() && !checks.is_empty() && !same(&checks) && (run.is_none() || exit.is_some());
    if edited {
        checks.clear();
    }
    for check in listed.into_iter().skip(checks.len()) {
        checks.push(check);
    }
    let unset = checks.is_empty()
        && (review.is_some_and(|r| {
            r.warnings.iter().map(|w| &w.0).chain(r.notes.iter()).any(|n| n.contains("No project checks are configured"))
        }) || read.gate == StepState::Attention);
    // coop recorded the fork's last run as a conflict, and the fork is still what it ran on.
    let conflicted = read.conflict || (last.is_some() && recorded_conflict(f, head));
    // Where they conflict: this window's run says, else the recorded run it still stands for.
    let conflict_files: Vec<String> = if read.conflict {
        read.conflict_files.clone()
    } else {
        last.filter(|l| l.conflict && conflicted).map(|l| l.conflict_files.clone()).unwrap_or_default()
    };
    // How long a check took: coop's own figure, else the time between the lines around it.
    let took = |c: &Check| check_took(c, at, ended);
    let check_says = |c: &Check| match c.state {
        StepState::NotRun if conflicted => format!("Did not run because the fork conflicts with {into}."),
        StepState::NotRun if run.is_some() && exit.is_none() => "Waiting for the checks before it".to_string(),
        StepState::NotRun if run.is_some() => "Did not run.".to_string(),
        StepState::NotRun => "Not run yet. The checks also run when you merge.".to_string(),
        StepState::Running => format!("Running for {}", lasted(took(c))),
        StepState::Passed => format!("Passed in {}", lasted(took(c))),
        StepState::Failed => failed_says(c, took(c)),
        StepState::Attention => String::new(),
    };
    let (rebase, rebase_says) = rebase_step(f, last, &read, conflicted, refused, into);
    let conflict = f.state == "conflict";
    let flagged: Vec<&(String, String)> = review.map(|r| flagged(r).collect()).unwrap_or_default();
    let (flag_state, flag_says) = match (review, flagged.len()) {
        (None, _) => (StepState::NotRun, "Reading the fork…".to_string()),
        (_, 0) => (StepState::Passed, "Nothing risky found.".to_string()),
        (_, 1) => (StepState::Attention, flagged[0].0.clone()),
        (_, n) => (StepState::Attention, format!("{n} notes: {}", flagged[0].0)),
    };
    let uncommitted =
        shell.fork_count().and_then(Result::ok).map_or_else(|| f.uncommitted || review.is_some_and(|r| r.uncommitted), |n| n > 0);
    let (left_state, left_says) =
        if uncommitted { (StepState::Attention, FORK_EDITS) } else { (StepState::Passed, "Every edit in the fork is saved.") };

    // The step whose output shows: the one clicked, else the first failed check, else the last
    // check that has printed.
    let ran = run.is_some();
    let printed = |c: &Check| ran && !edited && (c.state != StepState::NotRun || !c.lines.is_empty());
    let scroll = shell.scroll_on("check-log", &shell.log_scroll);
    let source = |step: &str| {
        let mut key = DefaultHasher::new();
        (&project.name, &f.name, run.as_ref().map(|op| op.started), step).hash(&mut key);
        key.finish()
    };
    // A later check can start while someone is selecting the previous output.
    let paused = scroll.paused_source().and_then(|held| {
        std::iter::once("rebase".to_owned()).chain((0..checks.len()).map(|i| format!("check:{i}"))).find(|key| source(key) == held)
    });
    let picked = shell.step.clone().or(paused).unwrap_or_else(|| {
        let failed = checks.iter().position(|c| c.state == StepState::Failed);
        failed.or_else(|| checks.iter().rposition(&printed)).map(|i| format!("check:{i}")).unwrap_or_else(|| "rebase".into())
    });
    let changed_since = stale && !conflict;
    let row = |key: String, state: StepState, name: String, chip: Option<String>, says: String, action: Option<Stateful<Div>>, has_output: bool| {
        // A failed step is picked even when no output of it was kept.
        let on = picked == key && (has_output || state == StepState::Failed);
        let first = key == "rebase";
        action_if(SharedString::from(key.clone()), has_output)
            .flex_none()
            .min_h(px(52.))
            .px(px(theme::SPACE_16))
            .py(px(theme::SPACE_8))
            .flex()
            .items_center()
            .gap(px(theme::SPACE_12))
            .when(!first, |d| d.border_t_1().border_color(theme::rule()))
            .when(on, |d| d.bg(theme::wash_selected()))
            .when(has_output, |d| {
                d.when(!on, |d| d.hover(|s| s.bg(theme::wash_hover()))).on_click(cx.listener(move |this, _, _, cx| {
                    this.step = Some(key.clone());
                    cx.notify();
                }))
            })
            .child(div().size(px(theme::ICON_MD)).flex_none().child(step_mark(state)))
            .child(
                div()
                    .flex_1()
                    .min_w_0()
                    .flex()
                    .flex_col()
                    .gap(px(theme::SPACE_1))
                    .child(
                        div()
                            .flex()
                            .items_center()
                            .gap(px(theme::SPACE_8))
                            .child(div().flex_none().font_weight(FontWeight::MEDIUM).text_color(theme::text()).child(name))
                            .when_some(chip, |d, c| {
                                d.child(
                                    div()
                                        .min_w_0()
                                        .px(px(theme::SPACE_6))
                                        .rounded(px(theme::RADIUS_4))
                                        .bg(theme::fill_control())
                                        .font_family(MONO)
                                        .type_xs()
                                        .text_color(theme::body())
                                        .clipped(c),
                                )
                            }),
                    )
                    .child(
                        div()
                            .type_base()
                            .text_color(if first && changed_since {
                                // Out of date: it waits for the person to run the checks again.
                                theme::attention()
                            } else if matches!(state, StepState::Failed | StepState::Attention) {
                                step_color(state)
                            } else {
                                theme::muted()
                            })
                            .clipped(says),
                    ),
            )
            // A step's own button sits before the arrow that opens its output.
            .children(action.map(|a| a.flex_none()))
            .when(has_output, |d| d.child(icon(Glyph::GoTo, theme::ICON_SM, if on { theme::text() } else { theme::glyph_idle() })))
    };
    // Why the checks cannot run now, when they cannot. The button says it under the pointer.
    let held: Option<String> = if op_running {
        Some("Another command is running. Wait for it to finish.".into())
    } else if f.running {
        Some("This fork is running. Stop it first.".into())
    } else {
        match review {
            None => Some("Still reading the fork.".into()),
            Some(r) if !r.failed.is_empty() => Some(format!("co:op could not read this fork: {}", r.failed)),
            Some(r) if r.commits.is_empty() => Some("This fork has no commits to check.".into()),
            Some(_) => None,
        }
    };
    let mut run_checks = Some(match held {
        Some(why) => idle_button("fork-checks", "Run checks", why),
        // The header holds the page's one filled button; this one repeats it beside the results.
        None => checks_button("fork-checks", false, cx),
    });
    // Results that no longer match the fork get no notice: the first row says so in its line.
    // When the rows' results are from, said at the end of the first row's line.
    let short = |id: &str| id.chars().take(8).collect::<String>();
    let on = |id: &str| if id.is_empty() { String::new() } else { format!(" on {}", short(id)) };
    let when = match (&run, last) {
        (Some(op), _) => Some(format!("{} {}{}.", if exit.is_none() { "Started" } else { "Checked" }, fmt_ago(op.started), on(&op.basis))),
        (None, Some(l)) => l.at.map(|at| format!("Checked {}{}{}.", if l.kind == "merge" { "in a merge " } else { "" }, fmt_ago(at), on(&l.commit))),
        (None, None) => None,
    };
    let rebase_says = match when {
        Some(when) if changed_since => format!("Not run since the fork changed. Last {}", when.replacen("Checked", "checked", 1)),
        None if changed_since => "Not run since the fork changed.".to_string(),
        Some(when) => format!("{rebase_says} {when}"),
        None => rebase_says,
    };
    // Results older than the fork are not a pass: the first row takes the mark its amber line has.
    let rebase = if changed_since && rebase == StepState::Passed { StepState::Attention } else { rebase };
    // The button sits in the checks' own row, or in the first row of a project with no check.
    let in_row = |b: Stateful<Div>| b.h(px(26.)).flex_none();
    let mut steps = panel().mx(px(theme::SPACE_20)).flex_none().flex().flex_col().overflow_hidden().child(row(
        "rebase".into(),
        rebase,
        fits_on(into),
        None,
        rebase_says,
        if checks.is_empty() { run_checks.take().map(in_row) } else { None },
        ran,
    ));
    if exit.is_none()
        && let Some(op) = run.as_ref()
    {
        let quiet = at.last().map_or_else(|| elapsed(op.started), |at| (now() - at).max(0.) as u64);
        if quiet >= 90 {
            steps = steps.child(notice(
                Tone::Warn,
                format!("No output for {}", fmt_dur(quiet)),
                "Open the running step to see its output. co:op keeps waiting.",
            ));
        }
    }
    // The project's checks are one row: the buttons act on all of them, and a line under it is one
    // check with its own output. The editor takes the lines' place.
    let editor = super::project_settings::fork_editor(shell, &project.name, &f.name, cx);
    let edit = |label: &'static str, cx: &Context<Shell>| {
        let (at, fork) = (project.name.clone(), f.name.clone());
        in_row(button("checks-edit", label, false))
            .tipped("The checks every fork of this project runs before it merges")
            .on_click(cx.listener(move |this, _, _, cx| {
                cx.stop_propagation();
                this.open_settings_form(&at, super::project_settings::Place::Fork(fork.clone()), cx);
            }))
    };
    let actions = || div().id("checks-actions").flex().flex_none().items_center().gap(px(theme::SPACE_8));
    let count = |state: StepState| checks.iter().filter(|c| c.state == state).count();
    let (passed, failed) = (count(StepState::Passed), count(StepState::Failed));
    let (state, says) = if editor.is_some() {
        (StepState::NotRun, format!("Every fork of {} runs these before it merges.", project.name))
    } else if checks.is_empty() {
        (StepState::NotRun, "None are set up, so a merge runs none.".to_string())
    } else if count(StepState::Running) > 0 {
        (StepState::Running, format!("Running, {} of {} done", passed + failed, checks.len()))
    } else if failed > 0 {
        (StepState::Failed, if passed > 0 { format!("{failed} failed, {passed} passed") } else { format!("{failed} failed") })
    } else if passed == checks.len() {
        (StepState::Passed, format!("{passed} passed in {}", lasted(checks.iter().map(|c| took(c).floor()).sum())))
    } else {
        // Not run, or stopped part way: the first check that did not run says why.
        (StepState::NotRun, checks.iter().find(|c| c.state == StepState::NotRun).map(&check_says).unwrap_or_default())
    };
    if editor.is_some() || unset || !checks.is_empty() {
        let buttons = match (&editor, checks.is_empty()) {
            (Some(_), _) => None,
            (None, true) => Some(actions().child(edit("Add checks", cx)).child(in_row(super::project_settings::ask_button("ask-checks", shell, &project.name, ButtonSize::REGULAR, cx)))),
            (None, false) => Some(
                actions()
                    .children(fix.as_ref().filter(|_| !fix_in_header).map(|failed| in_row(fix_button("check-fix", shell, &project.name, f, failed, false, cx))))
                    .child(edit("Edit", cx))
                    .children(run_checks.take().map(in_row)),
            ),
        };
        let (editing, fields) = editor.unzip();
        steps = steps.child(row("gate".into(), state, "Project checks".into(), None, says, buttons, false).children(editing));
        let inset = theme::SPACE_16 + theme::ICON_MD + theme::SPACE_12;
        if let Some(fields) = fields {
            steps = steps.child(fields.pl(px(inset)).pr(px(theme::SPACE_16)).pb(px(theme::SPACE_16)));
        } else if !checks.is_empty() {
            let mut lines = div().flex().flex_col().pl(px(inset - theme::SPACE_8)).pr(px(theme::SPACE_8)).pb(px(theme::SPACE_8));
            for (i, c) in checks.iter().enumerate() {
                let (key, opens) = (format!("check:{i}"), printed(c));
                let on = picked == key && (opens || c.state == StepState::Failed);
                let short = match c.state {
                    StepState::Passed => lasted(took(c)),
                    StepState::NotRun if run.is_some() && exit.is_none() => "Waiting".to_string(),
                    StepState::NotRun if run.is_some() => "Did not run".to_string(),
                    StepState::NotRun | StepState::Attention => String::new(),
                    StepState::Running | StepState::Failed => check_says(c),
                };
                lines = lines.child(
                    action_if(SharedString::from(key.clone()), opens)
                        .min_h(px(36.))
                        .px(px(theme::SPACE_8))
                        .flex()
                        .items_center()
                        .gap(px(theme::SPACE_8))
                        .rounded(px(theme::RADIUS_8))
                        .when(on, |d| d.bg(theme::wash_selected()))
                        .when(opens, |d| {
                            d.when(!on, |d| d.hover(|s| s.bg(theme::wash_hover()))).on_click(cx.listener(move |this, _, _, cx| {
                                this.step = Some(key.clone());
                                cx.notify();
                            }))
                        })
                        .child(div().flex_none().child(line_mark(c.state)))
                        .when(!c.name.is_empty(), |d| {
                            d.child(div().flex_none().type_base().font_weight(FontWeight::MEDIUM).text_color(theme::text()).child(c.name.clone()))
                        })
                        .child(
                            div()
                                .min_w_0()
                                .px(px(theme::SPACE_6))
                                .rounded(px(theme::RADIUS_4))
                                .bg(theme::fill_control())
                                .font_family(MONO)
                                .type_xs()
                                .text_color(theme::body())
                                .clipped(c.command.clone()),
                        )
                        .child(div().flex_1())
                        .child(div().flex_none().type_sm().text_color(if c.state == StepState::Failed { theme::danger() } else { theme::muted() }).child(short))
                        .child(div().size(px(theme::ICON_SM)).flex_none().when(opens, |d| {
                            d.child(icon(Glyph::GoTo, theme::ICON_SM, if on { theme::text() } else { theme::glyph_idle() }))
                        })),
                );
            }
            steps = steps.child(lines);
        }
    }
    let steps =
        steps.child(row("flags".into(), flag_state, "Changes that need your review".into(), None, flag_says, None, false)).child(
            row("left".into(), left_state, format!("{UNSAVED_EDITS} in this fork"), None, left_says.to_string(), None, false)
                .when(uncommitted, |d| d.child(look_buttons("left", project, f, cx))),
        );

    let output = if output_not_kept(ran, last) {
        // coop kept no output of that run: one line, not an empty frame.
        div().mx(px(theme::SPACE_20)).mt(px(theme::SPACE_12)).type_base().text_color(theme::muted()).child("This run’s output was not kept. Run checks to see it again.")
    } else if !ran && !conflict_files.is_empty() {
        // The recorded run stopped at a conflict: its files are what there is to show.
        well().mt(px(theme::SPACE_12)).child(conflict_files_list(shell, into, &conflict_files))
    } else if !ran {
        div()
    } else {
        let check = picked.strip_prefix("check:").and_then(|i| i.parse::<usize>().ok()).and_then(|i| checks.get(i));
        let (name, state, shown): (String, StepState, Vec<&String>) = match check {
            Some(c) if c.lines.is_empty() => (c.title(), c.state, c.output.iter().collect()),
            Some(c) => (c.title(), c.state, lines[c.lines.start.min(lines.len())..c.lines.end.min(lines.len())].iter().collect()),
            None => {
                // Everything coop itself printed, around the checks' own output.
                let marker = read.gate_lines.start.min(lines.len());
                (
                    if merge { "Merge".into() } else { fits_on(into) },
                    read.rebase,
                    lines[..marker].iter().chain(lines[read.gate_lines.end.min(lines.len())..].iter()).collect(),
                )
            }
        };
        let word = match state {
            StepState::NotRun => "Not run",
            StepState::Running => "Running",
            StepState::Passed => "Passed",
            StepState::Failed => "Failed",
            StepState::Attention => "Needs a look",
        };
        well()
            .mt(px(theme::SPACE_12))
            .child(
                div()
                    .flex_none()
                    .h(px(38.))
                    .px(px(theme::SPACE_16))
                    .flex()
                    .items_center()
                    .gap(px(theme::SPACE_12))
                    .border_b_1()
                    .border_color(theme::rule())
                    .child(div().size(px(theme::ICON_MD)).flex_none().child(step_mark(state)))
                    .child(div().min_w_0().font_family(MONO).type_sm().text_color(theme::text()).clipped(name))
                    .child(status(word, step_color(state)))
                    .when(check.is_some_and(|c| c.truncated && c.lines.is_empty()), |d| {
                        d.child(div().type_sm().text_color(theme::muted()).child("the end of its output"))
                    })
                    .child(div().flex_1())
                    .when_some(exit.filter(|code| *code != 0), |d, code| {
                        d.child(num(format!("exit {code}")).type_sm().text_color(theme::muted()))
                    }),
            )
            .child(if shown.is_empty() && check.is_none() && conflicted && !conflict_files.is_empty() {
                conflict_files_list(shell, into, &conflict_files).into_any_element()
            } else if shown.is_empty() && check.is_none() && conflicted {
                // A coop from before it listed the files.
                blank(&format!("The fork’s commits do not apply on {into}"), "co:op does not report which files conflict.").into_any_element()
            } else if shown.is_empty() {
                blank(if ran && exit.is_none() { "No output yet" } else { "This step printed nothing" }, "").into_any_element()
            } else {
                let count = shown.len();
                console(shell, cx, "check-log", &scroll, shown.into_iter(), count, source(&picked)).into_any_element()
            })
    };
    div()
        .flex_1()
        .min_h_0()
        .flex()
        .flex_col()
        .child(
            div()
                .id("fork-check-steps")
                .min_h_0()
                .max_h(relative(0.67))
                .overflow_y_scroll()
                .children(refusal)
                // Room above the rows, which the line that stood here gave.
                .child(steps)
                .when_some(review.filter(|r| r.reviewed.len() > 1), |d, r| {
                    d.child(
                        panel()
                            .mx(px(theme::SPACE_20))
                            .mt(px(theme::SPACE_12))
                            .bg(theme::bg())
                            .child(panel_head("Agent notes", div()))
                            .child(div().px(px(theme::SPACE_16)).pb(px(theme::PAD_CARD)).child(agent_notes(&r.reviewed[1..], true))),
                    )
                })
                .scrolled(&shell.scroll("fork-check-steps")),
        )
        .child(output)
}

/// What happened to a fork: what this window did to it, newest first, and
/// under that the fork's own loop output.
fn fork_activity(shell: &Shell, w: &World, project: &Project, f: &Fork, cx: &mut Context<Shell>) -> Div {
    type Activity = (SystemTime, Glyph, bool, Hsla, String, String, Option<Tab>);
    let mut events: Vec<Activity> = Vec::new();
    if let Some(op) = shell.check_run(&project.name, &f.name) {
        let mut state = op.state.lock().unwrap_or_else(|e| e.into_inner());
        let read = state.read();
        let what = if op.kind == OpKind::Merge { "The merge" } else { "The checks" };
        // Still running: the work's own motion, the merge's flow or the checks' turning ring.
        let work = if op.kind == OpKind::Merge { Glyph::Merged } else { Glyph::Loading };
        let (glyph, running, color, word) = match state.exit {
            None => (work, true, theme::working(), "are running"),
            Some(0) => (Glyph::Passed, false, theme::success(), "passed"),
            Some(_) => (Glyph::Failed, false, theme::danger(), "failed"),
        };
        let word = if op.kind == OpKind::Merge { word.replace("are running", "is running") } else { word.to_string() };
        let ran: Vec<&str> = read.checks.iter().map(|c| if c.name.is_empty() { c.command.as_str() } else { c.name.as_str() }).collect();
        events.push((op.started, glyph, running, color, format!("{what} {word}"), ran.join(", "), Some(Tab::Checks)));
    }
    events.sort_by_key(|item| std::cmp::Reverse(item.0));

    // The conversation with the fork's agent. The loop's output has a tab of its own.
    let thread = shell.fork_thread(&project.name, &f.name);
    let log = match thread.as_ref().filter(|t| !t.is_empty() || t.state() != crate::acp::State::Off) {
        None => div()
            .flex_1()
            .min_h_0()
            .flex()
            .flex_col()
            .child(blank("No conversation yet", "")),
        Some(t) => {
            let rev = t.rev();
            shell.scroll("fork-thread").follow_chat(&shell.fork_follow, shell.fork_drawn.replace(rev) != rev);
            div().flex_1().min_h_0().flex().flex_col().child(
                div()
                    .id("fork-thread")
                    .flex_1()
                    .min_h_0()
                    .overflow_y_scroll()
                    .on_scroll(cx.listener(|this, e: &gpui::ScrollEvent, _, _| {
                        let handle = this.scroll("fork-thread").handle;
                        let dy = f32::from(e.delta.pixel_delta(px(16.)).y);
                        let at_end = f32::from(handle.offset().y) + dy <= -f32::from(handle.max_offset().y) + 24.0;
                        this.fork_follow.set(dy <= 0.0 && at_end);
                    }))
                    .px(px(theme::SPACE_28))
                    .pt(px(theme::SPACE_6))
                    .pb(px(theme::SPACE_16))
                    .child(div().w_full().max_w(px(READING_W)).mx_auto().child(super::tasks::said(shell, w, t, &shell.fork_input, cx)))
                    .scrolled(&shell.scroll("fork-thread")),
            )
        }
    };
    // Under it, the place to write to the agent. Comments not yet sent go with the message.
    let pending = shell.open_comments().iter().filter(|c| c.unsent()).count();
    let to = crate::queue::To::Fork(project.name.clone(), f.name.clone());
    let editing = shell.queues.editing(&to).is_some();
    let typed = !shell.fork_input.read(cx).content.trim().is_empty() || (!editing && shell.has_answers(thread.as_ref(), cx));
    let composer = div()
        .id("fork-composer")
        .flex_none()
        .w_full()
        .max_w(px(956.))
        .mx_auto()
        .px(px(theme::SPACE_28))
        .mt(px(theme::SPACE_6))
        .mb(px(theme::SPACE_12))
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_6))
        // A file dropped here is named in the message, as under a task.
        .on_drop(cx.listener(|this, dropped: &gpui::ExternalPaths, _, cx| this.attach_files(dropped.paths().to_vec(), 2, cx)))
        .child({
            // Who answers, how full its context is, and the arrows.
            div()
                .h(px(28.))
                .flex()
                .items_center()
                .gap(px(theme::SPACE_8))
                .child(crate::pieces::run_pickers(shell, w, 2, project.path.clone(), cx))
                .children(thread.as_ref().and_then(|t| shell.context_meter("context-fork", t, cx)))
                .children(crate::pieces::agent_stop("fork-agent-rest", thread.clone(), cx))
                .children(thread.as_ref().and_then(crate::pieces::plan_mark))
                .child(div().flex_1())
                .children(shell.talk_steps(
                    true,
                    thread.as_ref().is_some_and(|t| t.has_you()),
                    cx,
                ))
        })
        .when(pending > 0 && !editing, |d| {
            d.child(
                div()
                    .flex()
                    .items_center()
                    .gap(px(theme::SPACE_6))
                    .type_sm()
                    .text_color(theme::muted())
                    .child(icon(Glyph::Comment, theme::ICON_SM, theme::muted()))
                    .child(if pending == 1 {
                        "1 comment goes with this message".to_string()
                    } else {
                        format!("{pending} comments go with this message")
                    }),
            )
        })
        .children(super::tasks::queued(shell, to, cx))
        .child(div().relative().children(crate::ui::suggest_list(shell, 2, cx)).child(crate::pieces::message_box(
            shell.message_tools(2, cx),
            shell.fork_input.clone(),
            editing,
            thread.as_ref().is_some_and(|t| t.busy()),
            if editing { typed } else { (typed || pending > 0) && !shell.fork_loop_runs(&project.name, f) },
            if shell.fork_loop_runs(&project.name, f) {
                "This fork’s loop is running. Its agent takes a message once it stops."
            } else {
                "Type a message first."
            },
            cx.listener(|this, _: &gpui::ClickEvent, _, cx| this.send_fork(cx)),
            cx.listener(|this, _: &gpui::ClickEvent, _, cx| this.stop_fork_thread(cx)),
        )));

    div()
        .flex_1()
        .min_h_0()
        .flex()
        .flex_col()
        .when(!events.is_empty(), |d| {
            d.child(panel().mx(px(theme::SPACE_20)).mb(px(theme::SPACE_12)).flex_none().flex().flex_col().children(events.into_iter().enumerate().map(
                |(i, (at, glyph, running, color, title, detail, tab))| {
                    div()
                        .id(("event", i))
                        .h(px(38.))
                        .px(px(theme::SPACE_16))
                        .flex()
                        .items_center()
                        .gap(px(theme::SPACE_12))
                        .when(i > 0, |d| d.border_t_1().border_color(theme::rule()))
                        .child(if running {
                            charts::working(glyph, theme::ICON_MD, color).into_any_element()
                        } else {
                            icon(glyph, theme::ICON_MD, color).into_any_element()
                        })
                        .child(div().flex_none().font_weight(FontWeight::MEDIUM).text_color(theme::text()).child(title))
                        .when(!detail.is_empty(), |d| {
                            d.child(div().min_w_0().type_base().text_color(theme::muted()).clipped(detail))
                        })
                        .child(div().flex_1())
                        .child(ago(("event-at", i), at).flex_none().type_sm().text_color(theme::muted()))
                        // The row stays here. Its link names the tab that holds the rest.
                        .when_some(tab, |d, tab| {
                            let label = match tab {
                                Tab::Checks => "Open checks",
                                Tab::Files => "Open changes",
                                _ => "Open comments",
                            };
                            // Comments live under their lines in the diff: the link goes to the first one.
                            let first =
                                shell.open_comments().iter().find(|c| c.open()).or(shell.open_comments().first()).and_then(|c| c.row);
                            d.child(
                                ButtonSize::SMALL
                                    .ghost(("event-open", i), label, false)
                                    .child(icon(Glyph::GoTo, theme::ICON_SM, theme::muted()))
                                    .on_click(cx.listener(move |this, _, _, cx| {
                                        match (tab, first) {
                                            (Tab::Activity, Some(row)) => show_row(this, row),
                                            (Tab::Activity, None) => this.show_committed_files(),
                                            _ => this.tab = tab,
                                        }
                                        cx.notify();
                                    })),
                            )
                        })
                },
            )))
        })
        .child(log)
        .child(composer)
}

/// What the fork's loop printed, newest at the end.
fn fork_output(shell: &Shell, w: &World, project: &Project, f: &Fork, cx: &mut Context<Shell>) -> Div {
    let (lines, total, loaded) = if w.demo {
        let lines = demo::fork_log(w, &project.name, &f.name);
        let total = lines.len();
        (lines, total, true)
    } else {
        match shell.fork_tail.as_ref().filter(|t| t.container == f.name && t.role == project.name) {
            Some(tail) => {
                let lines = tail.lines.lock().unwrap_or_else(|e| e.into_inner());
                (lines.clone(), tail.completed.load(Ordering::Relaxed), tail.loaded.load(Ordering::Relaxed))
            }
            None => (Vec::new(), 0, false),
        }
    };
    let log =
        well()
            .child(
                div()
                    .flex_none()
                    .h(px(38.))
                    .px(px(theme::SPACE_16))
                    .flex()
                    .items_center()
                    .gap(px(theme::SPACE_12))
                    .border_b_1()
                    .border_color(theme::rule())
                    .child(
                        div()
                            .flex_none()
                            .type_lg()
                            .font_weight(FontWeight::SEMIBOLD)
                            .text_color(theme::text())
                            .child("The fork’s loop output"),
                    )
                    .child(div().flex_1())
                    .when(f.detached, |d| {
                        d.child(standing_status(f.standing()))
                }),
        )
        .child(if !loaded {
            shell.loading_state("Reading the fork’s log…").into_any_element()
        } else if lines.iter().all(|l| l.trim().is_empty()) {
            blank("This fork has printed nothing", "").into_any_element()
        } else {
            console(shell, cx, "fork-log", &shell.scroll_on("fork-log", &shell.fork_tail_scroll), lines.iter(), total, 0).into_any_element()
        });
    div().flex_1().min_h_0().flex().flex_col().child(log)
}

// Only the face can be disabled. The menu still opens on a clean checkout.
fn split_action(
    face: Stateful<Div>,
    menu: &'static str,
    choices: Option<Stateful<Div>>,
    primary: bool,
    hint: &'static str,
    cx: &mut Context<Shell>,
) -> Div {
    let open = choices.is_some();
    let arrow = crate::controls::probe(ButtonSize::REGULAR.arrow(menu, primary, open), || format!("{menu} arrow"))
        .when(!open, |d| d.tipped(hint))
        .on_click(cx.listener(move |this, _, _, cx| this.toggle_run_menu(menu, "", cx)));
    split_button(face, arrow)
        .when_some(choices, |d, choices| d.child(gpui::deferred(choices.top(relative(1.)).right_0().below_gap(theme::SPACE_6)).with_priority(2)))
}

fn checkout_button(id: &'static str, project: &str, fork: Option<&str>, cx: &mut Context<Shell>) -> Stateful<Div> {
    let changes = button(id, super::checkout::TITLE, false);
    if let Some(name) = fork {
        changes.tipped(format!("Opens the edits in {name}")).on_click(cx.listener(|this, _, _, cx| this.show_fork_edits(true, cx)))
    } else {
        let name = project.to_owned();
        changes
            .tipped(format!("Opens the {name} project checkout"))
            .on_click(cx.listener(move |this, _, _, cx| this.open_checkout(&name, cx)))
    }
}

fn checkout_options(
    watch: Option<&super::checkout::Watch>,
    mode: Mode,
    project: &str,
    fork: Option<&str>,
    cx: &Context<Shell>,
) -> Vec<Stateful<Div>> {
    let history = if watch.is_some_and(|w| !w.history.is_empty()) {
        let name = project.to_owned();
        let in_fork = fork.is_some();
        menu_row("open-undo", None, super::checkout::DISCARDED.into(), None, false).tipped(super::checkout::RECOVERY_HINT).on_click(
            cx.listener(move |this, _, _, cx| {
                this.shut_run_menu(cx);
                if in_fork {
                    this.open_fork_history(cx);
                } else {
                    this.open_discard_history(&name, cx);
                }
            }),
        )
    } else {
        let why = if mode == Mode::Demo || watch.is_some_and(|w| w.history_loaded) {
            "No discarded changes in the last 7 days"
        } else {
            "Checking for discarded changes…"
        };
        disabled_menu_row("open-undo", super::checkout::DISCARDED, why)
    };
    let name = project.to_owned();
    let in_project = fork.is_none();
    let fork = fork.map(str::to_owned);
    let editor = menu_row("checkout-open", None, "Open in editor".into(), None, false)
        .tipped(format!("Opens {}", fork.as_ref().unwrap_or(&name)))
        .on_click(cx.listener(move |this, _, _, cx| {
            this.shut_run_menu(cx);
            if let Some(fork) = &fork {
                this.open_fork_in_editor(&name, fork, cx);
            } else {
                this.open_folder_in_editor(&name, cx);
            }
        }));
    // A fork's own Checks tab has the editor.
    let checks = in_project.then(|| {
        let name = project.to_owned();
        menu_row("edit-checks", None, "Edit checks".into(), None, false).tipped("The checks a fork runs before it merges").on_click(cx.listener(move |this, _, _, cx| {
            this.shut_run_menu(cx);
            this.open_settings_form(&name, super::project_settings::Place::Checks, cx);
        }))
    });
    [history, editor].into_iter().chain(checks).collect()
}

fn checkout_action(shell: &Shell, project: &str, fork: Option<&str>, cx: &mut Context<Shell>) -> Option<Div> {
    // A sample project has no watcher. Its clean branch offers the same simulated editor action as a sample fork.
    let watch = shell.checkout_watch.as_ref().filter(|w| w.for_checkout(project, fork));
    let choices = (shell.run_menu == Some("checkout-more")).then(|| {
        crate::pieces::menu_card("menu-checkout", theme::MENU_PICKER, cx).children(checkout_options(watch, shell.mode, project, fork, cx))
    });
    let id = "local-changes";
    // With no change and nothing discarded to bring back there is nothing to review: a project
    // offers its folder, which a fork has in its own menu.
    if !matches!(watch.and_then(|w| w.count), Some(Ok(1..) | Err(_))) && watch.is_none_or(|w| w.history.is_empty()) {
        let name = project.to_owned();
        return fork.is_none().then(|| {
            let face = crate::controls::probe(button("checkout-open", "Open in editor", false), || "branch open in editor")
                .tipped(format!("Opens {name}"))
                .on_click(cx.listener(move |this, _, _, cx| this.open_folder_in_editor(&name, cx)));
            split_action(face, "checkout-more", choices, false, "More checkout actions", cx)
        });
    }
    let changes = match watch.and_then(|w| w.count) {
        None => idle_button(id, super::checkout::TITLE, "Checking for changes…"),
        Some(Ok(0)) => idle_button(id, super::checkout::TITLE, "No uncommitted changes"),
        Some(result) => checkout_button(id, project, fork, cx)
            .gap(px(theme::SPACE_8))
            .when_some(result.ok(), |d, n| d.child(num(n.to_string()).text_color(theme::muted()))),
    };
    Some(split_action(changes, "checkout-more", choices, false, "More checkout actions", cx))
}

pub(super) fn project_branch(project: &str, branch: &str) -> Div {
    div()
        .flex()
        .items_end()
        .min_w_0()
        .gap(px(theme::SPACE_8))
        .child(
            header_text(div(), theme::SANS, theme::TEXT_MD, FontWeight::MEDIUM)
                .min_w_0()
                .when(!branch.is_empty(), |d| d.flex_none().max_w(px(140.)))
                .clipped(project.to_owned()),
        )
        .when(!branch.is_empty(), |d| d.child(branch_label(branch)))
}

/// The branch name in a project's branch header. It opens the branch menu: the local branches,
/// a new branch, and a delete, each naming its Git command.
fn branch_switcher(shell: &Shell, w: &World, project: &Project, b: &Branch, cx: &mut Context<Shell>) -> Div {
    let open = shell.run_menu == Some("branches");
    let busy = shell.branch_busy.as_deref() == Some(project.name.as_str());
    let name = project.name.clone();
    let face = crate::controls::probe(action("branch-name"), || "branch name")
        .min_w_0()
        .flex()
        .items_center()
        .gap(px(theme::SPACE_4))
        .px(px(theme::SPACE_4))
        .rounded(px(theme::RADIUS_6))
        .hover(|s| s.bg(theme::wash_control_hover()))
        .child(branch_label(&b.name).text_color(theme::body()))
        .child(icon(Glyph::OpensBelow, theme::ICON_SM, theme::muted()))
        .when(!open, |d| d.tipped(if busy { "A branch command is running" } else { "Switch to another branch, create one or delete one" }))
        .on_click(cx.listener(move |this, _, _, cx| this.toggle_branch_menu(&name, cx)));
    div().relative().min_w_0().flex().child(face).when(open, |d| {
        d.child(gpui::deferred(branch_menu(shell, w, project, b, cx).top(relative(1.)).left_0().below_gap(theme::SPACE_6)).with_priority(2))
    })
}

fn branch_menu(shell: &Shell, w: &World, project: &Project, b: &Branch, cx: &mut Context<Shell>) -> Stateful<Div> {
    use crate::git::BranchOp;
    const WIDTH: f32 = 380.;
    let card = crate::pieces::menu_card("menu-branches", WIDTH, cx);
    let Some(list) = shell.branch_list.as_ref().filter(|(p, _)| *p == project.name).map(|(_, list)| list.clone()) else {
        return card.child(crate::pieces::menu_head("Reading the branches…"));
    };
    let (moves, deletes) = (shell.branch_hold(w, project, true), shell.branch_hold(w, project, false));
    // One field finds a branch and names a new one: the list narrows to what is typed, and the
    // last row creates a branch of that name.
    let typed = shell.branch_new.read(cx).text().trim().to_string();
    let wanted = typed.to_lowercase();
    let rows = list.iter().enumerate().filter(|(_, branch)| wanted.is_empty() || branch.to_lowercase().contains(&wanted)).map(|(i, branch)| {
        let current = *branch == b.name;
        let (at, to) = (project.name.clone(), branch.clone());
        // The branch's mark: a tick on the one checked out, the branch glyph on the others.
        let mark = if current { icon(Glyph::Ticked, theme::ICON_SM, theme::cyan()) } else { icon(Glyph::Branch, theme::ICON_SM, theme::muted()) }.into_any_element();
        let row = match moves {
            _ if current => menu_item(("branch-row", i), false)
                .child(mark)
                .child(div().min_w_0().text_color(theme::text()).clipped(branch.clone()))
                .child(div().flex_1())
                .child(div().flex_none().font_family(crate::theme::SANS).type_sm().text_color(theme::muted()).child("checked out")),
            Some(why) => disabled_menu_row(("branch-row", i), branch.clone(), why).child(div().flex_1()),
            None => menu_row(("branch-row", i), Some(mark), branch.clone(), None, false)
                .tipped("Switches the checkout to this branch. Git refuses when your uncommitted changes would be overwritten.\nRuns git switch.")
                .on_click(cx.listener(move |this, _, _, cx| this.run_branch(&at, BranchOp::Switch(to.clone()), cx))),
        };
        let (at, gone) = (project.name.clone(), branch.clone());
        const DELETES: &str = "Deletes this branch. Never forced: Git keeps a branch whose commits are nowhere else.\nRuns git branch -d.";
        // Quiet until the pointer is on its row, as every row's own button is.
        // The project's main branch has no delete: every fork and worktree starts from it.
        let delete = (!current && !matches!(branch.as_str(), "main" | "master")).then(|| match deletes {
            Some(why) => IconSize::SMALL.button_if(("branch-delete", i), Glyph::Discard, DELETES, false, why),
            None => IconSize::SMALL.quiet(("branch-delete", i), Glyph::Discard, DELETES, "branch-row").on_click(cx.listener(move |this, _, _, cx| {
                cx.stop_propagation();
                this.ask_delete_branch(&at, &gone, cx)
            })),
        });
        let name = branch.clone();
        let row = crate::controls::probe(
            row.group("branch-row").font_family(MONO).children(delete.map(|d| crate::controls::probe(d, || format!("branch menu delete {name}")))),
            || format!("branch menu row {branch}"),
        );
        // The question about a delete is asked where it was pressed: the row opens into it.
        match shell.branch_delete.as_ref().filter(|a| a.project == project.name && a.branch == *branch) {
            Some(ask) => branch_delete_ask(shell, &project.name, ask, cx).into_any_element(),
            None => row.into_any_element(),
        }
    });
    let rows: Vec<gpui::AnyElement> = rows.collect();
    let found = rows.len();
    let create = (!typed.is_empty()).then(|| {
        let label = format!("Create {typed}");
        let from = format!("from {}", b.name);
        let plus = icon(Glyph::Add, theme::ICON_SM, theme::muted()).into_any_element();
        let row = match crate::ui::branches::new_branch_refusal(&typed, &list).or(moves) {
            Some(why) => disabled_menu_row("branch-create", label, why).child(div().flex_1()),
            None => {
                let (at, new) = (project.name.clone(), typed.clone());
                menu_row("branch-create", Some(plus), label, Some(from), false)
                    .tipped("Creates the branch at the current commit and switches to it.\nRuns git switch -c.")
                    .on_click(cx.listener(move |this, _, _, cx| this.run_branch(&at, BranchOp::Create(new.clone()), cx)))
            }
        };
        crate::controls::probe(row.font_family(MONO), || "branch menu create")
    });
    card.child(
        div()
            .px(px(theme::SPACE_8))
            .pt(px(theme::SPACE_8))
            .pb(px(theme::SPACE_6))
            .flex()
            .items_center()
            .gap(px(theme::SPACE_8))
            .child(icon(Glyph::Search, theme::ICON_SM, theme::muted()))
            .child(crate::controls::text_field(&shell.branch_new).flex_1().min_w_0().font_family(MONO)),
    )
    .child(div().h(px(1.)).flex_none().bg(theme::rule()))
    .child(crate::pieces::menu_rows("branch-rows").children(rows))
    .when(found == 0 && typed.is_empty(), |d| d.child(crate::pieces::menu_head("No branches")))
    .when(found == 0 && !typed.is_empty(), |d| d.child(crate::pieces::menu_head("No branch has that in its name")))
    .when_some(create, |d, row| d.child(div().my(px(theme::SPACE_4)).h(px(1.)).flex_none().bg(theme::rule())).child(row))
}

/// A branch's row in the menu while it asks before a delete: its commits are on no other local
/// branch. The name, the one fact that matters, and the two answers, in the row's own place.
fn branch_delete_ask(shell: &Shell, project: &str, ask: &crate::ui::branches::DeleteAsk, cx: &mut Context<Shell>) -> Div {
    let said = match ask.commits {
        0 => "Git could not say whether its commits are on another branch.".to_string(),
        1 => "1 commit is only on this branch.".to_string(),
        n => format!("{n} commits are only on this branch."),
    };
    let color = theme::danger();
    let (at, gone) = (project.to_string(), ask.branch.clone());
    div()
        .mx(px(theme::SPACE_4))
        .my(px(theme::SPACE_2))
        .pl(px(theme::SPACE_8))
        .pr(px(theme::SPACE_6))
        .py(px(theme::SPACE_6))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        .rounded(px(theme::RADIUS_6))
        .bg(theme::tint_bg(color))
        .child(icon(Glyph::Discard, theme::ICON_SM, color))
        .child(
            div()
                .id("branch-delete-said")
                .flex_1()
                .min_w_0()
                .flex()
                .flex_col()
                // The question in words, the branch's name alone in the face of what a person types.
                .child(
                    div()
                        .flex()
                        .min_w_0()
                        .type_base()
                        .font_weight(FontWeight::SEMIBOLD)
                        .text_color(theme::text())
                        .child(div().flex_none().child("Delete\u{a0}"))
                        .child(div().min_w_0().font_family(MONO).type_sm().line_height(px(theme::LINE_BASE)).font_weight(FontWeight::NORMAL).clipped(ask.branch.clone())) // shares the line box of the question
                        .child(div().flex_none().child("?")),
                )
                .child(div().type_sm().text_color(theme::body()).child(said))
                .tipped("Deletes the branch and the commits that are only on it.\nRuns git branch -D."),
        )
        .child(ButtonSize::SMALL.button("branch-delete-cancel", "Keep", false).track_focus(&shell.confirm_focus).on_click(cx.listener(|this, _, _, cx| {
            cx.stop_propagation();
            this.branch_delete = None;
            cx.notify();
        })))
        .child(
            crate::controls::probe(crate::controls::destroys(ButtonSize::SMALL.danger("branch-delete-go", "Delete"), "branch-delete-go"), || "branch delete go")
                .on_click(cx.listener(move |this, _, _, cx| this.run_branch(&at, crate::git::BranchOp::Destroy(gone.clone()), cx))),
        )
}

pub(super) fn branch_label(branch: &str) -> Div {
    div()
        .flex()
        .min_w_0()
        .items_center()
        .gap(px(theme::SPACE_6))
        .child(icon(Glyph::Branch, theme::ICON_SM, theme::muted()))
        .child(header_text(div(), MONO, theme::TEXT_SM, FontWeight::NORMAL).min_w_0().clipped(branch.to_owned()))
}

// Let the actions take their own row before they cover a project name or status.
/// Row 1 of every detail header, the same for a fork, a branch, a worktree, a commit and a pull
/// request: the icon box, the title and the actions. The actions sit at the icon box's height
/// whatever the title's lines, so the main button is in one place for every kind. Row 2, the facts,
/// and row 3, the tabs or a section title, follow it in the caller.
pub(super) fn review_heading(glyph: impl IntoElement, title: Div, actions: impl Into<Option<Div>>) -> Div {
    div()
        .flex()
        .flex_wrap()
        .items_start()
        .gap(px(theme::SPACE_12))
        .child(
            div()
                .flex()
                .flex_grow(1.)
                .flex_basis(px(265.))
                .min_w_0()
                .items_start()
                .gap(px(theme::SPACE_12))
                .child(
                    div()
                        .size(px(HEADING_ROW))
                        .flex_none()
                        .flex()
                        .items_center()
                        .justify_center()
                        .rounded(px(theme::RADIUS_8))
                        .bg(theme::fill_control())
                        .child(glyph),
                )
                .child(div().flex_1().min_w_0().min_h(px(HEADING_ROW)).flex().items_center().child(title)),
        )
        .when_some(actions.into(), |d, actions| {
            d.child(div().ml_auto().max_w_full().min_h(px(HEADING_ROW)).flex().items_center().child(actions.flex_wrap()))
        })
}

/// The height of a detail header's first row: its icon box, and the line its actions sit on.
const HEADING_ROW: f32 = 36.;

/// The width a detail header keeps for its second, neutral button left of the main one (a preview's
/// Start, Open or Stop), so a change of its label does not move the buttons beside it.
pub(super) const SECOND_PLACE: f32 = 116.;

/// The second, neutral button of a detail header in its place.
pub(super) fn second_place(button: impl IntoElement) -> Div {
    div().flex_none().min_w(px(SECOND_PLACE)).flex().justify_end().child(button)
}

pub(super) fn destination_title(
    shell: &Shell,
    glyph: gpui::Svg,
    hint: String,
    title: impl IntoElement,
    checks: Option<actions::Target>,
    cx: &Context<Shell>,
) -> Div {
    div()
        .flex()
        .max_w_full()
        .items_center()
        .gap(px(theme::SPACE_6))
        .child(div().id("destination-state").flex_none().flex().items_center().h(px(18.)).child(glyph).tipped(hint))
        .child(title)
        .when_some(checks, |d, summary| d.child(actions::badge(shell, "destination-actions", summary, true, cx)))
}

// Both sides of a route share a title baseline and a quieter line of detail.
// Let the destination shrink without stretching its hover targets.
fn review_route(name: impl IntoElement, detail: Div, destination: (Div, Div)) -> Div {
    let pair = |title: AnyElement, caption: Div| {
        div()
            .min_w_0()
            .flex()
            .flex_col()
            .items_start()
            .child(div().flex().items_end().max_w_full().h(px(24.)).child(title))
            .child(div().flex().items_center().max_w_full().h(px(20.)).type_sm().text_color(theme::muted()).child(caption))
    };
    div()
        .flex_1()
        .min_w_0()
        .flex()
        .items_center()
        .gap(px(theme::SPACE_16))
        .child(pair(name.into_any_element(), detail).max_w(relative(0.46)))
        .child(icon(Glyph::GoTo, theme::ICON_MD, theme::muted()))
        .child(pair(destination.0.into_any_element(), destination.1).flex_1())
}

fn confirm_removal(this: &mut Shell, _: &gpui::ClickEvent, _: &mut gpui::Window, cx: &mut Context<Shell>) {
    this.run_menu = None;
    this.confirm_merge = false;
    this.confirm_discard = true;
    cx.notify();
}

fn delete_locally(held: Option<&'static str>, cx: &Context<Shell>) -> Stateful<Div> {
    let label = "Delete locally…";
    if let Some(why) = held {
        return idle_button("delete-local", label, why);
    }
    button("delete-local", label, false)
        .text_color(theme::danger())
        .tipped("Shows what will be deleted on this Mac first. The remote stays unchanged.")
        .on_click(cx.listener(confirm_removal))
}

fn github_row(pr: &Incoming, cx: &Context<Shell>) -> Stateful<Div> {
    let url = pr.link.url();
    menu_row("open-merged-pr", None, "Open on GitHub".into(), None, false).child(icon(Glyph::OpenOutside, theme::ICON_SM, theme::muted())).on_click(
        cx.listener(move |this, _, _, cx| {
            this.run_menu = None;
            cx.open_url(&url);
            cx.notify();
        }),
    )
}

fn removal_row(id: &'static str, label: &'static str, held: Option<&'static str>, cx: &Context<Shell>) -> Stateful<Div> {
    if let Some(why) = held {
        return disabled_menu_row(id, label, why);
    }
    menu_row(id, None, label.into(), None, false).text_color(theme::danger()).on_click(cx.listener(confirm_removal))
}

fn checks_button(id: &'static str, primary: bool, cx: &Context<Shell>) -> Stateful<Div> {
    button(id, "Run checks", primary).tipped("Tests the fork on a temporary copy of your branch. It changes nothing.\nRuns coop fork review --gate.").on_click(
        cx.listener(|this, _, _, cx| {
            cx.stop_propagation();
            this.run_menu = None;
            this.start_op(OpKind::Checks, cx)
        }),
    )
}

/// A line of a merge question that the person should read before the yes.
fn before_yes(text: &'static str) -> Div {
    div()
        .flex()
        .items_start()
        .gap(px(theme::SPACE_6))
        .type_base()
        .font_weight(FontWeight::MEDIUM)
        .text_color(theme::warning())
        .child(first_line_mark(theme::LINE_BASE, icon(Glyph::Warning, theme::ICON_SM, theme::warning())))
        .child(text)
}

fn confirm_merge(this: &mut Shell, cx: &mut Context<Shell>) {
    this.run_menu = None;
    this.confirm_discard = false;
    this.confirm_merge = true;
    cx.notify();
}

fn fork_detail(shell: &Shell, w: &World, project: &Project, f: &Fork, width: f32, cx: &mut Context<Shell>) -> Div {
    let compact = width < 690.;
    let previewing = super::preview::running(w, &project.name, Some(&f.name));
    let asked = shell.asked.get(&(project.name.clone(), f.name.clone())).copied();
    let review = shell.review.clone();
    let busy = shell.op_running();
    let source = pull_request::source(project, f, review.as_deref());
    let into = source.base.clone();
    let commits = review.as_ref().map(|r| r.commits.len()).unwrap_or(0);
    let show_project = shell.scope.project.as_ref() != Some(&project.name);
    // The checks passed on the commit the fork is at now: in a run from this window, or in the
    // last run coop recorded. A project with no checks has nothing to pass.
    let head = source.head.clone();
    // The check that failed on what the fork is now: the fork's agent can be asked to fix it.
    let fix = (f.state != "conflict").then(|| failed_check(shell, &project.name, f, &head)).flatten();
    let checked = review.as_ref().and_then(|r| r.checks.as_ref()).is_some_and(|c| !c.configured)
        || match displayed_run(shell, &project.name, f, &head) {
            Some(op) => {
                op.state.lock().map(|state| state.exit == Some(0)).unwrap_or(false)
                    && !head.is_empty()
                    && !checks_changed(f, &head, Some(&op))
            }
            None => f.last_checks.as_ref().is_some_and(|l| l.passed && same_commit(&l.commit, &head)),
        };
    // Why a button is not live, when it is not. The button says it when the
    // pointer rests on it.
    let held = |what: &str| -> Option<String> {
        if busy {
            Some("Another command is running. Wait for it to finish.".into())
        } else if let Some(why) = f.merge_hold() {
            Some(why.into())
        } else if review.is_none() {
            Some("Still reading the fork.".into())
        } else if let Some(why) = review.as_ref().map(|r| &r.failed).filter(|w| !w.is_empty()) {
            Some(format!("co:op could not read this fork: {why}"))
        } else if commits == 0 {
            Some(format!("This fork has no commits to {what}."))
        } else {
            None
        }
    };
    let published = shell.watched_pr(&source);
    let cleanup = published.filter(|pr| pr.merged_at_tip());
    let destination = shell.displayed_link(&source);
    let verifying = destination.is_some() && published.is_none() && !shell.pr_watches.fork.as_ref().is_some_and(|watch| watch.failed);
    let linked = shell.linked_pr(&source);
    let incoming = linked.filter(|pr| pr.count > 0 || pr.diverged);
    let ahead = linked.is_some_and(|pr| pr.local_changes(&source));
    let pulling = shell.pulling_pr.as_ref() == Some(&source);
    if let Some(form) = shell.pull_request.as_ref().filter(|form| form.matches(&source)) {
        return pull_request::render(shell, w, form, &source, held("publish"), cx);
    }
    let standing = standing_of(shell, &project.name, f);
    let broken = standing == "Failed";
    // coop refused the last merge for the person's checkout: once it is clean, the same merge goes.
    let refusal = run_read(shell, &project.name, f).filter(|r| r.refused && !r.stale);
    let refused = refusal.is_some();
    // The files that stopped it: Merge again waits until none are left.
    let refused_files = refusal.map_or(0, |r| r.checkout_files);
    let merge_label = if refused { "Merge again" } else { "Merge" };
    let hold = held("merge");
    let can_merge = !verifying && !broken && incoming.is_none() && !pulling && hold.is_none();
    let direct = refused || (checked && standing != "Checks failed");
    let recovery = if f.running || f.detached {
        None
    } else if f.state == "conflict" && !f.isolated {
        Some(("fork-rebase", update_to(&into), format!("The agent updates the fork to the latest {into}, runs the checks and reviews the result.")))
    } else if f.reviews_again() {
        let hint = if f.drift == "ahead" {
            "The agent reviews commits added since the last review."
        } else {
            "The agent updates the fork to the latest project branch and reviews the result."
        };
        Some(("fork-review-again", "Review again".to_owned(), hint.to_owned()))
    } else if broken || (standing == "Checks failed" && hold.is_some() && fix.is_none()) {
        Some(("fork-restart", "Restart loop".to_owned(), "The agent works through the fork’s tasks again in the background.".to_owned()))
    } else {
        None
    };
    let restart = {
        let (project, name, agent) = (project.name.clone(), f.name.clone(), f.agent.clone());
        move |this: &mut Shell, _: &gpui::ClickEvent, _: &mut gpui::Window, cx: &mut Context<Shell>| {
            this.run_menu = None;
            this.restart_fork(&project, &name, &agent, cx)
        }
    };
    let reopen = published.is_some_and(|pr| pr.state == PrState::Closed && !pr.diverged) && held("publish").is_none();
    // While the checks have failed, the main button asks the fork's agent to fix them, and Run
    // checks and Restart loop wait in the menu.
    let fix_face = fix.is_some() && !pulling && incoming.is_none() && cleanup.is_none() && recovery.is_none();
    let checkout = checkout_action(shell, &project.name, Some(&f.name), cx);
    // With a pull request, the route (agent, arrow, title) needs about 560 points and the actions up
    // to 440 more (a checkout button 160 more), so a narrower pane gives the actions their own row
    // and the title keeps its width.
    let below = destination.is_some() && width < if checkout.is_some() { 1160. } else { 1000. };
    let actions = div()
        .flex()
        .flex_none()
        .items_center()
        .gap(px(theme::SPACE_8))
        .children(checkout)
        // The second place: the fork's own preview, a neutral button left of the main one: its dev
        // server, started from the fork's folder.
        .when(project.dev_server, |d| d.child(second_place(super::preview::control(shell, w, project, Some(&f.name), cx))))
        .when(shell.pr_watches.fork.as_ref().is_some_and(|w| w.failed), |d| {
            // A word for the state and a Retry that runs the same check again.
            d.child(div().id("pr-unchecked").child(status("Not checked", theme::warning())).tipped("Could not check the pull request for updates."))
                .child(
                    ButtonSize::REGULAR
                        .icon(icon(Glyph::Retry, theme::ICON_SM, theme::body()))
                        .button("pr-retry", "Check again", false)
                        .tipped("Checks the pull request for updates again.")
                        .on_click(cx.listener(|this, _, _, cx| this.refresh_linked_pr(std::time::Duration::ZERO, cx))),
                )
        })
        .child({
            let discard_hold =
                if busy { Some("Wait for the current command to finish") } else { review.is_none().then_some("Still reading the fork…") };
            let choices = (shell.run_menu == Some("merge-more")).then(|| {
                let publish = shell.mode == Mode::Live
                    && held("publish").is_none()
                    && (destination.is_none() || (broken && ahead) || (reopen && recovery.is_some()));
                let merge = can_merge && (!direct || destination.is_some());
                // While Merge cannot run and the header shows another step, the menu still lists it
                // and says why. Not with nothing to merge, nor once GitHub merged it, nor beside the
                // header's own idle Merge, which says why already.
                let header_merge =
                    !pulling && incoming.is_none() && !f.detached && recovery.is_none() && !fix_face && !reopen && destination.is_none();
                let merge_why = (!can_merge && commits > 0 && cleanup.is_none() && !header_merge).then(|| {
                    if let Some(why) = hold.clone() {
                        why
                    } else if incoming.is_some_and(|pr| pr.diverged) {
                        "Open the pull request to compare the branches. co:op keeps your local commits.".to_string()
                    } else if pulling || incoming.is_some() {
                        "Get the latest from the pull request first.".to_string()
                    } else if verifying {
                        "Still checking the fork’s pull request.".to_string()
                    } else {
                        "Restart the failed loop first.".to_string()
                    }
                });
                let runnable = !busy && !f.running && review.as_ref().is_some_and(|r| r.failed.is_empty() && !r.commits.is_empty());
                let retry = (can_merge && standing == "Checks failed") || (fix_face && !busy && !f.running && !f.detached);
                // Every action that applies is listed; one that cannot run now says why on hover.
                let checks_why = if busy {
                    Some("Another command is running. Wait for it to finish.")
                } else if f.running {
                    Some("The fork’s agent is at work. Wait for it to stop.")
                } else if !runnable {
                    Some("Still reading the fork, or it has no commits.")
                } else {
                    None
                };
                let pr_label = if ahead { "Push commits…" } else if reopen { "Reopen PR…" } else { "Create pull request…" };
                let pr_why = if shell.mode != Mode::Live {
                    Some("The simulated projects cannot publish.".to_string())
                } else if let Some(why) = held("publish") {
                    Some(why)
                } else if !publish {
                    Some("The fork already has a pull request.".to_string())
                } else if project.github.is_empty() {
                    Some(pull_request::NO_GITHUB.to_string())
                } else {
                    None
                };
                let (editor_project, editor_name) = (project.name.clone(), f.name.clone());
                crate::pieces::menu_card("menu-merge", theme::MENU_PICKER, cx)
                    .when_some(cleanup, |d, pr| d.child(github_row(pr, cx)))
                    .child(probe(
                        match checks_why {
                            Some(why) => disabled_menu_row("merge-checks", "Run checks", why),
                            None => menu_row("merge-checks", None, "Run checks".into(), Some("coop fork review --gate".into()), false).on_click(cx.listener(|this, _, _, cx| {
                                this.run_menu = None;
                                this.start_op(OpKind::Checks, cx)
                            })),
                        },
                        || "fork menu checks",
                    ))
                    .child(match pr_why {
                        Some(why) => disabled_menu_row("fork-pr", pr_label, why),
                        None => {
                            let source = source.clone();
                            menu_row("fork-pr", None, pr_label.into(), None, false)
                                .on_click(cx.listener(move |this, _, _, cx| this.preview_pr(source.clone(), cx)))
                        }
                    })
                    .child(probe(menu_row("fork-editor", None, "Open in editor".into(), None, false), || "fork menu editor").on_click(cx.listener(move |this, _, _, cx| {
                        this.run_menu = None;
                        this.open_fork_in_editor(&editor_project, &editor_name, cx)
                    })))
                    .map(|d| {
                        let label = if destination.is_some() { "Merge on this Mac…" } else { "Merge…" };
                        match merge_why {
                            Some(why) => d.child(crate::controls::probe(disabled_menu_row("merge-anyway", label, why), || "fork menu merge")),
                            None if merge => d.child(crate::controls::probe(
                                menu_row("merge-anyway", None, label.into(), Some("coop fork merge".into()), false)
                                    .tipped("Asks before it runs checks and merges into your local branch.")
                                    .on_click(cx.listener(|this, _, _, cx| confirm_merge(this, cx))),
                                || "fork menu merge",
                            )),
                            None => d,
                        }
                    })
                    .child(if f.detached {
                        // coop fork stop keeps the fork's work and its task.
                        let (project, name) = (project.name.clone(), f.name.clone());
                        menu_row("fork-stop-row", None, "Stop loop".into(), Some("coop fork stop".into()), false).on_click(cx.listener(move |this, _, _, cx| {
                            this.run_menu = None;
                            this.stop_fork(&project, &name, cx)
                        }))
                    } else if retry {
                        menu_row("fork-restart", None, "Restart loop".into(), None, false).on_click(cx.listener(restart.clone()))
                    } else {
                        let why = if busy {
                            "Wait for the current command to finish."
                        } else if f.running {
                            "The fork’s agent is at work. Wait for it to stop."
                        } else {
                            "Restart is only for a failed loop or failed checks."
                        };
                        disabled_menu_row("fork-restart", "Restart loop", why)
                    })
                    .when(cleanup.is_none(), |d| {
                        d.child(div().my(px(theme::SPACE_4)).h(px(1.)).flex_none().bg(theme::rule()))
                            .child(probe(removal_row("fork-discard", "Discard fork…", discard_hold, cx), || "fork menu discard"))
                    })
            });
            // While a confirm card asks below, the header's button waits, so one button decides.
            let (face, primary) = if (shell.confirm_merge && can_merge) || (shell.confirm_discard && review.is_some() && !busy) {
                let label = if shell.confirm_merge { merge_label.to_string() } else if cleanup.is_some() { "Delete locally".into() } else { "Discard the fork".into() };
                (idle_button("fork-confirming", label, CONFIRM_BELOW), false)
            } else if pulling {
                (busy_button_as("pulling-pr", Glyph::Fetch, "Getting the latest…"), false)
            } else if let Some(pr) = incoming {
                if pr.diverged {
                    // The status word beside the title says the versions differ; the pull request
                    // is where the person compares them.
                    (
                        pull_request::visit(pr.link.url(), true, cx)
                            .tipped("Open the pull request to compare the branches. co:op keeps your local commits."),
                        true,
                    )
                } else {
                    let count = if pr.count == 1 { "1 commit".to_owned() } else { format!("{} commits", pr.count) };
                    let why = if busy
                        || f.in_use()
                        || shell.fork_agent_alive(&source.project, &source.fork)
                        || shell.pulling.contains(&source.project)
                    {
                        Some("Wait for the fork to be idle.")
                    } else {
                        match shell.fork_count() {
                            Some(Ok(0)) => None,
                            Some(Ok(_)) => Some("Save or discard the fork’s edits in Files changed first."),
                            _ => Some("Waiting for the fork’s folder."),
                        }
                    };
                    let source = source.clone();
                    let pr = pr.clone();
                    let pull = if let Some(why) = why {
                        idle_button("pull-pr", "Get the latest", why)
                    } else {
                        button("pull-pr", "Get the latest", true)
                            .tipped(format!("Brings {} up to date with pull request #{}", f.name, pr.link.number()))
                            .on_click(cx.listener(move |this, _, _, cx| this.pull_pr(source.clone(), pr.clone(), cx)))
                    };
                    (pull.gap(px(theme::SPACE_4)).child(count), why.is_none())
                }
            } else if f.detached {
                // While the loop runs, stopping it is the one thing to do, so the split does not move.
                let (project, name) = (project.name.clone(), f.name.clone());
                (
                    button("fork-stop", "Stop", false)
                        .tipped("Stops the fork’s loop. Its work and its task are kept.")
                        .on_click(cx.listener(move |this, _, _, cx| this.stop_fork(&project, &name, cx))),
                    false,
                )
            } else if cleanup.is_some() {
                (delete_locally(discard_hold, cx), false)
            } else if let Some((id, label, hint)) = recovery {
                if busy {
                    (idle_button(id, label, "Wait for the current command to finish"), false)
                } else {
                    (button(id, label, true).tipped(hint).on_click(cx.listener(restart.clone())), true)
                }
            } else if let Some(failed) = fix.as_ref().filter(|_| fix_face) {
                (fix_button("fork-fix", shell, &project.name, f, failed, true, cx), agent_held(shell, f).is_none())
            } else if reopen {
                (pull_request::publish_button(&source, &project.github, "Reopen PR…", cx), true)
            } else if ahead && can_merge {
                (pull_request::publish_button(&source, &project.github, "Push commits…", cx), true)
            } else if let Some(pr) = destination {
                (pull_request::visit(pr.url(), true, cx), true)
            } else if !can_merge {
                (idle_button("fork-merge", merge_label, hold.unwrap_or_else(|| "Restart the failed loop first.".into())), false)
            } else if refused_files > 0 {
                let files = if refused_files == 1 { "changed file".to_string() } else { format!("{refused_files} changed files") };
                (idle_button("fork-merge", merge_label, format!("Save or discard the {files} in {} first.", project.name)), false)
            } else if direct {
                (
                    button("fork-merge", merge_label, true)
                        .when(refused, |d| d.tipped("Tries the merge again. Review the local changes first."))
                        .on_click(cx.listener(|this, _, _, cx| confirm_merge(this, cx))),
                    true,
                )
            } else {
                (checks_button("merge-checks", true, cx), true)
            };
            let face = crate::controls::probe(face.track_focus(&shell.confirm_opener[0]), || "fork primary");
            split_action(face, "merge-more", choices, primary, "More fork actions", cx)
        });

    // The size of the change, from the diff once it is read.
    let (added, removed) = review.as_ref().map(|r| (r.diff.added, r.diff.removed)).unwrap_or((f.added, f.removed));
    let (tasks_done, tasks_total) = f.progress();
    let mut first = true;
    let mut part = |d: Div| {
        let separator = !std::mem::take(&mut first);
        d.when(separator, |d| d.child(dot_sep()))
    };
    let (beside, underneath) = if below { (None, Some(actions)) } else { (Some(actions), None) };
    let header = div()
        .flex_none()
        .px(px(theme::SPACE_20))
        .pb(px(theme::SPACE_12))
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_8))
        .child({
            let name =
                header_text(div().id("review-fork-name"), DISPLAY, theme::TEXT_XL, FontWeight::SEMIBOLD)
                    .min_w_0()
                    .text_color(theme::text())
                    .clipped(f.name.clone())
                    .when(!f.branch.is_empty(), |d| d.tipped(format!("{}\u{a0}· {}", f.name, f.branch)));
            let title = if let Some(link) = destination {
                let byline = div()
                    .flex()
                    .items_center()
                    .min_w_0()
                    .gap(px(theme::SPACE_8))
                    .when(!f.agent.is_empty(), |d| d.child(div().min_w_0().clipped(f.agent.clone())))
                    .when(!f.agent.is_empty() && f.updated_at.is_some(), |d| d.child(dot_sep()))
                    .when_some(f.updated_at, |d, at| d.child(ago_after("fork-updated", "updated", at).flex_none()));
                review_route(name, byline, pull_request::destination(shell, project, link, shell.displayed_pr(&source), cx))
            } else {
                div()
                    .flex_1()
                    .min_w_0()
                    .flex()
                    .items_end()
                    .gap(px(theme::SPACE_8))
                    .child(name)
                    .when(f.isolated, |d| d.child(tag("isolated").self_center()))
                    .child(icon(Glyph::GoTo, theme::ICON_MD, theme::muted()).self_center())
                    .child(branch_label(&into).text_color(theme::body()))
            };
            review_heading(agent_icon(&agent_of(&f.agent), RunKind::Fork, theme::ICON_LG, theme::text()), title, beside)
        })
        .child(
            // What the tabs below do not already say: where, who, how big, how far.
            div()
                .flex()
                .flex_wrap()
                .items_center()
                .gap_x(px(if compact { 8. } else { 10. }))
                .gap_y(px(theme::SPACE_4))
                .type_base()
                .text_color(theme::muted())
                .when(f.isolated && destination.is_some(), |d| part(d).child(tag("isolated")))
                .when(show_project, |d| part(d).child(div().flex_none().text_color(theme::body()).child(project.name.clone())))
                .when(destination.is_none() && !f.agent.is_empty(), |d| {
                    part(d).child(div().type_sm().child(f.agent.clone()).flex_none().text_color(theme::body()))
                })
                .when(added + removed > 0, |d| part(d).child(counts(added, removed)))
                .when(tasks_total > 0, |d| {
                    part(d)
                        .child(div().flex().flex_none().items_center().gap(px(theme::SPACE_6)).child(meter_moving(("fork-tasks", &f.name), tasks_done as f32 / tasks_total as f32, theme::success()).w(px(40.))).child(num(format!("{tasks_done} of {tasks_total} {} done", if tasks_total == 1 { "task" } else { "tasks" }))))
                        .when(f.reviewing > 0, |d| d.child(status(format!("{} in review", f.reviewing), theme::cyan())))
                        .when(f.blocked > 0, |d| d.child(status(format!("{} blocked", f.blocked), theme::attention())))
                })
                .when_some(f.request_label(), |d, label| part(d).child(label))
                .when_some(underneath, |d, a| d.child(a.ml_auto().max_w_full().flex_wrap())),
        )
        // A change a new review cannot take: coop's own line says what moved and what to do.
        .when(f.state == "changed" && !f.drift_line.is_empty() && !f.reviews_again(), |d| {
            d.child(notice(Tone::Warn, "Its loop cannot review this change", drift_words(&f.drift_line)))
        })
        // coop merges a fork only once its boxes stop, the preview's too: it says so and offers Stop.
        .when(shell.confirm_merge && can_merge && previewing, |d| {
            d.child(
                notice(Tone::Warn, format!("Fork {}’s preview is running", f.name), "co:op merges the fork after its preview stops.")
                    .items_center()
                    .child(super::preview::stop_button(shell, &project.name, Some(&f.name), cx)),
            )
        })
        .when(shell.confirm_merge && can_merge, |d| {
            // The second press. It says everything the merge will do.
            let sparse = review.as_ref().and_then(|r| r.sparse.as_ref());
            d.child(confirm_card(
                Tone::Warn,
                format!("Merge {commits} {} into {into}?", if commits == 1 { "commit" } else { "commits" }),
                div()
                            .when(asked.is_some_and(|a| !a.answered), |d| d.child(before_yes("Your review has not been answered yet.")))
                            .when(sparse.is_some_and(|s| s.changed), |d| {
                                d.child(crate::controls::probe(before_yes("The project’s sparse checkout changed since this fork was reviewed."), || "merge sparse"))
                            })
                            .when_some(sparse.filter(|s| s.changed || s.left_out_count > 0), |d, sparse| d.child(sparse.says()))
                            .child(format!("co:op adds this work to {into}, runs checks, signs it if you sign your commits, and deletes the fork’s copy."))
                            .when_some(destination, |d, link| d.child(format!("This does not merge pull request #{} on the remote.", link.number()))),
                button("merge-cancel", "Cancel", false).on_click(cx.listener(|this, _, _, cx| {
                    this.confirm_merge = false;
                    cx.notify();
                })),
                crate::controls::probe(
                    if previewing {
                        idle_button("merge-go", "Merge and delete the fork", "Stop the fork’s preview first")
                    } else {
                        // A merge loses nothing, so Return confirms it; the red cards focus Cancel.
                        button("merge-go", "Merge and delete the fork", true).track_focus(&shell.confirm_focus).on_click(cx.listener(|this, _, _, cx| this.start_op(OpKind::Merge, cx)))
                    },
                    || "merge go",
                ),
            ))
        })
        .when(shell.confirm_discard && review.is_some() && !busy, |d| {
            // The second press. It says everything the fork holds that goes with it.
            let returning = tasks_total.saturating_sub(f.blocked);
            let mut lost = Vec::new();
            if commits > 0 && cleanup.is_none() {
                lost.push(format!("{commits} {} not in {into}", if commits == 1 { "commit" } else { "commits" }));
            }
            let dirty = shell
                .fork_count()
                .and_then(Result::ok)
                .map_or_else(|| f.uncommitted || review.as_ref().is_some_and(|r| r.uncommitted), |n| n > 0);
            if dirty {
                lost.push(UNSAVED_EDITS.to_lowercase());
            }
            let unread = review.as_ref().is_some_and(|r| !r.failed.is_empty());
            let mut said = match lost.len() {
                // An unread fork's commits could not be counted, so nothing here says it is empty.
                _ if unread => format!(
                    "Deletes the local folder and session. co:op could not count the fork’s commits.{}",
                    if dirty { " It has unsaved edits." } else { "" }
                ),
                0 => "Deletes the local folder and session.".to_string(),
                _ => format!("Deletes the local folder and session, including {}.", lost.join(" and ")),
            };
            // Discarding stops whatever still works in the fork: its loop, its agent, its other boxes.
            let talking = shell.fork_threads.get(&(project.name.clone(), f.name.clone())).is_some_and(|t| !matches!(t.state(), crate::acp::State::Off));
            if f.detached || f.running || talking || previewing {
                said.push_str(" Its agent and boxes are stopped first.");
            }
            if returning > 0 {
                said.push_str(&format!(" {returning} {} to Todo.", if returning == 1 { "task returns" } else { "tasks return" }));
            }
            if f.blocked > 0 {
                said.push_str(&format!(" {} {} blocked.", f.blocked, if f.blocked == 1 { "task stays" } else { "tasks stay" }));
            }
            if let Some(link) = destination {
                said.push_str(&format!(" Pull request #{} stays on the remote.", link.number()));
            } else if shell.pr_watches.fork.as_ref().is_some_and(|watch| watch.failed) {
                said.push_str(" The remote is unchanged.");
            }
            let (question, confirm) = if cleanup.is_some() {
                (format!("Delete fork {} locally?", f.name), "Delete locally")
            } else {
                (format!("Discard fork {}? This cannot be undone.", f.name), "Discard the fork")
            };
            let (project_d, name_d) = (project.name.clone(), f.name.clone());
            d.child(confirm_card(
                Tone::Fail,
                question,
                div().child(said),
                button("discard-cancel", "Cancel", false).track_focus(&shell.confirm_focus).on_click(cx.listener(|this, _, _, cx| {
                    this.confirm_discard = false;
                    cx.notify();
                })),
                crate::controls::probe(danger_button("discard-go", confirm).on_click(cx.listener(move |this, _, _, cx| this.discard_fork(&project_d, &name_d, cx))), || "discard go"),
            ))
        });

    let files = review.as_ref().map(|r| r.diff.files).unwrap_or(0);
    let count = shell.fork_count();
    let dirty = count.and_then(Result::ok).map_or_else(|| f.uncommitted || review.as_ref().is_some_and(|r| r.uncommitted), |n| n > 0);
    let edits = shell.fork_edits();
    let show_local = shell.mode == Mode::Live && (dirty || edits.is_some() || count == Some(Err(())));
    let ran = run_read(shell, &project.name, f);
    let check_mark = checks_mark(ran.as_ref(), f, &head, dirty || review.as_ref().is_some_and(|r| flagged(r).next().is_some()));
    let thread = shell.fork_thread(&project.name, &f.name);
    let bar = tabs(
        shell,
        compact,
        vec![
            (Tab::Summary, "Summary", None, Mark::None),
            (Tab::Commits, "Commits", Some(commits), Mark::None),
            (Tab::Checks, "Checks", None, check_mark),
            (Tab::Files, "Files changed", Some(files as usize), if show_local { Mark::Warn("Unsaved edits in the fork") } else { Mark::None }),
            (Tab::Activity, "Conversation", None, if thread.as_ref().is_some_and(|t| t.busy()) { Mark::Busy(Glyph::Loading, "The agent is working") } else { Mark::None }),
            (Tab::Output, "Loop output", None, if shell.fork_loop_runs(&project.name, f) { Mark::Busy(Glyph::Loop, "The loop is running") } else { Mark::None }),
        ],
        cx,
    );
    // A loop in the project's own checkout, whose uncommitted work can be what stops a merge.
    let looping = project.background_loop == Some(true) || w.runs.iter().any(|r| r.project == project.name && r.kind == RunKind::Loop);

    // A file of an ordinary fork opens from the fork's folder. An isolated
    // fork's editor gets a private copy from coop, so only the whole fork opens.
    let editor = (!f.isolated).then(live::editor_name);
    // The check that failed, for the Summary: only while the fork waits for the person.
    let failed = fix.clone().filter(|_| shell.tab == Tab::Summary && !f.running && !f.detached);
    // A stopped loop's last words, for the cause its notice states and for Ask why.
    let stopped = (shell.tab == Tab::Summary && f.loop_stopped()).then(|| loop_tail(shell, w, &project.name, f));
    let body = match (shell.tab, &review, edits) {
        (Tab::Files, _, Some(local)) => super::checkout::render(shell, local, w, cx),
        (Tab::Activity, _, _) => fork_activity(shell, w, project, f, cx),
        (Tab::Output, _, _) => fork_output(shell, w, project, f, cx),
        (Tab::Checks, r, _) => checks_tab(shell, project, f, r.as_deref(), &into, looping, fix_face, cx),
        (_, None, _) => shell.loading_state("Reading the fork…"),
        (_, Some(r), _) if !r.failed.is_empty() => fork_unread(project, f, &r.failed, cx),
        (Tab::Commits, Some(r), _) => fork_commits(shell, project, f, r, cx),
        (Tab::Files, Some(r), _) => well().child(review_bar(shell, w, cx)).children(auto_review_failed(shell, cx)).child(diff_list(
            shell,
            shell.open_rows().unwrap_or_else(|| r.diff.rows.clone()),
            &project.name,
            project.path.clone(),
            editor,
            cx,
        )),
        (Tab::Summary, Some(r), _) if f.tasks.is_empty() && f.launch_wait.is_empty() && f.error.is_empty()
            && failed.is_none() && asked.is_none() && !dirty && flagged(r).next().is_none() && r.notes.is_empty()
            && shell.fork_shots.is_empty() && shell.fork_files.is_empty() => {
            if r.commits.is_empty() {
                blank("No commits yet", "")
            } else {
                div().flex_1().flex().items_center().justify_center().child(
                    button("view-commits", "Show commits", false).on_click(cx.listener(|this, _, _, cx| {
                        this.tab = Tab::Commits;
                        cx.notify();
                    }))
                )
            }
        }
        (Tab::Summary, Some(r), _) => div().flex_1().min_h_0().flex().flex_col().child(
            div()
                .id("fork-summary")
                .flex_1()
                .min_h_0()
                .overflow_y_scroll()
                .px(px(theme::SPACE_20))
                .pb(px(theme::SPACE_24))
                .flex()
                .flex_col()
                // Capped at the conversation's reading width and left on the header's edge, so
                // on a wide window a task's status stays near its title.
                .child(div().flex_none().w_full().max_w(px(READING_W)).flex().flex_col().gap(px(theme::SPACE_16))
                .when(!f.launch_wait.is_empty(), |d| d.child(notice(Tone::Warn, "Waiting for services", f.launch_wait.clone())))
                .when(!f.error.is_empty(), |d| {
                    let reason = if f.state == "idle" { "The fork could not start" } else { "The fork’s loop stopped" };
                    let words = loop_error_words(&f.error);
                    let Some(tail) = stopped.clone() else { return d.child(notice(Tone::Fail, reason, words)) };
                    let cause = tail.as_deref().and_then(loop_cause);
                    let says = match &cause {
                        Some(cause) => format!("{words} The last try ended with: {cause}"),
                        None => words.clone(),
                    };
                    let ask = match (agent_held(shell, f), tail) {
                        (Some(why), _) => ButtonSize::SMALL.idle("ask-why", "Ask why", why),
                        (None, None) => ButtonSize::SMALL.idle("ask-why", "Ask why", "Reading the loop’s output…"),
                        (None, Some(tail)) => {
                            let (project, name) = (project.name.clone(), f.name.clone());
                            ButtonSize::SMALL
                                .button("ask-why", "Ask why", false)
                                .tipped("Sends the end of the loop’s output to the fork’s agent and opens the conversation for its answer.")
                                .on_click(cx.listener(move |this, _, _, cx| this.ask_why_stopped(&project, &name, &words, &tail, cx)))
                        }
                    };
                    d.child(notice(Tone::Fail, reason, says).items_center().child(ask.flex_none()))
                })
                .when_some(failed, |d, failed| {
                    d.child(
                        notice(
                            Tone::Fail,
                            format!("Checks failed: {}", failed.name),
                            format!("{}. Fix with the agent sends the end of its output to the fork's agent, and the checks run again when it is done.", failed.how),
                        )
                        .items_center()
                        .child(
                            div()
                                .flex()
                                .flex_none()
                                .gap(px(theme::SPACE_8))
                                // The header holds it as the main button, unless a stopped loop holds the header.
                                .when(!fix_face, |d| d.child(fix_button("failed-fix", shell, &project.name, f, &failed, false, cx)))
                                .child(ButtonSize::SMALL.button("failed-checks", "Go to checks", false).on_click(cx.listener(|this, _, _, cx| {
                                    this.tab = Tab::Checks;
                                    cx.notify();
                                }))),
                        ),
                    )
                })
                .when_some(asked, |d, a| {
                    let noun = if a.count == 1 { "comment" } else { "comments" };
                    let secs = (now() - a.at).max(0.0) as u64;
                    let since = fmt_ago(SystemTime::now() - std::time::Duration::from_secs(secs));
                    d.child(if f.running {
                        notice(
                            Tone::Info,
                            format!("The agent is working on your {} {noun}", a.count),
                            format!("You asked {since}. This page updates when the fork changes."),
                        )
                    } else if a.answered && r.commits.len() > a.commits {
                        let new = r.commits.len() - a.commits;
                        notice(
                            Tone::Info,
                            format!("{new} new {} since your {noun}", if new == 1 { "commit" } else { "commits" }),
                            "Each comment below says whether its line changed. Read the diff again, then merge.",
                        )
                    } else {
                        notice(
                            Tone::Info,
                            format!("You asked for changes {since}"),
                            format!("{} {noun} went to this fork's agent. The fork has no new commit since.", a.count),
                        )
                    })
                })
                .when(dirty, |d| {
                    d.child(notice(Tone::Warn, "This fork has unsaved edits", FORK_EDITS).items_center().when(
                        show_local,
                        |d| {
                            d.child(
                                button("fork-edits", "Review them", false)
                                    .on_click(cx.listener(|this, _, _, cx| this.show_fork_edits(true, cx))),
                            )
                        },
                    ))
                })
                .children(flagged(r).enumerate().map(|(i, (title, text))| {
                    // Each warning leads to the Checks tab, which lists it with its state and what
                    // to do about it.
                    notice(Tone::Warn, title.clone(), text.clone()).items_center().child(
                        ButtonSize::SMALL.button(("warn-checks", i), "Go to checks", false).flex_none().on_click(cx.listener(|this, _, _, cx| {
                            this.tab = Tab::Checks;
                            cx.notify();
                        })),
                    )
                }))
                .children(for_users(shell, &project.name, f, r, cx))
                .children(tasks_block(project, f, cx))
                .when(!shell.fork_shots.is_empty(), |d| {
                    d.child(block(
                        "Screenshots",
                        Some(shell.fork_shots.len().to_string()),
                        super::tasks::screenshots(shell, &shell.fork_shots, &Default::default(), None, super::tasks::SHOTS_PANEL, cx).pt(px(0.)),
                    ))
                })
                .when(!shell.fork_files.is_empty(), |d| {
                    d.child(block(
                        "Artifacts",
                        Some(shell.fork_files.len().to_string()),
                        super::tasks::artifacts(shell, &f.path, &shell.fork_files, cx).pt(px(0.)),
                    ))
                })
                .when(!r.notes.is_empty(), |d| d.child(block("Agent notes", None, agent_notes(&r.notes, false)))))
                .scrolled(&shell.scroll("fork-summary")),
        ),
    };
    let switch = (shell.tab == Tab::Files && show_local).then(|| {
        let uncommitted = count.and_then(Result::ok);
        div().mx(px(theme::SPACE_20)).mb(px(theme::SPACE_12)).flex_none().flex().child(segmented([
            segment("fork-committed", "Committed", edits.is_none())
                .gap(px(theme::SPACE_6))
                .child(count_num(files.to_string()))
                .on_click(cx.listener(|this, _, _, cx| this.show_fork_edits(false, cx))),
            segment("fork-uncommitted", "Uncommitted", edits.is_some())
                .gap(px(theme::SPACE_6))
                .when_some(uncommitted, |d, n| d.child(count_num(n.to_string())))
                .on_click(cx.listener(|this, _, _, cx| this.show_fork_edits(true, cx))),
        ]))
    });
    div().flex_1().min_w_0().h_full().flex().flex_col().child(header).child(bar).children(switch).child(body)
}

fn worktree_name<'a>(name: &'a str, repo: &str) -> &'a str {
    name.strip_prefix(repo).and_then(|s| s.strip_prefix('-')).filter(|s| !s.is_empty()).unwrap_or(name)
}

// Push compares HEAD with its own upstream. Only the commit list compares
// patches with the remote's default branch.
fn worktree_push(b: &Branch) -> (String, Hsla) {
    if b.name == "HEAD" {
        ("Detached HEAD".into(), theme::warning())
    } else if b.upstream.is_empty() {
        ("No upstream".into(), theme::muted())
    } else if b.ahead.is_empty() {
        ("Pushed".into(), theme::success())
    } else {
        (to_push(b.ahead.len()), theme::warning())
    }
}

fn branch_info(w: &World, p: &Project, b: &Branch, state: Option<Div>) -> Div {
    let repo = repo_name(w, &p.name);
    let worktree = !p.worktree_of.is_empty();
    // A worktree's row is titled by the worktree: under its repository, the repository's name
    // would only repeat on every row. Its branch follows when it is named differently.
    let name = if worktree { worktree_name(&p.name, &repo).to_owned() } else { repo };
    let branch = if worktree && b.name == name { "" } else { b.name.as_str() };
    let label = div().min_w_0().font_family(MONO).type_sm().text_color(theme::muted()).clipped(branch.to_owned());
    let title = div().min_w_0().type_lg().font_weight(FontWeight::MEDIUM).text_color(theme::text()).clipped_as(name, p.name.clone());
    div()
        .flex_1()
        .min_w_0()
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_2))
        // The repository's name keeps the whole first line; the branch gives way on the second.
        .child(title)
        .child(div().flex().items_center().gap(px(theme::SPACE_8)).children(state.map(|s| s.flex_none())).child(label))
}

fn branch_count(n: usize, label: &str) -> Div {
    num(format!("{n} {label}")).flex_none().type_sm().text_color(theme::muted())
}

fn merged_worktree<'a>(p: &Project, b: &Branch, pr: Option<&'a Incoming>) -> Option<&'a Incoming> {
    pr.filter(|pr| b.ahead.is_empty() && pr.merged_at_tip() && p.worktree.as_ref().is_some_and(|w| w.base == pr.link.base()))
}

fn worktree_standing(p: &Project, b: &Branch, pr: Option<&Incoming>) -> Div {
    if p.worktree.as_ref().is_some_and(|w| w.dirty) {
        return status("Uncommitted changes", theme::warning());
    }
    if let Some(pr) = pr.filter(|_| b.ahead.is_empty()) {
        return pr.state.badge(Some(pr.link.number()), pr.draft);
    }
    let (label, color) = worktree_push(b);
    status(label, color)
}

fn worktree_commits(w: Option<&Worktree>, b: &Branch) -> String {
    match w {
        _ if !b.ahead.is_empty() => "Not pushed".into(),
        Some(w) if !w.unknown => format!("Not merged into {}", w.compared()),
        _ => "Commits".into(),
    }
}

fn worktree_line(w: &Worktree, b: &Branch) -> String {
    let (n, base) = (w.missing.len(), w.compared());
    let changes = match n {
        0 => format!("All committed changes are in {base}."),
        1 => format!("1 commit has not been merged into {base}."),
        _ => format!("{n} commits have not been merged into {base}."),
    };
    if b.name == "HEAD" || b.upstream.is_empty() {
        format!("{changes} {}.", worktree_push(b).0)
    } else if b.ahead.is_empty() {
        format!("{changes} Pushed to {}.", b.upstream)
    } else {
        format!("{changes} {} to push to {}.", b.ahead.len(), b.upstream)
    }
}

fn push_error(shell: &Shell, project: &str, branch: &Branch) -> Option<&'static str> {
    let op = shell.op.as_ref().filter(|op| op.kind == OpKind::Push)?;
    op.state.lock().ok()?.push_failure.as_ref()?.for_branch(project, branch)
}

// A single commit is a read-only snapshot. Leave the fork's review, line
// comments and Viewed marks attached to its full diff.
pub struct ForkCommit {
    sha: String,
    loaded: Option<(String, Diff)>,
    state: gpui::ListState,
    headers: Arc<Vec<usize>>,
}

impl Shell {
    fn inspect_commit(&mut self, dir: String, fork: String, sha: String, cx: &mut Context<Self>) {
        self.review_pictures = Default::default();
        self.fork_commit = Some(ForkCommit {
            sha: sha.clone(),
            loaded: None,
            state: gpui::ListState::new(0, gpui::ListAlignment::Top, px(480.)),
            headers: Default::default(),
        });
        let want = self.landing.clone();
        let demo = self.mode == Mode::Demo;
        cx.spawn(async move |this, cx| {
            let id = sha.clone();
            let (body, diff) = cx
                .background_executor()
                .spawn(async move {
                    let (body, text) = if demo {
                        (String::new(), demo::diff_for(&dir, &id))
                    } else if crate::model::full_object_name(&id) {
                        live::fork_commit_show(&dir, &fork, &id)
                    } else {
                        ("Could not identify this commit.".into(), String::new())
                    };
                    (body, parse_review_diff(&text))
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                if this.landing == want
                    && let Some(c) = this.fork_commit.as_mut().filter(|c| c.sha == sha)
                {
                    c.headers = Arc::new(diff.spans.iter().map(|file| file.row).collect());
                    reset_diff(&c.state, diff.rows.len(), c.headers.len());
                    c.loaded = Some((body, diff));
                    cx.notify();
                }
            });
        })
        .detach();
        cx.notify();
    }
}

fn fork_commits(shell: &Shell, project: &Project, fork: &Fork, r: &ForkReview, cx: &mut Context<Shell>) -> Div {
    let selected = shell.fork_commit.as_ref().and_then(|c| r.commits.iter().find(|(id, _)| id == &c.sha).map(|(_, title)| (c, title)));
    let Some((c, title)) = selected else {
        if r.commits.is_empty() {
            return blank("No commits yet", "");
        }
        let shown = shell.rows_shown("fork-commits", ROWS_PAGE, r.commits.len());
        return commit_list(
            shell,
            "fork-commits",
            r.commits.iter().take(shown).enumerate().map(|(i, (sha, title))| {
                let dir = project.path.clone();
                let name = fork.name.clone();
                let id = sha.clone();
                commit_row(shell, i, sha, title, None, (None, None), shell.actions.commit(project, sha), cx)
                    .on_click(cx.listener(move |this, _, _, cx| this.inspect_commit(dir.clone(), name.clone(), id.clone(), cx)))
            }),
        );
    };
    let head = div()
        .flex_none()
        .px(px(theme::SPACE_12))
        .h(px(44.))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        .child(
            action("fork-commit-back")
                .flex()
                .items_center()
                .gap(px(theme::SPACE_4))
                .text_color(theme::muted())
                .hover(|s| s.text_color(theme::text()))
                .child(icon(Glyph::Left, theme::ICON_SM, theme::muted()))
                .child("Commits")
                .on_click(cx.listener(|this, _, _, cx| {
                    this.fork_commit = None;
                    cx.notify();
                })),
        )
        .child(short_id(&c.sha, 7).text_color(theme::muted()))
        .child(div().min_w_0().flex_1().clipped(title.clone()))
        .when_some(shell.actions.commit(project, &c.sha), |d, summary| d.child(actions::badge(shell, "fork-commit-actions", summary, false, cx)))
        .child(wrap_button(shell, cx));
    let pane = well().child(head);
    let Some((body, diff)) = &c.loaded else { return pane.child(shell.loading_state("Reading commit…")) };
    let pane = pane.when(!body.is_empty(), |d| {
        d.child(
            div()
                .px(px(theme::SPACE_12))
                .pb(px(theme::SPACE_12))
                .text_color(theme::body())
                .max_h(px(110.))
                .id("fork-commit-body")
                .overflow_y_scroll()
                .child(body.clone())
                .scrolled(&shell.scroll("fork-commit-body")),
        )
    });
    if diff.rows.is_empty() {
        return if body.is_empty() { pane.child(blank("No text changed", "")) } else { pane };
    }
    let rows = diff.rows.clone();
    let spans = diff.spans.clone();
    let positions = FilePositions::default();
    let headers = pinned_files(
        positions.clone(),
        c.state.clone(),
        c.headers.clone(),
        move |_, i, _| {
            file_heading_frame(div().id(("commit-file", i)), false)
                .child(div().min_w_0().font_family(MONO).clipped_path(path_line(&spans[i].path)))
                .when(spans[i].hidden > 0, |d| d.child(hidden_mark(("commit-file-hidden", i))))
                .into_any_element()
        },
        cx,
    );
    let wrap = shell.wrap_diff;
    let (files, sideways) = (diff.spans.clone(), shell.diff_sideways.clone());
    let dir = project.path.clone();
    pane.child(
        div()
            .relative()
            .flex_1()
            .min_h_0()
            .overflow_hidden()
            .child(
                list(
                    c.state.clone(),
                    cx.processor(move |this: &mut Shell, i: usize, window, cx| {
                        if rows[i].kind == RowKind::File {
                            positions.placeholder(i)
                        } else {
                            let shift = file_of(&files, i).map(|f| sideways.shift("commit", &f.path, &rows, f.row..f.end, i, window));
                            let line = diff_row(i, &rows, false, false, wrap, None, None, shift);
                            let diff = this.fork_commit.as_ref().and_then(|c| c.loaded.as_ref());
                            let blobs = diff.and_then(|(_, diff)| diff.blobs.get(&i)).cloned();
                            with_pictures(this, line, &dir, &files, &rows, i, blobs, cx)
                        }
                    }),
                )
                .size_full(),
            )
            .child(headers)
            .reveals_list(&c.state)
            .child(shell.scroll("fork-commit-diff").list_bar(&c.state, || {})),
    )
}

fn commit_list(shell: &Shell, key: &'static str, rows: impl Iterator<Item = Stateful<Div>>) -> Div {
    div().flex_1().min_h_0().flex().flex_col().child(
        div()
            .id(key)
            .flex_1()
            .min_h_0()
            .overflow_y_scroll()
            .px(px(theme::SPACE_20))
            .pb(px(theme::SPACE_24))
            .child(panel().flex().flex_col().children(rows))
            .scrolled(&shell.scroll(key)),
    )
}

/// When an unpushed commit was made. Nothing else shows in its place: undoing the newest one is
/// on its branch's row and in the branch's menu, so a commit's row never changes under the pointer.
fn unpushed_time(c: &Ahead, compact: bool) -> Div {
    let time = ago(SharedString::from(format!("unpushed-at-{}", c.sha)), c.at).when(compact, |d| d.type_xs()).when(!compact, |d| d.type_sm()).text_color(theme::muted());
    // A list row's time is the part of its second line that gives way, to the counts and the sign
    // mark; the full time stays on hover.
    if compact { div().min_w_0().child(time.min_w_0().overflow_hidden().whitespace_nowrap().text_ellipsis()) } else { div().flex_none().child(time) }
}

/// A row of a commit list in the detail pane: the fork's commits, or a branch's. `known` is what
/// the project's history says of the commit (the task it closed and its size), when it has it.
fn commit_row(
    shell: &Shell,
    i: usize,
    sha: &str,
    subject: &str,
    metadata: Option<(&Project, &Ahead)>,
    known: (Option<String>, Option<(u32, u32)>),
    summary: Option<actions::Target>,
    cx: &Context<Shell>,
) -> Stateful<Div> {
    let facts = CommitFacts {
        subject: subject.to_owned(),
        sha: sha.to_owned(),
        time: metadata.map(|(_, c)| unpushed_time(c, false).into_any_element()),
        size: known.1,
        signed: metadata.filter(|(p, _)| p.branch.as_ref().is_some_and(Branch::signs)).map(|(_, c)| c.signed),
        task: known.0,
        project: None,
        actions: summary.map(|s| actions::badge(shell, ("row-actions", i), s, true, cx).into_any_element()),
    };
    crate::controls::probe(action(("ahead", i)), || format!("commit row {i}"))
        .group("commit-row")
        .flex_none()
        .h(px(44.))
        .px(px(theme::SPACE_12))
        .flex()
        .items_center()
        .when(i > 0, |d| d.border_t_1().border_color(theme::rule()))
        .hover(|s| s.bg(theme::wash_hover()))
        .child(commit_line(format!("ahead-{i}"), facts, Density::Detail, false))
}

/// What a project's history says of one of its commits: the title of the task it closed, and its size.
fn commit_known(w: &World, project: &Project, sha: &str) -> (Option<String>, Option<(u32, u32)>) {
    let Some(c) = w.commit(&project.name, sha) else { return (None, None) };
    let task = (!c.task.is_empty()).then(|| project.find_task(&c.task).map_or(c.task.clone(), |t| t.title.clone()));
    (task, Some((c.added, c.removed)))
}

/// The line under a branch's title, when there is something to say that neither the title nor
/// the page's empty state does.
fn branch_summary(b: &Branch) -> Option<&'static str> {
    (b.upstream.is_empty() && !b.ahead.is_empty()).then_some("Not published yet")
}

/// How many tasks the commits to push close: a second count beside the commits' own.
fn branch_closes(w: &World, project: &Project, b: &Branch) -> Option<usize> {
    if b.upstream.is_empty() || b.ahead.is_empty() {
        return None;
    }
    {
        let tasks: std::collections::HashSet<&str> = b
            .ahead
            .iter()
            .filter_map(|a| w.commit(&project.name, &a.sha))
            .filter(|c| !c.task.is_empty())
            .map(|c| c.task.as_str())
            .collect();
        Some(tasks.len()).filter(|n| *n > 0)
    }
}

fn worktree_title(shell: &Shell, p: &Project, repo: &str, b: &Branch, pr: Option<&Incoming>, cx: &Context<Shell>) -> Div {
    let name = header_text(div(), DISPLAY, theme::TEXT_XL, FontWeight::SEMIBOLD)
        .min_w_0()
        .text_color(theme::text())
        .clipped_as(worktree_name(&p.name, repo).to_owned(), p.name.clone());
    if let Some(pr) = pr {
        return review_route(name, project_branch(repo, &b.name), pull_request::destination(shell, p, &pr.link, Some(pr), cx));
    }
    let (state, color) = worktree_push(b);
    if b.upstream.is_empty() {
        return div().flex().flex_col().min_w_0().child(name).child(
            div()
                .flex()
                .items_center()
                .gap(px(theme::SPACE_8))
                .type_sm()
                .text_color(theme::muted())
                .child(div().min_w_0().font_family(MONO).clipped(b.name.clone()))
                .child(status(state, color)),
        );
    }
    // A local upstream can contain slashes too. Only split a known remote ref.
    let (remote, branch) = p.tracked_branch().and_then(|(name, _)| name.split_once('/')).unwrap_or((repo, b.upstream.as_str()));
    let repository = if remote == "origin" && !p.github.is_empty() { &p.github } else { remote };
    let title = header_text(div(), theme::SANS, theme::TEXT_LG, FontWeight::MEDIUM)
        .min_w_0()
        .text_color(theme::body())
        .clipped_as(branch.to_owned(), b.upstream.clone());
    let checks = p.worktree_tip().and_then(|sha| shell.actions.commit(p, sha));
    // Pushed shows the branch itself; commits to push show the push mark in the state color.
    let symbol = if b.ahead.is_empty() { icon(Glyph::Branch, theme::ICON_MD, theme::muted()) } else { icon(Glyph::Push, theme::ICON_MD, color) };
    let hint = format!("{state} · {}", b.upstream);
    let destination = destination_title(shell, symbol, hint, title, checks, cx);
    let local = if b.name == branch { "" } else { b.name.as_str() };
    review_route(name, project_branch(repo, local), (destination, project_branch(repository, "")))
}

fn branch_detail(shell: &Shell, w: &World, project: &Project, b: &Branch, width: f32, cx: &mut Context<Shell>) -> Div {
    let unsigned = b.unsigned();
    // A person who does not sign by default but has a key can still sign on request.
    let sign_row = b.signing == Signing::Key;
    let busy = shell.op_running();
    let name = project.name.clone();
    let worktree = !project.worktree_of.is_empty();
    let watched = shell.worktree_watch(project);
    let pr = watched.and_then(|(_, watch)| watch.current());
    let published = b.ahead.is_empty();
    let can_create = published && project.worktree.as_ref().is_some_and(|w| !w.unknown && !w.missing.is_empty());
    let syncing = busy || shell.pulling.contains(&project.name);
    if let Some(form) = &shell.pull_request
        && let Some(previous) = form.worktree(project)
    {
        let held = if syncing {
            Some("Wait for the current command to finish".into())
        } else if !can_create || watched.is_none() {
            Some("Check the branch and its upstream before creating a pull request.".into())
        } else {
            None
        };
        return pull_request::render(shell, w, form, watched.map_or(previous, |(source, _)| source), held, cx);
    }
    let linked = pr.filter(|_| published);
    let cleanup = linked.filter(|pr| pr.merged_at_tip());
    let offer = watched.filter(|_| can_create && !syncing && pr.is_none());
    let held = if busy {
        Some("Another command is running. Wait for it to finish.")
    } else if shell.pulling.contains(&project.name) {
        Some("An update from the remote is running here. Wait for it to finish.")
    } else if b.name.is_empty() || b.name == "HEAD" {
        Some("This checkout is on no branch, so there is nothing to push. Switch to a branch first.")
    } else if b.upstream.is_empty() {
        // A new branch: Push publishes it, to the remote this names.
        b.publish_remote().err()
    } else if b.ahead.is_empty() {
        Some("No local commits to push")
    } else {
        None
    };
    // A merge that just finished here: its result, and the push as the next step when there is a
    // remote to push to. The note's button is then the page's one filled button.
    let merged_here = shell.just_merged.as_ref().is_some_and(|(p, _)| *p == project.name);
    let offers_push = merged_here && !b.upstream.is_empty() && !b.ahead.is_empty();
    let merged_note = merged_here.then(|| merged_note(shell, project, b, offers_push, held, cx));
    let remove_hold = if !worktree {
        None
    } else if busy || shell.pulling.contains(&project.name) {
        Some("Wait for the current command to finish")
    } else if w.runs.iter().any(|r| r.project == project.name) {
        Some("Stop the agent in this worktree first")
    } else if project.worktree.as_ref().is_none_or(|w| w.unknown) {
        Some("Git has not verified this worktree yet")
    } else {
        None
    };
    let failure = push_error(shell, &project.name, b);
    let push_running = shell.op.as_ref().is_some_and(|op| matches!(op.kind, OpKind::Push | OpKind::Sign)) && shell.op_running();
    let update = crate::model::push_face(failure, b.behind > 0, shell.pulling.contains(&project.name), project.background_loop == Some(true), push_running);
    let refused = update != crate::model::PushFace::Push;
    let actions = div().flex().flex_none().items_center().gap(px(theme::SPACE_8)).children(checkout_action(shell, &project.name, None, cx)).child({
        let face = if shell.running_on(OpKind::Sign, &project.name) {
            busy_button("branch-sign", "Signing…")
        } else if shell.running_on(OpKind::Push, &project.name) {
            busy_button_as("branch-push", Glyph::Push, push_busy(shell))
        } else if cleanup.is_some() {
            delete_locally(remove_hold, cx)
        } else if let Some(pr) = linked {
            pull_request::visit(pr.link.url(), true, cx)
        } else if let Some((source, watch)) = offer {
            if watch.failed {
                button("worktree-retry", "Check PR again", false).on_click(cx.listener(|this, _, _, cx| {
                    this.refresh_linked_pr(std::time::Duration::ZERO, cx);
                }))
            } else if watch.checking() {
                busy_button_as("checking-pr", Glyph::Fetch, "Checking for PR…")
            } else {
                pull_request::publish_button(source, &project.github, "Create pull request…", cx)
            }
        } else if update == crate::model::PushFace::Updating {
            // A long rebase says how far it is: each commit is replayed and signed again.
            busy_button_as("branch-update", Glyph::Fetch, match live::pull_progress(&project.path) {
                Some((at, of)) => format!("Rebasing {} of {}…", crate::model::fmt_count(at as u64), crate::model::fmt_count(of as u64)),
                None => "Updating from the remote…".to_string(),
            })
        } else if let crate::model::PushFace::UpdateHeld(why) = update {
            idle_button("branch-update", "Update from the remote", why)
        } else if let Some(why) = held.filter(|_| !refused) {
            idle_button("branch-idle", if unsigned > 0 { "Sign" } else { "Push" }, why)
        } else if refused {
            let pull = project.name.clone();
            crate::controls::probe(button("branch-update", "Update from the remote", !offers_push), || "branch update")
                .tipped(
                    "Fetches the remote and rebases this branch onto it. Uncommitted changes are kept. On a conflict the update is undone, and the project’s agent can resolve it. Push is in the menu beside this button.\nRuns git pull --rebase --autostash.",
                )
                .on_click(cx.listener(move |this, _, _, cx| this.update_project(&pull, cx)))
        } else if unsigned > 0 {
            crate::controls::probe(button("branch-sign", "Sign", !offers_push), || "branch sign")
                .tipped("Signs unsigned commits and their descendants with your key. Their IDs change. Nothing is pushed.\nRuns coop sign.")
                .on_click(cx.listener(|this, _, _, cx| this.start_op(OpKind::Sign, cx)))
        } else {
            let publish = b.publish_remote().ok().filter(|_| b.upstream.is_empty());
            crate::controls::probe(button("branch-push", "Push", !offers_push), || "branch push")
                .map(|d| match publish {
                    Some(remote) => d.tipped(format!(
                        "Publishes this branch to {remote} and sets it to follow {remote}/{0}.\nRuns git push {remote} {0}.",
                        b.name
                    )),
                    None => d.tipped("Sends this branch’s commits to its remote. Never forced.\nRuns git push."),
                })
                .on_click(cx.listener(move |this, _, _, cx| this.ask_push(vec![name.clone()], false, cx)))
        };
        let choices = (shell.run_menu == Some("push")).then(|| {
            let (fetch, pull) = (project.name.clone(), project.name.clone());
            let push = project.name.clone();
            crate::pieces::menu_card("menu-push", theme::MENU_LIST, cx)
                .when_some(cleanup, |d, pr| d.child(github_row(pr, cx)))
                .when(sign_row, |d| {
                    let why = if b.ahead.is_empty() {
                        Some("No commits to sign")
                    } else if b.without_signature() == 0 {
                        Some("All commits signed")
                    } else {
                        held
                    };
                    d.child(match why {
                        Some(why) => disabled_menu_row("branch-all-signed", "Sign", why).into_any_element(),
                        None => menu_row("branch-sign-row", None, "Sign".into(), Some("coop sign".into()), false)
                            .tipped("Signs these commits with your key. Their IDs change. Nothing is pushed.")
                            .on_click(cx.listener(|this, _, _, cx| {
                                this.run_menu = None;
                                this.start_op(OpKind::Sign, cx);
                            }))
                            .into_any_element(),
                    })
                })
                .when(unsigned == 0 && b.signs(), |d| {
                    let why = if b.ahead.is_empty() { "No commits to sign" } else { "All commits signed" };
                    d.child(disabled_menu_row("branch-all-signed", "Sign", why))
                })
                .when(unsigned > 0, |d| {
                    let row = match held {
                        Some(why) => disabled_menu_row("branch-sign-push", "Sign and push", why),
                        None => menu_row("branch-sign-push", None, "Sign and push".into(), Some("coop sign, git push".into()), false).on_click(cx.listener(
                            move |this, _, _, cx| {
                                this.run_menu = None;
                                this.ask_push(vec![push.clone()], false, cx);
                            },
                        )),
                    };
                    d.child(crate::controls::probe(row, || "branch menu sign and push"))
                })
                // The push the Push button runs, in the app; after a refusal, Update from the remote
                // is the main button and Push waits here. Sign and push stands for it while commits
                // are unsigned.
                .when(refused || unsigned == 0, |d| {
                    let push = project.name.clone();
                    let row = match held {
                        Some(why) => disabled_menu_row("push-again", "Push", why),
                        None => menu_row("push-again", None, "Push".into(), Some("git push".into()), false).on_click(cx.listener(move |this, _, _, cx| {
                            this.run_menu = None;
                            this.ask_push(vec![push.clone()], false, cx);
                        })),
                    };
                    d.child(crate::controls::probe(row, || "branch menu push"))
                })
                .child(uncommit::menu_entry(shell, project, cx))
                .child(
                    // Each names its Git command, so someone who knows Git knows what runs.
                    menu_row("push-fetch", None, "Check the remote".into(), Some("git fetch".into()), false)
                        .tipped("Reads what the remote has. Your branch and your files do not change.")
                        .on_click(cx.listener(move |this, _, _, cx| this.sync_branch(&fetch, false, cx))),
                )
                .child(
                    menu_row("push-pull", None, "Update from the remote".into(), Some("git pull --rebase --autostash".into()), false)
                        .tipped("Fetches the remote and rebases this branch onto it. On a conflict the update is undone, and the project’s agent can resolve it.")
                        .on_click(cx.listener(move |this, _, _, cx| this.update_project(&pull, cx))),
                )
                .when(worktree && cleanup.is_none(), |d| {
                    d.child(div().my(px(theme::SPACE_4)).h(px(1.)).flex_none().bg(theme::rule())).child(removal_row(
                        "worktree-remove",
                        "Remove worktree…",
                        remove_hold,
                        cx,
                    ))
                })
        });
        let primary = !offers_push && (held.is_none() || update == crate::model::PushFace::Update || (linked.is_some() && cleanup.is_none()) || offer.is_some_and(|(_, w)| !w.failed && !w.checking()));
        // While the removal card asks below, the header's button waits, so one button decides.
        let confirming = worktree && shell.confirm_discard;
        let face = if confirming { idle_button("branch-confirming", if cleanup.is_some() { "Delete locally" } else { "Remove the worktree" }, CONFIRM_BELOW) } else { face };
        split_action(face.track_focus(&shell.confirm_opener[0]), "push", choices, primary && !confirming, "More branch actions", cx)
    });
    let log = ButtonSize::SMALL.button("push-log", "Show the log", false).flex_none().on_click(cx.listener(|this, _, _, cx| {
        if let Some(op) = this.op.clone().filter(|op| op.kind == OpKind::Push) {
            this.op_console(&op, cx);
        }
    }));
    // Git needed a password or a passphrase, which the app cannot ask for: a terminal can.
    let in_terminal = (failure == Some(crate::model::AUTH_FAILED)).then(|| {
        let terminal = project.name.clone();
        crate::controls::probe(ButtonSize::SMALL.button("push-terminal", "Push in a terminal", false), || "branch push in a terminal")
            .flex_none()
            .tooltip(command_tip("Git needs a password or a passphrase, which you can type in a terminal. Opens one in the project and runs", "git push"))
            .map(|d| crate::controls::Carded::detailed(d, "Git needs a password or a passphrase, which you can type in a terminal. Opens one in the project and runs git push"))
            .on_click(cx.listener(move |this, _, _, cx| this.push_in_terminal(&terminal, cx)))
    });
    // The branch's own status word turns into the reason; a worktree has no such word, so it gets the notice.
    let (inline, notice) = match failure {
        Some(reason) if worktree => (None, Some(notice(Tone::Fail, "The push failed", reason).items_center().child(log).children(in_terminal))),
        Some(reason) => (
            Some(div().flex().flex_none().items_center().gap(px(theme::SPACE_8)).child(status(reason, theme::danger())).child(log).children(in_terminal)),
            None,
        ),
        None => (None, None),
    };
    let min_width = if pr.is_some() || offer.is_some() { 985. } else { 850. };
    let (beside, underneath) = if worktree && width < min_width { (None, Some(actions)) } else { (Some(actions), None) };
    let heading = if worktree {
        let title = worktree_title(shell, project, &repo_name(w, &project.name), b, pr, cx);
        review_heading(icon(Glyph::Branch, theme::ICON_LG, theme::text()), title, beside)
    } else {
        // The same word as the branch's row in the list; a push failure comes with its log.
        let indicator = inline.or_else(|| (!b.ahead.is_empty() || b.behind > 0).then(|| branch_word(shell, &project.name, b, true)).flatten());
        review_heading(
            icon(Glyph::Push, theme::ICON_LG, theme::text()),
            div()
                .flex_1()
                .min_w_0()
                .flex()
                .items_end()
                .gap(px(theme::SPACE_8))
                .when(failure.is_some(), |d| d.flex_wrap().gap_y(px(theme::SPACE_2)))
                .child(
                    header_text(div(), DISPLAY, theme::TEXT_XL, FontWeight::SEMIBOLD)
                        .min_w_0()
                        .max_w(px(280.))
                        .text_color(theme::text())
                        .clipped(project.name.clone()),
                )
                .child(branch_switcher(shell, w, project, b, cx))
                .children(indicator.map(|d| header_text(d, theme::SANS, theme::TEXT_SM, FontWeight::SEMIBOLD))),
            beside,
        )
    };
    // Row 2, the facts, under the title as on a fork and a commit.
    let facts = (!worktree)
        .then(|| branch_summary(b))
        .flatten()
        .map(|said| div().type_base().text_color(theme::muted()).clipped(said));
    // Once everything is pushed, compare the worktree to the default branch.
    let commits = if b.ahead.is_empty() { project.worktree.as_ref().map_or(&[][..], |w| w.missing.as_slice()) } else { &b.ahead };
    let total = commits.len();
    let merged = merged_worktree(project, b, pr);
    let header = div()
        .flex_none()
        .px(px(theme::SPACE_20))
        .pb(px(theme::SPACE_12))
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_8))
        .child(heading)
        .children(facts)
        .children(notice)
        .children(merged_note)
        .when(total > 0 || underneath.is_some(), |d| {
            d.child(
                div()
                    .flex()
                    .items_center()
                    .gap(px(theme::SPACE_8))
                    .type_base()
                    .text_color(theme::muted())
                    .when(total > 0, |d| {
                        let label =
                            if worktree && merged.is_none() { worktree_commits(project.worktree.as_ref(), b) } else { "Commits".into() };
                        // The tasks they close share the count's line and take no row of their own.
                        let closes = (!worktree).then(|| branch_closes(w, project, b)).flatten();
                        d.child(section_label(label, Some(total.to_string())).min_w_0())
                            .when_some(closes, |d, n| {
                                let said = if n == 1 { "These commits close 1 task".to_string() } else { format!("These commits close {n} tasks") };
                                d.child(
                                    section_label("Tasks closed", Some(crate::model::fmt_count(n as u64)))
                                        .id("branch-closes")
                                        .ml(px(theme::SPACE_12))
                                        .flex_none()
                                        .tipped(said),
                                )
                            })
                    })
                    .when_some(underneath, |d, a| d.child(a.ml_auto().max_w_full().flex_wrap())),
            )
        })
        .when(worktree && shell.confirm_discard, |d| {
            // The second press. It says, fact by fact, what exists only in this folder.
            let Some(state) = project.worktree.as_ref().filter(|_| remove_hold.is_none()) else {
                return d.child(
                    div().flex().items_center().gap(px(theme::SPACE_8)).child(remove_hold.unwrap_or("Git has not verified this worktree yet")).child(
                        button("worktree-back", "Cancel", false).on_click(cx.listener(|this, _, _, cx| {
                            this.confirm_discard = false;
                            cx.notify();
                        })),
                    ),
                );
            };
            let (question, confirm) = if cleanup.is_some() {
                (format!("Delete worktree {} locally?", project.name), "Delete locally")
            } else {
                (format!("Remove worktree {}?", project.name), "Remove the worktree")
            };
            let (dirty, n) = (state.dirty, state.missing.len());
            let open = project.counts[0] + project.counts[1] + project.counts[2];
            // (nothing is lost by it, what it says)
            let mut facts: Vec<(bool, String)> = Vec::new();
            let detached = b.name == "HEAD";
            let line =
                merged.map_or_else(|| worktree_line(state, b), |pr| format!("Pull request #{} was merged into {}.", pr.link.number(), state.base));
            facts.push((!detached || n == 0, line));
            facts.push(if dirty { (false, "Uncommitted changes here are deleted.".into()) } else { (true, "No uncommitted changes.".into()) });
            if open > 0 {
                facts.push((false, format!("{} in this folder's own queue {} deleted.", if open == 1 { "1 open task".to_string() } else { format!("{open} open tasks") }, if open == 1 { "is" } else { "are" })));
            }
            let retention = if detached {
                "This checkout is not on a branch, so its commits can be lost. Create a branch for those you need first.".to_string()
            } else {
                format!("The branch {} stays.", b.name)
            };
            let said = format!("Git deletes {} and its local files, including ignored tasks and artifacts. {retention}", project.path);
            let name = project.name.clone();
            d.child(confirm_card(
                Tone::Fail,
                question,
                div()
                            .child(said)
                            .children(facts.into_iter().map(|(fine, text)| div().flex().items_center().gap(px(theme::SPACE_8)).type_base().child(icon(if fine { Glyph::Passed } else { Glyph::Warning }, theme::ICON_SM, if fine { theme::success() } else { theme::warning() })).child(div().min_w_0().text_color(if fine { theme::body() } else { theme::text() }).child(text)))),
                button("worktree-cancel", "Cancel", false).track_focus(&shell.confirm_focus).on_click(cx.listener(|this, _, _, cx| {
                    this.confirm_discard = false;
                    cx.notify();
                })),
                danger_button("worktree-go", confirm).on_click(cx.listener(move |this, _, _, cx| this.remove_worktree(&name, dirty, cx))),
            ))
        });

    let shown = shell.rows_shown("branch-commits", ROWS_PAGE, total);
    let listed = &commits[..shown.min(total)];
    let body = if listed.is_empty() && worktree && project.worktree.is_none() && project.history_unread {
        shell.loading_state("Comparing branches…")
    } else if listed.is_empty() {
        let (icon, title, hint) = if worktree && project.worktree.as_ref().is_none_or(|w| w.unknown) {
            (Glyph::Branch, "No comparison available", "")
        } else if worktree {
            (Glyph::Merged, "No commits to merge", "")
        } else if b.unborn {
            (Glyph::Branch, "No commits yet", "")
        } else if b.upstream.is_empty() {
            (Glyph::Branch, "Not published yet", "")
        } else {
            (Glyph::Push, "No commits to push", "")
        };
        div().flex_1().min_h_0().flex().items_center().child(empty_state(icon, title, hint))
    } else {
        commit_list(
            shell,
            "branch-commits",
            listed.iter().enumerate().map(|(i, c)| {
                let summary = shell.actions.commit(project, &c.sha);
                let (name, sha) = (project.name.clone(), c.sha.clone());
                commit_row(shell, i, &c.sha, &c.subject, Some((project, c)), commit_known(w, project, &c.sha), summary, cx)
                    .on_click(cx.listener(move |this, _, _, cx| this.open_commit(&name, &sha, cx)))
            }),
        )
    };
    div().flex_1().min_w_0().h_full().flex().flex_col().child(header).child(body)
}

fn commit_metadata() -> Div {
    div().flex().items_center().gap(px(theme::SPACE_6)).type_sm().line_height(px(theme::LINE_BASE)).text_color(theme::muted()) // looser: the row holds the commit's chips
}

/// Where a commit row is drawn: in the Review list (`List`, or `Nested` under its branch, set in
/// so its subject starts where the names above it start) or in a commit list of the detail pane.
#[derive(Clone, Copy, PartialEq)]
pub(super) enum Density {
    List,
    Nested,
    Detail,
}

/// What one commit row shows. `signed` is set only for a person who signs commits; `task` is the
/// title of the task the commit closed; `project` names it where the list mixes projects.
#[derive(Default)]
pub(super) struct CommitFacts {
    pub subject: String,
    pub sha: String,
    pub time: Option<AnyElement>,
    pub size: Option<(u32, u32)>,
    pub signed: Option<bool>,
    pub task: Option<String>,
    pub project: Option<String>,
    pub actions: Option<AnyElement>,
}

/// More commits are coming: a commit row's parts and colors where the next one will be, its text
/// changing and its size squares gray, so the end of what is read so far does not look like the
/// end of the history.
fn commit_placeholder() -> Stateful<Div> {
    div()
        .id("commit-loading")
        .flex_none()
        .px(px(ROW_INSET))
        .py(px(theme::SPACE_8))
        .border_1()
        .border_color(gpui::transparent_black())
        .flex()
        .items_center()
        .gap(px(theme::SPACE_12))
        .child(list_box(30.).child(icon(Glyph::Commit, theme::ICON_SM, theme::muted())))
        .child(
            div()
                .flex_1()
                .min_w_0()
                .flex()
                .flex_col()
                .gap(px(theme::SPACE_2))
                .child(
                    scramble(34, 1)
                        .type_md()
                        .line_height(px(theme::LINE_BASE)) // tighter: a subject clamps to two lines in a dense row
                        .font_weight(FontWeight::MEDIUM)
                        .text_color(theme::text()),
                )
                .child(
                    commit_metadata()
                        .child(scramble(9, 2).text_color(theme::body()))
                        .child(dot_sep())
                        .child(scramble(7, 3))
                        .child(dot_sep())
                        .child(scramble(5, 4))
                        .child(div().flex_1())
                        .child(
                            div()
                                .flex()
                                .flex_none()
                                .items_center()
                                .gap(px(theme::SPACE_6))
                                .font_weight(FontWeight::MEDIUM)
                                .child(div().flex().text_color(theme::success()).child("+").child(scramble(2, 5).text_color(theme::success())))
                                .child(div().flex().text_color(theme::danger()).child("−").child(scramble(2, 6).text_color(theme::danger())))
                                .child(diff_squares(0, 0)),
                        ),
                ),
        )
}

/// The time of a commit as every commit row writes it, with the exact time on hover.
fn commit_time(id: impl Into<gpui::ElementId>, at: SystemTime) -> AnyElement {
    ago(id, at).flex_none().into_any_element()
}

/// The least width of a project's name on a Review list row: a few letters and the ellipsis.
const LIST_NAME_MIN: f32 = 40.;
/// The longest project name a Review list row always shows whole.
const LIST_NAME_WHOLE: usize = 6;

/// The leading box of a row in the Review list, which holds the row's identity glyph.
fn list_box(size: f32) -> Div {
    div().size(px(size)).flex().flex_none().items_center().justify_center().rounded(px(theme::RADIUS_8)).bg(theme::fill_control())
}

/// One commit, drawn the same way everywhere: its glyph (the task it closed, else a commit), its
/// subject, then its id, its time, its signing, its checks and its size. The list stacks the facts
/// under the subject; the detail pane keeps them on the subject's line.
pub(super) fn commit_line(id: impl Into<SharedString>, f: CommitFacts, density: Density, lit: bool) -> Div {
    let id: SharedString = id.into();
    let glyph = match &f.task {
        Some(title) => div()
            .id(SharedString::from(format!("{id}-task")))
            .flex_none()
            .tipped(format!("Closed task: {title}"))
            // The task it closed, as a thing: a green mark here would read as the checks mark at the end.
            .child(icon(Glyph::TaskClosed, theme::ICON_SM, theme::muted()))
            .into_any_element(),
        None => icon(Glyph::Commit, theme::ICON_SM, theme::muted()).into_any_element(),
    };
    let slot = match density {
        Density::List => list_box(30.).child(glyph),
        Density::Nested => list_box(20.).child(glyph),
        Density::Detail => div().w(px(16.)).flex().flex_none().justify_center().child(glyph),
    };
    let sign = f.signed.map(|signed| if signed { status("Signed", theme::success()) } else { status("Unsigned", theme::attention()) });
    // A list row's second line is narrow: a project name or a sign mark there takes the room of the
    // squares, and the mark stands with the counts, so neither is drawn over the other. The name
    // keeps a readable start and shows in full on hover.
    let list = density != Density::Detail;
    let crowded = list && (f.project.is_some() || sign.is_some());
    let (sign_in_facts, sign_at_end) = if list { (None, sign) } else { (sign, None) };
    let facts = commit_metadata()
        .when_some(f.project, |d, name| {
            // A short name is never cut; a longer one keeps its first letters.
            let least = if list && name.chars().count() > LIST_NAME_WHOLE { LIST_NAME_MIN } else { 0. };
            let shown = div().when(least == 0. && list, |d| d.flex_none()).min_w(px(least)).max_w(px(110.)).text_color(theme::body()).clipped(name);
            d.child(crate::controls::probe(shown, || format!("{id} name"))).child(dot_sep())
        })
        .child(short_id(&f.sha, 7))
        // In the detail pane's table each fact is a column: as wide in every row, so the ids,
        // the times, the signing and the counts stand under each other.
        .when_some(f.time, |d, time| d.child(dot_sep()).child(if list { time } else { div().w(px(COMMIT_TIME_W)).flex_none().child(time).into_any_element() }))
        .when_some(sign_in_facts, |d, sign| d.child(div().w(px(COMMIT_SIGN_W)).flex_none().flex().child(sign)));
    let end = div()
        .flex()
        .flex_none()
        .items_center()
        .gap(px(theme::SPACE_8))
        .children(f.actions)
        .children(sign_at_end.map(|sign| crate::controls::probe(sign, || format!("{id} sign"))))
        .when_some(f.size, |d, (added, removed)| {
            d.child(if !list {
                column_counts(added, removed)
            } else if crowded {
                numbers(added, removed)
            } else {
                row_counts(added, removed)
            })
        });
    let subject = div().min_w_0().text_color(if lit || density != Density::Nested { theme::text() } else { theme::body() });
    let row = div().flex_1().min_w_0().flex().items_center().gap(px(theme::SPACE_12));
    match density {
        Density::Detail => row
            .child(slot)
            .child(subject.flex_1().clipped(f.subject))
            .child(facts.flex_none())
            .child(end),
        Density::List | Density::Nested => row.child(slot).child(
            div()
                .flex_1()
                .min_w_0()
                .flex()
                .flex_col()
                .gap(px(theme::SPACE_2))
                .child(
                    subject
                        .type_md()
                        .line_height(px(theme::LINE_BASE)) // tighter: a subject clamps to two lines in a dense row
                        .font_weight(FontWeight::MEDIUM)
                        .clamped(2, f.subject),
                )
                .child(
                    div().flex().items_center().justify_between().gap(px(theme::SPACE_8))
                        .child(crate::controls::probe(facts.min_w_0().overflow_hidden(), || format!("{id} meta")))
                        .child(crate::controls::probe(end, || format!("{id} end"))),
                ),
        ),
    }
}

fn commit_detail(shell: &Shell, w: &World, project: &str, sha: &str, cx: &mut Context<Shell>) -> Div {
    let shipped = w.commit(project, sha);
    let ahead = w.project(project).and_then(|p| {
        p.branch.iter().flat_map(|b| &b.ahead).chain(p.worktree.iter().flat_map(|tree| &tree.missing)).find(|c| c.sha == sha)
    });
    let subject = shipped.map(|c| c.subject.clone()).or_else(|| ahead.map(|c| c.subject.clone())).unwrap_or_else(|| sha.to_string());
    let at = shipped.map(|c| c.at).or_else(|| ahead.map(|c| c.at));
    let task = shipped.map(|c| c.task.clone()).unwrap_or_default();
    let who = shipped.and_then(Shipped::who);
    // "(#N)" at the end of the subject links the pull request when origin is on GitHub.
    let github = w.project(project).map(|p| p.github.clone()).unwrap_or_default();
    let pr = pull_request(&subject).filter(|_| !github.is_empty()).map(|(text, n, after)| (text.to_string(), n, after.to_string()));
    let title = title_xl();
    let title = match pr {
        None => title.child(subject),
        Some((text, n, after)) => {
            let url = format!("https://github.com/{github}/pull/{n}");
            title
                .flex()
                .flex_wrap()
                .items_baseline()
                .gap_x(px(theme::SPACE_8))
                .child(text)
                .child(
                    action("commit-pr")
                        .flex_none()
                        .text_color(theme::cyan())
                        .hover(|s| s.underline())
                        .tipped(url.clone())
                        .on_click(cx.listener(move |this, _, _, cx| this.open_link(&url, cx)))
                        .child(format!("#{n}")),
                )
                .when(!after.is_empty(), |d| d.child(after))
        }
    };
    // A long body folds after a few lines.
    let body_text = shell.commit_body.clone();
    let long = body_text.lines().count() > BODY_LINES || body_text.len() > 90 * BODY_LINES;
    let open = shell.body_open;
    let message = (!body_text.is_empty()).then(|| {
        div()
            .flex()
            .flex_col()
            .items_start()
            .gap(px(theme::SPACE_4))
            .child(
                div()
                    .max_w(px(760.))
                    .type_md()
                    .text_color(theme::body())
                    // GPUI clamps a paragraph's wrapped rows, not the lines after a line break.
                    .map(|d| {
                        if long && !open {
                            let preview = body_text.lines().take(BODY_LINES).collect::<Vec<_>>().join("\n");
                            d.clamped_styled(BODY_LINES, gpui::StyledText::new(preview), body_text.into())
                        } else {
                            d.child(body_text)
                        }
                    }),
            )
            .when(long, |d| {
                d.child(
                    action("commit-body-fold")
                        .type_base()
                        .text_color(theme::muted())
                        .hover(|s| s.text_color(theme::text()))
                        .on_click(cx.listener(|this, _, _, cx| {
                            this.body_open = !this.body_open;
                            cx.notify();
                        }))
                        .child(if open { "Show less" } else { "Show more" }),
                )
            })
    });
    let totals = shell.diff.as_ref().map(|d| (d.files, d.added, d.removed)).or_else(|| shipped.map(|c| (c.files, c.added, c.removed)));
    // Wrap the details as a group so a separator never ends up on its own.
    let identity = commit_metadata()
        .min_w_0()
        .when(shell.scope.project.as_deref() != Some(project) && shell.commit_from.as_deref() != Some(project), |d| {
            d.child(div().min_w_0().text_color(theme::body()).clipped(repo_name(w, project))).child(dot_sep())
        })
        .when_some(who, |d, who| d.child(div().min_w_0().clipped(who)).child(dot_sep()))
        .child({
            let full = sha.to_string();
            action("commit-hash")
                .flex_none()
                .hover(|s| s.text_color(theme::text()))
                .tipped(format!("Copies {sha}"))
                .on_click(cx.listener(move |this, _, _, cx| this.copy(&full, cx)))
                .child(mono(sha.chars().take(7).collect::<String>()).type_xs())
        })
        .when_some(at, |d, at| d.child(dot_sep()).child(ago("commit-at", at).flex_none()));
    let checks = w.project(project).and_then(|p| shell.actions.commit(p, sha));
    let show_task = !task.is_empty() && w.project(project).is_some_and(|p| p.find_task(&task).is_some());
    let details = commit_metadata()
        .flex_none()
        .when_some(checks, |d, summary| {
            d.child(actions::badge(shell, "commit-actions", summary, false, cx)).when(totals.is_some() || show_task, |d| d.child(dot_sep()))
        })
        .when_some(totals, |d, (files, added, removed)| {
            d.child(num(format!("{files} {}", if files == 1 { "file" } else { "files" })))
                .child(counts(added, removed))
                .when(show_task, |d| d.child(dot_sep()))
        })
        .when(show_task, |d| {
            let project = project.to_owned();
            d.child(
                action("commit-task")
                    // Named for the window self-test, which walks Tab to it.
                    .tipped_in("CommitTask", task.clone())
                    .flex()
                    .flex_none()
                    .items_center()
                    .gap(px(theme::SPACE_6))
                    .hover(|s| s.text_color(theme::text()))
                    .on_click(cx.listener(move |this, _, _, cx| this.open_task(&project, &task, cx)))
                    .child(icon(Glyph::TaskClosed, theme::ICON_SM, theme::muted()))
                    .child("Task"),
            )
        });
    let body = match &shell.diff {
        None => shell.loading_state("Reading the diff…"),
        Some(diff) => {
            let dir = w.project(project).map(|p| p.path.clone()).unwrap_or_default();
            diff_list(shell, diff.rows.clone(), project, dir, Some(live::editor_name()), cx)
        }
    };
    div()
        .flex_1()
        .min_w_0()
        .h_full()
        .flex()
        .flex_col()
        .child(
            div()
                .flex_none()
                .px(px(theme::SPACE_20))
                .pb(px(theme::SPACE_12))
                .flex()
                .flex_col()
                .gap(px(theme::SPACE_6))
                // Opened from a branch's page: the way back to it.
                .when_some(shell.commit_from.clone(), |d, from| {
                    let to = from.clone();
                    let branch = w.project(&from).and_then(|p| p.branch.as_ref()).map_or("", |b| b.name.as_str());
                    let goes = if branch.is_empty() { format!("Goes back to {from}") } else { format!("Goes back to {from} on {branch}") };
                    d.child(
                        // Tight at the left, so its arrow lines up with the heading under it. As
                        // wide as its label: the column would stretch it across the page.
                        crate::controls::probe(ButtonSize::REGULAR.ghost_frame("commit-back", false), || "commit back")
                            .self_start()
                            .px(px(theme::SPACE_6))
                            .max_w_full()
                            .tipped(goes)
                            .on_click(cx.listener(move |this, _, _, cx| this.open_branch(&to, cx)))
                            .child(icon(Glyph::Left, theme::ICON_SM, theme::muted()))
                            .child(project_branch(&from, branch)),
                    )
                })
                .child({
                    // The main place holds Uncommit (the newest commit not pushed) or Undo this change… (a shipped one).
                    // One of the two, never both: a commit that can be taken off needs no second commit
                    // that undoes it.
                    let main: Vec<_> = w
                        .project(project)
                        .and_then(|p| uncommit::header_button(shell, p, sha, cx))
                        .or_else(|| undo::header_button(w, project, sha, cx))
                        .into_iter()
                        .collect();
                    let actions = (!main.is_empty()).then(|| div().flex().flex_none().items_center().gap(px(theme::SPACE_8)).children(main));
                    review_heading(icon(Glyph::Commit, theme::ICON_LG, theme::text()), title.min_w_0(), actions)
                })
                .child(div().flex().flex_wrap().items_center().gap_x(px(theme::SPACE_16)).gap_y(px(theme::SPACE_4)).child(identity).child(details))
                .children(undo::card(shell, w, project, sha, cx))
                .children(message),
        )
        .child(well().when(shell.diff.is_some(), |d| d.child(review_bar(shell, w, cx)).children(auto_review_failed(shell, cx))).child(body))
}

fn section(title: &str, count: impl ToString) -> Div {
    section_label(title.to_string(), Some(count.to_string())).flex_none().h(px(30.)).mt(px(theme::SPACE_6)).px(px(theme::SPACE_16))
}

/// A list row's padding inside its 1-point border: its glyph starts under the section label.
const ROW_INSET: f32 = theme::SPACE_16 - 1.;

fn item(id: SharedString, on: bool) -> Stateful<Div> {
    crate::controls::row(div().id(id))
        .flex_none()
        .px(px(ROW_INSET))
        .py(px(theme::SPACE_8))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_12))
        .rounded(px(theme::RADIUS_10))
        .map(|d| selected_row(d, on))
        .when(!on, |d| d.hover(|s| s.bg(theme::wash_hover())))
}

/// A focused project may include worktrees tracking different destinations.
/// At the status command's 200-commit limit we cannot rule out further local commits.
fn shipped_title(w: &World, scope: &Scope, commits: &[&Shipped]) -> String {
    let Some(project) = scope.project.as_deref() else { return "Shipped".into() };
    let upstream = |name: &str| {
        w.project(name)
            .and_then(|p| p.branch.as_ref())
            .filter(|b| !b.upstream.is_empty() && b.ahead.len() < 200)
            .map(|b| b.upstream.as_str())
    };
    let Some(destination) = upstream(project) else { return "Shipped".into() };
    if scope.also.iter().any(|name| upstream(name) != Some(destination) && commits.iter().any(|c| &c.project == name)) {
        return "Shipped".into();
    }
    format!("Shipped to {}", destination.strip_prefix("origin/").unwrap_or(destination))
}

/// The newest commit Shipped lists, which Review opens on when nothing waits for a person.
pub fn newest_shipped<'a>(w: &'a World, scope: &Scope) -> Option<&'a Shipped> {
    shipped_list(w, scope).0.first().copied()
}

/// The commits Shipped lists, newest first, and the projects whose older commits it needs next.
/// A repository and its worktrees share their history, so a commit is listed once. While a
/// project has older commits to read, no other project's commit from its oldest read second or
/// before is listed, so a page read later never lands between rows already shown.
pub(crate) fn shipped_list<'a>(w: &'a World, scope: &Scope) -> (Vec<&'a Shipped>, Vec<&'a str>) {
    ShippedOrder::default().list(w, scope)
}

// Keep just the order, so a redraw always reads the current commit metadata.
// Unrelated updates (including CPU samples) leave the list intact.
#[derive(Default)]
pub struct ShippedOrder {
    key: Option<u64>,
    commits: Vec<usize>,
    older: Vec<usize>,
}

impl ShippedOrder {
    fn list<'a>(&mut self, w: &'a World, scope: &Scope) -> (Vec<&'a Shipped>, Vec<&'a str>) {
        let mut key = DefaultHasher::new();
        (w.history_key, &scope.project, &scope.also).hash(&mut key);
        for p in w.projects.iter().filter(|p| scope.has_project(&p.name)) {
            (&p.name, p.worktree_of.is_empty()).hash(&mut key);
            if let Some(branch) = p.branch.as_ref().filter(|b| !b.upstream.is_empty()) {
                for c in &branch.ahead {
                    c.sha.hash(&mut key);
                }
            }
        }
        let key = key.finish();
        // The simulator edits history in place without a Git log key.
        if w.history_key == 0 || self.key != Some(key) {
            (self.commits, self.older) = shipped_order(w, scope);
            self.key = Some(key);
        }
        (self.commits.iter().map(|&i| &w.history[i]).collect(), self.older.iter().map(|&i| w.history_more[i].as_str()).collect())
    }
}

fn shipped_order(w: &World, scope: &Scope) -> (Vec<usize>, Vec<usize>) {
    // A commit that waits to be pushed is listed under its branch, so Shipped holds only what
    // is on the upstream already. A branch with no upstream has nowhere to push to: its commits
    // stay under Shipped.
    let waiting: std::collections::HashSet<&str> = w
        .projects
        .iter()
        .filter(|p| scope.has_project(&p.name))
        .filter_map(|p| p.branch.as_ref())
        .filter(|b| !b.upstream.is_empty())
        .flat_map(|b| b.ahead.iter().map(|c| c.sha.as_str()))
        .collect();
    // A commit the repository lists too is listed under the repository, not one of its worktrees.
    let worktrees: std::collections::HashSet<_> =
        w.projects.iter().filter(|p| !p.worktree_of.is_empty() && scope.has_project(&p.name)).map(|p| p.name.as_str()).collect();
    let scoped = || w.history.iter().enumerate().filter(|(_, c)| scope.has_project(&c.project));
    let mut in_repository = std::collections::HashSet::new();
    if !worktrees.is_empty() {
        in_repository.extend(scoped().filter(|(_, c)| !worktrees.contains(c.project.as_str())).map(|(_, c)| c.sha.as_str()));
    }
    let mut oldest = std::collections::HashMap::new();
    let mut seen = std::collections::HashSet::new();
    let mut commits = Vec::new();
    for (index, c) in scoped() {
        // Page boundaries include the commits hidden by deduplication or waiting for a push.
        if !w.history_more.is_empty() {
            oldest.entry(c.project.as_str()).and_modify(|t: &mut SystemTime| *t = (*t).min(c.at)).or_insert(c.at);
        }
        let duplicate = worktrees.contains(c.project.as_str()) && in_repository.contains(c.sha.as_str());
        if !duplicate && !waiting.contains(c.sha.as_str()) && seen.insert(c.sha.as_str()) {
            commits.push(index);
        }
    }
    let unread: Vec<_> = w.history_more.iter().enumerate().filter_map(|(i, p)| Some((i, *oldest.get(p.as_str())?))).collect();
    let edge = unread.iter().map(|p| p.1).max();
    let next: Vec<usize> = unread.into_iter().filter(|p| Some(p.1) == edge).map(|p| p.0).collect();
    if let Some(edge) = edge {
        commits.retain(|&i| w.history[i].at > edge || next.iter().any(|&p| w.history_more[p] == w.history[i].project));
    }
    // Stable, so commits made in the same second keep Git's order.
    commits.sort_by_key(|&i| std::cmp::Reverse(w.history[i].at));
    (commits, next)
}

/// The repository a project's commits belong to: for a git worktree, the repository's project as
/// the list names it, else its folder's name.
fn repo_name(w: &World, project: &str) -> String {
    let Some(p) = w.project(project).filter(|p| !p.worktree_of.is_empty()) else { return project.to_string() };
    w.projects.iter().find(|m| m.path == p.worktree_of).map(|m| m.name.clone()).unwrap_or_else(|| {
        std::path::Path::new(&p.worktree_of).file_name().map_or_else(|| project.to_string(), |n| n.to_string_lossy().into_owned())
    })
}

/// A list row's project label, or None when the window is scoped to that project: every row would
/// repeat it. A worktree listed under its repository's scope keeps its own name, which tells rows apart.
pub(crate) fn shown_label(w: &World, scope: &Scope, label: String) -> Option<String> {
    match scope.project.as_deref() {
        Some(s) if label == s || label == repo_name(w, s) => None,
        _ => Some(label),
    }
}

/// The width of the list on the left, with its right border.
pub fn list_width(window: &gpui::Window) -> f32 {
    // Keep a full row of fork tabs at the minimum window width.
    (f32::from(window.viewport_size().width) - RAIL - 592.).clamp(340., 396.)
}

/// How many lines of a commit's message body show before "Show more".
const BODY_LINES: usize = 4;

/// How many of a branch's unpushed commits the list shows before "Show more".
const BRANCH_ROWS: usize = 6;
/// The words of a Show more or Show fewer button, after the arrow for the way the list goes.
fn fold_words(glyph: Drawn, words: String) -> Div {
    div().flex().items_center().gap(px(theme::SPACE_6)).child(icon(glyph, theme::ICON_SM, theme::muted())).child(words)
}

/// The row under a list of commits: "Show N more" at its left and "Show fewer" at its right, set
/// in so the left words start under the commits' subjects. Nothing with neither.
fn more_fewer(more: Option<Stateful<Div>>, fewer: Option<Stateful<Div>>) -> Option<gpui::AnyElement> {
    if more.is_none() && fewer.is_none() {
        return None;
    }
    Some(
        div()
            .flex_none()
            .ml(px(theme::SPACE_12))
            .pl(px(theme::SPACE_12 + 20. + theme::SPACE_12 - theme::SPACE_8))
            .pr(px(ROW_INSET))
            .flex()
            .items_center()
            .children(more)
            .child(div().flex_1())
            .children(fewer)
            .into_any_element(),
    )
}

/// How many shipped commits a repository's group reads ahead before anyone asks for more.
const SHIPPED_PRELOAD: usize = 40;

/// How many rows of a fork's commits and files, or of a branch's commits, are drawn at first; one
/// more page each time the list is scrolled near its end.
const ROWS_PAGE: usize = 100;

/// A branch with commits its upstream lacks, listed under "Not pushed".
fn unpushed(p: &Project) -> Option<&Branch> {
    p.branch.as_ref().filter(|b| !b.ahead.is_empty() && !b.upstream.is_empty())
}

/// A count as the row's pull and push icons write it: whole up to 999, then in thousands.
fn short_count(n: usize) -> String {
    match n {
        0..=999 => n.to_string(),
        1000..=9949 => format!("{:.1}k", n as f32 / 1000.),
        _ => format!("{}k", (n + 500) / 1000),
    }
}

/// A row's pull or push icon. With nothing to move it is the plain icon, muted. With commits to
/// move it is lit: the same icon in the body color, with the count hung under it in small
/// tabular figures as heavy as the icon's stroke. `what` ends the
/// hover's first sentence: "3 commits to pull".
fn count_icon(id: SharedString, plain: Glyph, count: usize, what: &str, says: &str, why: Option<&'static str>) -> Stateful<Div> {
    if count == 0 || why.is_some() {
        return IconSize::SMALL.button_if(id, plain, says.to_string(), why.is_none(), why.unwrap_or_default());
    }
    let commits = if count == 1 { "1 commit".to_string() } else { format!("{} commits", crate::model::fmt_count(count as u64)) };
    // The icon keeps the size and place of the plain icons beside it; the count hangs under it.
    action(id)
        .relative()
        .size(px(theme::HEIGHT_SMALL))
        .flex_none()
        .flex()
        .items_center()
        .justify_center()
        .rounded(px(theme::RADIUS_6))
        .hover(|s| s.bg(theme::wash_control_hover()))
        .tipped(format!("{commits} {what}. {says}"))
        .child(icon(plain, theme::ICON_SM, theme::body()))
        .child(icon_count(count, theme::body()))
}

/// A branch row's push icon while its push runs: the same place and size as the icon it stands
/// for, in the working color, with the arrow leaving again and again and the count still under it.
fn pushing_icon(id: SharedString, count: usize, signing: bool) -> Stateful<Div> {
    let commits = if count == 1 { "1 commit".to_string() } else { format!("{} commits", crate::model::fmt_count(count as u64)) };
    div()
        .id(id)
        .relative()
        .size(px(theme::HEIGHT_SMALL))
        .flex_none()
        .flex()
        .items_center()
        .justify_center()
        .tipped(if signing { format!("Signing {commits} before the push…") } else { format!("Pushing {commits}…") })
        .child(charts::working(Glyph::Push, theme::ICON_SM, theme::cyan()))
        .when(count > 0, |d| d.child(icon_count(count, theme::cyan())))
}

/// The count that hangs under a row's pull or push icon.
fn icon_count(count: usize, color: Hsla) -> Div {
    // Proportional figures: a lone 1 in a tabular cell sits left of the icon's axis.
    div()
        .absolute()
        // One point higher than its 10-point text alone: LINE_MARK is 2 points taller.
        .top(px(theme::HEIGHT_SMALL - 5.))
        .left(px(-8.))
        .right(px(-8.))
        .text_center()
        .type_mark()
        .font_weight(FontWeight::SEMIBOLD)
        .text_color(color)
        .child(short_count(count))
}

/// A branch row's update from its remote, as an icon: `git pull --rebase` for that project alone.
/// None for a branch that follows no remote.
fn update_icon(shell: &Shell, p: &Project, id: SharedString, cx: &mut Context<Shell>) -> Option<Stateful<Div>> {
    p.branch.as_ref().filter(|b| !b.upstream.is_empty())?;
    let pushing = shell.op.as_ref().is_some_and(|op| matches!(op.kind, OpKind::Push | OpKind::Sign)) && shell.op_running();
    let why = if shell.pulling.contains(&p.name) {
        Some("An update from the remote is running. Wait for it to finish.")
    } else if pushing {
        Some("A push is running. Wait for it to finish.")
    } else if p.background_loop == Some(true) {
        Some("This project’s loop is running: its agent commits on this branch.")
    } else {
        None
    };
    let name = p.name.clone();
    let behind = p.branch.as_ref().map_or(0, |b| b.behind);
    // While this branch's own update runs: the same icon in the same place, in the working
    // color, with its arrow coming down again and again.
    if shell.pulling.contains(&p.name) {
        return Some(
            div()
                .id(id)
                .relative()
                .size(px(theme::HEIGHT_SMALL))
                .flex_none()
                .flex()
                .items_center()
                .justify_center()
                .tipped("Updating this branch from its remote…")
                .child(charts::working(Glyph::Fetch, theme::ICON_SM, theme::cyan()))
                .when(behind > 0, |d| d.child(icon_count(behind, theme::cyan()))),
        );
    }
    Some(
        count_icon(
            id,
            Glyph::Fetch,
            behind,
            "to pull, as of the last fetch",
            "Updates this branch from its remote. Uncommitted changes are kept. On a conflict the update is undone.\nRuns git pull --rebase --autostash.",
            why,
        )
            .when(why.is_none(), |d| {
                d.on_click(cx.listener(move |this, _, _, cx| {
                    cx.stop_propagation();
                    this.update_project(&name, cx)
                }))
            }),
    )
}

/// How many of a project's shipped commits its group lists at first, and how many more each
/// press of "Show more" adds.
const SHIPPED_ROWS: usize = 5;
const SHIPPED_MORE: usize = 20;

/// A repository's git worktree, listed when the repository is on the list too.
fn listed_worktree(w: &World, p: &Project) -> bool {
    !p.worktree_of.is_empty() && p.branch.is_some() && w.projects.iter().any(|m| m.path == p.worktree_of)
}

/// Whether `hay` holds `typed`, which is in lower case, in any case. Without allocating for ASCII,
/// because the list asks this of every commit read so far.
fn holds(hay: &str, typed: &str) -> bool {
    if typed.is_empty() {
        return true;
    }
    if hay.is_ascii() {
        hay.as_bytes().windows(typed.len()).any(|w| w.eq_ignore_ascii_case(typed.as_bytes()))
    } else {
        hay.to_lowercase().contains(typed)
    }
}

/// A Shipped commit the search finds: by its subject, its sha's start, its task, or its project.
/// `repo` is the repository's name for a worktree's commit, which `repos` works out once per frame.
fn commit_found(c: &Shipped, typed: &str, repo: Option<&str>) -> bool {
    holds(&c.subject, typed)
        || c.sha.starts_with(typed)
        || holds(&c.task, typed)
        || holds(&c.project, typed)
        || repo.is_some_and(|r| holds(r, typed))
}

/// The repository name of each listed project that is a git worktree.
fn repos(w: &World) -> std::collections::HashMap<&str, String> {
    w.projects.iter().filter(|p| !p.worktree_of.is_empty()).map(|p| (p.name.as_str(), repo_name(w, &p.name))).collect()
}

fn repository<'a>(repos: &'a HashMap<&str, String>, name: &'a str) -> &'a str {
    repos.get(name).map_or(name, String::as_str)
}

// Index the visible history once, including folded rows. Repositories with
// outgoing commits come first, then the most recently shipped. Keep project
// order for ties and the original row indices for selection and paging.
fn commit_groups<'a>(
    repos: &'a HashMap<&str, String>,
    projects: &[&'a Project],
    branches: &[(&Project, &Branch, Option<Vec<usize>>)],
    commits: &[&'a Shipped],
) -> Vec<(&'a str, Vec<usize>)> {
    let mut groups: Vec<(&str, Vec<usize>)> = Vec::new();
    let mut slots = HashMap::new();
    let mut add = |name: &'a str, row: Option<usize>| {
        let repo = repository(repos, name);
        let index = *slots.entry(repo).or_insert_with(|| {
            groups.push((repo, Vec::new()));
            groups.len() - 1
        });
        if let Some(row) = row {
            groups[index].1.push(row);
        }
    };
    for p in projects {
        add(&p.name, None);
    }
    for (i, c) in commits.iter().enumerate() {
        add(&c.project, Some(i));
    }
    let waiting: std::collections::HashSet<_> = branches.iter().map(|(p, ..)| repository(repos, &p.name)).collect();
    groups.sort_by_key(|(name, rows)| (!waiting.contains(name), rows.first().copied().unwrap_or(usize::MAX)));
    groups
}

/// An unpushed branch under a search: `None` when it is not listed, `Some(None)` when its name or
/// project matches and it lists its commits as usual, else the commits the search finds.
fn branch_found(p: &Project, b: &Branch, typed: &str) -> Option<Option<Vec<usize>>> {
    if holds(&p.name, typed) || holds(&b.name, typed) {
        return Some(None);
    }
    let found: Vec<usize> =
        (0..b.ahead.len()).filter(|&n| holds(&b.ahead[n].subject, typed) || b.ahead[n].sha.starts_with(typed)).collect();
    (!found.is_empty()).then_some(Some(found))
}

// The Back link remembers where the commit was opened. Only use its own
// branch as a fallback when the commit has no row in the current list.
fn selected_entry<'a>(landing: Option<&'a Landing>, shipped: &[&Shipped]) -> Option<&'a str> {
    match landing? {
        Landing::Branch { project } => Some(project),
        Landing::Commit { project, sha } if !shipped.iter().any(|c| c.project == *project && c.sha == *sha) => Some(project),
        _ => None,
    }
}

/// A section's count: all of it, or what the search shows of it.
fn shown_of(shown: usize, total: usize) -> String {
    if shown == total { total.to_string() } else { format!("{shown} of {total}") }
}

// Keep the selected branch reachable after the last push. It is separate
// from the unpushed list so it never participates in Push all.
fn branch_home(p: &Project, scope: &Scope) -> bool {
    scope.project.as_ref() == Some(&p.name) && p.branch.is_some() && unpushed(p).is_none()
}

/// Whether the scope has anything to land. Without it Review shows its empty state and no list,
/// so the window's header draws no line at the list's edge either.
pub fn has_list(w: &World, scope: &Scope) -> bool {
    w.projects
        .iter()
        .filter(|p| scope.has_project(&p.name))
        .any(|p| !p.forks.is_empty() || unpushed(p).is_some() || listed_worktree(w, p) || branch_home(p, scope))
        // If a commit is waiting for a push its branch already passed the test above.
        || w.history.iter().any(|c| scope.has_project(&c.project))
}

fn landing_detail(shell: &Shell, w: &World, detail_width: f32, cx: &mut Context<Shell>) -> Div {
    match &shell.landing {
        Some(Landing::Fork { project, name }) => {
            match w.project(project).and_then(|p| p.forks.iter().find(|f| f.name == *name).map(|f| (p, f))) {
                Some((p, f)) => fork_detail(shell, w, p, f, detail_width, cx),
                None => blank("That fork is gone", ""),
            }
        }
        Some(Landing::Branch { project }) => match w.project(project).and_then(|p| p.branch.as_ref().map(|b| (p, b))) {
            Some((p, b)) => branch_detail(shell, w, p, b, detail_width, cx),
            None => blank("That project has no branch checked out", ""),
        },
        Some(Landing::Commit { project, sha }) => commit_detail(shell, w, project, sha, cx),
        None => blank("Pick a fork, a branch or a commit", "")
            .flex_col()
            .gap(px(theme::SPACE_12))
            .children(shell.scope.project.as_deref().and_then(|p| checkout_action(shell, p, None, cx))),
    }
}

pub fn render(shell: &mut Shell, w: &World, window: &gpui::Window, cx: &mut Context<Shell>) -> impl IntoElement {
    if let Some(review) = shell.standalone_checkout() {
        return super::checkout::render(shell, review, w, cx).into_any_element();
    }
    let projects: Vec<&Project> = w.projects.iter().filter(|p| shell.scope.has_project(&p.name)).collect();
    let poll = shell.mode == Mode::Live && window.is_window_active() && !shell.dock_full;
    if !has_list(w, &shell.scope) {
        if projects.iter().any(|p| p.history_unread) {
            if poll {
                shell.sync_actions(w, &[], 0, cx);
            }
            return shell.loading_state("Reading the history…").into_any_element();
        }
        return blank("Nothing to review yet", "")
            .flex_col()
            .gap(px(theme::SPACE_12))
            .children(shell.scope.project.as_deref().and_then(|p| checkout_action(shell, p, None, cx)))
            .into_any_element();
    }

    let width = f32::from(window.viewport_size().width) - RAIL;
    if wide(shell, w) {
        if poll {
            shell.sync_actions(w, &[], 0, cx);
        }
        return div().flex_1().min_h_0().flex().flex_col().child(landing_detail(shell, w, width, cx)).into_any_element();
    }
    let detail_width = width - list_width(window);
    let (mut commits, older) = shell.shipped_order.list(w, &shell.scope);
    // The search narrows every section by name, subject, project and sha.
    let raw = shell.review_search.read(cx).content.trim().to_string();
    let typed = raw.to_lowercase();
    let q = typed.as_str();

    // Forks: what waits to merge first, then what is still being worked on.
    let mut forks: Vec<(&Project, &Fork)> = projects.iter().flat_map(|p| p.forks.iter().map(move |f| (*p, f))).collect();
    forks.sort_by_key(|(p, f)| standing_rank(standing_of(shell, &p.name, f)).unwrap_or(u8::MAX));
    forks.retain(|(p, f)| holds(&f.name, q) || holds(&p.name, q) || holds(&f.branch, q));
    // A branch whose name or project matches lists its commits as usual; otherwise only the
    // commits the search finds, and none means the branch is not listed.
    // Push all and its count cover every unpushed branch, listed or not.
    let unpushed_all: Vec<(&Project, &Branch)> = projects.iter().filter_map(|p| unpushed(p).map(|b| (*p, b))).collect();
    let branches: Vec<(&Project, &Branch, Option<Vec<usize>>)> =
        unpushed_all.iter().filter_map(|&(p, b)| branch_found(p, b, q).map(|found| (p, b, found))).collect();
    let repositories = repos(w);
    let mut entries: Vec<&Project> = projects
        .iter()
        .copied()
        .filter(|p| listed_worktree(w, p) || branch_home(p, &shell.scope))
        .filter(|p| {
            holds(&p.name, q) || holds(repository(&repositories, &p.name), q) || p.branch.as_ref().is_some_and(|b| holds(&b.name, q))
        })
        .collect();
    if !q.is_empty() {
        commits.retain(|c| commit_found(c, q, repositories.get(c.project.as_str()).map(String::as_str)));
    }
    // Older commits read for a search: until they arrive, an empty list is not "Nothing matches".
    let reading = !q.is_empty() && live::reading_history();
    let mut list: Vec<AnyElement> = Vec::new();
    let none = forks.is_empty() && branches.is_empty() && entries.is_empty() && commits.is_empty() && !reading;
    if none {
        list.push(no_match(shell, &raw, w, &older, cx).into_any_element());
    }
    // An open fork, branch or commit the search leaves out of the list: the detail says so.
    let hidden = !q.is_empty()
        && match &shell.landing {
            Some(Landing::Fork { project, name }) => !forks.iter().any(|(p, f)| &p.name == project && &f.name == name),
            Some(Landing::Branch { project }) => {
                !branches.iter().any(|(p, ..)| &p.name == project) && !entries.iter().any(|p| &p.name == project)
            }
            Some(Landing::Commit { project, sha }) => !commits.iter().any(|c| &c.project == project && &c.sha == sha),
            None => false,
        };
    if !forks.is_empty() {
        list.push(section("Forks", forks.len()).into_any_element());
    }
    for (i, (p, f)) in forks.iter().enumerate() {
        let on = shell.landing == Some(Landing::Fork { project: p.name.clone(), name: f.name.clone() });
        let standing = standing_of(shell, &p.name, f);
        let selected = on.then(|| pull_request::source(p, f, shell.review.as_deref()));
        let published = selected.as_ref().and_then(|source| shell.displayed_pr(source));
        let (project, name) = (p.name.clone(), f.name.clone());
        let ring = shell.step_row(ListStep::Landing(Landing::Fork { project: project.clone(), name: name.clone() }), "landing", list.len());
        list.push(
            crate::controls::ring_row(item(SharedString::from(format!("fork-{i}")), on), &ring)
                .on_click(cx.listener(move |this, _, _, cx| this.open_fork(&project, &name, cx)))
                .child(
                    div()
                        .size(px(30.))
                        .flex_none()
                        .flex()
                        .items_center()
                        .justify_center()
                        .rounded(px(theme::RADIUS_8))
                        .bg(theme::fill_control())
                        .child(agent_icon(&agent_of(&f.agent), RunKind::Fork, theme::ICON_MD, theme::text())),
                )
                .child(
                    div()
                        .flex_1()
                        .min_w_0()
                        .flex()
                        .flex_col()
                        .gap(px(theme::SPACE_2))
                        .child(
                            div()
                                .flex()
                                .items_center()
                                .gap(px(theme::SPACE_8))
                                .child(
                                    div()
                                        .min_w_0()
                                        .type_lg()
                                        .font_weight(FontWeight::MEDIUM)
                                        .text_color(theme::text())
                                        .clipped(f.name.clone()),
                                )
                                .when_some(shown_label(w, &shell.scope, p.name.clone()), |d, name| {
                                    d.child(div().max_w(px(110.)).min_w_0().type_sm().text_color(theme::muted()).clipped(name))
                                })
                                // Keep the full second line for the status and age.
                                .when(f.has_changes(), |d| d.child(div().flex_1()).child(numbers(f.added, f.removed))),
                        )
                        .child(
                            div()
                                .flex()
                                .items_center()
                                .gap(px(theme::SPACE_8))
                                .child(if let Some(pr) = published.filter(|_| standing == "Ready to merge") {
                                    match pr.state {
                                        PrState::Open if pr.diverged => status("Versions differ", theme::warning()),
                                        PrState::Open if pr.count > 0 => status("PR updated", theme::attention()),
                                        _ => pr.state.badge(Some(pr.link.number()), pr.draft),
                                    }
                                } else if standing == "Ready to merge"
                                    && let Some(link) = selected.as_ref().and_then(|s| shell.displayed_link(s))
                                {
                                    status(format!("PR #{}", link.number()), theme::muted())
                                } else {
                                    standing_status(standing)
                                })
                                .when_some(published.and_then(|pr| shell.actions.pr(pr, &p.name, &p.path)), |d, summary| {
                                    d.child(actions::badge(shell, ("fork-actions", i), summary, true, cx))
                                })
                                .when_some(f.updated_at, |d, at| {
                                    d.child(ago(("fork-updated", i), at).flex_none().type_sm().text_color(theme::muted()))
                                }),
                        ),
                )
                .into_any_element(),
        );
    }
    let shown = shell.rows_shown("landing", page_size(window, 44.), commits.len());
    // A worktree with outgoing commits also has a row under Not pushed.
    // That section owns selection for the branch and its folded commits.
    entries.sort_by_key(|p| !p.worktree_of.is_empty());
    let selected = selected_entry(shell.landing.as_ref(), &commits[..shown.min(commits.len())])
        .filter(|project| !branches.iter().any(|(p, _, _)| p.name == *project))
        .and_then(|project| entries.iter().position(|p| p.name == project));
    let roots = entries.partition_point(|p| p.worktree_of.is_empty());
    // The list is one group per repository in view: its branch, what it has not pushed, its
    // worktrees, then what it shipped, folded. A search lists by kind.
    let groups = if q.is_empty() { commit_groups(&repositories, &projects, &branches, &commits) } else { Vec::new() };
    let grouped = !groups.is_empty();
    if grouped && poll {
        shell.sync_actions(w, &[], 0, cx);
    }
    // One project needs no heading alone, but under the forks it does: its branch is not a fork.
    if groups.len() > 1 || (grouped && !forks.is_empty()) {
        list.push(section("Projects", groups.len()).into_any_element());
    }
    // Search shows a single list across repositories.
    let sections = groups.into_iter().map(|(name, rows)| (Some(name), rows)).chain((!grouped).then(|| (None, Vec::new())));
    for (gi, (group, mine)) in sections.enumerate() {
    let in_group = |project: &str| group.is_none_or(|g| repository(&repositories, project) == g);
    // Room between one repository's rows and the next.
    if grouped && gi > 0 {
        list.push(div().flex_none().h(px(theme::SPACE_8)).into_any_element());
    }
    // A repository with nothing to push still has its row, so it can be opened and updated.
    if let Some(g) = group
        && !branches.iter().any(|(p, ..)| p.name == g)
    {
        match w.project(g).and_then(|p| p.branch.as_ref().map(|b| (p, b))) {
            Some((p, b)) => {
                let on = shell.landing == Some(Landing::Branch { project: p.name.clone() });
                let project = p.name.clone();
                let ring = shell.step_row(ListStep::Landing(Landing::Branch { project: project.clone() }), "landing", list.len());
                let word = if b.unborn {
                    "No commits yet"
                } else if b.upstream.is_empty() {
                    "Not published"
                } else {
                    "Nothing to push"
                };
                list.push(
                    crate::controls::ring_row(item(SharedString::from(format!("group-{gi}")), on), &ring)
                        .on_click(cx.listener(move |this, _, _, cx| this.open_branch(&project, cx)))
                        .child(list_box(30.).child(icon(Glyph::Branch, theme::ICON_MD, theme::text())))
                        .child(branch_info(w, p, b, Some(status(word, theme::muted()))))
                        .children(update_icon(shell, p, SharedString::from(format!("group-update-{gi}")), cx))
                        .into_any_element(),
                );
            }
            None => list.push(section(g, "").into_any_element()),
        }
    }
    for phase in if grouped { [1, 0] } else { [0, 1] } {
    if phase == 0 {
    if grouped && poll {
        let mine: Vec<&Project> = entries.iter().copied().filter(|p| !p.worktree_of.is_empty() && in_group(&p.name)).collect();
        shell.sync_worktree_rows(&mine, list.len(), cx);
    }
    for (i, p) in entries.iter().enumerate() {
        let root = p.worktree_of.is_empty();
        if grouped {
            if root || !in_group(&p.name) {
                continue;
            }
        } else if root {
            list.push(section("Branch", roots).into_any_element());
        } else if i == roots {
            list.push(section("Worktrees", entries.len() - roots).into_any_element());
            if poll {
                shell.sync_worktree_rows(&entries[roots..], list.len(), cx);
            }
        }
        let Some(b) = p.branch.as_ref() else { continue };
        let on = selected == Some(i);
        let project = p.name.clone();
        let pr = shell.worktree_watch(p).and_then(|(_, watch)| watch.current());
        let count = p.worktree.as_ref().filter(|tree| !tree.unknown && !tree.missing.is_empty() && merged_worktree(p, b, pr).is_none());
        // Under Not pushed the same branch has the row the arrow keys stop on.
        // Under Not pushed the same branch has the row the arrows stop on: this one has no mark.
        let ring = match branches.iter().any(|(bp, ..)| bp.name == p.name) {
            true => crate::controls::RowMark::new(false, true),
            false => shell.step_row(ListStep::Landing(Landing::Branch { project: project.clone() }), "landing", list.len()),
        };
        list.push(
            crate::controls::ring_row(item(SharedString::from(format!("worktree-{i}")), on), &ring)
                .on_click(cx.listener(move |this, _, _, cx| this.open_branch(&project, cx)))
                .child(
                    div()
                        .id(("branch-label", i))
                        .tipped(b.name.clone())
                        .size(px(30.))
                        .flex_none()
                        .flex()
                        .items_center()
                        .justify_center()
                        .rounded(px(theme::RADIUS_8))
                        .bg(theme::fill_control())
                        .child(icon(Glyph::Branch, theme::ICON_MD, theme::text())),
                )
                .child(branch_info(w, p, b, Some(worktree_standing(p, b, pr))))
                .when_some(count, |d, tree| d.child(branch_count(tree.missing.len(), "unmerged")))
                .into_any_element(),
        );
    }
    } else {
    if !grouped && !branches.is_empty() {
        // No button pushes them all: each branch has its own in its row, so one click pushes one
        // project.
        let shown: usize = branches.iter().map(|(_, b, found)| found.as_ref().map_or(b.ahead.len(), Vec::len)).sum();
        list.push(section("Not pushed", shown_of(shown, unpushed_all.iter().map(|(_, b)| b.ahead.len()).sum())).into_any_element());
        // More than one branch waits for this card: it names each before anything is pushed.
        if let Some((asked, _)) = shell.confirm_push.as_ref().filter(|(p, _)| p.len() > 1) {
            let named: Vec<String> =
                unpushed_all.iter().filter(|(p, _)| asked.contains(&p.name)).map(|(p, b)| format!("{} {}", p.name, b.name)).collect();
            let signs: usize = unpushed_all.iter().filter(|(p, _)| asked.contains(&p.name)).map(|(_, b)| b.unsigned()).sum();
            let branches = format!("{} branches", asked.len());
            let label = if signs > 0 { "Sign and push all" } else { "Push all" };
            let question = if signs > 0 {
                format!("Sign {signs} {} and push {branches}?", if signs == 1 { "commit" } else { "commits" })
            } else {
                format!("Push {branches}?")
            };
            list.push(
                div()
                    .px(px(theme::SPACE_12))
                    .pb(px(theme::SPACE_12))
                    .flex()
                    .flex_col()
                    .child(
                        confirm_card(
                            Tone::Info,
                            question,
                            div().child(format!("{}.", crate::setup::list(&named))),
                            ButtonSize::SMALL.button("push-all-cancel", "Cancel", false).on_click(cx.listener(|this, _, _, cx| {
                                this.confirm_push = None;
                                cx.notify();
                            })),
                            ButtonSize::SMALL.button("push-all-go", label, true)
                                .track_focus(&shell.confirm_focus)
                                .on_click(cx.listener(|this, _, _, cx| this.start_op(OpKind::Push, cx))),
                        ),
                    )
                    .into_any_element(),
            );
        }
    }
    for (i, (p, b, found)) in branches.iter().enumerate() {
        if !in_group(&p.name) {
            continue;
        }
        let on = shell.landing == Some(Landing::Branch { project: p.name.clone() });
        let project = p.name.clone();
        // The commit that is open is listed even past the first few.
        let open_at = match &shell.landing {
            Some(Landing::Commit { project, sha }) if *project == p.name => b.ahead.iter().position(|c| c.sha == *sha),
            _ => None,
        };
        let folded = found.is_none() && shell.branch_rows.get(&p.name) == Some(&0);
        let rows = match folded {
            true => 0,
            false => shell.branch_rows.get(&p.name).copied().unwrap_or(BRANCH_ROWS).max(open_at.map_or(0, |at| at + 1)).min(b.ahead.len()),
        };
        // Folded over the commit that is open, the branch row stands for it.
        let on = on || (folded && open_at.is_some());
        let fold = p.name.clone();
        let ring = shell.step_row(ListStep::Landing(Landing::Branch { project: project.clone() }), "landing", list.len());
        list.push(
            crate::controls::ring_row(item(SharedString::from(format!("branch-{i}")), on), &ring)
                .group(uncommit::BRANCH_ROW)
                .on_click(cx.listener(move |this, _, _, cx| this.open_branch(&project, cx)))
                // The same glyph as the branch's header; folding is its own button at the end.
                .child(list_box(30.).child(icon(Glyph::Push, theme::ICON_MD, theme::text())))
                .child(branch_info(
                    w,
                    p,
                    b,
                    branch_word(shell, &p.name, b, false),
                ))
                .child(uncommit::row_button(shell, p, cx))
                // This branch's own update and push, as icons: one click acts on one project.
                .children(update_icon(shell, p, SharedString::from(format!("branch-update-{i}")), cx))
                .when(unpushed_all.iter().any(|(q, _)| q.name == p.name), |d| {
                    let why = if shell.running_on(OpKind::Push, &p.name) {
                        Some("This branch is being pushed.")
                    } else if shell.pulling.contains(&p.name) {
                        Some("An update from the remote is running. Wait for it to finish.")
                    } else if shell.op_running() {
                        Some("Another command is running. Wait for it to finish.")
                    } else {
                        None
                    };
                    let says = if b.unsigned() > 0 {
                        "Signs unsigned commits and their descendants, then pushes this branch to its upstream.\nRuns coop sign, then git push."
                    } else {
                        "Pushes this branch to its upstream.\nRuns git push."
                    };
                    let name = p.name.clone();
                    // The push at work on this branch: its icon sends arrows up until it ends.
                    let at_work = shell
                        .op
                        .as_ref()
                        .filter(|op| shell.running_on(OpKind::Push, &p.name) && op.covers(&p.name))
                        .and_then(|op| op.push_at())
                        .filter(|(now, _)| *now == p.name)
                        .map(|(_, signing)| signing);
                    if let Some(signing) = at_work {
                        return d.child(crate::controls::probe(pushing_icon(SharedString::from(format!("branch-pushing-{i}")), b.ahead.len(), signing), || format!("branch pushing {}", p.name)));
                    }
                    d.child(
                        count_icon(SharedString::from(format!("branch-push-{i}")), Glyph::Push, b.ahead.len(), "to push", says, why)
                            .when(why.is_none(), |d| {
                                d.on_click(cx.listener(move |this, _, _, cx| {
                                    cx.stop_propagation();
                                    this.ask_push(vec![name.clone()], false, cx)
                                }))
                            }),
                    )
                })
                .when(!b.ahead.is_empty() && found.is_none(), |d| {
                    d.child(crate::controls::probe(
                        small_icon_button(("branch-fold", i))
                            .tipped(if folded { "Shows its commits" } else { "Hides its commits" })
                            .on_click(cx.listener(move |this, _, _, cx| {
                                cx.stop_propagation();
                                this.show_branch_rows(&fold, if folded { None } else { Some(0) }, cx);
                            }))
                            .child(icon(if folded { Glyph::Right } else { Glyph::OpensBelow }, theme::ICON_SM, theme::muted())),
                        || format!("review fold {}", p.name),
                    ))
                })
                .into_any_element(),
        );
        if let Some(conflict) = shell.branch_conflicts.get(&p.name) {
            list.push(branch_conflict_note(shell, &p.name, conflict, i, cx).into_any_element());
        }
        // Under a search, every commit it found and nothing else.
        let listed: Vec<usize> = found.clone().unwrap_or_else(|| (0..rows).collect());
        for n in listed {
            let c = &b.ahead[n];
            let lit = open_at == Some(n);
            let (project, sha) = (p.name.clone(), c.sha.clone());
            let ring = shell.step_row(ListStep::Landing(Landing::Commit { project: project.clone(), sha: sha.clone() }), "landing", list.len());
            list.push(
                {
                    let (task, size) = commit_known(w, p, &c.sha);
                    let facts = CommitFacts {
                        subject: c.subject.clone(),
                        sha: c.sha.clone(),
                        time: Some(unpushed_time(c, true).into_any_element()),
                        size,
                        // The branch's row counts the unsigned ones; a row says only its own.
                        signed: (b.signs() && !c.signed).then_some(false),
                        task,
                        project: None,
                        actions: shell.actions.commit(p, &c.sha).map(|summary| {
                            actions::badge(shell, SharedString::from(format!("branch-actions-{i}-{n}")), summary, true, cx).into_any_element()
                        }),
                    };
                    let row = crate::controls::ring_row(crate::controls::row(div().id(SharedString::from(format!("branch-{i}-commit-{n}")))), &ring)
                        .group("commit-row")
                        .flex_none()
                        // Set in under its branch; the subject starts where the branch's name does:
                        // past the branch's inset and 30 box, less this row's indent and 20 box.
                        .ml(px(theme::SPACE_12))
                        .pl(px(ROW_INSET + 30. - 20. - theme::SPACE_12))
                        .pr(px(ROW_INSET))
                        .py(px(theme::SPACE_8))
                        .flex()
                        .items_center()
                        .rounded(px(theme::RADIUS_8))
                        .map(|d| selected_row(d, lit))
                        .when(!lit, |d| d.hover(|s| s.bg(theme::wash_hover())))
                        // keys: the arrows in the Review list
                        .on_click(cx.listener(move |this, _, _, cx| this.open_commit(&project, &sha, cx)))
                        .child(commit_line(format!("branch-{i}-commit-{n}"), facts, Density::Nested, lit));
                    crate::controls::probe(row, || format!("review commit {} {n}", p.name)).into_any_element()
                },
            );
        }
        // One row under the commits: more of them at its left, back to the first few at its right.
        if found.is_none() && !folded {
            let more = (rows < b.ahead.len()).then(|| {
                let name = p.name.clone();
                ghost_button(("branch-more", i), fold_words(Glyph::OpensBelow.into(), format!("Show {} more", b.ahead.len() - rows)), false)
                    .on_click(cx.listener(move |this, _, _, cx| this.show_branch_rows(&name, Some(usize::MAX), cx)))
            });
            let fewer = (rows > BRANCH_ROWS && open_at.is_none_or(|at| at < BRANCH_ROWS)).then(|| {
                let name = p.name.clone();
                ghost_button(("branch-fewer", i), fold_words(Glyph::OpensBelow.at(State::Open), format!("Show {} fewer", rows - BRANCH_ROWS)), false).on_click(cx.listener(move |this, _, _, cx| this.show_branch_rows(&name, None, cx)))
            });
            list.extend(more_fewer(more, fewer));
        }
    }
    }
    }
    if !grouped && !commits.is_empty() {
        // Update from the remote is each branch's own icon in its row above.
        let count = if older.is_empty() { commits.len().to_string() } else { format!("{}+", commits.len()) };
        list.push(
            section(&shipped_title(w, &shell.scope, &commits), count).into_any_element(),
        );
    }
    // A group's shipped commits: folded until its row is pressed, or one of them is open.
    let open_at = match &shell.landing {
        Some(Landing::Commit { project, sha }) => mine.iter().position(|&i| commits[i].project == *project && commits[i].sha == *sha),
        _ => None,
    };
    let key = group.unwrap_or_default().to_string();
    // A repository folded at its branch row hides everything under it, its shipped commits too.
    let group_folded = grouped && shell.branch_rows.get(&key) == Some(&0) && open_at.is_none();
    let unfolded = !group_folded && (shell.shipped_open.contains(&key) || open_at.is_some());
    let rows = shell.shipped_rows.get(&key).copied().unwrap_or(SHIPPED_ROWS).max(open_at.map_or(0, |at| at + 1)).min(mine.len());
    // The group's projects whose history has older commits not read yet.
    let more_history: Vec<String> =
        older.iter().filter(|name| grouped && in_group(name)).filter_map(|name| w.project(name)).map(|p| p.path.clone()).collect();
    // A branch far ahead of its remote fills the first pages with commits not pushed yet, so
    // older pages are read until the group has a useful number of shipped commits.
    if poll && grouped && !group_folded && mine.len() < SHIPPED_PRELOAD {
        for path in &more_history {
            live::more_history(path);
        }
    }
    if grouped && !group_folded && (!mine.is_empty() || !more_history.is_empty()) {
        let fold = key.clone();
        // The checks of the newest shipped commit: whether the remote branch is green, read
        // while this row is in view.
        let newest = mine.first().map(|&i| commits[i]);
        if poll && !unfolded && let Some(c) = newest {
            shell.sync_actions(w, &[c], list.len(), cx);
            if let Some(p) = w.project(&c.project) {
                shell.sync_commit_actions(p, &c.sha, cx);
            }
        }
        let checks = newest.and_then(|c| w.project(&c.project).and_then(|p| shell.actions.commit(p, &c.sha))).map(|summary| {
            actions::badge(shell, SharedString::from(format!("shipped-fold-actions-{gi}")), summary, true, cx)
        });
        // None read yet, with older history to read: no count, and opening the row reads them.
        let count = match (mine.len(), more_history.is_empty()) {
            (0, _) => None,
            (n, true) => Some(n.to_string()),
            (n, false) => Some(format!("{n}+")),
        };
        let unread = if mine.is_empty() { more_history.clone() } else { Vec::new() };
        list.push(
            crate::controls::probe(action(SharedString::from(format!("shipped-fold-{gi}"))), move || format!("landing fold {gi}"))
                .flex_none()
                .ml(px(theme::SPACE_12))
                .pl(px(ROW_INSET + 30. - 20. - theme::SPACE_12))
                .pr(px(ROW_INSET))
                .h(px(theme::HEIGHT_SMALL))
                .flex()
                .items_center()
                .gap(px(theme::SPACE_8))
                .rounded(px(theme::RADIUS_8))
                .type_sm()
                .text_color(theme::muted())
                .hover(|s| s.bg(theme::wash_hover()).text_color(theme::text()))
                .child(div().w(px(20.)).flex().flex_none().justify_center().child(icon(if unfolded { Glyph::OpensBelow } else { Glyph::Right }, theme::ICON_SM, theme::muted())))
                .child(div().font_weight(FontWeight::MEDIUM).child("Shipped"))
                .children(count.map(num))
                .child(div().flex_1())
                .children(checks)
                .on_click(cx.listener(move |this, _, _, cx| {
                    if !this.shipped_open.remove(&fold) {
                        this.shipped_open.insert(fold.clone());
                        for path in &unread {
                            live::more_history(path);
                        }
                    }
                    cx.notify();
                }))
                .into_any_element(),
        );
    }
    let picks: Vec<usize> = if !grouped {
        (0..shown.min(commits.len())).collect()
    } else if unfolded {
        mine[..rows].to_vec()
    } else {
        Vec::new()
    };
    if poll && !grouped {
        shell.sync_actions(w, &commits[..shown.min(commits.len())], list.len(), cx);
    } else if poll && !picks.is_empty() {
        let drawn: Vec<&Shipped> = picks.iter().map(|&i| commits[i]).collect();
        shell.sync_actions(w, &drawn, list.len(), cx);
    }
    // A list the wide diff hides keeps its last place, which may be its end.
    // Under a search the end of the list is always in view, so older commits are read on a press.
    if !grouped && q.is_empty() && shown >= commits.len() && shell.near_end("landing") {
        for name in &older {
            if let Some(p) = w.project(name) {
                live::more_history(&p.path);
            }
        }
    }
    for (i, c) in picks.iter().map(|&i| (i, &commits[i])) {
        let on = shell.landing == Some(Landing::Commit { project: c.project.clone(), sha: c.sha.clone() });
        let (project, sha) = (c.project.clone(), c.sha.clone());
        let ring = shell.step_row(ListStep::Landing(Landing::Commit { project: project.clone(), sha: sha.clone() }), "landing", list.len());
        // A commit that closed a task is marked, and names the task on hover.
        let task = (!c.task.is_empty())
            .then(|| w.project(&c.project).and_then(|p| p.find_task(&c.task)).map_or(c.task.clone(), |t| t.title.clone()));
        let facts = CommitFacts {
            subject: c.subject.clone(),
            sha: c.sha.clone(),
            time: Some(commit_time(("shipped-at", i), c.at)),
            size: Some((c.added, c.removed)),
            signed: None,
            task,
            // The name gives way first, so the id, age and counts stay whole.
            // A group's rows are all its repository's: none repeats the name.
            project: if grouped { None } else { shown_label(w, &shell.scope, repo_name(w, &c.project)) },
            actions: w
                .project(&c.project)
                .and_then(|p| shell.actions.commit(p, &c.sha))
                .map(|summary| actions::badge(shell, ("shipped-actions", i), summary, true, cx).into_any_element()),
        };
        list.push(
            crate::controls::probe(crate::controls::ring_row(item(SharedString::from(format!("commit-{i}")), on), &ring), || format!("landing commit {i}"))
                .on_click(cx.listener(move |this, _, _, cx| this.open_commit(&project, &sha, cx)))
                .child(commit_line(format!("commit-{i}"), facts, Density::List, on))
                .into_any_element(),
        );
    }
    // The rest of the group's shipped commits, or older ones its history has not read yet, at the
    // row's left; back to the first few at its right.
    if grouped && unfolded {
        let (name, left) = (key.clone(), mine.len() - rows);
        let more = if left > 0 {
            Some(ghost_button(SharedString::from(format!("shipped-more-{gi}")), fold_words(Glyph::OpensBelow.into(), format!("Show {} more", left.min(SHIPPED_MORE))), false).on_click(cx.listener(
                move |this, _, _, cx| {
                    this.shipped_rows.insert(name.clone(), rows + SHIPPED_MORE);
                    cx.notify();
                },
            )))
        } else if !more_history.is_empty() {
            Some(ghost_button(SharedString::from(format!("shipped-older-{gi}")), fold_words(Glyph::OpensBelow.into(), "Read older commits".into()), false).on_click(cx.listener(move |this, _, _, cx| {
                for path in &more_history {
                    live::more_history(path);
                }
                this.shipped_rows.insert(name.clone(), rows + SHIPPED_MORE);
                cx.notify();
            })))
        } else {
            None
        };
        let fewer = (rows > SHIPPED_ROWS && open_at.is_none_or(|at| at < SHIPPED_ROWS)).then(|| {
            let name = key.clone();
            ghost_button(SharedString::from(format!("shipped-fewer-{gi}")), fold_words(Glyph::OpensBelow.at(State::Open), format!("Show {} fewer", rows - SHIPPED_ROWS)), false).on_click(cx.listener(move |this, _, _, cx| {
                this.shipped_rows.remove(&name);
                cx.notify();
            }))
        });
        list.extend(more_fewer(more, fewer));
    }
    }
    // More commits are coming: a row of changing characters where the next one will be, so the
    // end of what is read so far does not look like the end of the history.
    // Older commits being read, or more to come: one placeholder row either way.
    if reading {
        list.push(commit_placeholder().into_any_element());
    } else if !none && !q.is_empty() && shown >= commits.len() && !older.is_empty() {
        let older: Vec<String> = older.iter().filter_map(|n| w.project(n)).map(|p| p.path.clone()).collect();
        list.push(
            ghost_button("commit-search-older", "Search older commits", false)
                .justify_start()
                .px(px(theme::SPACE_16))
                .on_click(cx.listener(move |_, _, _, cx| {
                    for path in &older {
                        live::more_history(path);
                    }
                    cx.notify();
                }))
                .into_any_element(),
        );
    } else if !grouped && !commits.is_empty() && (shown < commits.len() || !older.is_empty()) {
        list.push(commit_placeholder().into_any_element());
    }

    let detail = landing_detail(shell, w, detail_width, cx);

    div()
        .flex_1()
        .min_h_0()
        .flex()
        .child(
            div()
                .w(px(list_width(window)))
                .flex_none()
                .h_full()
                .flex()
                .flex_col()
                .border_r_1()
                .border_color(theme::rule())
                .child(div().flex_none().px(px(theme::SPACE_12)).pb(px(theme::SPACE_4)).child(search_field("review-search-clear", &shell.review_search, cx)))
                .child(
                    shell.list_root(crate::panels::List::Main, div().id("landing"))
                        .flex_1()
                        .min_h_0()
                        .overflow_y_scroll()
                        .px(px(theme::SPACE_12))
                        .pb(px(theme::SPACE_20))
                        .flex()
                        .flex_col()
                        .gap(px(theme::SPACE_2))
                        .children(list)
                        .scrolled(&shell.scroll("landing")),
                ),
        )
        .child(shell.panel_root(crate::panels::Panel::Detail, div().flex_1().min_w_0().h_full().flex().flex_col(), window, cx).when(hidden, |d| d.child(outside_search(&raw))).child(detail))
        .into_any_element()
}

/// What the list shows when the search finds nothing: the typed text, a button that clears it
/// and, when the history has older commits, one that reads them for the search.
fn no_match(shell: &Shell, typed: &str, w: &World, older: &[&str], cx: &mut Context<Shell>) -> Div {
    let field = shell.review_search.clone();
    let clear = probe(button("review-clear-search", "Clear search", false), || "review clear search").on_click(cx.listener(move |_, _, _, cx| {
        field.update(cx, |i, cx| i.set_text("", cx));
        cx.notify();
    }));
    let older: Vec<String> = older.iter().filter_map(|n| w.project(n)).map(|p| p.path.clone()).collect();
    let search_older = (!typed.is_empty() && !older.is_empty()).then(|| {
        button("commit-search-older", "Search older commits", false).on_click(cx.listener(move |_, _, _, cx| {
            for path in &older {
                live::more_history(path);
            }
            cx.notify();
        }))
    });
    empty_state(Glyph::Search, &format!("No fork, branch or commit matches “{typed}”"), "").child(
        div().mt(px(theme::SPACE_12)).flex().gap(px(theme::SPACE_8)).child(clear).children(search_older),
    )
}

/// A line over the detail when the search leaves the open fork, branch or commit out of the list.
fn outside_search(typed: &str) -> Div {
    div()
        .flex_none()
        .px(px(theme::SPACE_16))
        .py(px(theme::SPACE_6))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_6))
        .border_b_1()
        .border_color(theme::rule())
        .type_sm()
        .text_color(theme::muted())
        .child(icon(Glyph::Search, theme::ICON_SM, theme::muted()))
        .child(div().min_w_0().child(format!("Not in the list: it does not match the search “{typed}”")))
}

impl Shell {
    /// The state of the task a comment was filed as, when `sent` names a task of that project.
    pub fn filed_task(&self, project: &str, sent: &str) -> Option<TaskState> {
        let shared = self.shared().clone();
        let world = shared.world.lock().unwrap_or_else(|e| e.into_inner());
        let p = world.projects.iter().find(|p| p.name == project)?;
        p.tasks.iter().find(|t| t.id == sent).map(|t| t.state)
    }

    /// Routine branch actions keep their log on the operation until a failure.
    /// Retrying clears the previous failure without opening a replacement.
    pub fn op_console(&mut self, op: &Arc<Op>, cx: &mut Context<Self>) {
        let failed = op.state.lock().unwrap_or_else(|e| e.into_inner()).exit.is_some_and(|code| code != 0);
        if failed {
            return self.show_operation_log(op, cx);
        }
        let label = Self::operation_label(op);
        if let Some(old) = self.consoles.iter().find(|c| c.pid == 0 && c.label == label).cloned() {
            self.remove_console(&old);
        }
    }

    /// Deletes a fork and everything in it: `coop fork rm <name> --force --yes`.
    /// It runs only on the second press, after the window has said what is lost.
    pub fn discard_fork(&mut self, project: &str, name: &str, cx: &mut Context<Self>) {
        let gone = Landing::Fork { project: project.to_string(), name: name.to_string() };
        if !std::mem::take(&mut self.confirm_discard) || self.landing.as_ref() != Some(&gone) || self.review.is_none() || self.op_running()
        {
            return cx.notify();
        }
        let leave = move |this: &mut Self, cx: &mut Context<Self>| {
            if this.landing.as_ref() == Some(&gone) {
                this.landing = None;
                this.review = None;
                this.tab = Tab::Summary;
            }
            cx.notify();
        };
        let done = format!("Discarded fork {name}.");
        // Its preview stops first, as closing its console tab stops it; coop's removal stops any
        // other box the fork still has.
        let previewed = self.shared().world.lock().ok().and_then(|w| views::preview::folder(&w, project, Some(name)));
        if let Some(console) = previewed.and_then(|dir| self.active_console(&crate::start::console_label(project, Some(name)), &dir)) {
            self.remove_console(&console);
        }
        if self.mode == Mode::Demo {
            self.demo.update(|w| {
                demo::serve(w, project, Some(name), false);
                demo::discard_fork(w, project, name);
            });
            leave(self, cx);
            return self.say(done, cx);
        }
        let Some(dir) = self.project_path(project) else { return };
        // The fork's conversation agent runs in a box that holds the fork's folder: it ends first.
        // What was said stays until the fork is really gone.
        let key = (project.to_string(), name.to_string());
        let thread = self.fork_threads.get(&key).cloned();
        if let Some(thread) = &thread {
            thread.close();
        }
        self.say(format!("Discarding fork {name}…"), cx);
        let (shared, at, name) = (self.live.clone(), dir.clone(), name.to_string());
        cx.spawn(async move |this, cx| {
            let result = cx
                .background_executor()
                .spawn(async move {
                    // The closed agent's box needs a moment to stop.
                    for _ in 0..40 {
                        if thread.as_ref().is_none_or(|t| t.state() == crate::acp::State::Off || matches!(t.state(), crate::acp::State::Failed(_))) {
                            break;
                        }
                        std::thread::sleep(Duration::from_millis(250));
                    }
                    let coop = |args: &[&str]| {
                        let argv: Vec<String> = std::iter::once("coop").chain(args.iter().copied()).map(String::from).collect();
                        run_coop(&argv, &dir).ok()
                    };
                    let rm = || coop(&["fork", "rm", &name, "--force", "--yes"]);
                    let out = rm()?;
                    if out.status.success() {
                        return Some(out);
                    }
                    // coop refuses while a box still has the fork open, and names the command that
                    // stops each one. The person already agreed to stop its work, so do that and retry.
                    let said = format!("{}\n{}", String::from_utf8_lossy(&out.stdout), String::from_utf8_lossy(&out.stderr));
                    let ids: Vec<String> = said
                        .split("coop stop ")
                        .skip(1)
                        .filter_map(|rest| rest.split_whitespace().next())
                        .filter(|id| id.chars().all(|c| c.is_ascii_alphanumeric() || c == '-' || c == '_'))
                        .map(String::from)
                        .collect();
                    if ids.is_empty() {
                        return Some(out);
                    }
                    for id in &ids {
                        coop(&["stop", id]);
                    }
                    rm()
                })
                .await;
            shared.poke.store(true, Ordering::Relaxed);
            let _ = this.update(cx, |this, cx| match result {
                Some(out) if out.status.success() => {
                    this.fork_threads.remove(&key);
                    leave(this, cx);
                    this.say(done, cx);
                }
                Some(out) => {
                    let all = format!("{}\n{}", String::from_utf8_lossy(&out.stdout), String::from_utf8_lossy(&out.stderr));
                    let said = command_failure(&out.stdout, &out.stderr).map(|l| plain_line(&l)).unwrap_or_else(|| "co:op could not discard the fork.".into());
                    this.say_failed("Discard fork", said, &at, &all, cx);
                }
                None => this.warn("Could not run coop.", cx),
            });
        })
        .detach();
    }

    /// Sends what is typed under the open fork's conversation, with the comments not yet sent.
    pub fn send_fork(&mut self, cx: &mut Context<Self>) {
        let Some(Landing::Fork { project, name }) = self.landing.clone() else { return };
        let typed = self.fork_input.read(cx).text().trim().to_string();
        if self.queue_if_busy(crate::queue::To::Fork(project.clone(), name.clone()), self.fork_thread(&project, &name), &typed, cx) {
            return;
        }
        let (mut typed, asked) = self.outgoing(self.fork_thread(&project, &name).as_ref(), &typed, cx);
        if !self.link_files(&mut typed, 2, &self.fork_tags) {
            return self.warn("The file or its folder changed. Reattach the files before sending.", cx);
        }
        let pending: Vec<Comment> = self.open_comments().iter().filter(|c| c.unsent()).cloned().collect();
        if typed.is_empty() && pending.is_empty() {
            return;
        }
        let (text, shown) = if pending.is_empty() {
            (typed, None)
        } else {
            (review_message(&name, &pending, &typed), Some(review_shown(&pending, &typed)))
        };
        if !self.say_to_fork(&project, &name, text, shown, cx) {
            return;
        }
        self.clear_asks(&asked, cx);
        if !pending.is_empty() {
            let commits = self.review.as_ref().map(|r| r.commits.len()).unwrap_or(0);
            self.asked.insert((project.clone(), name.clone()), Asked { at: now(), commits, count: pending.len(), answered: false });
            self.mark_sent(&Landing::Fork { project, name }, "the fork’s agent", &pending, None, cx);
        }
        self.fork_input.update(cx, |i, cx| i.set_text("", cx));
        self.fork_tags.clear();
        cx.notify();
    }

    /// "Ask why" on a fork whose loop stopped: coop's reason and the end of the loop's output go to the
    /// fork's agent in its conversation, which opens to show the answer.
    pub fn ask_why_stopped(&mut self, project: &str, fork: &str, reason: &str, output: &[String], cx: &mut Context<Self>) {
        let text = crate::model::loop_question(reason, output);
        let shown = format!("Why did the loop stop? {reason} The end of its output went with this question.");
        if self.say_to_fork(project, fork, text, Some(shown), cx) {
            self.tab = Tab::Activity;
        }
        cx.notify();
    }

    /// "Ask the agent to describe it": the fork's agent is asked in its conversation what changes for
    /// the person's users, and the conversation opens to show the answer.
    pub fn ask_for_users(&mut self, project: &str, fork: &str, cx: &mut Context<Self>) {
        let shown = "What changes for your users, and how can I try it?".to_string();
        if self.say_to_fork(project, fork, crate::model::users_question(), Some(shown.clone()), cx) {
            self.tab = Tab::Activity;
            let key = (project.to_string(), fork.to_string());
            let asked = self.fork_threads.get(&key).and_then(|t| t.items().iter().rposition(|i| *i == crate::acp::Item::You(shown.clone())));
            if let Some(at) = asked {
                self.users_asked.insert(key, at);
            }
        }
        cx.notify();
    }

    pub fn stop_fork_thread(&mut self, cx: &mut Context<Self>) {
        if let Some(Landing::Fork { project, name }) = self.landing.clone() {
            if let Some(t) = self.fork_thread(&project, &name) {
                t.cancel();
            }
            self.queues.pause(&crate::queue::To::Fork(project, name), STOPPED);
        }
        cx.notify();
    }

    /// Files a task for the project's agent to set up the checks a merge runs, once per project.
    /// A failure says why and offers it again.
    pub fn ask_for_checks(&mut self, project: &str, cx: &mut Context<Self>) {
        if !self.checks_asked.insert(project.to_string()) {
            return;
        }
        let done = format!("Added a task to {project}’s queue to set up checks");
        let argv = checks_task();
        if self.mode == Mode::Demo {
            let mut id = String::new();
            self.demo.update(|w| id = demo::add_task(w, project, &argv));
            return self.say_made(done, Made::Task { project: project.to_string(), id }, cx);
        }
        let Some(dir) = self.project_path(project) else {
            self.checks_asked.remove(project);
            return self.warn(crate::ui::PROJECT_GONE, cx);
        };
        let (shared, at, project) = (self.live.clone(), dir.clone(), project.to_string());
        cx.notify();
        cx.spawn(async move |this, cx| {
            let argv: Vec<String> = argv.into_iter().chain(["--json".to_string()]).collect();
            let result = cx.background_executor().spawn(async move { run_coop(&argv, &dir).ok() }).await;
            shared.poke.store(true, Ordering::Relaxed);
            let _ = this.update(cx, |this, cx| {
                match result {
                    Some(out) if out.status.success() => {
                        // --json prints the new task's id. A task filed without one still counts as filed.
                        let v = serde_json::from_slice::<serde_json::Value>(&out.stdout).ok();
                        match v.and_then(|v| v.get("id").and_then(|id| id.as_str()).map(String::from)) {
                            Some(id) => this.say_made(done, Made::Task { project, id }, cx),
                            None => this.say(done, cx),
                        }
                    }
                    Some(out) => {
                        this.checks_asked.remove(&project);
                        let said = command_failure(&out.stdout, &out.stderr)
                            .map(|l| plain_line(&l))
                            .unwrap_or_else(|| "co:op did not add the task.".into());
                        let all = format!("{}\n{}", String::from_utf8_lossy(&out.stdout), String::from_utf8_lossy(&out.stderr));
                        this.say_failed("Ask for checks", said, &at, &all, cx);
                    }
                    None => {
                        this.checks_asked.remove(&project);
                        this.say_failed("Ask for checks", "Could not run coop.", &at, "", cx);
                    }
                }
                cx.notify();
            });
        })
        .detach();
    }

    /// Starts the fork's loop again in the background, with the agent it had.
    pub fn restart_fork(&mut self, project: &str, name: &str, agent: &str, cx: &mut Context<Self>) {
        let argv: Vec<String> = ["coop", "fork", name]
            .into_iter()
            .map(String::from)
            .chain((!agent.is_empty()).then(|| agent.to_string()))
            .chain(["-d".to_string()])
            .collect();
        if self.mode == Mode::Demo {
            return self.say(format!("Simulated: would run  {}", shell_line(&argv)), cx);
        }
        let Some(dir) = self.project_path(project) else { return };
        self.run_quiet(dir, argv, format!("Fork {name} is working again."), cx);
    }

    /// The comments on what is open, sent or not.
    pub fn open_comments(&self) -> &[Comment] {
        self.landing.as_ref().and_then(|l| self.comments.get(l)).map(|c| c.as_slice()).unwrap_or(&[])
    }

    /// The same, as the shared list: a change to the comments replaces it, so a diff laid out
    /// for this list holds while it is the one here.
    pub fn open_comments_shared(&self) -> Option<Arc<Vec<Comment>>> {
        self.landing.as_ref().and_then(|l| self.comments.get(l)).cloned()
    }

    /// Opens the comment field under the last of several lines: the lines
    /// from `anchor` to `to` that follow each other.
    pub fn comment_span(&mut self, anchor: usize, to: usize, window: &mut Window, cx: &mut Context<Self>) {
        self.selecting = None;
        let Some(rows) = self.open_rows() else { return };
        if row_place(&rows, anchor).is_none() {
            return;
        }
        let (first, last) = span(&rows, anchor, to);
        if self.editing.is_some() || self.replying.is_some() || self.note_replying.is_some() {
            self.cancel_comment(cx);
        }
        self.composing = Some(last);
        self.compose_from = Some(first).filter(|f| *f != last);
        let focus = self.comment_input.read(cx).focus_handle(cx);
        window.focus(&focus, cx);
        cx.notify();
    }

    /// The line the keyboard is on in the open diff: the one the arrows moved to, or the first
    /// one in view.
    pub fn line_cursor(&self) -> Option<usize> {
        let layout = self.diff_layout.borrow();
        let lines = &layout.as_ref()?.lines;
        self.line_at.get().filter(|at| lines.binary_search(at).is_ok()).or_else(|| {
            let top = self.diff_top.get().unwrap_or(0);
            lines.get(lines.partition_point(|row| *row < top)).or_else(|| lines.first()).copied()
        })
    }

    /// Up and Down in the focused diff. With `more` (Shift held) the line the keyboard was on
    /// stays selected and the selection grows or shrinks, within lines that follow each other.
    pub fn step_line(&mut self, by: isize, more: bool, cx: &mut Context<Self>) {
        let layout = self.diff_layout.borrow();
        let Some(lines) = layout.as_ref().map(|l| &l.lines) else { return };
        let Some(at) = self.line_cursor().and_then(|row| lines.binary_search(&row).ok()) else { return };
        // The first press shows where the keyboard is; the next ones move.
        let to = if self.line_at.get().is_none() { at } else { (at as isize + by).clamp(0, lines.len() as isize - 1) as usize };
        let mut row = lines[to];
        if more {
            let anchor = self.line_from.get().unwrap_or(lines[at]);
            // A comment covers lines that follow each other: the selection stops at a hunk's edge.
            if let Some(rows) = self.open_rows() {
                let (first, last) = span(&rows, anchor, row);
                row = if row < anchor { first } else { last };
            }
            self.line_from.set(Some(anchor));
        } else {
            self.line_from.set(None);
        }
        self.line_at.set(Some(row));
        self.line_reveal.set(Some(row));
        cx.notify();
    }

    /// The lines chosen by keyboard in the open diff: the selection, else the line the keyboard is on.
    pub fn chosen_lines(&self) -> Option<(usize, usize)> {
        let at = self.line_cursor()?;
        let from = self.line_from.get().unwrap_or(at);
        Some((from.min(at), from.max(at)))
    }

    /// Return in the focused diff: a comment on the selected lines, or on the line the keyboard is on.
    pub fn comment_line(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        if let Some((first, last)) = self.chosen_lines() {
            self.line_at.set(Some(last));
            self.line_from.set(None);
            self.comment_span(first, last, window, cx);
        }
    }

    /// Command-C in the focused diff: the chosen lines as the file has them, without the diff's marks.
    pub fn copy_lines(&mut self, cx: &mut Context<Self>) {
        let (Some((first, last)), Some(rows)) = (self.chosen_lines(), self.open_rows()) else { return };
        let Some(text) = lines_text(&rows, first, last) else { return };
        let n = text.lines().count().max(1);
        cx.write_to_clipboard(ClipboardItem::new_string(text));
        self.say(format!("Copied {n} {}", if n == 1 { "line" } else { "lines" }), cx);
    }

    pub fn marked_rows(&self) -> Option<(usize, usize)> {
        if let (Some((anchor, to)), Some(rows)) = (self.selecting, self.open_rows()) {
            return Some(span(&rows, anchor, to));
        }
        if let (Some(from), Some(at)) = (self.line_from.get(), self.line_at.get()) {
            return Some((from.min(at), from.max(at)));
        }
        self.composing.map(|last| (self.compose_from.unwrap_or(last), last))
    }

    /// The files of the open diff.
    pub fn open_files(&self) -> Arc<Vec<FileSpan>> {
        self.open_diff().map(|d| d.spans.clone()).unwrap_or_default()
    }

    pub fn is_viewed(&self, file: &FileSpan) -> bool {
        self.viewed.get(&viewed_key(self.open_project(), &file.path)) == Some(&file.sum)
    }

    pub fn is_folded(&self, file: &FileSpan) -> bool {
        self.folded.get(&file.path).copied().unwrap_or_else(|| self.is_viewed(file))
    }

    pub fn toggle_fold(&mut self, path: &str, cx: &mut Context<Self>) {
        let files = self.open_files();
        if let Some(file) = files.iter().find(|f| f.path == path) {
            let folded = self.is_folded(file);
            if !folded && !self.can_fold(file, cx) {
                return;
            }
            self.folded.insert(path.to_string(), !folded);
        }
        cx.notify();
    }

    /// Marks a file as viewed, or takes the mark back. A viewed file folds.
    /// The mark is kept across restarts and holds while the file's diff stays the same.
    pub fn toggle_viewed(&mut self, path: &str, cx: &mut Context<Self>) {
        let files = self.open_files();
        if let Some(file) = files.iter().find(|f| f.path == path) {
            let key = viewed_key(self.open_project(), path);
            if self.is_viewed(file) {
                self.viewed.remove(&key);
            } else {
                if !self.is_folded(file) && !self.can_fold(file, cx) {
                    return;
                }
                self.viewed.insert(key, file.sum);
            }
            self.folded.remove(path);
            if self.mode == Mode::Live {
                write_viewed(&self.viewed);
            }
        }
        cx.notify();
    }

    /// Folds every file of the open diff, or unfolds them all when every one is folded. A file
    /// with a comment being written stays open, as when it is folded by itself.
    pub fn fold_all_files(&mut self, cx: &mut Context<Self>) {
        let files = self.open_files();
        let fold = !files.iter().all(|f| self.is_folded(f));
        for file in files.iter() {
            if fold && !self.is_folded(file) && !self.can_fold(file, cx) {
                continue;
            }
            self.folded.insert(file.path.clone(), fold);
        }
        cx.notify();
    }

    fn can_fold(&mut self, file: &FileSpan, cx: &mut Context<Self>) -> bool {
        let row = self.composing.or_else(|| self.open_comments().get(self.replying?)?.row);
        if row.is_some_and(|row| row > file.row && row < file.end) {
            if self.editing.is_some() || !self.comment_input.read(cx).content.is_empty() {
                self.warn_as("Collapse file", "Finish or cancel the comment before you collapse this file.", cx);
                return false;
            }
            self.cancel_comment(cx);
        }
        true
    }

    /// A scrolling area has been laid out and its end is in view, or nearly.
    pub fn near_end(&self, key: &str) -> bool {
        let handle = self.scroll(key).handle;
        let (at, max) = (-f32::from(handle.offset().y), f32::from(handle.max_offset().y));
        f32::from(handle.bounds().size.height) > 0.0 && at >= max - 400.0
    }

    /// Keeps what was typed as a comment on the line. Nothing is sent yet.
    pub fn add_comment(&mut self, cx: &mut Context<Self>) {
        let text = self.comment_input.read(cx).text().trim().to_string();
        let (Some(row), Some(landing), Some(rows)) = (self.composing, self.landing.clone(), self.open_rows()) else { return };
        let Some((file, line, removed)) = row_place(&rows, row) else { return };
        if text.is_empty() {
            return;
        }
        if let Some((ix, original)) = &self.editing {
            let target = self.comments.get_mut(&landing).map(Arc::make_mut).and_then(|list| list.get_mut(*ix));
            let Some(target) = target.filter(|c| **c == *original) else {
                return self.warn("That comment changed. Copy your edit before reopening it.", cx);
            };
            target.text = text;
            return self.cancel_comment(cx);
        }
        let from = self.compose_from.filter(|f| *f < row).unwrap_or(row);
        let above: Vec<String> = rows[from..row].iter().map(|r| r.text.clone()).collect();
        let first = rows[from].new.or(rows[from].old).unwrap_or(line);
        // A fork's comments are numbered: its agent answers each by its number.
        let id = if matches!(landing, Landing::Fork { .. }) {
            self.comments.get(&landing).into_iter().flat_map(|c| c.iter()).map(|c| c.id).max().unwrap_or(0) + 1
        } else {
            0
        };
        Arc::make_mut(self.comments.entry(landing).or_default()).push(Comment {
            row: Some(row),
            file,
            line,
            removed,
            code: rows[row].text.clone(),
            text,
            sent: None,
            above,
            first,
            id,
            replies: Vec::new(),
            resolved: false,
            noted: false,
            question: false,
            suggested: false,
            seen: 0,
            outdated: false,
        });
        self.composing = None;
        self.compose_from = None;
        self.comment_input.update(cx, |input, cx| input.set_text("", cx));
        cx.notify();
    }

    /// Puts what a fork's agent answered under the comments it answered: each line of a `review`
    /// block in its replies goes to the comment with that number, and a note opens a thread of
    /// its own. Read once the agent has finished speaking.
    pub(crate) fn take_review_answers(&mut self) {
        use crate::markdown::Block;
        let fresh: Vec<((String, String), Arc<crate::acp::Thread>)> = self
            .fork_threads
            .iter()
            .filter(|(key, t)| !t.busy() && self.review_read.get(*key) != Some(&t.rev()))
            .map(|(k, t)| (k.clone(), t.clone()))
            .collect();
        for (key, thread) in fresh {
            self.review_read.insert(key.clone(), thread.rev());
            let lines: Vec<crate::markdown::ReviewLine> = thread
                .items()
                .iter()
                .filter_map(|i| if let crate::acp::Item::Agent(text) = i { Some(crate::markdown::parse(text, None)) } else { None })
                .flatten()
                .filter_map(|b| if let Block::Review(l) = b { Some(l) } else { None })
                .flatten()
                .collect();
            if lines.is_empty() {
                continue;
            }
            let landing = Landing::Fork { project: key.0.clone(), name: key.1.clone() };
            let comments = Arc::make_mut(self.comments.entry(landing.clone()).or_default());
            let mut noted = false;
            for line in lines {
                if line.id == 0 {
                    let Some((file, at)) = line.place.rsplit_once(':') else { continue };
                    let at: u32 = at.parse().unwrap_or(0);
                    // The same note, wherever its line has moved to since: the conversation is read
                    // whole each time, and a stored note follows its line as the diff changes.
                    if comments.iter().any(|c| c.noted && c.file == file && c.text == line.text) {
                        continue;
                    }
                    let id = comments.iter().map(|c| c.id).max().unwrap_or(0) + 1;
                    comments.push(Comment {
                        row: None,
                        file: file.to_string(),
                        line: at,
                        removed: false,
                        code: String::new(),
                        text: line.text,
                        sent: None,
                        above: Vec::new(),
                        first: at,
                        id,
                        replies: Vec::new(),
                        resolved: false,
                        noted: true,
                        question: false,
                        suggested: false,
                        seen: 0,
                        outdated: false,
                    });
                    noted = true;
                    continue;
                }
                let Some(c) = comments.iter_mut().find(|c| c.id == line.id) else { continue };
                let reply = Reply { mine: false, kind: line.kind, text: line.text, commit: line.commit, sent: true };
                // The conversation is read whole each time, so an answer already there is not added twice.
                if !c.replies.contains(&reply) {
                    c.replies.push(reply);
                }
            }
            if noted
                && self.landing.as_ref() == Some(&landing)
                && let (Some(rows), Some(comments)) = (self.open_rows(), self.comments.get_mut(&landing).map(Arc::make_mut))
            {
                reanchor(comments, &rows);
            }
        }
    }

    /// Keeps what was typed as a question about the line and, when the fork's agent is free,
    /// asks it now. The answer comes back under the line. Nothing in the fork changes.
    pub fn ask_comment(&mut self, cx: &mut Context<Self>) {
        let Some(Landing::Fork { project, name }) = self.landing.clone() else { return };
        let landing = Landing::Fork { project: project.clone(), name: name.clone() };
        let before = self.comments.get(&landing).map(|c| c.len()).unwrap_or(0);
        self.add_comment(cx);
        let Some(asked) = self.comments.get_mut(&landing).map(Arc::make_mut).filter(|c| c.len() > before).and_then(|c| c.last_mut())
        else {
            return;
        };
        asked.question = true;
        let (text, shown) = (review_message(&name, std::slice::from_ref(asked), ""), review_shown(std::slice::from_ref(asked), ""));
        let busy = self.fork_thread(&project, &name).is_some_and(|t| t.busy()) || self.task_fork_running(&project, &name);
        if busy {
            return self.say("The fork’s agent is working. Your question is sent with your next message.", cx);
        }
        if self.say_to_fork(&project, &name, text, Some(shown), cx)
            && let Some(c) = self.comments.get_mut(&landing).map(Arc::make_mut).and_then(|c| c.last_mut())
        {
            c.sent = Some("the fork’s agent".to_string());
        }
        cx.notify();
    }

    /// A fork's loop is at work, read from the frame's own copy of the fork.
    pub fn fork_loop_runs(&self, project: &str, f: &Fork) -> bool {
        f.running && !self.fork_agent_alive(project, &f.name)
    }

    /// Makes a first reader's finding the person's own comment, to go out with the next send.
    pub fn take_suggestion(&mut self, ix: usize, cx: &mut Context<Self>) {
        let Some(landing) = self.landing.clone() else { return };
        if let Some(c) = self.comments.get_mut(&landing).map(Arc::make_mut).and_then(|c| c.get_mut(ix)) {
            (c.suggested, c.noted, c.sent) = (false, false, None);
        }
        cx.notify();
    }

    /// Asks the project's super agent to read the open fork first: what it changes, the order
    /// to read it in, and its findings, which land on their lines for the person to send on
    /// or dismiss. It changes nothing.
    pub fn first_read(&mut self, cx: &mut Context<Self>) {
        let Some(key) = self.landing.clone() else { return };
        // A fork, or a commit that already shipped: both have a diff to read and lines to comment on.
        let (project, what, diff) = match &key {
            Landing::Fork { project, name } => {
                // A fork's review says what it merges into. A commit has no such review.
                let Some(review) = self.review.clone() else { return };
                let into = if review.into.is_empty() { "main" } else { review.into.as_str() };
                (project.clone(), format!("fork {name}"), format!("Its commits are in the branch review/{name}: read `git diff {into}...review/{name}`"))
            }
            Landing::Commit { project, sha } => {
                let short: String = sha.chars().take(7).collect();
                (project.clone(), format!("commit {short}"), format!("Read `git show {sha}`"))
            }
            Landing::Branch { .. } => return,
        };
        self.use_picks_of(4, &project);
        if self.first_reads.contains_key(&key) {
            return;
        }
        if self.mode == Mode::Demo {
            // Simulated: two findings on lines the fork added.
            let landing = key.clone();
            let rows = self.open_rows().unwrap_or_default();
            let comments = Arc::make_mut(self.comments.entry(landing).or_default());
            let mut file = String::new();
            let mut found = 0;
            // The first added line and one from the middle, whatever the diff's size.
            let added = rows.iter().filter(|r| r.kind == RowKind::Add && r.new.is_some()).count();
            let mut nth = 0;
            for row in rows.iter() {
                if row.kind == RowKind::File {
                    file = row.text.clone();
                }
                let (true, Some(line)) = (row.kind == RowKind::Add, row.new) else { continue };
                nth += 1;
                if (nth != 1 && nth != added / 2 + 1) || found == 2 {
                    continue;
                }
                let id = comments.iter().map(|c| c.id).max().unwrap_or(0) + 1;
                let text = if found == 0 {
                    "This runs on every retry. Nothing stops it when the context is already cancelled."
                } else {
                    "The error is returned without the id, so the caller cannot tell which delivery failed."
                };
                comments.push(Comment {
                    row: None,
                    file: file.clone(),
                    line,
                    removed: false,
                    code: row.text.clone(),
                    text: text.to_string(),
                    sent: None,
                    above: Vec::new(),
                    first: line,
                    id,
                    replies: Vec::new(),
                    resolved: false,
                    noted: true,
                    question: false,
                    suggested: true,
                    seen: 0,
                    outdated: false,
                });
                found += 1;
            }
            reanchor(comments, &rows);
            self.auto_reviews.insert(key, AutoReview::found(found));
            self.tab = Tab::Files;
            self.auto_review_open = false;
            self.review_ask.update(cx, |i, cx| i.set_text("", cx));
            return self.say(format!("Simulated: the Super Agent read {what} and found {found} {}", if found == 1 { "thing" } else { "things" }), cx);
        }
        let thread = match self.project_threads.get(&project).cloned() {
            Some(t) => t,
            None => {
                let Some(spec) = self.agent_spec(&project) else { return self.warn(crate::ui::PROJECT_GONE, cx) };
                let t = crate::acp::Thread::open(spec);
                self.project_threads.insert(project.clone(), t.clone());
                t
            }
        };
        if thread.busy() {
            return self.warn(format!("{project}’s Super Agent is working. Wait for it, then ask again."), cx);
        }
        // The agent picked in the review's card does the review: it takes the conversation over
        // when it is not the one the conversation has.
        let Some(current) = self.agent_spec(&project).filter(|s| s.dir == thread.spec.dir) else {
            return self.warn("The project for this review is no longer available.", cx);
        };
        let thread = match Some(current.clone()).filter(|spec| !thread.matches_command(spec) && !thread.reuse(spec)) {
            Some(spec) => {
                let picked = self.run_spec();
                let fresh = crate::acp::Thread::hand_over(&thread, spec, if picked.is_empty() { "The default agent" } else { &picked });
                self.project_threads.insert(project.clone(), fresh.clone());
                fresh
            }
            None => thread,
        };
        let wants = self.review_ask.read(cx).text().trim().to_string();
        let text = format!(
            "Read {what} for me before I review it. {diff} and the files around what changed. Change nothing.\n\nAnswer with two or three sentences on what it changes and why, then the order to read its files in, naming the ones that are only mechanical. Then your findings, most serious first, in one fenced block named `review`, one line each:\n\n```review\nnote <file>:<line>: <what is wrong or risky, and what you would do>\n```\n\nThe line is the line in the new file, and it must be a line it added or changed. Report only real problems: a bug, a missed case, a risk, something that contradicts the task. No remarks on style. If you find nothing, say so and write no block."
        );
        let text = if wants.is_empty() { text } else { format!("{text}\n\nWhat I want you to look at in particular: {wants}") };
        let first = thread.items().len();
        self.write_brief(&project, &thread);
        if !thread.send_review(&current, text, crate::acp::Item::Coop(format!("Asked to read {what} first."))) {
            return self.warn("The selected agent is no longer available. Try again.", cx);
        }
        self.auto_review_open = false;
        self.review_ask.update(cx, |i, cx| i.set_text("", cx));
        self.auto_reviews.remove(&key);
        self.first_reads.insert(key, first);
        self.say(format!("{project}’s Super Agent is reading {what}. Its findings show on their lines."), cx);
    }

    /// Stops the open fork's or commit's Auto review: its agent stops answering, and the
    /// button goes back to starting one.
    pub fn stop_auto_review(&mut self, cx: &mut Context<Self>) {
        let Some(key) = self.landing.clone() else { return };
        if self.first_reads.remove(&key).is_none() {
            return;
        }
        self.auto_review_open = false;
        if let Some(thread) = self.project_threads.get(key.project()) {
            thread.cancel();
        }
        self.say("Stopped the Auto review", cx);
    }

    /// The open diff's first comment the Auto review left, shown.
    pub fn show_first_finding(&mut self, cx: &mut Context<Self>) {
        if let Some(row) = self.open_comments().iter().filter(|c| crate::model::stands(c)).filter_map(|c| c.row).min() {
            crate::views::review::show_row(self, row);
        }
        cx.notify();
    }

    /// Puts a first read's findings on their lines, once the super agent has finished.
    pub(crate) fn take_first_reads(&mut self, cx: &mut Context<Self>) {
        if self.first_reads.is_empty() {
            return;
        }
        use crate::markdown::Block;
        let done: Vec<(Landing, usize, Arc<crate::acp::Thread>)> = self
            .first_reads
            .iter()
            .filter_map(|(key, from)| self.project_threads.get(key.project()).filter(|t| !t.busy()).map(|t| (key.clone(), *from, t.clone())))
            .collect();
        for (key, from, thread) in done {
            if let Some(reason) = thread.cut() {
                self.first_reads.remove(&key);
                self.auto_reviews.insert(key, AutoReview::failed(&reason));
                cx.notify();
                continue;
            }
            let items = thread.items();
            // Nothing after the request yet: it has not started answering.
            if !items.iter().skip(from).any(|i| matches!(i, crate::acp::Item::Agent(_)))
                && thread.state() != crate::acp::State::Off
                && !matches!(thread.state(), crate::acp::State::Failed(_))
            {
                continue;
            }
            self.first_reads.remove(&key);
            // The agent stopped without a word of answer: that is a failure, not "nothing found".
            if let crate::acp::State::Failed(reason) = thread.state()
                && !items.iter().skip(from).any(|i| matches!(i, crate::acp::Item::Agent(_)))
            {
                self.auto_reviews.insert(key, AutoReview::failed(&reason));
                cx.notify();
                continue;
            }
            let notes: Vec<crate::markdown::ReviewLine> = items
                .iter()
                .skip(from)
                .filter_map(|i| if let crate::acp::Item::Agent(text) = i { Some(crate::markdown::parse(text, None)) } else { None })
                .flatten()
                .filter_map(|b| if let Block::Review(l) = b { Some(l) } else { None })
                .flatten()
                .filter(|l| l.id == 0)
                .collect();
            let landing = key.clone();
            let comments = Arc::make_mut(self.comments.entry(landing.clone()).or_default());
            let mut found = 0;
            for note in notes {
                let Some((file, at)) = note.place.rsplit_once(':') else { continue };
                let at: u32 = at.parse().unwrap_or(0);
                if comments.iter().any(|c| c.file == file && c.text == note.text) {
                    continue;
                }
                let id = comments.iter().map(|c| c.id).max().unwrap_or(0) + 1;
                comments.push(Comment {
                    row: None,
                    file: file.to_string(),
                    line: at,
                    removed: false,
                    code: String::new(),
                    text: note.text,
                    sent: None,
                    above: Vec::new(),
                    first: at,
                    id,
                    replies: Vec::new(),
                    resolved: false,
                    noted: true,
                    question: false,
                    suggested: true,
                    seen: 0,
                    outdated: false,
                });
                found += 1;
            }
            if self.landing.as_ref() == Some(&landing)
                && let (Some(rows), Some(comments)) = (self.open_rows(), self.comments.get_mut(&landing).map(Arc::make_mut))
            {
                reanchor(comments, &rows);
            }
            self.auto_reviews.insert(key.clone(), AutoReview::found(found));
            let what = match found {
                0 => "found nothing to point at".to_string(),
                1 => "found 1 thing".to_string(),
                n => format!("found {n} things"),
            };
            let read = match &key {
                Landing::Fork { name, .. } => format!("fork {name}"),
                Landing::Commit { sha, .. } => format!("commit {}", sha.chars().take(7).collect::<String>()),
                Landing::Branch { project } => project.clone(),
            };
            self.say(format!("The Super Agent read {read} and {what}. Its summary is in its conversation."), cx);
        }
    }

    /// For a picture: reads the agent's answers now, where a frame would.
    pub fn take_answers_now(&mut self) {
        self.take_review_answers();
    }

    /// Sends the review of the open fork to the fork's loop, not to its conversation: coop
    /// adds the comments to the fork's task as its next round and starts the loop on it in the
    /// background. The loop does the work with its checks and its own review.
    pub fn rework_review(&mut self, cx: &mut Context<Self>) {
        let Some(Landing::Fork { project, name }) = self.landing.clone() else { return };
        let pending: Vec<Comment> = self.open_comments().iter().filter(|c| c.unsent()).cloned().collect();
        let note = self.review_note.read(cx).text();
        let feedback = review_feedback(&pending, &note);
        if feedback.trim().is_empty() {
            return;
        }
        self.rework(project, name, feedback, pending, Some(note), "your review", cx);
    }

    /// "Fix with the agent" on a failed check: its name and the end of its output go to the fork's loop
    /// the way a review does, and the loop starts on them in the background.
    pub fn fix_check(&mut self, project: &str, name: &str, check: &str, how: &str, output: &[String], cx: &mut Context<Self>) {
        let feedback = crate::model::check_fix(check, how, output);
        self.rework(project.to_owned(), name.to_owned(), feedback, Vec::new(), None, "the failed check", cx);
    }

    /// Starts a fork's loop on `feedback` with `coop fork rework`. `pending` and `note` are the review
    /// it carries, marked sent once coop takes it; `about` ends the line that says the loop started.
    fn rework(
        &mut self,
        project: String,
        name: String,
        feedback: String,
        pending: Vec<Comment>,
        note: Option<String>,
        about: &'static str,
        cx: &mut Context<Self>,
    ) {
        if self.sending {
            return;
        }
        let landing = Landing::Fork { project: project.clone(), name: name.clone() };
        self.run_menu = None;
        if self.mode == Mode::Demo {
            let lines: Vec<(String, String)> = pending.iter().map(|c| (c.file.clone(), c.code.clone())).collect();
            self.demo.update(|w| demo::request_changes(w, &project, &name, lines));
            self.mark_sent(&landing, "the fork’s loop", &pending, note.as_deref(), cx);
            self.tab = Tab::Output;
            return self.say(format!("Simulated: fork {name}’s loop started on {about}"), cx);
        }
        let Some(dir) = self.project_path(&project) else { return self.warn(crate::ui::PROJECT_GONE, cx) };
        self.sending = true;
        let shared = self.live.clone();
        // The fork's name and the feedback are one argument each. No shell reads them.
        let argv = ["coop", "fork", "rework"].map(String::from);
        let argv: Vec<String> = argv.into_iter().chain([task_text_arg(&name), task_text_arg(&feedback), "--json".into()]).collect();
        cx.spawn(async move |this, cx| {
            let result = cx.background_executor().spawn(async move { run_coop(&argv, &dir) }).await;
            let _ = this.update(cx, |this, cx| {
                this.sending = false;
                match result {
                    Ok(out) if out.status.success() => {
                        this.mark_sent(&landing, "the fork’s loop", &pending, note.as_deref(), cx);
                        shared.poke.store(true, Ordering::Relaxed);
                        // Its output is where the work shows.
                        if this.landing.as_ref() == Some(&landing) {
                            this.tab = Tab::Output;
                        }
                        this.say(format!("Fork {name}’s loop started on {about}"), cx);
                    }
                    // coop says why: the fork runs, its branch changed since its review, its task is blocked.
                    Ok(out) => this.warn(command_failure(&out.stdout, &out.stderr).map(|why| plain_line(&why)).unwrap_or_else(|| "co:op did not start the rework".into()), cx),
                    Err(err) => this.warn(format!("Could not run coop: {err}"), cx),
                }
            });
        })
        .detach();
        cx.notify();
    }

    /// Opens the reply field in a comment's thread, or closes it.
    pub fn reply_to(&mut self, ix: usize, window: &mut Window, cx: &mut Context<Self>) {
        let open = self.replying != Some(ix);
        self.cancel_comment(cx);
        self.replying = open.then_some(ix);
        if self.replying.is_some() {
            let focus = self.comment_input.read(cx).focus_handle(cx);
            window.focus(&focus, cx);
        }
        cx.notify();
    }

    /// Keeps what was typed as a reply in the thread. It goes out with the next send.
    pub fn add_reply(&mut self, cx: &mut Context<Self>) {
        let text = self.comment_input.read(cx).text().trim().to_string();
        let (Some(ix), Some(landing)) = (self.replying, self.landing.clone()) else { return };
        if text.is_empty() {
            return;
        }
        if let Some(c) = self.comments.get_mut(&landing).map(Arc::make_mut).and_then(|c| c.get_mut(ix)) {
            c.replies.push(Reply { mine: true, kind: ReplyKind::Said, text, commit: String::new(), sent: false });
            c.resolved = false;
        }
        self.replying = None;
        self.comment_input.update(cx, |input, cx| input.set_text("", cx));
        cx.notify();
    }

    /// Takes back a reply that was not sent.
    pub fn remove_reply(&mut self, ix: usize, cx: &mut Context<Self>) {
        let Some(landing) = self.landing.clone() else { return };
        if let Some(c) = self.comments.get_mut(&landing).map(Arc::make_mut).and_then(|c| c.get_mut(ix))
            && c.replies.last().is_some_and(|r| r.mine && !r.sent)
        {
            c.replies.pop();
        }
        cx.notify();
    }

    /// Closes a comment's thread, or opens it again.
    pub fn resolve_comment(&mut self, ix: usize, cx: &mut Context<Self>) {
        let Some(landing) = self.landing.clone() else { return };
        if let Some(c) = self.comments.get_mut(&landing).map(Arc::make_mut).and_then(|c| c.get_mut(ix)) {
            c.resolved = !c.resolved;
        }
        if self.replying == Some(ix) {
            self.replying = None;
        }
        cx.notify();
    }

    pub fn remove_comment(&mut self, ix: usize, cx: &mut Context<Self>) {
        let Some(landing) = self.landing.clone() else { return };
        if let Some(comments) = self.comments.get_mut(&landing).map(Arc::make_mut).filter(|c| ix < c.len()) {
            comments.remove(ix);
            if self.replying.is_some_and(|i| i >= ix) || self.editing.as_ref().is_some_and(|(i, _)| *i >= ix) {
                self.cancel_comment(cx);
            }
        }
        cx.notify();
    }

    /// Takes a comment that was not sent back into the field, to change it.
    pub fn edit_comment(&mut self, ix: usize, window: &mut Window, cx: &mut Context<Self>) {
        let Some(landing) = self.landing.clone() else { return };
        let Some(comments) = self.comments.get_mut(&landing).map(Arc::make_mut).filter(|c| ix < c.len()) else { return };
        if comments[ix].sent.is_some() || comments[ix].row.is_none() {
            return;
        }
        let c = comments[ix].clone();
        self.cancel_comment(cx);
        self.editing = Some((ix, c.clone()));
        self.comment_input.update(cx, |input, cx| input.set_text(&c.text, cx));
        self.composing = c.row;
        self.compose_from = c.row.filter(|_| !c.above.is_empty()).map(|row| row.saturating_sub(c.above.len()));
        let focus = self.comment_input.read(cx).focus_handle(cx);
        window.focus(&focus, cx);
        cx.notify();
    }

    /// What sending the open comments would run or say, for the bar above
    /// the diff and for the copy button: a commit's comments become the
    /// arguments of `coop tasks add`, a fork's become a message to its agent.
    ///
    /// It reads the world it is given and takes no lock: a page calls it
    /// while it draws, with the world already locked.
    pub fn review_draft(&self, world: &World, note: &str) -> Option<ReviewDraft> {
        let landing = self.landing.clone()?;
        let pending: Vec<Comment> = self.open_comments().iter().filter(|c| c.unsent()).cloned().collect();
        let note = note.trim();
        if pending.is_empty() && note.is_empty() {
            return None;
        }
        let count = pending.len() + usize::from(!note.is_empty());
        match landing {
            Landing::Commit { project, sha } => {
                let shipped = world.commit(&project, &sha);
                let ahead = world.project(&project).and_then(|p| p.branch.as_ref()).and_then(|b| b.ahead.iter().find(|c| c.sha == sha));
                let subject =
                    shipped.map(|c| c.subject.clone()).or_else(|| ahead.map(|c| c.subject.clone())).unwrap_or_else(|| sha.clone());
                let closed = shipped.map(|c| c.task.clone()).unwrap_or_default();
                // The commit closed a task: that task goes back to todo with the comments, unless
                // the person asked for a new task.
                let argv = if closed.is_empty() || self.review_as_new { correction_task(&sha, &subject, &closed, &pending, note) } else { reopen_task(&closed, &sha, &subject, &pending, note) };
                Some(ReviewDraft::Task { project, argv, count })
            }
            Landing::Fork { project, name } => Some(ReviewDraft::Message {
                project,
                text: review_message(&name, &pending, note),
                shown: review_shown(&pending, note),
                fork: name,
                count,
            }),
            Landing::Branch { .. } => None,
        }
    }

    /// The first press on Discard in a Review menu: the menu asks before anything is dropped.
    pub fn ask_discard_review(&mut self, cx: &mut Context<Self>) {
        self.discard_asked = true;
        cx.notify();
    }

    /// Drops the review being written: its note and every comment on a line not yet sent.
    /// The Review menu asks first (`views::review::discard_question`).
    pub fn discard_review(&mut self, cx: &mut Context<Self>) {
        let note = !self.review_note.read(cx).content.trim().is_empty();
        self.review_note.update(cx, |i, cx| i.set_text("", cx));
        let dropped = self.open_comments().iter().map(Comment::unsent_parts).sum();
        if let Some(landing) = self.landing.clone()
            && let Some(comments) = self.comments.get_mut(&landing).map(Arc::make_mut)
        {
            comments.retain(|c| c.sent.is_some() || c.noted || c.suggested);
            for c in comments.iter_mut() {
                c.replies.retain(|r| !r.mine || r.sent);
            }
        }
        self.shut_run_menu(cx);
        self.say(views::review::discarded(dropped, note), cx);
    }

    pub fn copy_review(&mut self, cx: &mut Context<Self>) {
        let note = self.review_note.read(cx).text().trim().to_string();
        let pending: Vec<_> = self.open_comments().iter().filter(|c| c.unsent()).cloned().collect();
        let text = review_shown(&pending, &note);
        if text.is_empty() {
            return;
        }
        let (changes, questions, replies) = review_counts(&pending);
        let n = changes + questions + replies + usize::from(!note.is_empty());
        cx.write_to_clipboard(ClipboardItem::new_string(text));
        self.say(format!("Copied {n} {}", if n == 1 { "comment" } else { "comments" }), cx);
    }

    fn mark_sent(&mut self, landing: &Landing, to: &str, submitted: &[Comment], note: Option<&str>, cx: &mut Context<Self>) {
        self.review_sent.insert(landing.clone(), to.to_string());
        if self.landing.as_ref() == Some(landing) {
            self.run_menu = None;
            if note.is_some_and(|n| n == self.review_note.read(cx).text()) {
                self.review_note.update(cx, |input, cx| input.set_text("", cx));
            }
        }
        let key = landing.note_key();
        if self.drafts.get(&key).is_some_and(|d| Some(d.0.as_str()) == note) {
            self.drafts.remove(&key);
        }
        // The CLI may finish after a new comment, edit or page change.
        if let Some(current) = self.comments.get_mut(landing).map(Arc::make_mut) {
            for original in submitted {
                if let Some(c) = current.iter_mut().find(|c| **c == *original) {
                    if c.sent.is_none() && !c.noted {
                        c.sent = Some(to.to_string());
                    }
                    c.replies.iter_mut().for_each(|r| r.sent = true);
                }
            }
        }
    }

    /// Sends the open comments to an agent.
    ///
    /// On a commit that is on the branch they become one task in the
    /// project's queue: `coop tasks add`, with the commit, the task it closed
    /// and every comment written out, because the agent that takes the task
    /// has seen none of this.
    ///
    /// On a fork they go to the agent that works in that fork, as a message
    /// in the fork's own session (`coop fork <name> acp`).
    pub fn send_review(&mut self, cx: &mut Context<Self>) {
        let draft = {
            let shared = self.shared().clone();
            let world = shared.world.lock().unwrap_or_else(|e| e.into_inner());
            self.review_draft(&world, &self.review_note.read(cx).text())
        };
        let (Some(landing), Some(draft)) = (self.landing.clone(), draft) else { return };
        if self.sending {
            return;
        }
        let pending: Vec<_> = self.open_comments().iter().filter(|c| c.unsent()).cloned().collect();
        let note = self.review_note.read(cx).text();
        match draft {
            ReviewDraft::Task { project, argv, count } => {
                let noun = if count == 1 { "comment" } else { "comments" };
                let reopens = argv.get(2).is_some_and(|verb| verb == "reopen");
                self.review_as_new = false;
                let done = if reopens { format!("Reopened the task with your {count} {noun}. It is back in {project}’s Todo") } else { format!("Added a task with your {count} {noun} to {project}’s queue") };
                if self.mode == Mode::Demo {
                    let mut id = String::new();
                    if reopens {
                        id = argv.get(3).cloned().unwrap_or_default();
                        let mut found = false;
                        self.demo.update(|w| {
                            if let Some(p) = w.projects.iter_mut().find(|p| p.name == project) {
                                found = p.reopen(&id);
                            }
                        });
                        // The first line coop prints when it refuses to reopen a task that is gone,
                        // which the live path shows: the comments stay unsent.
                        if !found {
                            return self.warn(format!("✗ No task matching “{id}”"), cx);
                        }
                    } else {
                        self.demo.update(|w| id = demo::add_task(w, &project, &argv));
                    }
                    self.mark_sent(&landing, &id, &pending, Some(&note), cx);
                    return self.say_made(done, Made::Task { project, id }, cx);
                }
                let Some(dir) = self.project_path(&project) else { return self.warn(crate::ui::PROJECT_GONE, cx) };
                self.sending = true;
                let shared = self.live.clone();
                let reopened = reopens.then(|| argv.get(3).cloned()).flatten();
                cx.spawn(async move |this, cx| {
                    let result = cx
                        .background_executor()
                        .spawn(async move {
                            // Each comment is its own argument. No shell reads them.
                            let argv: Vec<String> = argv.into_iter().chain(["--json".to_string()]).collect();
                            run_coop(&argv, &dir)
                        })
                        .await;
                    let _ = this.update(cx, |this, cx| {
                        this.sending = false;
                        match result {
                            Ok(out) if out.status.success() => {
                                // --json prints the new task's id on stdout.
                                let made = serde_json::from_slice::<serde_json::Value>(&out.stdout)
                                    .ok()
                                    .and_then(|v| v.get("id").and_then(|id| id.as_str()).map(String::from))
                                    .or(reopened);
                                let id = made.clone().unwrap_or_else(|| "a new task".into());
                                this.mark_sent(&landing, &id, &pending, Some(&note), cx);
                                shared.poke.store(true, Ordering::Relaxed);
                                match made {
                                    Some(id) => this.say_made(done, Made::Task { project, id }, cx),
                                    None => this.say(done, cx),
                                }
                            }
                            // coop's own refusal for this case, by its exit code: the comments stay, to
                            // send as a new task.
                            Ok(out) if reopened.is_some() && out.status.code() == Some(REOPEN_SEVERAL_COMMITS) => {
                                this.review_as_new = true;
                                let why = "This task was finished in more than one step, so it cannot be reopened. A follow-up task can carry your feedback.";
                                this.warn(why, cx);
                            }
                            Ok(out) => {
                                let said = String::from_utf8_lossy(if out.stderr.is_empty() { &out.stdout } else { &out.stderr })
                                    .lines()
                                    .find(|l| !l.trim().is_empty())
                                    .unwrap_or("co:op did not add the task")
                                    .trim()
                                    .to_string();
                                this.warn(said, cx);
                            }
                            Err(err) => this.warn(format!("Could not run coop: {err}"), cx),
                        }
                    });
                })
                .detach();
                cx.notify();
            }
            ReviewDraft::Message { project, fork, text, shown, count } => {
                if !self.say_to_fork(&project, &fork, text, Some(shown), cx) {
                    return;
                }
                let commits = self.review.as_ref().map(|r| r.commits.len()).unwrap_or(0);
                // What the fork changes after this is the next round.
                if let Some(head) = self.review.as_ref().and_then(|r| r.commits.first()).map(|c| c.0.clone()).filter(|c| !c.is_empty()) {
                    self.review_rounds.insert((project.clone(), fork.clone()), head);
                }
                self.round = None;
                self.round_on = false;
                self.asked.insert((project.clone(), fork.clone()), Asked { at: now(), commits, count, answered: false });
                self.mark_sent(&landing, "the fork’s agent", &pending, Some(&note), cx);
                // The diff stays: the answers come back under its lines.
                if self.mode == Mode::Demo {
                    let lines: Vec<(String, String)> = self.open_comments().iter().map(|c| (c.file.clone(), c.code.clone())).collect();
                    self.demo.update(|w| demo::request_changes(w, &project, &fork, lines));
                    return self.say("Simulated: the fork’s agent has your comments and is working on them", cx);
                }
                self.say("Sent to the fork’s agent", cx);
            }
        }
    }

    /// Reads the open fork again when `coop fork ls` shows it changed, so new
    /// commits appear without leaving the page.
    pub(crate) fn refresh_review(&mut self, cx: &mut Context<Self>) {
        // A stopped loop may have failed. Only the new review can establish
        // whether the fork gained a commit after the local request.
        let Some(Landing::Fork { project, name }) = self.landing.clone() else { return };
        let now_sig = {
            let world = self.shared().world.lock().unwrap_or_else(|e| e.into_inner());
            world.project(&project).and_then(|p| p.forks.iter().find(|f| f.name == name)).map(fork_sig)
        };
        if now_sig.is_some() && self.review_sig != now_sig {
            // What is shown stays until the new review is read: the page does not go blank and
            // draw again each time the fork's agent commits.
            let shown = self.review.clone();
            self.load_review(&project, &name, cx);
            if self.review.is_none() {
                self.review = shown;
            }
        }
    }

    /// Reads what the open fork changed since its last review was sent, when it has commits
    /// newer than that. The fork then opens on those changes alone.
    pub(crate) fn load_round(&mut self, cx: &mut Context<Self>) {
        let (Some(Landing::Fork { project, name }), Some(review)) = (self.landing.clone(), self.review.clone()) else { return };
        let Some(since) = self.review_rounds.get(&(project.clone(), name.clone())).cloned() else { return };
        // The commits are listed newest first: the ones before the reviewed commit are new.
        let Some(newer) = review.commits.iter().position(|c| c.0 == since).filter(|n| *n > 0) else {
            self.round = None;
            self.round_on = false;
            return;
        };
        let request = self.review_request;
        let key = (project.clone(), name.clone());
        let sha = since.clone();
        let (Some(dir), want) = (self.project_path(&project), Landing::Fork { project, name: name.clone() }) else { return };
        let had = self.round.is_some();
        cx.spawn(async move |this, cx| {
            let diff = cx
                .background_executor()
                .spawn(async move { live::round_diff(&dir, &since, &name).map(|text| (Arc::new(parse_review_diff(&text)), newer)) })
                .await;
            let _ = this.update(cx, |this, cx| {
                if this.review_request != request || this.landing.as_ref() != Some(&want) || this.review_rounds.get(&key) != Some(&sha) {
                    return;
                }
                this.round = diff;
                // A round that just appeared is what the fork opens on; a choice made since stays.
                if !had {
                    this.round_on = this.round.is_some();
                }
                this.settle_comments();
                cx.notify();
            });
        })
        .detach();
    }

    /// Shows what changed since the last review, or everything the fork changed.
    pub fn show_round(&mut self, on: bool, cx: &mut Context<Self>) {
        if self.round.is_some() && self.round_on != on {
            self.round_on = on;
            self.settle_comments();
        }
        cx.notify();
    }

    /// Opens a project's branch: the commits its upstream does not have.
    /// Folds or opens a branch's unpushed commits in the Review list; `all` lists every one.
    pub fn show_branch_rows(&mut self, project: &str, rows: Option<usize>, cx: &mut Context<Self>) {
        match rows {
            Some(n) => self.branch_rows.insert(project.to_string(), n),
            None => self.branch_rows.remove(project),
        };
        cx.notify();
    }

    /// The last command ended and the window has said how it went and moved on.
    pub fn op_settled(&self) -> bool {
        self.op_settled
    }

    pub fn running_on(&self, kind: OpKind, project: &str) -> bool {
        self.op.as_ref().is_some_and(|op| op.kind == kind && op.covers(project) && op.state.lock().is_ok_and(|s| s.exit.is_none()))
    }

    /// Forget closed forks and branches that were pushed elsewhere.
    pub(crate) fn forget_old_review_results(&mut self) {
        let demo = self.mode == Mode::Demo;
        let shared = self.shared().clone();
        let world = shared.world.lock().unwrap_or_else(|e| e.into_inner());
        self.check_runs.retain(|(in_demo, project, fork), op| {
            *in_demo != demo
                || op.state.lock().unwrap_or_else(|e| e.into_inner()).exit.is_none()
                || world.project(project).is_none_or(|p| p.forks.iter().any(|f| f.name == *fork))
        });
        if self.op_settled
            && let Some(op) = self.op.as_ref().filter(|op| op.kind == OpKind::Push)
            && let Ok(mut state) = op.state.lock()
            && let Some(failed) = &state.push_failure
            && let Some(branch) = world.project(&failed.project).and_then(|p| p.branch.as_ref())
            && failed.for_branch(&failed.project, branch).is_none()
        {
            state.push_failure = None;
        }
    }

    /// Runs a fork's checks, merges a fork, signs a branch, or signs and
    /// pushes branches. Each operation keeps its own output.
    ///
    /// A merge is `coop fork merge <name> --yes`. `--yes` answers both of
    /// coop's questions, so the fork is deleted once its commits are in. The
    /// window asks first and says so. A push asks first too.
    pub fn start_op(&mut self, kind: OpKind, cx: &mut Context<Self>) {
        if self.op_running() {
            return;
        }
        let (project, target, projects): (String, String, Vec<String>) = match (kind, self.landing.clone()) {
            (OpKind::Checks | OpKind::Merge, Some(Landing::Fork { project, name })) => (project.clone(), name, vec![project]),
            (OpKind::Sign, Some(Landing::Branch { project })) => (project.clone(), String::new(), vec![project]),
            (OpKind::Push, _) => match self.confirm_push.take() {
                Some((projects, _)) if !projects.is_empty() => (projects[0].clone(), String::new(), projects),
                _ => return,
            },
            _ => return,
        };
        if kind == OpKind::Merge {
            let hold = {
                let world = self.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                match world.project(&project).and_then(|p| p.forks.iter().find(|f| f.name == target)) {
                    Some(f) => f.merge_hold(),
                    None => Some("That fork is no longer available."),
                }
            };
            if let Some(why) = hold {
                self.confirm_merge = false;
                return self.warn(why, cx);
            }
        }
        let on_fork = matches!(kind, OpKind::Checks | OpKind::Merge);
        // What the fork was when this started: its newest commit, and the
        // size of its change as `coop fork ls` gives it.
        let basis = if on_fork {
            self.review.as_ref().and_then(|r| r.commits.first()).map(|c| c.0.clone()).unwrap_or_default()
        } else {
            String::new()
        };
        let size = {
            let world = self.shared().world.lock().unwrap_or_else(|e| e.into_inner());
            world
                .project(&project)
                .and_then(|p| p.forks.iter().find(|f| on_fork && f.name == target))
                .map(|f| (f.added, f.removed))
                .unwrap_or((0, 0))
        };
        let mut steps = Vec::new();
        if self.mode == Mode::Live {
            // One step per command, each in its project's folder.
            for name in &projects {
                let Some(dir) = self.project_path(name) else { return self.warn(crate::ui::PROJECT_GONE, cx) };
                match kind {
                    OpKind::Checks => steps.push(Step {
                        json: true,
                        ..Step::run(
                            &dir,
                            vec![
                                "coop".into(),
                                "fork".into(),
                                "review".into(),
                                target.clone(),
                                "--stat".into(),
                                "--gate".into(),
                                "--json".into(),
                            ],
                        )
                    }),
                    OpKind::Merge => {
                        let sparse = self.review.as_ref().and_then(|r| r.sparse.as_ref());
                        steps.push(Step::run(&dir, crate::model::merge_command(&target, sparse)))
                    }
                    OpKind::Sign => steps.push(Step::run(&dir, words("coop sign"))),
                    // Setup starts its own (`fetch_history`); `start_op` returned above.
                    OpKind::History => {}
                    OpKind::Push => {
                        let branch = {
                            let world = self.live.world.lock().unwrap_or_else(|e| e.into_inner());
                            world.project(name).and_then(|p| p.branch.clone())
                        };
                        let Some(b) = branch else { return self.say_failed(kind.label(), format!("Cannot read the branch for {name}."), &dir, "", cx) };
                        let run = |command| Step { push: Some((name.clone(), b.name.clone())), ..Step::run(&dir, words(command)) };
                        let commits = |n: usize| format!("{n} {}", if n == 1 { "commit" } else { "commits" });
                        steps.push(Step::say(format!("{name} · {}", b.name)));
                        if b.unsigned() > 0 {
                            // An unsigned merge can also change the IDs of signed descendants.
                            steps.push(Step::say("  Signing commits…".into()));
                            steps.push(run("coop sign"));
                        }
                        // Git must fail and say why when it would otherwise ask for a password.
                        let prompt = vec![("GIT_TERMINAL_PROMPT".to_string(), "0".to_string())];
                        if b.upstream.is_empty() {
                            // A new branch: pushed to the remote by name, to the same branch name, then
                            // set to follow it. Never forced.
                            let remote = match b.publish_remote() {
                                Ok(remote) => remote.to_string(),
                                Err(why) => return self.warn(why, cx),
                            };
                            let refspec = format!("refs/heads/{0}:refs/heads/{0}", b.name);
                            steps.push(Step::say(format!("  Publishing {} to {remote}", b.name)));
                            steps.push(Step {
                                env: prompt,
                                push: Some((name.clone(), b.name.clone())),
                                publish: Some((b.name.clone(), remote.clone())),
                                ..Step::run(&dir, vec!["git".into(), "push".into(), remote, refspec])
                            });
                        } else {
                            steps.push(Step::say(format!("  Pushing {} to {}", commits(b.ahead.len()), b.upstream)));
                            steps.push(Step { env: prompt, ..run("git push") });
                        }
                    }
                }
            }
        }
        self.stash_drafts(cx);
        let op = Arc::new(Op {
            kind,
            project: project.clone(),
            target: target.clone(),
            projects: projects.clone(),
            started: std::time::SystemTime::now(),
            basis,
            size,
            state: Default::default(),
        });
        self.op = Some(op.clone());
        self.op_settled = false;
        self.confirm_merge = false;
        self.confirm_discard = false;
        self.confirm_push = None;
        self.step = None;
        if on_fork {
            self.check_runs.insert((self.mode == Mode::Demo, project.clone(), target.clone()), op.clone());
            self.tab = Tab::Checks;
        } else {
            // The output of a push of several branches shows on the first.
            if !matches!(&self.landing, Some(Landing::Branch { project: open }) if projects.contains(open)) {
                self.select_landing(Landing::Branch { project: project.clone() }, cx);
            }
            self.tab = Tab::Summary;
            self.op_console(&op, cx);
        }
        if self.mode == Mode::Demo {
            let shared = self.demo.clone();
            let script = {
                let world = shared.world.lock().unwrap_or_else(|e| e.into_inner());
                demo::op_script(&world, kind, &project, &target, &projects)
            };
            std::thread::spawn(move || {
                for (pause, line) in script {
                    std::thread::sleep(Duration::from_millis(pause));
                    op.say(line);
                }
                shared.update(|w| demo::op_apply(w, kind, &project, &target, &projects));
                op.end(0);
            });
        } else {
            let shared = self.live.clone();
            std::thread::spawn(move || {
                let mut exit = 0;
                for (i, step) in steps.iter().enumerate() {
                    if let Some(line) = &step.say {
                        op.say(line.clone());
                    }
                    if !step.argv.is_empty() {
                        let start = op.state.lock().unwrap_or_else(|e| e.into_inner()).said;
                        exit = run_logged(&op, step, i);
                        if exit == 0
                            && let Some((branch, remote)) = &step.publish
                            && let Err(e) = crate::git::set_upstream(&step.dir, branch, remote)
                        {
                            // The push stands; only the branch's tracking was not written.
                            op.say(format!("  Pushed, but {branch} was not set to follow {remote}/{branch}."));
                            let why = match e.kind() {
                                std::io::ErrorKind::Unsupported => Unset::Submodule { remote: remote.clone(), branch: branch.clone() },
                                _ => Unset::Failed,
                            };
                            op.state.lock().unwrap_or_else(|e| e.into_inner()).upstream_unset = Some(why);
                        }
                        if exit != 0 {
                            if let Some((project, branch)) = &step.push {
                                let mut state = op.state.lock().unwrap_or_else(|e| e.into_inner());
                                let from = state.lines.len().saturating_sub(state.said - start);
                                let reason = if step.argv[0] == "coop" { "Signing failed" } else { push_reason(&state.lines[from..]) };
                                state.push_failure = Some(PushFailure { project: project.clone(), branch: branch.clone(), reason });
                            }
                            break;
                        }
                    }
                }
                // coop refused the merge for the person's checkout: list what is uncommitted there.
                if kind == OpKind::Merge && exit == MERGE_CHECKOUT_CHANGED {
                    let dir = steps.first().map(|s| s.dir.as_str()).unwrap_or_default();
                    let listed = crate::git::read(dir, &["status", "--porcelain=v1", "-z", "--untracked-files=no", "--no-renames"]);
                    op.state.lock().unwrap_or_else(|e| e.into_inner()).checkout = porcelain_paths(&listed.unwrap_or_default());
                }
                shared.poke.store(true, Ordering::Relaxed);
                op.end(exit);
                let dir = steps.first().map(|s| s.dir.as_str()).unwrap_or_default();
                let result = if exit == 0 { "Finished".into() } else { format!("Failed · exit {exit}") };
                let source = crate::diagnostics::Source::Operation(Arc::downgrade(&op));
                crate::diagnostics::record(
                    dir,
                    kind.label(),
                    op.started.elapsed().unwrap_or_default().as_secs_f64(),
                    &result,
                    Some(source),
                );
            });
        }
        cx.notify();
    }

    /// Runs once when a command ends: says how it went and moves on to the
    /// next step of landing the work.
    pub(crate) fn settle_op(&mut self, cx: &mut Context<Self>) {
        if self.op_settled {
            return;
        }
        let Some(op) = self.op.clone() else { return };
        let Some(exit) = op.state.lock().ok().and_then(|s| s.exit) else {
            return;
        };
        self.op_settled = true;
        match (op.kind, exit) {
            (OpKind::Checks, 0) => self.say("The checks passed.", cx),
            // A run that printed nothing stopped before the checks, as on a conflict: there is
            // no output to offer, and the Checks tab's rows say what stopped it.
            (OpKind::Checks, _) if op.state.lock().map(|s| s.lines.is_empty()).unwrap_or(false) => {
                self.warn_as("Checks", "The checks did not run. The Checks tab says why.", cx);
            }
            (OpKind::Checks, _) => {
                self.warn_as("Checks", "The checks failed. Their output is on the Checks tab.", cx);
                self.offer_output(Work::Op(op.clone()));
            }
            (OpKind::Merge, 0) => {
                // The fork is gone and its commits are on the branch, so the
                // branch is what to look at next: sign, then push.
                if self.page == Page::Review
                    && matches!(&self.landing, Some(Landing::Fork {project, name}) if project == &op.project && name == &op.target)
                {
                    self.after_merge(&op.project, &op.target, cx);
                }
                self.say(format!("Merged {}. Its commits are on the branch.", op.target), cx);
            }
            (OpKind::Merge, MERGE_CHECKOUT_CHANGED) => {
                let visible = self.page == Page::Review
                    && self.tab == Tab::Checks
                    && matches!(&self.landing, Some(Landing::Fork { project, name }) if project == &op.project && name == &op.target);
                if !visible {
                    self.warn("Merge paused. Review local changes in Checks.", cx);
                }
            }
            (OpKind::Merge, _) => {
                self.warn_as("Merge", "co:op did not merge it. The output says why.", cx);
                self.offer_output(Work::Op(op.clone()));
                // What the merge refused, such as a sparse checkout that changed, may be news to the page:
                // read again, so the next question shows it.
                if matches!(&self.landing, Some(Landing::Fork { project, name }) if project == &op.project && name == &op.target) {
                    self.load_review(&op.project, &op.target, cx);
                }
            }
            (OpKind::Sign, 0) => self.say("Signed.", cx),
            (OpKind::Sign, _) => {
                self.warn_as("Sign", "co:op could not sign. The output says why.", cx);
                self.offer_output(Work::Op(op.clone()));
            }
            (OpKind::Push, 0) => {
                for project in &op.projects {
                    self.push_retried.remove(project);
                }
                self.just_merged = self.just_merged.take().filter(|(p, _)| !op.projects.contains(p));
                let signed = op.state.lock().map(|s| s.lines.iter().any(|l| l.trim_start().starts_with("Signing"))).unwrap_or(false);
                let did = if signed { "Signed and pushed" } else { "Pushed" };
                if self.mode != Mode::Demo {
                    live::pushed(&op.projects);
                    let world = self.live.world.lock().unwrap_or_else(|e| e.into_inner());
                    for project in op.projects.iter().filter_map(|name| world.project(name)) {
                        self.actions.pushed(&project.github);
                    }
                }
                let unset = op.state.lock().ok().and_then(|s| s.upstream_unset.clone());
                match unset {
                    Some(Unset::Failed) => self.warn(format!("{did}, but co:op could not set the branch to follow its remote."), cx),
                    Some(Unset::Submodule { remote, branch }) => {
                        self.warn(format!("{did}. {UPSTREAM_SUBMODULE}"), cx);
                        if let Some(toast) = self.toast.as_mut() {
                            toast.open = Some(Made::UpstreamCommand { remote, branch });
                        }
                    }
                    None => self.say(if op.projects.len() == 1 { format!("{did}.") } else { format!("{did} {} branches.", op.projects.len()) }, cx),
                }
            }
            // A history fetch is setup's own and never `self.op`: `fetched_history` reports it.
            (OpKind::History, _) => {}
            (OpKind::Push, _) => {
                let Some(failure) = op.state.lock().ok().and_then(|s| s.push_failure.clone()) else {
                    self.warn_as("Push", "Push failed", cx);
                    return self.offer_output(Work::Op(op.clone()));
                };
                // The remote has commits this Mac lacks: update from it and push again, once per
                // press. A conflict undoes the update and stays on the branch's row; a second
                // refusal is shown as it is.
                if failure.reason == crate::model::REMOTE_AHEAD && op.projects.len() == 1 && self.push_retried.insert(failure.project.clone()) {
                    self.push_after_update.insert(failure.project.clone());
                    self.update_project(&failure.project, cx);
                    if self.pulling.contains(&failure.project) {
                        return self.say("The remote has new commits. Updating from it, then pushing again…", cx);
                    }
                    self.push_after_update.remove(&failure.project);
                }
                self.push_retried.remove(&failure.project);
                let visible =
                    self.page == Page::Review && matches!(&self.landing, Some(Landing::Branch { project }) if project == &failure.project);
                if !visible {
                    self.warn_as("Push", format!("{} · {}", failure.project, failure.reason), cx);
                    self.offer_output(Work::Op(op.clone()));
                }
            }
        }
    }

    /// Opens the branch a fork was just merged into, with the merge's result and the push.
    pub fn after_merge(&mut self, project: &str, fork: &str, cx: &mut Context<Self>) {
        self.select_landing(Landing::Branch { project: project.to_string() }, cx);
        self.review = None;
        self.tab = Tab::Summary;
        self.just_merged = Some((project.to_string(), fork.to_string()));
        cx.notify();
    }

    /// Signs what is unsigned and pushes. One branch goes at once: the button is the decision.
    /// More than one waits for the card that lists them. `listed` is true when it is every branch
    /// on the page.
    pub fn ask_push(&mut self, projects: Vec<String>, listed: bool, cx: &mut Context<Self>) {
        if projects.is_empty() || self.op_running() || projects.iter().any(|p| self.pulling.contains(p)) {
            return;
        }
        self.confirm_merge = false;
        self.confirm_discard = false;
        let several = projects.len() > 1;
        self.confirm_push = Some((projects, listed));
        if several {
            return cx.notify();
        }
        self.start_op(OpKind::Push, cx);
    }

    /// The demo's "push-refused:<project>": that branch's push as it ends when the remote has
    /// commits this Mac lacks, with git's own lines in its log; with `auth` ("push-auth:<project>")
    /// as it ends when Git needed a password it could not ask for. Nothing runs; on live projects
    /// it does nothing.
    pub fn stage_push_failed(&mut self, project: &str, auth: bool, cx: &mut Context<Self>) {
        if self.mode != Mode::Demo || self.op_running() {
            return;
        }
        let branch = {
            let world = self.demo.world.lock().unwrap_or_else(|e| e.into_inner());
            world.project(project).and_then(|p| p.branch.clone()).filter(|b| !b.ahead.is_empty())
        };
        let Some(b) = branch else { return };
        let n = b.ahead.len();
        let mut lines = vec![
            format!("{project} · {}", b.name),
            format!("  Pushing {n} {} to {}", if n == 1 { "commit" } else { "commits" }, b.upstream),
        ];
        let refused = [
            format!("To github.com:acme/{project}.git"),
            // text: git's output
            format!(" ! [rejected]        {0} -> {0} (non-fast-forward)", b.name),
            format!("error: failed to push some refs to 'github.com:acme/{project}.git'"),
            "hint: Updates were rejected because the tip of your current branch is behind".to_string(),
            "hint: its remote counterpart. Integrate the remote changes (e.g.".to_string(),
            // text: git's output
            "hint: 'git pull ...') before pushing again.".to_string(),
        ];
        match auth {
            true => lines.push("fatal: could not read Username for 'https://github.com': terminal prompts disabled".to_string()),
            false => lines.extend(refused),
        }
        let op = Arc::new(Op {
            kind: OpKind::Push,
            project: project.to_string(),
            target: String::new(),
            projects: vec![project.to_string()],
            started: std::time::SystemTime::now(),
            basis: String::new(),
            size: (0, 0),
            state: Default::default(),
        });
        for line in &lines {
            op.say(line.clone());
        }
        let reason = push_reason(&lines[1..]);
        op.state.lock().unwrap_or_else(|e| e.into_inner()).push_failure = Some(PushFailure { project: project.to_string(), branch: b.name, reason });
        op.end(1);
        // The staged refusal is shown as it ends: no automatic update and second push.
        self.push_retried.insert(project.to_string());
        self.op = Some(op);
        self.op_settled = false;
        self.select_landing(Landing::Branch { project: project.to_string() }, cx);
        self.tab = Tab::Summary;
        cx.notify();
    }

    /// "new-branch:<project>:submodule": that branch's push published it from a submodule, whose
    /// config co:op does not write, so it follows no remote branch.
    pub fn stage_published_submodule(&mut self, project: &str, cx: &mut Context<Self>) {
        if self.mode != Mode::Demo || self.op_running() {
            return;
        }
        let branch = {
            let mut world = self.demo.world.lock().unwrap_or_else(|e| e.into_inner());
            world.projects.iter_mut().find(|p| p.name == project).and_then(|p| p.branch.as_mut()).map(|b| {
                b.upstream.clear();
                b.ahead.clear();
                b.name.clone()
            })
        };
        let Some(branch) = branch else { return };
        let op = Arc::new(Op {
            kind: OpKind::Push,
            project: project.to_string(),
            target: String::new(),
            projects: vec![project.to_string()],
            started: std::time::SystemTime::now(),
            basis: String::new(),
            size: (0, 0),
            state: Default::default(),
        });
        op.say(format!("{project} · {branch}"));
        op.say(format!("  Publishing {branch} to origin"));
        op.state.lock().unwrap_or_else(|e| e.into_inner()).upstream_unset = Some(Unset::Submodule { remote: "origin".into(), branch });
        op.end(0);
        self.op = Some(op);
        self.op_settled = false;
        self.select_landing(Landing::Branch { project: project.to_string() }, cx);
        self.tab = Tab::Summary;
        cx.notify();
    }

    /// The projects Update from the remote runs in: shown here, not pulling already, and following a
    /// remote. A project whose loop runs is skipped.
    pub fn rebases(&self, p: &Project) -> bool {
        self.scope.has_project(&p.name)
            && !self.pulling.contains(&p.name)
            && p.branch.as_ref().is_some_and(|b| !b.upstream.is_empty())
            && (self.mode == Mode::Demo || std::path::Path::new(&p.path).is_dir())
    }

    /// Fetches a project's remote, or with `pull` also moves the branch forward to it. A pull
    /// only fast-forwards: it never merges or rebases, so it cannot rewrite anything here.
    pub fn sync_branch(&mut self, project: &str, pull: bool, cx: &mut Context<Self>) {
        self.run_menu = None;
        if self.mode == Mode::Demo {
            return self.say(if pull { "Simulated: pulled" } else { "Simulated: fetched" }, cx);
        }
        let Some(dir) = self.project_path(project) else { return };
        self.sync_branch_in(dir, project.to_string(), pull, cx);
    }

    /// Keeps "to pull" current while Review is open on real projects: fetches the remotes of the
    /// branches in view on opening and every few minutes after. It is quiet: a remote that cannot
    /// be read says so when the person presses Check the remote, not here. A fetch changes no
    /// branch and no file. A checkout is fetched only at the remote addresses a fetch or an update
    /// the person pressed has reached before (`live::fetch_unasked`).
    pub(crate) fn watch_remotes(&mut self, cx: &mut Context<Self>) {
        const EVERY: std::time::Duration = std::time::Duration::from_secs(300);
        if self.mode != Mode::Live || self.page != Page::Review || self.remotes_reading {
            return;
        }
        if self.remotes_read.is_some_and(|at| at.elapsed() < EVERY) {
            return;
        }
        // A push, a signing or an update moves the same remote branches.
        if self.op_running() || !self.pulling.is_empty() {
            return;
        }
        // A repository and its worktrees share their remote branches: one fetch reads them all.
        let mut repos = std::collections::BTreeMap::new();
        {
            let world = self.shared().world.lock().unwrap_or_else(|e| e.into_inner());
            for p in world.projects.iter().filter(|p| self.rebases(p)) {
                let repo = if p.worktree_of.is_empty() { p.path.clone() } else { p.worktree_of.clone() };
                repos.entry(repo).or_insert_with(|| (p.path.clone(), p.name.clone()));
            }
        }
        self.remotes_read = Some(std::time::Instant::now());
        if repos.is_empty() {
            return;
        }
        self.remotes_reading = true;
        let shared = self.live.clone();
        cx.spawn(async move |this, cx| {
            cx.background_executor()
                .spawn(async move {
                    for (dir, name) in repos.into_values() {
                        live::fetch_unasked(&dir, &name);
                    }
                })
                .await;
            shared.poke.store(true, Ordering::Relaxed);
            let _ = this.update(cx, |this, cx| {
                this.remotes_reading = false;
                cx.notify();
            });
        })
        .detach();
    }

    /// `sync_branch` in a folder. The `pull=` and `fetch=` shot hooks run it on a scratch clone.
    pub fn sync_branch_in(&mut self, dir: String, project: String, pull: bool, cx: &mut Context<Self>) {
        self.say(if pull { "Getting the latest…" } else { "Checking the remote…" }, cx);
        let shared = self.live.clone();
        cx.spawn(async move |this, cx| {
            let at = dir.clone();
            let result = cx.background_executor().spawn(async move { live::fetch_or_pull(&at, &project, pull) }).await;
            shared.poke.store(true, Ordering::Relaxed);
            // git's reason in one line; the copy button adds all it printed.
            let _ = this.update(cx, |this, cx| match result {
                Ok(done) => this.say(done, cx),
                Err((said, all)) => this.say_failed("Update branch", said, &dir, &all, cx),
            });
        })
        .detach();
    }

    /// Fetches the remote of every project in view and rebases its branch onto it, all at once,
    /// and says how each went when the last one ends. A project whose loop is running is left
    /// alone: its agent is committing on that branch.
    pub fn fetch_and_rebase(&mut self, cx: &mut Context<Self>) {
        self.update_from_remote(None, cx);
    }

    /// Update from the remote for one project: a branch's main button after the remote refused
    /// its push for commits this Mac lacks. The same step, guards and toast as for all of them.
    pub fn update_project(&mut self, project: &str, cx: &mut Context<Self>) {
        self.run_menu = None;
        self.update_from_remote(Some(project), cx);
    }

    /// `fetch_and_rebase` for every project in view, or for `only` that one.
    fn update_from_remote(&mut self, only: Option<&str>, cx: &mut Context<Self>) {
        // A push signs and moves the branch a rebase moves, so one waits for the other.
        if self.op.as_ref().is_some_and(|op| matches!(op.kind, OpKind::Push | OpKind::Sign)) && self.op_running() {
            return self.say(crate::model::UPDATE_HELD_BY_PUSH, cx);
        }
        let demo = self.mode == Mode::Demo;
        let (mut run, mut skipped) = (Vec::new(), Vec::new());
        {
            let world = self.shared().world.lock().unwrap_or_else(|e| e.into_inner());
            for p in world.projects.iter().filter(|p| self.rebases(p) && only.is_none_or(|name| p.name == name)) {
                if p.background_loop == Some(true) {
                    skipped.push(p.name.clone());
                } else {
                    // A repository and its worktrees share their remote branches, and two fetches
                    // at once fail to update them, so they are pulled one after another.
                    let repo = if p.worktree_of.is_empty() { p.path.clone() } else { p.worktree_of.clone() };
                    run.push((repo, p.path.clone(), p.name.clone()));
                }
            }
        }
        let skipped_names = skipped;
        let skipped =
            (!skipped_names.is_empty()).then(|| format!("Skipped {}: a loop is running there.", crate::setup::list_few(&skipped_names)));
        if run.is_empty() {
            if self.pulling.iter().any(|n| self.scope.has_project(n)) {
                return;
            }
            self.say(skipped.unwrap_or_else(|| "No branch here follows a remote".into()), cx);
            if let Some(toast) = self.toast.as_mut() {
                toast.report = pull_report(&[], &skipped_names);
            }
            return;
        }
        let names: Vec<String> = run.iter().map(|(_, _, name)| name.clone()).collect();
        self.pulling.extend(names.iter().cloned());
        cx.notify();
        if demo {
            // A real pull takes a few seconds, so the simulated one does too.
            cx.spawn(async move |this, cx| {
                cx.background_executor().timer(Duration::from_millis(2500)).await;
                let _ = this.update(cx, |this, cx| {
                    this.pulling.retain(|n| !names.contains(n));
                    for name in &names {
                        this.updated(name);
                    }
                    this.say("Simulated: updated from the remote", cx);
                    this.push_updated(&names, cx)
                });
            })
            .detach();
            return;
        }
        let groups = by_repository(run);
        let shared = self.live.clone();
        cx.spawn(async move |this, cx| {
            let pulled = cx
                .background_executor()
                .spawn(async move {
                    std::thread::scope(|s| {
                        let pulls: Vec<_> = groups
                            .iter()
                            .map(|group| (group, s.spawn(move || group.iter().map(|(dir, _)| live::pull_rebase(dir)).collect::<Vec<_>>())))
                            .collect();
                        let mut pulled = Vec::new();
                        for (group, pull) in pulls {
                            let ended = pull.join().unwrap_or_else(|_| group.iter().map(|_| Err(("git stopped".into(), String::new()))).collect());
                            pulled.extend(group.iter().cloned().zip(ended));
                        }
                        pulled
                    })
                })
                .await;
            shared.poke.store(true, Ordering::Relaxed);
            let _ = this.update(cx, |this, cx| {
                this.pulling.retain(|n| !names.contains(n));
                let done: Vec<String> = pulled.iter().filter(|(_, r)| r.is_ok()).map(|((_, name), _)| name.clone()).collect();
                for name in &done {
                    this.updated(name);
                }
                let mut said: Vec<String> = Vec::new();
                if !done.is_empty() {
                    said.push(format!("Updated {} from the remote.", crate::setup::list_few(&done)));
                }
                // The update stands, and uncommitted changes that no longer applied stay on the
                // branch's row, with a way on.
                for ((_, name), r) in &pulled {
                    if let Ok(Some(overlap)) = r {
                        this.note_branch_conflict(name, overlap.files.clone(), Some(overlap.kept.clone()));
                        said.push(format!("Your uncommitted changes in {name} overlap with it."));
                    }
                }
                let failures: Vec<(String, String, String)> = pulled
                    .iter()
                    .filter_map(|((_, name), r)| {
                        r.as_ref().err().map(|(why, all)| (name.clone(), why.trim_end_matches('.').to_string(), all.clone()))
                    })
                    .collect();
                // Up to three failures each say why; past that the line counts them, and the copy
                // button holds every reason and output.
                if failures.len() <= 3 {
                    said.extend(failures.iter().map(|(name, why, _)| format!("Could not update {name}: {why}.")));
                } else {
                    let names: Vec<String> = failures.iter().map(|(name, _, _)| name.clone()).collect();
                    said.push(format!("Could not update {}.", crate::setup::list_few(&names)));
                }
                // A rebase that stopped on a conflict stays on the branch's row, with a way on.
                for (name, _, all) in &failures {
                    if all.contains(live::REBASE_UNDONE) {
                        this.note_branch_conflict(name, crate::model::conflict_paths(all), None);
                    } else if this.branch_conflicts.get(name).is_none_or(|c| c.kept.is_none()) {
                        // Overlapping changes stay until an update works: git refuses one while
                        // their conflict marks are there.
                        this.forget_branch_conflict(name);
                    }
                }
                let failed = pulled.iter().find_map(|((dir, _), r)| r.as_ref().err().map(|(_, all)| (dir.clone(), all.clone())));
                said.extend(skipped);
                match failed {
                    None => this.say(said.join(" "), cx),
                    Some((dir, all)) => this.say_failed("Get updates", said.join(" "), &dir, &all, cx),
                }
                if let Some(toast) = this.toast.as_mut() {
                    toast.report = pull_report(&failures, &skipped_names);
                }
                for (name, _, _) in &failures {
                    this.push_after_update.remove(name);
                }
                this.push_updated(&done, cx);
            });
        })
        .detach();
    }

    /// Pushes again the updated branches whose push the remote had refused.
    fn push_updated(&mut self, updated: &[String], cx: &mut Context<Self>) {
        for name in updated {
            if self.push_after_update.remove(name) {
                self.ask_push(vec![name.clone()], false, cx);
            }
        }
    }

    /// Keeps a project branch's conflict with its remote for the branch's row.
    pub(crate) fn note_branch_conflict(&mut self, project: &str, files: Vec<String>, kept: Option<String>) {
        let names = {
            let world = self.shared().world.lock().unwrap_or_else(|e| e.into_inner());
            world.project(project).and_then(|p| p.branch.as_ref()).map(|b| (b.name.clone(), b.upstream.clone()))
        };
        if let Some((branch, upstream)) = names {
            self.keep_branch_conflict(project, crate::ui::BranchConflict { branch, upstream, files, kept, asked: false, progress: Vec::new() });
        }
    }

    /// Runs `git push` in a terminal, offered only after a push failed because Git needed a
    /// password or a passphrase it could not ask for in the app.
    pub fn push_in_terminal(&mut self, project: &str, cx: &mut Context<Self>) {
        // The demo's folders are not on this Mac: `console` says what it would run instead.
        let dir = match self.project_path(project) {
            Some(dir) => dir,
            None if self.mode == Mode::Demo => String::new(),
            None => return self.warn(crate::ui::PROJECT_GONE, cx),
        };
        self.console(&format!("Push · {project}"), &dir, &words("git push"), false, cx);
    }

    /// Opens a fork in your editor through `coop fork open`, which gives an
    /// isolated fork's editor a private copy.
    pub fn open_fork_in_editor(&mut self, project: &str, name: &str, cx: &mut Context<Self>) {
        if self.mode == Mode::Demo {
            return self.say(format!("Simulated data. On this Mac this opens fork {name} in {}.", live::editor_name()), cx);
        }
        let Some(dir) = self.project_path(project) else { return };
        let started = std::process::Command::new(live::find("coop"))
            .args(["fork", "open", name])
            .current_dir(dir)
            .env("PATH", live::child_path())
            .stdin(std::process::Stdio::null())
            .stdout(std::process::Stdio::null())
            .stderr(std::process::Stdio::null())
            .spawn();
        match started {
            Ok(_) => self.say(format!("Opening fork {name} in {}", live::editor_name()), cx),
            Err(err) => self.warn(format!("Could not run coop: {err}"), cx),
        }
    }

    /// Keeps the open fork's loop output current while its Activity tab is
    /// showing: `coop fork logs <name> --follow`, stopped when the tab closes. The
    /// simulated world needs no reader; its log is made when it is drawn.
    /// The log opens at its end, where the newest lines are.
    pub(crate) fn sync_fork_log(&mut self) {
        let showing = match (&self.landing, self.page, self.tab) {
            (Some(Landing::Fork { project, name }), Page::Review, Tab::Output) => Some((project.clone(), name.clone())),
            // A loop that stopped printed why at the end of its last run: the Summary's notice says
            // it, and Ask why sends it to the fork's agent.
            (Some(Landing::Fork { project, name }), Page::Review, Tab::Summary) if self.mode == Mode::Live && {
                let w = self.live.world.lock().unwrap_or_else(|e| e.into_inner());
                w.project(project).and_then(|p| p.forks.iter().find(|f| &f.name == name)).is_some_and(|f| f.loop_stopped())
            } => Some((project.clone(), name.clone())),
            _ => None,
        };
        if showing != self.fork_log_for {
            self.fork_log_for = showing.clone();
            self.scrolls.get_mut().remove("fork-log");
            self.output_fields.get_mut().remove("fork-log");
        }
        let want = showing.filter(|_| self.mode == Mode::Live);
        if self.fork_tail.as_ref().map(|t| (t.role.clone(), t.container.clone())) == want {
            return;
        }
        if let Some(tail) = self.fork_tail.take() {
            tail.stop.store(true, Ordering::Relaxed);
        }
        let Some((project, name)) = want else { return };
        let Some(dir) = self.project_path(&project) else { return };
        let tail = Arc::new(LogTail { container: name.clone(), role: project, ..Default::default() });
        self.fork_tail = Some(tail.clone());
        std::thread::spawn(move || {
            let mut command = std::process::Command::new(live::find("coop"));
            command.args(["fork", "logs", &name, "--follow"]).current_dir(dir);
            live::follow_log(command, &tail, 600);
        });
    }

    /// Opens a project's folder in the editor. An editor that runs in a terminal is not
    /// started: the Finder shows the folder.
    pub fn open_folder_in_editor(&mut self, project: &str, cx: &mut Context<Self>) {
        if self.mode == Mode::Demo {
            return self.say(format!("Simulated data. On this Mac this opens {project} in {}.", live::editor_name()), cx);
        }
        let Some(dir) = self.project_path(project) else { return self.warn("That folder is not here any more.", cx) };
        let editor: Vec<String> = live::editor().into_iter().filter(|a| a != "--wait" && a != "-w").collect();
        let (_, terminal) = editor_argv(&editor, &dir, 1);
        let mut command = match editor.split_first() {
            Some((program, args)) if !terminal => {
                let mut c = std::process::Command::new(live::find(program));
                c.args(args).arg(&dir);
                c
            }
            _ => {
                let mut c = std::process::Command::new("/usr/bin/open");
                c.arg(&dir);
                c
            }
        };
        match command
            .env("PATH", live::child_path())
            .stdin(std::process::Stdio::null())
            .stdout(std::process::Stdio::null())
            .stderr(std::process::Stdio::null())
            .spawn()
        {
            Ok(_) => self.say(format!("Opening {project}"), cx),
            Err(err) => self.warn(format!("Could not open {project}: {err}"), cx),
        }
    }

    /// Removes a git worktree: `git worktree remove <folder>`, run in its repository. The
    /// branch stays. `force` is for one that holds uncommitted changes, which are lost. It
    /// runs only on the second press, after the window has said what goes.
    pub fn remove_worktree(&mut self, project: &str, force: bool, cx: &mut Context<Self>) {
        if !std::mem::take(&mut self.confirm_discard)
            || !matches!(&self.landing, Some(Landing::Branch { project: name }) if name == project)
            || self.op_running()
            || self.pulling.iter().any(|name| name == project)
        {
            return cx.notify();
        }
        let (path, main) = {
            let world = self.shared().world.lock().unwrap_or_else(|e| e.into_inner());
            match world.project(project) {
                Some(p)
                    if !p.worktree_of.is_empty()
                        && p.worktree.as_ref().is_some_and(|tree| !tree.unknown && tree.dirty == force)
                        && !world.runs.iter().any(|r| r.project == project) =>
                {
                    (p.path.clone(), p.worktree_of.clone())
                }
                _ => return,
            }
        };
        let parent = self.worktree_parent(project);
        let gone = project.to_string();
        let leave = move |this: &mut Self, cx: &mut Context<Self>| this.leave_project(&gone, parent, cx);
        let done = format!("Removed worktree {project}.");
        if self.mode == Mode::Demo {
            self.demo.update(|w| w.projects.retain(|p| p.name != project));
            leave(self, cx);
            return self.say(done, cx);
        }
        let mut argv: Vec<String> = vec!["git".into(), "worktree".into(), "remove".into()];
        if force {
            argv.push("--force".into());
        }
        argv.push(path);
        self.run_then(main, argv, done, leave, cx);
    }
}

/// The text of the diff's rows `first` to `last`: the code lines only, one per line, as the file
/// has them. `None` when none of the rows is a code line.
pub fn lines_text(rows: &[DiffRow], first: usize, last: usize) -> Option<String> {
    let code = rows.get(first..=last.min(rows.len().saturating_sub(1)))?.iter().filter(|r| matches!(r.kind, RowKind::Add | RowKind::Del | RowKind::Context));
    let lines: Vec<&str> = code.map(|r| r.text.as_str()).collect();
    (!lines.is_empty()).then(|| lines.join("\n"))
}

#[cfg(test)]
mod shipped_tests {
    use super::*;
    use std::time::Duration;

    #[test]
    fn the_file_arrows_go_to_the_nearest_unviewed_file_either_way_round_the_ends() {
        fn nearest_unviewed(read: &[(bool, bool)], current: usize, back: bool) -> Option<usize> {
            super::nearest_unviewed(read.len(), current, back, |i| read[i])
        }
        // (viewed, folded) for five files; files 1 and 3 are not viewed.
        let read = [(true, true), (false, false), (true, true), (false, false), (true, true)];
        assert_eq!(nearest_unviewed(&read, 2, false), Some(3));
        assert_eq!(nearest_unviewed(&read, 2, true), Some(1));
        // From the last unviewed file, next goes round to the first; from the first, previous to the last.
        assert_eq!(nearest_unviewed(&read, 3, false), Some(1));
        assert_eq!(nearest_unviewed(&read, 1, true), Some(3));
        assert_eq!(nearest_unviewed(&read, 4, false), Some(1));
        assert_eq!(nearest_unviewed(&read, 0, true), Some(3));
        // The file in view is the only one left: it counts only while folded, in both directions.
        let alone = [(true, true), (false, false), (true, true)];
        assert_eq!(nearest_unviewed(&alone, 1, false), None);
        assert_eq!(nearest_unviewed(&alone, 1, true), None);
        let folded = [(true, true), (false, true), (true, true)];
        assert_eq!(nearest_unviewed(&folded, 1, true), Some(1));
        // Every file viewed, or none at all: nowhere to go.
        assert_eq!(nearest_unviewed(&[(true, true); 3], 0, false), None);
        assert_eq!(nearest_unviewed(&[(true, true); 3], 0, true), None);
        assert_eq!(nearest_unviewed(&[], 0, true), None);
    }

    #[test]
    fn a_recorded_conflict_names_no_output_that_was_not_kept() {
        let last = |state: &str, check: &str| {
            LastChecks::from_json(&serde_json::from_str(&format!(
                r#"{{"at":"2026-12-18T20:00:00Z","kind":"review","commit":"c","base":"b","state":"{state}","list":[{{"command":"./check","state":"{check}"}}]}}"#
            )).unwrap())
            .unwrap()
        };
        assert!(output_not_kept(false, Some(&last("failed", "failed"))), "a failed run's output was not kept");
        assert!(output_not_kept(false, Some(&last("passed", "passed"))));
        assert!(!output_not_kept(false, Some(&last("conflict", "not_run"))), "no check ran, so there is no output to name");
        assert!(!output_not_kept(true, Some(&last("failed", "failed"))), "this window's own run shows its output");
        assert!(!output_not_kept(false, None));
    }

    #[test]
    fn a_recorded_conflict_reads_as_one_until_the_fork_moves() {
        let head = "9ca2da24fd8afc56c425bb26f09551ac6f00a3f4";
        let fork = |state: &str, list: &str| Fork {
            name: "probe".into(),
            state: "idle".into(),
            last_checks: LastChecks::from_json(&serde_json::from_str(&format!(
                r#"{{"at":"2026-12-18T20:00:00Z","kind":"review","commit":"{head}","base":"b","state":"{state}","list":[{list}]}}"#
            )).unwrap()),
            ..Default::default()
        };
        // coop recorded the conflict: a red mark, the first row failed with the conflict words, and no
        // failed check for Summary to name.
        let conflict = fork("conflict", r#"{"command":"./check","state":"not_run"}"#);
        let (mark, rebase, says, failed) = checks_at_rest(&conflict, head, "main");
        assert!(matches!(mark, Mark::Failed("The fork has a merge conflict")));
        assert_eq!((rebase, says.as_str(), failed), (StepState::Failed, "The fork conflicts with main.", None));
        // The run it replaced: its failed check, on a rebase that went through.
        let older = fork("failed", r#"{"command":"./check","state":"failed","exit_code":4,"duration_ms":10}"#);
        let (mark, rebase, _, failed) = checks_at_rest(&older, head, "main");
        assert!(matches!(mark, Mark::Failed("Checks failed")));
        assert_eq!((rebase, failed.as_deref()), (StepState::Passed, Some("Project checks")));
        // Once the fork has another commit, the conflict is out of date, not a failed rebase.
        let (mark, rebase, _, _) = checks_at_rest(&conflict, "0123456789abcdef", "main");
        assert!(matches!(mark, Mark::Warn("Checks out of date")));
        assert_eq!(rebase, StepState::NotRun);
    }

    #[test]
    fn a_note_sets_only_commit_ids_apart() {
        assert!(commit_id("4c1d9e2") && commit_id("25d51599"));
        // Hex letters alone are a word, digits alone a number, and a short id is not marked.
        assert!(!commit_id("defaced") && !commit_id("1234567") && !commit_id("4c1d9e") && !commit_id("4C1D9E2"));
    }

    #[test]
    fn a_commit_row_knows_its_task_and_size_from_the_history_only() {
        let mut w = World::default();
        let p = Project { name: "app".into(), ..Default::default() };
        w.history.push(Shipped { added: 3, removed: 1, ..commit("app", "abc", 5, "t1") });
        w.history.push(commit("app", "def", 9, ""));
        // A task the project no longer lists is named by its id.
        assert_eq!(commit_known(&w, &p, "abc"), (Some("t1".into()), Some((3, 1))));
        assert_eq!(commit_known(&w, &p, "def"), (None, Some((1, 0))));
        // A commit the history lacks, or another project's, says nothing.
        assert_eq!(commit_known(&w, &p, "zzz"), (None, None));
        assert_eq!(commit_known(&w, &Project { name: "other".into(), ..Default::default() }, "abc"), (None, None));
    }

    #[test]
    fn a_sideways_wheel_moves_one_file_within_its_widest_line() {
        let store = Sideways::default();
        let wheel = |key: &str, dx: f32, dy: f32| {
            let event = gpui::ScrollEvent { delta: gpui::ScrollDelta::Pixels(gpui::point(px(dx), px(dy))), ..Default::default() };
            store.wheel(key, px(500.), &event, px(20.))
        };
        // Not drawn yet: nothing to move, so the list keeps the event.
        assert!(!wheel("diff\na.rs", -50., 0.));
        store.0.borrow_mut().files.entry("diff\na.rs".into()).or_default().view = px(400.);
        assert!(wheel("diff\na.rs", -60., 5.));
        assert_eq!(store.place("diff\na.rs", px(500.)), (px(60.), px(100.)));
        // An up-down turn belongs to the list, and the file stops at its widest line.
        assert!(!wheel("diff\na.rs", 0., -40.));
        assert!(wheel("diff\na.rs", -400., 0.));
        assert_eq!(store.place("diff\na.rs", px(500.)).0, px(100.));
        assert_eq!(store.place("diff\nb.rs", px(500.)).0, px(0.));
        let files = file_spans(&[
            DiffRow { kind: RowKind::File, text: "a".into(), old: None, new: None, counts: (0, 0), detail: None },
            DiffRow { kind: RowKind::Add, text: "x".into(), old: None, new: Some(1), counts: (0, 0), detail: None },
            DiffRow { kind: RowKind::File, text: "b".into(), old: None, new: None, counts: (0, 0), detail: None },
            DiffRow { kind: RowKind::Add, text: "y".into(), old: None, new: Some(1), counts: (0, 0), detail: None },
        ]);
        assert_eq!(file_of(&files, 1).map(|f| f.path.as_str()), Some("a"));
        assert_eq!(file_of(&files, 3).map(|f| f.path.as_str()), Some("b"));
    }

    /// `git show --format=` of one commit in a scratch repository (git 2.50): a mode change with
    /// edits, a rename with edits, a final newline gained and one lost, a rename alone, a mode alone.
    #[test]
    fn a_moved_forks_line_names_no_command() {
        let said = [
            ("Changed: its repository is shallow; coop fork merge a says how to go on", "Its repository is shallow."),
            ("Conflicts with main; rebase and review: coop fork a --loop", "Conflicts with main; rebase and review."),
            ("Changed: it would land changed; change it, or discard it (coop fork rm a --force) and start again", "It would land changed; change it, or discard it and start again."),
        ];
        for (line, words) in said {
            assert_eq!(drift_words(line), words);
        }
    }

    const KINDS: &str = "diff --git a/both.sh b/both.sh\nold mode 100644\nnew mode 100755\nindex 4ea150a..05cfd7f\n--- a/both.sh\n+++ b/both.sh\n@@ -1,2 +1,2 @@\n #!/bin/sh\n-echo old\n+echo new\ndiff --git a/edit.txt b/edited.txt\nsimilarity index 85%\nrename from edit.txt\nrename to edited.txt\nindex b566061..8767b06 100644\n--- a/edit.txt\n+++ b/edited.txt\n@@ -3,4 +3,4 @@ two\n three\n four\n five\n-six\n+SIX\ndiff --git a/gain.txt b/gain.txt\nindex 1b32298..b77b4eb 100644\n--- a/gain.txt\n+++ b/gain.txt\n@@ -1,2 +1,2 @@\n x\n-y\n\\ No newline at end of file\n+y\ndiff --git a/lose.txt b/lose.txt\nindex b77b4eb..1b32298 100644\n--- a/lose.txt\n+++ b/lose.txt\n@@ -1,2 +1,2 @@\n x\n-y\n+y\n\\ No newline at end of file\ndiff --git a/keep.txt b/moved.txt\nsimilarity index 100%\nrename from keep.txt\nrename to moved.txt\ndiff --git a/run.sh b/run.sh\nold mode 100644\nnew mode 100755\n";

    #[test]
    fn a_diff_names_renames_mode_changes_and_missing_final_newlines_in_words() {
        let diff = parse_review_diff(KINDS);
        let rows = &diff.rows;
        assert_eq!(diff.files, 6);
        assert_eq!((diff.added, diff.removed), (4, 4));
        let file = |path: &str| rows.iter().position(|r| r.kind == RowKind::File && r.text == path).unwrap();
        let after = |path: &str| -> Vec<(RowKind, &str, Option<&str>)> {
            rows[file(path) + 1..].iter().take_while(|r| r.kind != RowKind::File).map(|r| (r.kind, r.text.as_str(), r.detail.as_deref())).collect()
        };
        // Mode and edits: the words first, then the hunk.
        let both = after("both.sh");
        assert_eq!(both[0], (RowKind::Note, "Made executable", Some("Mode 100644 → 100755")));
        assert_eq!(both[1].0, RowKind::Hunk);
        assert_eq!(rows[file("both.sh")].counts, (1, 1));
        // A rename keeps the new path as the file and the old one beside it, with or without edits.
        assert_eq!(rows[file("edited.txt")].detail.as_deref(), Some("edit.txt"));
        assert!(after("edited.txt").iter().any(|r| r.0 == RowKind::Add && r.1 == "SIX"));
        assert_eq!(rows[file("moved.txt")].detail.as_deref(), Some("keep.txt"));
        assert!(after("moved.txt").is_empty());
        // The newline note follows the line it is about, on that line's side.
        let gain = after("gain.txt");
        let at = gain.iter().position(|r| r.1 == NO_NEWLINE).unwrap();
        assert_eq!((gain[at - 1].0, gain[at].2), (RowKind::Del, Some("The old file ends without a newline")));
        let lose = after("lose.txt");
        assert_eq!(lose.last().unwrap(), &(RowKind::Note, NO_NEWLINE, Some("The new file ends without a newline")));
        assert_eq!(lose[lose.len() - 2].0, RowKind::Add);
        // A mode alone is still a row, so the file is not an empty header.
        assert_eq!(after("run.sh"), vec![(RowKind::Note, "Made executable", Some("Mode 100644 → 100755"))]);
        // Git's own header lines never show as text.
        assert!(!rows.iter().any(|r| r.text.starts_with("old mode") || r.text.starts_with("rename ") || r.text.starts_with('\\')));
        // The other way, and a change that keeps the file runnable.
        let back = parse_review_diff("diff --git a/run.sh b/run.sh\nold mode 100755\nnew mode 100644\n");
        assert_eq!(back.rows[1].text, "No longer executable");
        // A renamed file is another change to mark as viewed, even with the same lines.
        let plain = parse_review_diff("diff --git a/moved.txt b/moved.txt\n");
        assert_eq!(diff.spans[4].path, "moved.txt");
        assert_ne!(plain.spans[0].sum, diff.spans[4].sum);
    }

    /// `git show --format=` (git 2.50) of a new file with lines, a new empty file, a deleted file,
    /// a new binary file and a deleted empty file.
    const ADDED_AND_DELETED: &str = "diff --git a/a.txt b/a.txt\nnew file mode 100644\nindex 0000000..5626abf\n--- /dev/null\n+++ b/a.txt\n@@ -0,0 +1 @@\n+one\ndiff --git a/docs/.keep b/docs/.keep\nnew file mode 100644\nindex 0000000..e69de29\ndiff --git a/old.rs b/old.rs\ndeleted file mode 100755\nindex 9a8b7c6..0000000\n--- a/old.rs\n+++ /dev/null\n@@ -1 +0,0 @@\n-gone\ndiff --git a/logo.png b/logo.png\nnew file mode 100644\nindex 0000000..a4c2f09\nBinary files /dev/null and b/logo.png differ\ndiff --git a/blank b/blank\ndeleted file mode 100644\nindex e69de29..0000000\ndiff --git a/last b/last\nnew file mode 100644\nindex 0000000..e69de29\n";

    #[test]
    fn a_diff_names_new_deleted_and_empty_files_in_words() {
        use crate::model::{DELETED_FILE, NEW_EMPTY_FILE, NEW_FILE};
        let diff = parse_review_diff(ADDED_AND_DELETED);
        let rows = &diff.rows;
        let after = |path: &str| -> Vec<(RowKind, &str, Option<&str>)> {
            let at = rows.iter().position(|r| r.kind == RowKind::File && r.text == path).unwrap();
            rows[at + 1..].iter().take_while(|r| r.kind != RowKind::File).map(|r| (r.kind, r.text.as_str(), r.detail.as_deref())).collect()
        };
        assert_eq!(after("a.txt")[0], (RowKind::Note, NEW_FILE, Some("Mode 100644")));
        assert_eq!(after("a.txt")[1].0, RowKind::Hunk);
        assert_eq!(after("docs/.keep"), vec![(RowKind::Note, NEW_EMPTY_FILE, Some("Mode 100644"))]);
        assert_eq!(after("old.rs")[0], (RowKind::Note, DELETED_FILE, Some("Mode 100755")));
        assert_eq!(after("logo.png"), vec![(RowKind::Note, NEW_FILE, Some("Mode 100644")), (RowKind::Note, "Binary file", None)]);
        assert_eq!(after("blank"), vec![(RowKind::Note, DELETED_FILE, Some("Mode 100644"))]);
        // The last file of the diff is empty too.
        assert_eq!(after("last"), vec![(RowKind::Note, NEW_EMPTY_FILE, Some("Mode 100644"))]);
        // Git's header lines never show as text, and the totals count only lines.
        assert!(!rows.iter().any(|r| r.text.contains("file mode")));
        assert_eq!((diff.files, diff.added, diff.removed), (6, 1, 1));
        // The notes repeat the lines: a file marked viewed before they existed stays viewed.
        let bare = parse_review_diff(&ADDED_AND_DELETED.replace("new file mode 100644\n", "").replace("deleted file mode 100755\n", "").replace("deleted file mode 100644\n", ""));
        let sums = |d: &crate::model::Diff| d.spans.iter().map(|s| s.sum).collect::<Vec<_>>();
        assert_eq!(sums(&diff), sums(&bare));
        // A diff cut right after the note may go on: it is not called empty.
        let cut = crate::model::parse_diff("diff --git a/a.txt b/a.txt\nnew file mode 100644\n@@ -0,0 +1 @@\n+one\n", 2);
        assert_eq!(cut.rows[1].text, NEW_FILE);
        // Uncommitted changes names a new file in its own list and keeps its rows as they were.
        let local = crate::model::parse_checkout_diff(&format!("Staged\n{ADDED_AND_DELETED}"));
        assert!(!local.rows.iter().any(|r| matches!(r.text.as_str(), NEW_FILE | NEW_EMPTY_FILE | DELETED_FILE)));
    }

    #[test]
    fn every_fork_standing_has_a_rank_and_decisions_sort_first() {
        // Every standing coop's fork states give, and the two `standing_of` adds.
        let raw = [
            "launch-wait", "elsewhere", "unknown", "cleanup", "partly-removed", "landing", "session", "parked", "conflict",
            "changed", "failed", "ready", "idle",
        ];
        let mut all: Vec<&str> = raw.iter().map(|state| Fork { state: state.to_string(), ..Default::default() }.standing()).collect();
        all.push(Fork { running: true, ..Default::default() }.standing());
        all.push(Fork { error: "boom".into(), ..Default::default() }.standing());
        all.push(Fork { added: 3, ..Default::default() }.standing());
        all.extend(["Changes requested", "Checks failed"]);
        for standing in &all {
            assert!(standing_rank(standing).is_some(), "{standing} has no place in the fork list");
        }
        let order = [
            "Ready to merge", "To review", "Checks failed", "Merge conflict", "Changed after review", "Failed", "Cleanup needed",
            "Running", "No changes",
        ];
        assert!(order.windows(2).all(|w| standing_rank(w[0]) < standing_rank(w[1])), "decisions sort before work");
        assert_eq!(standing_rank("Changes requested"), standing_rank("To review"));
        assert_eq!(standing_rank("Waiting for services"), standing_rank("Running"));
        assert_eq!(standing_rank("Something new"), None);
        // Work in progress pulses in one working color; nothing else does.
        for standing in &all {
            let (tone, busy, _) = standing_look(standing).unwrap();
            assert_eq!(busy, matches!(*standing, "Running" | "Merging"), "{standing}");
            assert_eq!(tone == theme::cyan(), busy, "{standing}");
        }
    }

    /// The rule card gui-confirm-by-what-is-lost: a question before an action is `confirm_card`,
    /// never a strip each page tints by hand.
    #[test]
    fn confirm_questions_use_the_shared_card() {
        let pages = [
            ("review.rs", include_str!("review.rs")),
            ("tasks.rs", include_str!("tasks.rs")),
            ("boxes.rs", include_str!("boxes.rs")),
            ("network.rs", include_str!("network.rs")),
            ("lightbox.rs", include_str!("lightbox.rs")),
            ("checkout.rs", include_str!("checkout.rs")),
            ("checkout/selection.rs", include_str!("checkout/selection.rs")),
            ("ui.rs", include_str!("../ui.rs")),
            ("pieces.rs", include_str!("../pieces.rs")),
            ("controls.rs", include_str!("../controls.rs")),
            ("scroll.rs", include_str!("../scroll.rs")),
            ("accounts.rs", include_str!("accounts.rs")),
            ("draft.rs", include_str!("draft.rs")),
            ("needs.rs", include_str!("needs.rs")),
            ("overview.rs", include_str!("overview.rs")),
            ("preview.rs", include_str!("preview.rs")),
            ("switcher.rs", include_str!("switcher.rs")),
        ];
        for (name, source) in pages {
            for color in ["danger", "amber"] {
                let strip = format!("bg(alpha(theme::{color}(), 0.08))");
                assert!(!source.contains(&strip), "{name} draws its own confirm strip ({strip}): use confirm_card");
            }
        }
        // The file menu's discard question is the shared card with Cancel focused, not rows of its own.
        let files = include_str!("checkout/selection.rs");
        assert!(files.contains("confirm_card(") && files.contains(".track_focus(confirm_focus)"), "the file discard asks in confirm_card");
    }

    #[test]
    fn a_stopped_loop_reads_as_a_sentence() {
        assert_eq!(loop_error_words("iteration failed 5 times since the last success"), "The loop stopped after 5 failed tries in a row.");
        // A line coop words some other way is shown as it is.
        assert_eq!(loop_error_words("no agent is signed in"), "no agent is signed in");
    }

    #[test]
    fn a_merge_says_where_the_work_is_and_offers_the_push_only_with_a_remote() {
        assert_eq!(merged_line("main", true), "Merged into main on this Mac. Push it so others and CI get it.");
        assert_eq!(merged_line("trunk", false), "Merged into trunk on this Mac.");
        assert!(!merged_line("main", false).contains("Push"), "no remote, no push to ask for");
    }

    #[test]
    fn a_pushed_worktree_can_still_have_unmerged_commits() {
        let mut branch = Branch { name: "patch".into(), upstream: "origin/patch".into(), ..Default::default() };
        let mut tree = Worktree {
            base: "trunk".into(),
            missing: vec![Ahead { sha: "a".repeat(40), subject: "Update dependencies".into(), signed: true, at: SystemTime::UNIX_EPOCH }],
            ..Default::default()
        };
        assert_eq!(worktree_push(&branch).0, "Pushed");
        assert_eq!(worktree_commits(Some(&tree), &branch), "Not merged into trunk");
        tree.on_origin = true;
        assert_eq!(worktree_commits(Some(&tree), &branch), "Not merged into origin/trunk");
        assert_eq!(worktree_line(&tree, &branch), "1 commit has not been merged into origin/trunk. Pushed to origin/patch.");
        tree.on_origin = false;
        assert_eq!(worktree_line(&tree, &branch), "1 commit has not been merged into trunk. Pushed to origin/patch.");

        tree.missing.clear();
        tree.dirty = true;
        assert_eq!(worktree_line(&tree, &branch), "All committed changes are in trunk. Pushed to origin/patch.");
        branch.ahead.push(Ahead { sha: "b".repeat(40), subject: "Local edit".into(), signed: true, at: SystemTime::UNIX_EPOCH });
        assert_eq!(worktree_push(&branch).0, "1 to push");
        assert_eq!(worktree_commits(Some(&tree), &branch), "Not pushed");
    }

    #[test]
    fn absent_tracking_and_unknown_comparisons_do_not_imply_success() {
        let mut branch = Branch { name: "feature".into(), ..Default::default() };
        assert_eq!(worktree_push(&branch).0, "No upstream");
        branch.name = "HEAD".into();
        assert_eq!(worktree_push(&branch).0, "Detached HEAD");
        let tree = Worktree { base: "main".into(), unknown: true, ..Default::default() };
        assert_eq!(worktree_commits(Some(&tree), &branch), "Commits");
        assert_eq!(worktree_commits(None, &branch), "Commits");
        assert_eq!(worktree_name("coop-feature", "coop"), "feature");
        assert_eq!(worktree_name("cooperative", "coop"), "cooperative");
    }

    fn commit(project: &str, sha: &str, mins: u64, task: &str) -> Shipped {
        let at = SystemTime::UNIX_EPOCH + Duration::from_secs(1_000_000 - mins * 60);
        Shipped {
            also: Vec::new(),
            sha: sha.into(),
            project: project.into(),
            at,
            subject: sha.into(),
            task: task.into(),
            files: 1,
            added: 1,
            removed: 0,
            authored: at,
            author: String::new(),
            coauthors: Vec::new(),
            top: Vec::new(),
            release: None,
            landed: None,
            fork: None,
        }
    }

    #[test]
    fn a_shipped_commit_has_one_selection_even_when_opened_from_a_branch() {
        let branch = Landing::Branch { project: "patch".into() };
        let detail = Landing::Commit { project: "patch".into(), sha: "abc".into() };
        let row = commit("patch", "abc", 0, "");
        assert_eq!(selected_entry(Some(&branch), &[&row]), Some("patch"));
        assert_eq!(selected_entry(Some(&detail), &[&row]), None);
        assert_eq!(selected_entry(Some(&detail), &[]), Some("patch"));
        let sibling = commit("other", "abc", 0, "");
        assert_eq!(selected_entry(Some(&detail), &[&sibling]), Some("patch"));
    }

    /// The search finds a commit by its subject, the start of its sha, its task or its project, in
    /// any case, and over the whole of a long history read so far.
    #[test]
    fn the_list_search_finds_commits_by_subject_sha_task_and_project() {
        assert!(holds("Fix the Quota path", "quota p") && holds("anything", "") && !holds("ab", "abc"));
        assert!(holds("Größe ändern", "größe") && !holds("Größe", "grosse"));
        let mut c = commit("blitz-infra", "0a1b2c3d", 1, "2026-12-01-fix");
        c.subject = "Cap the check output".into();
        for found in ["check out", "CAP", "0a1b", "12-01-fix", "blitz"] {
            assert!(commit_found(&c, &found.to_lowercase(), None), "{found}");
        }
        for missed in ["1b2c", "uncap", "ledger", "rollout"] {
            assert!(!commit_found(&c, missed, None), "{missed}");
        }
        // A worktree's commit is found by its repository's name too.
        assert!(commit_found(&c, "rollout", Some("rollout-tools")));
        let history: Vec<Shipped> = (0..20_000u64)
            .map(|i| Shipped { subject: format!("Commit number {i}"), ..commit("blitz-infra", &format!("{i:08x}"), i % 1000, "") })
            .collect();
        let hits = history.iter().filter(|c| commit_found(c, "number 1999", None)).count();
        assert_eq!(hits, 11, "1999 and 19990 to 19999");
    }

    /// A branch found by one of its five unpushed commits lists that one, and the section counts it
    /// out of all five, which Push all still pushes.
    #[test]
    fn a_branch_narrowed_by_the_search_lists_what_matched_and_counts_the_rest() {
        let ahead = |n: usize| Ahead { sha: format!("{n:07x}0"), subject: format!("Step {n}"), signed: false, at: SystemTime::UNIX_EPOCH };
        let branch = Branch { name: "main".into(), upstream: "origin/main".into(), ahead: (1..=5).map(ahead).collect(), ..Default::default() };
        let p = Project { name: "ledger".into(), ..Default::default() };
        assert_eq!(branch_found(&p, &branch, "step 3"), Some(Some(vec![2])));
        assert_eq!(branch_found(&p, &branch, "ledg"), Some(None), "the project's name lists every commit");
        assert_eq!(branch_found(&p, &branch, "main"), Some(None), "so does the branch's");
        assert_eq!(branch_found(&p, &branch, "zzz"), None);
        assert_eq!(shown_of(1, 5), "1 of 5");
        assert_eq!(shown_of(5, 5), "5");
    }

    /// A commit a worktree and its repository share is listed under the repository, and a commit
    /// only the worktree has is labelled with the repository's name.
    #[test]
    fn history_order_tracks_scope_outgoing_commits_and_log_replacement() {
        let mut order = ShippedOrder::default();
        let all = Scope::default();
        let mut w = World {
            history_key: 1,
            history: vec![commit("api", "a", 1, ""), commit("web", "b", 2, "")],
            projects: vec![Project { name: "api".into(), ..Default::default() }],
            ..Default::default()
        };
        assert_eq!(order.list(&w, &all).0.len(), 2);
        w.history[1].subject = "Updated".into();
        assert_eq!(order.list(&w, &all).0[1].subject, "Updated");
        let one = Scope { project: Some("api".into()), ..Default::default() };
        assert_eq!(order.list(&w, &one).0.len(), 1);
        let ahead = Ahead { sha: "a".into(), subject: String::new(), signed: true, at: SystemTime::UNIX_EPOCH };
        w.projects[0].branch = Some(Branch { upstream: "origin/main".into(), ahead: vec![ahead], ..Default::default() });
        assert!(order.list(&w, &one).0.is_empty());
        assert_eq!(order.list(&w, &all).0[0].sha, "b");
        w.history.clear();
        w.history_key += 1;
        assert!(order.list(&w, &all).0.is_empty());
    }

    #[test]
    fn folded_groups_keep_branch_priority_and_commit_order() {
        let project =
            |name: &str, of: &str| Project { name: name.into(), path: format!("/r/{name}"), worktree_of: of.into(), ..Default::default() };
        let w = World {
            projects: vec![project("idle", ""), project("main", ""), project("wt", "/r/main"), project("other", "")],
            history: vec![commit("other", "a", 1, ""), commit("wt", "b", 2, ""), commit("main", "c", 3, ""), commit("older", "d", 4, "")],
            ..Default::default()
        };
        let projects = w.projects.iter().collect::<Vec<_>>();
        let commits = w.history.iter().collect::<Vec<_>>();
        let repos = repos(&w);
        let branch = Branch::default();
        let groups = commit_groups(&repos, &projects, &[(projects[2], &branch, None)], &commits);
        assert_eq!(groups, [("main", vec![1, 2]), ("other", vec![0]), ("older", vec![3]), ("idle", vec![])]);
    }

    #[test]
    fn a_worktree_commit_is_listed_under_its_repository() {
        let project = |name: &str, path: &str, of: &str| Project {
            name: name.into(),
            path: path.into(),
            worktree_of: of.into(),
            ..Default::default()
        };
        let w = World {
            // The worktree is read first, as the list reads projects in any order.
            history: vec![commit("infra", "a1", 1, ""), commit("infra", "w1", 2, ""), commit("blitz-infra", "a1", 1, "")],
            projects: vec![project("infra", "/r/rollout/infra", "/r/blitz-infra"), project("blitz-infra", "/r/blitz-infra", "")],
            ..Default::default()
        };
        let (list, _) = shipped_list(&w, &Scope::default());
        let rows: Vec<(&str, &str)> = list.iter().map(|c| (c.project.as_str(), c.sha.as_str())).collect();
        assert_eq!(rows, [("blitz-infra", "a1"), ("infra", "w1")]);
        assert_eq!((repo_name(&w, "infra"), repo_name(&w, "blitz-infra")), ("blitz-infra".to_string(), "blitz-infra".to_string()));
        // Scoped to the worktree alone, its commits stay its own.
        let (list, _) = shipped_list(&w, &Scope { project: Some("infra".into()), ..Default::default() });
        assert_eq!(list.iter().map(|c| c.project.as_str()).collect::<Vec<_>>(), ["infra", "infra"]);
        // A repository the list does not follow is named by its folder.
        let w = World { projects: vec![project("infra", "/r/rollout/infra", "/r/blitz-infra")], ..w };
        assert_eq!(repo_name(&w, "infra"), "blitz-infra");
    }

    /// A row's project label shows under All projects, and only where it tells rows apart under one.
    #[test]
    fn a_row_hides_the_project_label_the_scope_already_names() {
        let project = |name: &str, path: &str, of: &str| Project {
            name: name.into(),
            path: path.into(),
            worktree_of: of.into(),
            ..Default::default()
        };
        let w = World {
            projects: vec![project("infra", "/r/rollout/infra", "/r/blitz-infra"), project("blitz-infra", "/r/blitz-infra", "")],
            ..Default::default()
        };
        let scope = |p: Option<&str>| Scope { project: p.map(Into::into), ..Default::default() };
        let label = |project: &str, s: Option<&str>| shown_label(&w, &scope(s), repo_name(&w, project));
        assert_eq!(label("blitz-infra", None), Some("blitz-infra".into()));
        assert_eq!(label("blitz-infra", Some("blitz-infra")), None);
        // Scoped to the worktree, its commits' repository label says nothing new either.
        assert_eq!(label("infra", Some("infra")), None);
        // A fork row names its project: the worktree's own name shows under its repository's scope.
        assert_eq!(shown_label(&w, &scope(Some("blitz-infra")), "infra".into()), Some("infra".into()));
        assert_eq!(shown_label(&w, &scope(Some("infra")), "infra".into()), None);
        assert_eq!(shown_label(&w, &scope(Some("blitz-infra")), "ledger".into()), Some("ledger".into()));
    }

    /// A list row keeps its squares while its counts are short, and drops them whole past that.
    #[test]
    fn a_commit_row_drops_its_squares_when_the_counts_are_long() {
        assert!(row_squares(0, 0));
        assert!(row_squares(1234, 567));
        assert!(!row_squares(25814, 6815));
        // Shortened past 9,999: "+12.3M −0" fits beside its squares.
        assert!(row_squares(12345678, 0));
        assert!(!row_squares(9999, 9999));
    }

    #[test]
    fn shipped_names_only_a_known_shared_destination_in_a_focused_project() {
        let project = |name: &str, upstream: &str| Project {
            name: name.into(),
            branch: Some(Branch { name: "local".into(), upstream: upstream.into(), ..Default::default() }),
            ..Default::default()
        };
        let w = World {
            projects: vec![project("api", "origin/release/v2"), project("fix", "origin/fix"), project("local", "")],
            ..Default::default()
        };
        let scope = Scope { project: Some("api".into()), also: vec!["fix".into()], ..Default::default() };
        let api = commit("api", "a", 1, "");
        let fix = commit("fix", "b", 2, "");
        assert_eq!(shipped_title(&w, &scope, &[&api]), "Shipped to release/v2");
        assert_eq!(shipped_title(&w, &scope, &[&api, &fix]), "Shipped");
        assert_eq!(shipped_title(&w, &Scope::default(), &[&api]), "Shipped");
        assert_eq!(shipped_title(&w, &Scope { project: Some("local".into()), ..Default::default() }, &[]), "Shipped");
    }

    /// Plain commits are listed with task commits, newest first, and a project with older
    /// commits unread holds back what is older than its oldest one read.
    #[test]
    fn shipped_lists_every_commit_up_to_the_oldest_one_a_project_still_has_to_page_past() {
        let world = |extra: Vec<Shipped>, projects: Vec<Project>| World {
            history: [
                commit("api", "a1", 1, ""),
                commit("api", "a2", 30, "2026-12-01-fix"),
                commit("api", "a3", 50, ""),
                commit("web", "w1", 10, ""),
                commit("web", "w2", 40, ""),
                commit("web", "w3", 90, ""),
                // A worktree of api shares its history.
                commit("api-wt", "a1", 1, ""),
            ]
            .into_iter()
            .chain(extra)
            .collect(),
            history_more: vec!["api".into()],
            projects,
            ..Default::default()
        };
        let w = world(Vec::new(), Vec::new());
        let (list, older) = shipped_list(&w, &Scope::default());
        let shas: Vec<&str> = list.iter().map(|c| c.sha.as_str()).collect();
        assert_eq!(shas, ["a1", "w1", "a2", "w2", "a3"], "w3 is older than api's oldest read commit");
        assert_eq!(older, ["api"]);
        assert_eq!(list[2].task, "2026-12-01-fix");
        assert_eq!(newest_shipped(&w, &Scope::default()).map(|c| (c.project.as_str(), c.sha.as_str())), Some(("api", "a1")));

        // A project read to its end lists everything; nothing waits to be read.
        let web = Scope { project: Some("web".into()), ..Default::default() };
        let (list, older) = shipped_list(&w, &web);
        assert_eq!(list.iter().map(|c| c.sha.as_str()).collect::<Vec<_>>(), ["w1", "w2", "w3"]);
        assert!(older.is_empty());

        // Another project's commit from the edge's own second waits for the edge project's next page.
        let w = world(vec![commit("web", "w-edge", 50, "")], Vec::new());
        let (list, _) = shipped_list(&w, &Scope::default());
        assert!(list.iter().all(|c| c.sha != "w-edge"));
        assert!(list.iter().any(|c| c.sha == "a3"));

        // A commit waiting to be pushed is listed under its branch, not here.
        let ahead = Ahead { sha: "a1".into(), subject: String::new(), signed: true, at: SystemTime::UNIX_EPOCH };
        let branch = Branch { upstream: "origin/main".into(), ahead: vec![ahead], ..Default::default() };
        let w = world(Vec::new(), vec![Project { name: "api".into(), branch: Some(branch), ..Default::default() }]);
        let (list, _) = shipped_list(&w, &Scope::default());
        assert!(list.iter().all(|c| c.sha != "a1"));
    }

    /// Review draws its list, and the header its edge, only when the scope has something to land.
    #[test]
    fn a_clean_branch_has_a_home_without_adding_a_push_target() {
        let branch = Branch { name: "main".into(), upstream: "origin/main".into(), ..Default::default() };
        let p = Project { name: "api".into(), branch: Some(branch), ..Default::default() };
        let scope = Scope { project: Some("api".into()), ..Default::default() };
        assert!(branch_home(&p, &scope));
        assert!(unpushed(&p).is_none());
        let w = World { projects: vec![p], ..Default::default() };
        assert!(has_list(&w, &scope));
        assert!(!has_list(&w, &Scope::default()));
    }

    #[test]
    fn a_scope_with_nothing_to_land_has_no_list() {
        let project = |name: &str, forks: Vec<Fork>| Project { name: name.into(), forks, ..Default::default() };
        let fork = Fork { name: "fix".into(), ..Default::default() };
        let w = World { projects: vec![project("empty", Vec::new()), project("api", vec![fork])], ..Default::default() };
        let empty = Scope { project: Some("empty".into()), ..Default::default() };
        assert!(!has_list(&w, &empty));
        assert!(has_list(&w, &Scope { project: Some("api".into()), ..Default::default() }), "one fork");
        assert!(has_list(&w, &Scope::default()));

        let w = World { history: vec![commit("empty", "e1", 1, "")], ..w };
        assert!(has_list(&w, &empty), "a shipped commit");
    }
}

#[cfg(test)]
mod layout_tests {
    use super::*;

    #[test]
    fn pinned_titles_push_off_at_the_actual_row_on_large_diffs() {
        let rows = [0, 12_000_000, 12_000_045, 12_000_047];
        let positions = FilePositions::default();
        positions.0.borrow_mut().extend([(rows[2], px(118.5)), (rows[3], px(162.5))]);
        assert_eq!(positions.top(&rows, 1, 1, px(100.)), Some(px(118.5 - FILE_ROW)));
        assert_eq!(positions.top(&rows, 2, 1, px(100.)), Some(px(118.5)));
        assert_eq!(positions.top(&rows, 3, 1, px(100.)), Some(px(162.5)));
        assert_eq!(positions.top(&rows, 2, 2, px(100.)), Some(px(100.)));
    }

    #[test]
    fn review_diff_reaches_later_files_without_scrolling() {
        let mut patch = String::new();
        for i in 0..400 {
            patch.push_str(&format!("diff --git a/{i} b/{i}\n@@ -0,0 +1,20 @@\n"));
            patch.push_str(&"+line\n".repeat(20));
        }
        let review = parse_review_json(&serde_json::json!({"diff":patch}).to_string());
        let files = &review.diff.spans;
        assert_eq!(files.len(), 400);
        assert_eq!(files.last().unwrap().path, "399");
        assert_eq!(review.diff.added, 8000);
        let layout = DiffLayout::new(&review.diff.rows, None, 1, None, files, |_| false);
        let state = gpui::ListState::new(0, gpui::ListAlignment::Top, px(480.));
        reset_diff(&state, layout.items.len(), layout.headers.len());
        let total = 400. * (FILE_ROW + 21. * ROW) + 399. * FILE_GAP;
        assert!((f32::from(state.max_offset_for_scrollbar().y) - total).abs() < 1.);
    }

    #[test]
    fn review_diff_limits_generated_files_individually() {
        let large = "+row\n".repeat(20_000);
        let patch = format!("diff --git a/gen b/gen\n@@ -0,0 +1,20000 @@\n{large}diff --git a/end b/end\n@@ -1 +1 @@\n-old\n+new\n");
        let diff = parse_review_diff(&patch);
        let spans = &diff.spans;
        assert_eq!(spans.len(), 2);
        assert_eq!(diff.rows[spans[1].row - 1].text, "File preview truncated");
        assert_eq!(diff.rows[0].counts, (20_000, 0));
        assert_eq!(diff.rows.last().unwrap().text, "new");
        assert_eq!((diff.added, diff.removed), (20_001, 1));
        let changed = parse_review_diff(&patch.replace("+row\ndiff --git", "+edited\ndiff --git"));
        assert_ne!(spans[0].sum, changed.spans[0].sum);
        assert_eq!(spans[1].sum, changed.spans[1].sum);
    }

    /// 6000 rows over 300 files of a header, a hunk and 18 lines.
    pub(super) fn big_diff() -> Arc<Vec<DiffRow>> {
        let row = |kind, text: String, new| DiffRow { kind, text, old: None, new, counts: (0, 0), detail: None };
        let mut rows = Vec::new();
        for f in 0..300 {
            rows.push(row(RowKind::File, format!("src/file{f}.rs"), None));
            rows.push(row(RowKind::Hunk, "@@ -1 +1,18 @@".into(), None));
            rows.extend((1..=18).map(|n| row(RowKind::Add, format!("line {n} of file {f}"), Some(n))));
        }
        Arc::new(rows)
    }

    fn comment(row: usize) -> Comment {
        Comment {
            row: Some(row),
            file: String::new(),
            line: 0,
            removed: false,
            code: String::new(),
            text: "Why?".into(),
            sent: None,
            above: Vec::new(),
            first: 0,
            id: 0,
            replies: Vec::new(),
            resolved: false,
            noted: false,
            question: false,
            suggested: false,
            seen: 0,
            outdated: false,
        }
    }

    #[test]
    fn a_refused_merge_names_the_files_that_stop_it_in_plain_words() {
        let files = ["a.rs", "b.rs", "c.rs"].map(String::from);
        let (title, detail) = refusal_words("atlas-api", &files, false);
        assert_eq!(title, "Merge paused: 3 files changed in atlas-api");
        assert_eq!(detail, "a.rs, b.rs and 1 more have edits that are not saved. Save or discard them, then merge again.");
        let (title, detail) = refusal_words("atlas-api", &[], true);
        assert_eq!(title, "Merge paused: atlas-api has unsaved edits");
        assert!(detail.starts_with("The project folder has edits that are not saved.") && detail.contains("A loop works"));
        assert_eq!(refusal_words("p", &files[..1], false).0, "Merge paused: 1 file changed in p");
        assert!(!format!("{:?}", refusal_words("p", &files, true)).contains("stash"));
        let failed = Check { exit: Some(2), ms: Some(14_000), ..Default::default() };
        assert_eq!(failed_says(&failed, check_took(&failed, &[], None)), "Failed after 14s, exit code 2");
    }

    #[test]
    fn discard_asks_with_what_it_drops_and_counts_only_the_unsent() {
        let reply = |mine, sent| Reply { mine, kind: ReplyKind::Said, text: "ok".into(), commit: String::new(), sent };
        let unsent = comment(1);
        let sent = Comment { sent: Some("abc".into()), replies: vec![reply(true, false), reply(true, true), reply(false, true)], ..comment(2) };
        let suggested = Comment { suggested: true, ..comment(3) };
        let dropped: usize = [unsent, sent, suggested].iter().map(Comment::unsent_parts).sum();
        assert_eq!(dropped, 2, "the unsent comment and the person's unsent reply");

        assert_eq!(discard_question(1, false), "Delete 1 unsent comment?");
        assert_eq!(discard_question(3, true), "Delete 3 unsent comments and the note?");
        assert_eq!(discard_question(0, true), "Delete the unsent note?");
        assert_eq!(discarded(3, false), "Deleted 3 unsent comments");
        assert_eq!(discarded(1, true), "Deleted 1 unsent comment and the note");
        assert_eq!(discarded(0, true), "Deleted the unsent note");
    }

    #[test]
    fn auto_review_says_how_it_ended_and_keeps_a_reason_as_plain_text() {
        let labels = [None, Some(AutoReview::Found(2)), Some(AutoReview::Nothing)].map(|o| auto_review_label(o.as_ref()));
        assert_eq!(labels, ["Auto review", "2 findings", "Nothing found"]);
        assert_eq!(auto_review_label(Some(&AutoReview::Found(1))), "1 finding");
        assert_eq!(AutoReview::found(0), AutoReview::Nothing);
        assert_eq!(AutoReview::found(1), AutoReview::Found(1));
        // Control characters from coop's or the agent's text are taken out; an empty reason still says something.
        assert_eq!(AutoReview::failed("Signed\u{1b} out\n\tof   claude\u{7}"), AutoReview::Failed("Signed out of claude".into()));
        assert_eq!(AutoReview::failed("\n"), AutoReview::Failed("The agent stopped before it answered.".into()));
    }

    #[test]
    fn a_finding_is_outdated_once_its_file_changes_and_only_then() {
        let diff = |file: &str, lines: &[&str]| {
            let mut rows = vec![DiffRow { kind: RowKind::File, text: file.into(), old: None, new: None, counts: (0, 0), detail: None }];
            rows.extend(lines.iter().enumerate().map(|(i, l)| DiffRow { kind: RowKind::Add, new: Some(i as u32 + 1), text: (*l).into(), old: None, counts: (0, 0), detail: None }));
            rows
        };
        let mut found = vec![Comment { suggested: true, noted: true, file: "a.txt".into(), code: "one".into(), line: 1, ..comment(1) }];
        reanchor(&mut found, &diff("a.txt", &["one"]));
        assert!(crate::model::stands(&found[0]));
        // Another file's change leaves it as it was, and so does a diff that is not read yet.
        let mut both = diff("a.txt", &["one"]);
        both.extend(diff("b.txt", &["new"]));
        reanchor(&mut found, &both);
        reanchor(&mut found, &[]);
        assert!(crate::model::stands(&found[0]));
        // Repeated paths contribute to one checksum. A tied quote keeps its first row.
        both.extend(diff("a.txt", &["one"]));
        reanchor(&mut found, &both);
        assert!(found[0].outdated);
        assert_eq!(found[0].row, Some(1));
        // Its own file's change does not, even where its line is the same.
        reanchor(&mut found, &diff("a.txt", &["one", "two"]));
        assert!(!crate::model::stands(&found[0]) && found[0].row.is_some());
    }

    #[test]
    fn the_review_summary_counts_a_typed_note_and_never_says_zero() {
        let kinds = |c, q| [(c, "code comment", "code comments"), (q, "question", "questions")];
        assert_eq!(review_summary(&kinds(1, 0), true), "1 code comment · 1 note");
        assert_eq!(review_summary(&kinds(2, 1), false), "2 code comments · 1 question");
        assert_eq!(review_summary(&kinds(0, 0), true), "Your note");
        assert_eq!(review_summary(&kinds(0, 0), false), "Nothing to send yet");
    }

    #[test]
    fn a_laid_out_diff_is_kept_until_its_rows_comments_or_folds_change() {
        let rows = big_diff();
        let files = file_spans(&rows);
        let mut comments = Some(Arc::new((0..40).map(|i| comment(2 + i * 20)).collect::<Vec<_>>()));
        let laid = DiffLayout::new(&rows, comments.clone(), 1, None, &files, |_| false);
        // Every row, every comment, and a gap between two files.
        assert_eq!(laid.items.len(), 6000 + 40 + 299);
        assert_eq!(laid.headers.len(), 300);
        assert_eq!(laid.lines.len(), 300 * 18);
        assert!(laid.fits(&rows, comments.as_ref(), 1));

        // A new comment replaces the shared list, because the layout still holds the old one.
        Arc::make_mut(comments.as_mut().unwrap()).push(comment(3));
        assert!(!laid.fits(&rows, comments.as_ref(), 1), "a new comment is laid out");
        let laid = DiffLayout::new(&rows, comments.clone(), 1, None, &files, |_| false);
        assert_eq!(laid.items.len(), 6000 + 41 + 299);
        // A reply or a close changes a comment in place, which also makes a new list.
        Arc::make_mut(comments.as_mut().unwrap())[0].resolved = true;
        assert!(!laid.fits(&rows, comments.as_ref(), 1), "a changed comment is laid out");
        assert!(!laid.fits(&rows, None, 1), "comments removed");

        let laid = DiffLayout::new(&rows, comments.clone(), 1, None, &files, |_| false);
        assert!(!laid.fits(&rows, comments.as_ref(), 2), "a fold or an open comment field");
        let same_text = Arc::new(rows.to_vec());
        assert!(!laid.fits(&same_text, comments.as_ref(), 1), "a diff read again");

        // A folded file is its header alone, and its comments go with its lines.
        let folded = DiffLayout::new(&rows, comments, 1, None, &files, |f| f.row == 0);
        assert_eq!(folded.items.len(), laid.items.len() - 19 - 2);
        assert_eq!(folded.lines.len(), laid.lines.len() - 18);
    }

    #[test]
    fn the_file_list_filter_keeps_every_matching_file_in_order() {
        let files = file_spans(&big_diff());
        assert_eq!(files_matching(&files, "").len(), 300, "no filter lists every file");
        assert_eq!(files_matching(&files, "  ").len(), 300);
        // file1.rs, file10.rs to file19.rs, file100.rs to file199.rs.
        let ones = files_matching(&files, " SRC/File1");
        assert_eq!(ones.len(), 111);
        assert!(ones.windows(2).all(|w| w[0] < w[1]));
        assert_eq!(files[ones[0]].path, "src/file1.rs");
        assert_eq!(files_matching(&files, "file299.rs"), [299]);
        assert!(files_matching(&files, "nothing").is_empty());
    }

    #[test]
    fn a_chosen_file_is_found_in_the_diff_as_it_is_now() {
        let rows = big_diff();
        let files = file_spans(&rows);
        assert_eq!(header_row(&files, "src/file3.rs"), Some(60));
        // Read again with the first file gone: the same path is 20 rows higher, and the row
        // the list was drawn with now holds another file.
        let again = file_spans(&rows[20..]);
        assert_eq!(header_row(&again, "src/file3.rs"), Some(40));
        assert_eq!(again.iter().find(|f| f.row == 60).map(|f| f.path.as_str()), Some("src/file4.rs"));
        assert_eq!(header_row(&again, "src/file0.rs"), None, "a file no longer in the diff goes nowhere");
    }


}

#[cfg(test)]
mod line_copy_tests {
    use super::*;

    fn row(kind: RowKind, text: &str) -> DiffRow {
        DiffRow { kind, text: text.into(), old: None, new: None, counts: (0, 0), detail: None }
    }

    /// The copied text is the code as the file has it: no file or hunk rows, no diff marks.
    #[test]
    fn copied_lines_are_the_code_lines_only() {
        let rows = [row(RowKind::Hunk, "@@ -1 +1,2 @@"), row(RowKind::Del, "old"), row(RowKind::Add, "new"), row(RowKind::Context, "  kept")];
        assert_eq!(lines_text(&rows, 1, 3).as_deref(), Some("old\nnew\n  kept"));
        assert_eq!(lines_text(&rows, 2, 2).as_deref(), Some("new"));
        // A row that is no code line gives nothing, and a range past the end stops at the end.
        assert_eq!(lines_text(&rows, 0, 0), None);
        assert_eq!(lines_text(&rows, 3, 9).as_deref(), Some("  kept"));
        assert_eq!(lines_text(&rows, 9, 9), None);
    }
}
