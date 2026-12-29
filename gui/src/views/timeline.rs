//! The Tasks page as a Gantt chart. The past is what happened: a task is drawn from the day it
//! was filed to the moment it closed, or to now while it is open. The future is the queue: each
//! task that has not started is drawn in the order it will be taken, after the task it waits
//! on. Tasks an agent holds sit under that agent's loop, fork or session.
//!
//! The chart pans and zooms: a scroll or a drag over it moves through time, and a scroll with
//! Command held zooms about the pointer. Over the titles a scroll moves through the rows.

use std::borrow::Cow;
use std::collections::{HashMap, HashSet, VecDeque};
use std::time::SystemTime;

use gpui::{
    Context, Div, FontWeight, MouseButton, MouseDownEvent, MouseMoveEvent, MouseUpEvent, PinchEvent, ScrollEvent, SharedString, canvas, div,
    linear_color_stop, linear_gradient, point, prelude::*, px,
};

use super::tasks::{ForkPlan, proof, state_color};
use crate::charts;
use crate::model::*;
use crate::theme::{self, alpha};
use crate::ui::*;

type Wait = (f64, f64);
type CommitMark<'a> = (Option<f32>, Option<f32>, bool, &'a Shipped);

const ROW: f32 = 36.;
/// The height of the dates over the chart, and of the strip under them that holds the release labels.
const AXIS: f32 = 30.;
const RELEASE_STRIP: f32 = 24.;
/// How much of the chart lies past now, as a share of the days before it.
const AHEAD: f64 = 0.6;
/// The widest and narrowest the chart zooms: days before now.
const SPAN: (f64, f64) = (0.2, 180.0);
/// The space kept between two release labels in a header row.
const LABEL_GAP: f32 = 6.;

#[derive(Clone, Copy, PartialEq)]
enum Kind {
    /// Closed.
    Done,
    /// Open and started, or stale in progress.
    Open,
    /// Waits for a person.
    Blocked,
    /// Not started: its place in the queue, whether the task it waits on is blocked, and
    /// whether a running loop or fork leads that queue.
    Plan { order: usize, held: bool, led: bool },
}

#[derive(Clone, Copy)]
struct Item<'a> {
    p: &'a Project,
    t: &'a Task,
    /// The day it was filed.
    filed: f64,
    /// Where its bar starts and ends.
    begin: f64,
    end: f64,
    /// When a run that works its queue one task at a time is expected to finish it.
    due: Option<f64>,
    kind: Kind,
}

enum Line<'a> {
    Head(&'a Project, usize, usize),
    /// A loop, fork or session and the tasks it holds.
    Run(&'a Run, usize),
    /// The rest of a project, by what they wait for.
    Group(&'static str, usize),
    Task(Item<'a>),
    /// A state, a fork or a label, when the chart is grouped by one: all its tasks on one row.
    Set(Set<'a>),
}

/// One group of a chart grouped by state, fork or label. Its row draws every task of the group
/// on one lane; opened, the tasks follow as rows of their own.
struct Set<'a> {
    name: String,
    open: bool,
    /// Its tasks the chart draws: started, then queued, then waiting for a person, then done.
    items: Vec<Item<'a>>,
    /// How many of its tasks are done, and how many it has, whatever time the chart shows.
    done: usize,
    total: usize,
}

/// The width of the slot that stands for a group's queued tasks.
const SET_SLOT: f32 = 68.;
const NO_LABEL: &str = "No label";
const NO_FORK: &str = "No fork";

/// The groups a task is in under a grouping, each with its place among the groups: states in
/// the board's order, labels and forks by name, and the tasks with neither last.
fn set_names(by: TaskGroup, t: &Task) -> impl Iterator<Item = (usize, Cow<'_, str>)> {
    let single = match by {
        TaskGroup::Label if !t.more.labels.is_empty() => None,
        TaskGroup::Label => Some((usize::MAX, Cow::Borrowed(NO_LABEL))),
        TaskGroup::Forks => Some(t.fork.as_ref().map_or((usize::MAX, Cow::Borrowed(NO_FORK)), |f| (0, Cow::Owned(format!("Fork {f}"))))),
        _ => Some((t.state.index(), Cow::Borrowed(t.state.label()))),
    };
    let labels = if single.is_none() { t.more.labels.as_slice() } else { &[] };
    single.into_iter().chain(labels.iter().map(|l| (0, Cow::Borrowed(l.as_str()))))
}

/// The rows of a chart grouped by state, fork or label: each group that has a task to draw, and
/// under an open group its tasks, the done ones under their own heading. `pool` holds the tasks
/// the chart draws and `shown` every task the filters leave, which a group's progress counts.
fn sets<'a>(by: TaskGroup, pool: Vec<Item<'a>>, shown: &[(&Project, &Task)], open: &HashSet<String>) -> Vec<Line<'a>> {
    let mut groups: std::collections::BTreeMap<(usize, Cow<'_, str>), Set> = std::collections::BTreeMap::new();
    for it in pool {
        for key in set_names(by, it.t) {
            groups
                .entry(key)
                .or_insert_with_key(|(_, name)| Set { open: open.contains(name.as_ref()), name: name.to_string(), items: Vec::new(), done: 0, total: 0 })
                .items
                .push(it);
        }
    }
    for (_, t) in shown.iter().filter(|(_, t)| !t.more.backlog) {
        for key in set_names(by, t) {
            if let Some(set) = groups.get_mut(&key) {
                set.total += 1;
                set.done += usize::from(t.state == TaskState::Done);
            }
        }
    }
    let rank = |kind: Kind| match kind {
        Kind::Open => 0,
        Kind::Plan { .. } => 1,
        Kind::Blocked => 2,
        Kind::Done => 3,
    };
    let mut lines = Vec::new();
    for (_, mut set) in groups {
        // Each project's tasks came in the chart's order; the done ones of several projects mix by date.
        set.items.sort_by(|a, b| rank(a.kind).cmp(&rank(b.kind)).then_with(|| if a.kind == Kind::Done { newest_done_first(a, b) } else { std::cmp::Ordering::Equal }));
        let rows: Vec<Item> = if set.open { set.items.clone() } else { Vec::new() };
        let (open, done): (Vec<Item>, Vec<Item>) = rows.into_iter().partition(|i| i.kind != Kind::Done);
        lines.push(Line::Set(set));
        // A group of done tasks alone needs no heading to say so.
        let heading = (!open.is_empty() && !done.is_empty()).then(|| Line::Group(TaskState::Done.label(), done.len()));
        lines.extend(open.into_iter().map(Line::Task));
        lines.extend(heading);
        lines.extend(done.into_iter().map(Line::Task));
    }
    lines
}

/// About how wide a release label is: the tag, and "+N" when it stands for N more.
fn label_width(name: &str, more: usize) -> f32 {
    let text = if more > 0 { format!("{name} +{more}") } else { name.to_string() };
    text.chars().count() as f32 * 6.2 + 14.
}

/// The release labels of one header row, each at its line, oldest first, gathered into groups
/// that do not overlap. A group's label is its newest tag's, at that tag's line, so a tag joins
/// the group before it when its own label would start inside that group's label.
fn merge_labels(marks: &[(f32, &str)]) -> Vec<Vec<usize>> {
    let mut groups: Vec<Vec<usize>> = Vec::new();
    for (k, (at, _)) in marks.iter().enumerate() {
        if let Some(last) = groups.last_mut() {
            let (newest, name) = marks[last[last.len() - 1]];
            if *at < newest + label_width(name, last.len() - 1) + LABEL_GAP {
                last.push(k);
                continue;
            }
        }
        groups.push(vec![k]);
    }
    groups
}

/// What a release label says on hover: each of its tags, newest first, with when it was made
/// and what it holds, and its project when the chart shows releases of more than one.
fn release_facts(group: &[(&str, &Tag)], projects: bool) -> Facts {
    let mut facts = Facts::default();
    facts.rows = group
        .iter()
        .rev()
        .map(|(project, t)| {
            let mut line = vec![FactText::Ago(t.at)];
            line.extend(t.holds().into_iter().flat_map(|h| [FactText::Dot, FactText::Quiet(h)]));
            let mut lines = vec![line];
            if projects {
                lines.push(vec![FactText::Quiet(project.to_string())]);
            }
            Fact::Item(t.name.clone(), lines)
        })
        .collect();
    facts
}

/// The rows, as a range of `count`, that a view `seen` pixels tall scrolled `top` down shows,
/// with a few past each edge. `top` is the last frame's: past the end of fewer rows now, the
/// view shows their end.
fn rows_in_view(top: f32, seen: f32, count: usize) -> (usize, usize) {
    let top = top.min((count as f32 * ROW + 24. - seen).max(0.));
    let first = ((top / ROW) as usize).saturating_sub(4).min(count);
    (first, (((top + seen) / ROW).ceil() as usize + 4).clamp(first, count))
}

/// Older tasks only have the date in their id. Keep that estimate out of measured durations.
fn filed_of(t: &Task) -> Option<f64> {
    let first = t.more.state_periods.first();
    if let Some(p) = first.filter(|p| p.filed) {
        return Some(day_frac(p.since));
    }
    let date = day_of(t.date()).map(|d| d as f64 + 0.375);
    match (date, first) {
        (Some(at), Some(p)) => Some(at.min(day_frac(p.since))),
        (None, Some(p)) => Some(day_frac(p.since)),
        _ => date,
    }
}

/// The scale and pan that show `by` times fewer days than `old`, within the chart's limits, with the
/// moment at `at` (a share of the chart's width) where it was.
fn zoomed(old: f64, pan: f64, days: u32, by: f64, at: f64) -> (f64, f64) {
    // Against now, which the chart and the pan both count from, so the clock cancels out.
    let under = -old + pan + at * old * (1.0 + AHEAD);
    let new = (old / by).clamp(SPAN.0, SPAN.1);
    (new / days.max(1) as f64, under - at * new * (1.0 + AHEAD) + new)
}

/// How many times closer one step of a pinch brings the chart. Never zero or less, however far
/// one step reports.
fn pinch_by(delta: f32) -> f64 {
    (1.0 + delta as f64).max(0.1)
}

/// The days before now the chart shows.
pub fn span(shell: &Shell) -> f64 {
    (shell.timeline_days.max(1) as f64 * shell.timeline_scale).clamp(SPAN.0, SPAN.1)
}

/// Moves the chart so `at` is a quarter of the way into its dates, when they do not include it.
pub fn bring_into_view(shell: &mut Shell, at: SystemTime) {
    let (now, span, day) = (day_frac(SystemTime::now()), span(shell), day_frac(at));
    let total = span * (1.0 + AHEAD);
    let start = now - span + shell.timeline_pan;
    if day < start || day > start + total {
        shell.timeline_pan = (day - total * 0.25 - now + span).clamp(-720.0, 720.0);
    }
}

/// When an open task ends: where its bar ends, when a run that works one task at a time is
/// expected to finish it, and whether it is stuck behind a person.
#[derive(Clone, Copy)]
struct Ends {
    bar: f64,
    due: f64,
    held: bool,
}

/// Places the tasks of one queue in the order a loop takes them: one at a time, passing over a
/// task whose blocker has not finished. The order does not move a bar: each starts at `from`,
/// or later where the task waits on another task's bar or on a time. `slot` is the width of a
/// bar and `length` how long a task typically takes, which gives each task's `due`. `ends` holds
/// the open tasks of the project; the placed tasks are added to it.
#[allow(clippy::too_many_arguments)]
fn plan<'a>(
    p: &'a Project,
    queue: Vec<&'a Task>,
    led: bool,
    now: f64,
    from: f64,
    slot: f64,
    length: f64,
    gap: f64,
    ends: &mut HashMap<String, Ends>,
) -> Vec<Item<'a>> {
    let mut placed: Vec<Item> = Vec::new();
    let mut held: Vec<&Task> = Vec::new();
    let mut waiting = queue;
    waiting.sort_by_key(|t| t.queue_order());
    let mut waiting = VecDeque::from(waiting);
    // When the run is free to take its next task.
    let mut cursor = now;
    while !waiting.is_empty() {
        // A high-priority task scheduled for tomorrow must not delay a
        // ready task today. Equal start times keep priority and queue order.
        let mut next: Option<(usize, f64, f64)> = None;
        for (index, t) in waiting.iter().enumerate() {
            if t.more.needs_host.is_some() {
                continue;
            }
            let (mut taken, mut begin) = (cursor, from);
            if let Some(on) = &t.more.waits_on {
                // Completed dependencies are cleared at ingestion. A missing
                // or blocked dependency cannot supply an estimated start.
                let Some(&Ends { bar, due, held: false }) = ends.get(on) else { continue };
                taken = taken.max(due);
                begin = begin.max(bar + gap * 2.5);
            }
            if let Some(at) = t.more.not_before {
                taken = taken.max(day_frac(at));
                begin = begin.max(day_frac(at));
            }
            if next.is_none_or(|(_, best, _)| taken < best) {
                next = Some((index, taken, begin));
                if taken == cursor {
                    break;
                }
            }
        }
        let Some((index, taken, begin)) = next else {
            held = waiting.into();
            break;
        };
        let t = waiting.remove(index).expect("index from the waiting queue");
        cursor = taken + length;
        ends.insert(t.id.clone(), Ends { bar: begin + slot, due: cursor, held: false });
        placed.push(Item {
            p,
            t,
            filed: filed_of(t).unwrap_or(begin),
            begin,
            end: begin + slot,
            due: Some(cursor),
            kind: Kind::Plan { order: placed.len(), held: false, led },
        });
    }
    // What a blocked task holds back comes last: nothing takes it until a person answers,
    // so no date is given for it.
    for t in held {
        ends.insert(t.id.clone(), Ends { bar: from + slot, due: cursor, held: true });
        placed.push(Item {
            p,
            t,
            filed: filed_of(t).unwrap_or(from),
            begin: from,
            end: from + slot,
            due: None,
            kind: Kind::Plan { order: placed.len(), held: true, led },
        });
    }
    placed
}

/// The stretches the task waited for a person, as (start, end) days: the periods coop recorded
/// that ended, oldest first, and the wait still under way, which runs to now. A blocked task with
/// no open period was blocked before coop recorded them, so its wait runs from when coop put it
/// there, else from its last change.
fn waits(t: &Task, now: f64) -> (Vec<Wait>, Option<Wait>) {
    let ended = t.more.blocked_periods.iter().filter_map(|b| Some((day_frac(b.since), day_frac(b.until?)))).collect();
    (ended, waiting_since(t).map(|at| (at, now)))
}

fn waiting_since(t: &Task) -> Option<f64> {
    match t.more.blocked_periods.iter().find(|b| b.until.is_none()) {
        Some(b) => Some(b.since),
        None if t.state == TaskState::Blocked => t.more.standing.as_ref().and_then(|s| s.since).or(t.more.changed),
        None => None,
    }
    .map(day_frac)
}

fn open_item<'a>(p: &'a Project, t: &'a Task, now: f64) -> Item<'a> {
    let filed = filed_of(t).unwrap_or(now).min(now);
    Item { p, t, filed, begin: filed, end: now, due: None, kind: if t.state == TaskState::Blocked { Kind::Blocked } else { Kind::Open } }
}

/// A queued task's row picked up to move it in the queue or give it to a fork.
#[derive(Clone)]
pub struct DragRow {
    project: String,
    id: String,
    title: String,
    /// Its place among the rows, to tell a move up from a move down.
    row: usize,
}

/// What follows the pointer while a row is dragged: the task's title.
struct DragRowView(String);

impl Render for DragRowView {
    fn render(&mut self, _: &mut gpui::Window, _: &mut Context<Self>) -> impl IntoElement {
        div()
            .max_w(px(300.))
            .h(px(26.))
            .px(px(theme::SPACE_12))
            .flex()
            .items_center()
            .rounded(px(theme::RADIUS_6))
            .bg(theme::raised())
            .border_1()
            .border_color(alpha(theme::cyan(), 0.6))
            .shadow(theme::shadow_float())
            .font_family(theme::SANS)
            .type_base()
            .text_color(theme::text())
            .child(div().clipped(self.0.clone()))
    }
}

/// The timeline's rows as a list of the arrows. It is named as a board column, so the board's
/// steps, Return and Space work on it as on one column of cards.
pub(crate) const TIMELINE_LIST: &str = "column-timeline";

/// The part Left (`by` -1) or Right steps to among `count`, from `at`: None is the whole bar,
/// which is also where a step past either end goes.
fn part_step(at: Option<usize>, count: usize, by: isize) -> Option<usize> {
    let next = match at {
        None if by > 0 => 0,
        None => count as isize - 1,
        Some(n) => n as isize + by,
    };
    (next >= 0 && (next as usize) < count).then_some(next as usize)
}
/// The menu Control-Return opens on a timeline row.
pub(crate) const ROW_MENU: &str = "timeline-row";

/// The queued row Option with Up (`by` -1) or Down (1) moves the row at `at` next to, among the
/// `len` queued rows of its project. None at either end.
pub(crate) fn queue_neighbour(at: usize, by: isize, len: usize) -> Option<usize> {
    at.checked_add_signed(by).filter(|to| *to < len)
}

/// The menu of a timeline row: open the task, and for a queued one the forks that can take it
/// and a new fork, as dropping it on a fork does.
fn row_menu(p: &Project, t: &Task, row: usize, queued: bool, cx: &mut Context<Shell>) -> gpui::Stateful<Div> {
    use crate::pieces::MenuGap;
    let key = (p.name.clone(), t.id.clone());
    let drag = DragRow { project: p.name.clone(), id: t.id.clone(), title: t.title.clone(), row };
    let mut card = crate::pieces::menu_card("menu-timeline-row", theme::MENU_LIST, cx).left(px(theme::SPACE_20)).top(gpui::relative(1.)).below_gap(4.);
    let (project, id) = key.clone();
    card = card.child(crate::controls::menu_row("timeline-menu-open", None, "Open the task".to_string(), None, false).on_click(cx.listener(move |this, _, _, cx| {
        this.run_menu = None;
        this.open_task(&project, &id, cx);
    })));
    if queued {
        card = card.child(crate::pieces::menu_head("Run in"));
        for (k, f) in p.forks.iter().enumerate() {
            let (drag, dir, name, generation) = (drag.clone(), p.path.clone(), f.name.clone(), f.task_generation.clone());
            let note = generation.is_empty().then(|| if f.running { "Its loop is running" } else { "Unavailable" }.to_string());
            card = card.child(crate::controls::menu_row(("timeline-menu-fork", k), None, f.name.clone(), note, false).on_click(cx.listener(move |this, _, _, cx| {
                this.run_menu = None;
                this.drop_on_fork(&drag, &dir, &name, &generation, cx);
            })));
        }
        let (project, id) = key;
        let new = crate::controls::menu_row("timeline-menu-new-fork", None, "A new fork".to_string(), None, false).on_click(cx.listener(move |this, _, _, cx| {
            this.run_menu = None;
            this.run_task(&project, &id, true, cx);
        }));
        card = card.child(crate::controls::probe(new, || "timeline menu new fork"));
    }
    card
}

/// For the self-test: drops one queued task on another that sits above it.
pub fn drop_for_test(shell: &mut Shell, project: &str, dragged: &str, target: &str, cx: &mut Context<Shell>) {
    let drag = DragRow { project: project.to_string(), id: dragged.to_string(), title: dragged.to_string(), row: 9 };
    shell.drop_on_row(&drag, target, 3, cx);
}

/// A day and time of the chart as a person reads it: the time alone for today.
fn clock(day: f64, now: f64) -> String {
    let (whole, mins) = (day.floor() as i64, ((day - day.floor()) * 1440.0).round() as i64);
    let time = format!("{:02}:{:02}", (mins / 60).min(23), mins % 60);
    if whole == now.floor() as i64 { time } else { format!("{} {time}", fmt_daynum(whole).0) }
}

/// The button that returns the timeline to now. Its arrow points to the side now is on.
impl Shell {
    /// A queued task dropped on another queued task of its project goes just before it, when
    /// dropped on a row above, or just after it, with coop tasks edit --before/--after.
    fn drop_on_row(&mut self, dragged: &DragRow, target: &str, row: usize, cx: &mut Context<Self>) {
        if dragged.id == target {
            return;
        }
        // Dropped on a row above, it goes just before that task; on a row below, just after it.
        let after = row > dragged.row;
        let other = {
            let world = self.shared().world.lock().unwrap_or_else(|e| e.into_inner());
            world.project(&dragged.project).and_then(|p| p.find_task(target)).map(|t| (t.title.clone(), t.state == TaskState::Todo))
        };
        let Some((other, queued)) = other else { return };
        if !queued {
            return self.warn(format!("“{other}” is not queued, so a task cannot be placed next to it."), cx);
        }
        let done = format!("“{}” is {} “{other}” in the queue", dragged.title, if after { "after" } else { "before" });
        if self.mode == Mode::Demo {
            let (project, id, target) = (dragged.project.clone(), dragged.id.clone(), target.to_string());
            self.demo.update(|w| {
                if let Some(p) = w.projects.iter_mut().find(|p| p.name == project) {
                    crate::demo::place_next_to(p, &id, &target, after);
                }
            });
            return self.say(format!("Simulated: {done}"), cx);
        }
        let Some(dir) = self.project_path(&dragged.project) else { return };
        let mut argv = task_command("edit", &dragged.id);
        argv.extend([if after { "--after" } else { "--before" }.to_string(), target.to_string()]);
        self.run_quiet(dir, argv, done, cx);
    }

    /// Opens a folded group's row of the grouped chart, or folds an open one.
    pub(crate) fn timeline_fold(&mut self, name: &str) {
        if !self.timeline_open.remove(name) {
            self.timeline_open.insert(name.to_string());
        }
    }

    /// Option with Up or Down on a queued timeline row: the task goes just before the queued
    /// task above it, or just after the one below, as a drop on that row does. False when the
    /// arrows are on no queued timeline row.
    pub(crate) fn timeline_move_step(&mut self, by: isize, cx: &mut Context<Self>) -> bool {
        let Some(ListStep::Task(project, id)) = self.board_cursor.clone() else { return false };
        let queue: Vec<(String, String, String, usize)> = self.timeline_queue.borrow().iter().filter(|q| q.0 == project).cloned().collect();
        let Some(at) = queue.iter().position(|q| q.1 == id) else { return false };
        if let Some(to) = queue_neighbour(at, by, queue.len()) {
            let cursor = self.board_cursor.clone();
            let drag = DragRow { project, id, title: queue[at].2.clone(), row: queue[at].3 };
            self.drop_on_row(&drag, &queue[to].1, queue[to].3, cx);
            // The ring stays on the task that moved.
            self.board_cursor = cursor;
        }
        true
    }

    /// Left or Right on a timeline row: the part of its bar before or after, and back to the whole
    /// bar past either end.
    pub(crate) fn timeline_part_step(&mut self, by: isize, cx: &mut Context<Self>) {
        let on_row = self.steps.borrow().iter().any(|(step, list, _)| list == TIMELINE_LIST && Some(step) == self.board_cursor.as_ref());
        if !on_row {
            return cx.propagate();
        }
        self.timeline_part.set(part_step(self.timeline_part.get(), self.timeline_parts.get(), by));
        self.rest();
        cx.notify();
    }

    /// Control-Return on a timeline row opens its menu. False when the arrows are on no row.
    pub(crate) fn timeline_row_menu(&mut self, cx: &mut Context<Self>) -> bool {
        // A group's row has no menu: only a task's row draws one.
        let on_task = matches!(self.board_cursor, Some(ListStep::Task(..)));
        let on_row = on_task && self.steps.borrow().iter().any(|(step, list, _)| list == TIMELINE_LIST && Some(step) == self.board_cursor.as_ref());
        if on_row {
            self.run_menu = Some(ROW_MENU);
            cx.notify();
        }
        on_row
    }

    /// Timeline starts the loop immediately. Bind the drop to the same checkout as the Forks board.
    fn drop_on_fork(&mut self, dragged: &DragRow, dir: &str, fork: &str, generation: &str, cx: &mut Context<Self>) {
        if generation.is_empty() {
            return self.warn(format!("Fork {fork} can’t take more tasks right now. Choose another fork."), cx);
        }
        let plan = ForkPlan { dir: dir.into(), name: fork.into(), generation: generation.into(), ids: vec![dragged.id.clone()] };
        let flags = {
            let world = self.shared().world.lock().unwrap_or_else(|e| e.into_inner());
            let Some(p) = world.project(&dragged.project) else { return };
            plan.flags(p)
        };
        let flags = match flags {
            Ok(flags) => flags,
            Err(why) => return self.warn(why, cx),
        };
        if self.mode == Mode::Demo {
            return self.say(format!("Simulated: fork {fork} took “{}”", dragged.title), cx);
        }
        let argv: Vec<String> = ["coop", "fork", fork, "-d"].into_iter().map(String::from).chain(flags).collect();
        let (at, name, label) = (plan.dir, plan.name, format!("Fork loop · {} · {}", dragged.title, dragged.project));
        self.run_then(dir.into(), argv, format!("Started the loop in {fork}"), move |this, cx| this.console(&label, &at, &["coop".into(), "fork".into(), "logs".into(), name, "--follow".into()], true, cx), cx);
    }

    /// A sideways scroll moves through time and an up-down one moves through the rows, wherever
    /// the pointer is. With Command held, a scroll over the chart zooms about the pointer.
    fn timeline_wheel(&mut self, ev: &ScrollEvent, cx: &mut Context<Self>) {
        let area = self.timeline_box.get();
        let width = f32::from(area.size.width);
        if width < 40. {
            return;
        }
        let delta = ev.delta.pixel_delta(px(18.));
        let (dx, dy) = (f32::from(delta.x), f32::from(delta.y));
        let zoom = (ev.modifiers.platform || ev.modifiers.control) && ev.position.x >= area.origin.x;
        if !zoom && dx.abs() <= dy.abs() {
            return; // up-down: the rows scroll
        }
        let old = span(self);
        if zoom {
            self.zoom_about(((dy as f64) * 0.004).exp(), (f32::from(ev.position.x - area.origin.x) / width) as f64);
        } else {
            self.timeline_pan = (self.timeline_pan - dx as f64 / width as f64 * old * (1.0 + AHEAD)).clamp(-720.0, 720.0);
        }
        cx.stop_propagation();
        cx.notify();
    }

    /// A trackpad pinch over the chart zooms about the pointer, as Command and the scroll wheel do.
    fn timeline_pinch(&mut self, ev: &PinchEvent, cx: &mut Context<Self>) {
        let area = self.timeline_box.get();
        let width = f32::from(area.size.width);
        if width < 40. || ev.position.x < area.origin.x {
            return;
        }
        // The event's delta is how much larger the picture grows in this step: 0.1 is 10% closer.
        self.zoom_about(pinch_by(ev.delta), (f32::from(ev.position.x - area.origin.x) / width) as f64);
        cx.stop_propagation();
        cx.notify();
    }

    /// Shows `by` times fewer days, keeping the moment at `at` (a share of the chart's width) in place.
    fn zoom_about(&mut self, by: f64, at: f64) {
        let (scale, pan) = zoomed(span(self), self.timeline_pan, self.timeline_days, by, at);
        (self.timeline_scale, self.timeline_pan) = (scale, pan);
    }

    /// The zoom buttons beside the range chips: about the middle of the chart.
    pub fn timeline_zoom(&mut self, by: f64, cx: &mut Context<Self>) {
        self.zoom_about(by, 0.5);
        cx.notify();
    }

    fn timeline_press(&mut self, ev: &MouseDownEvent) {
        self.timeline_moved = false;
        if ev.position.x >= self.timeline_box.get().origin.x {
            self.timeline_drag = Some((ev.position, self.timeline_pan, ev.position));
        }
    }

    /// A drag moves the chart with the pointer: through time sideways, through the rows up and down.
    fn timeline_move(&mut self, ev: &MouseMoveEvent, cx: &mut Context<Self>) {
        let Some((from, pan, last)) = self.timeline_drag else { return };
        if ev.pressed_button != Some(MouseButton::Left) {
            self.timeline_drag = None;
            return;
        }
        let (dx, dy) = (f32::from(ev.position.x - from.x), f32::from(ev.position.y - from.y));
        if !self.timeline_moved && dx.abs().max(dy.abs()) < 4. {
            return;
        }
        self.timeline_moved = true;
        let width = f32::from(self.timeline_box.get().size.width).max(40.);
        self.timeline_pan = (pan - dx as f64 / width as f64 * span(self) * (1.0 + AHEAD)).clamp(-720.0, 720.0);
        // The rows move by the pointer's step since the last move, so a row the open task's
        // anchor shifted between two moves stays shifted.
        let handle = self.scroll("timeline").handle;
        let lowest = -handle.max_offset().y;
        let off = handle.offset();
        handle.set_offset(point(off.x, (off.y + (ev.position.y - last.y)).clamp(lowest.min(px(0.)), px(0.))));
        self.timeline_drag = Some((from, pan, ev.position));
        cx.notify();
    }
}

/// How long a queued task is expected to take: the typical time a finished one took an agent,
/// where that is recorded.
fn typical_length(shell: &Shell, projects: &[&Project]) -> f64 {
    let mut typical: Vec<f64> = projects.iter().filter_map(|p| shell.histories.get(&p.name).and_then(|h| h.typical_days())).collect();
    typical.sort_by(f64::total_cmp);
    typical.get(typical.len() / 2).copied().unwrap_or(3.0 / 24.0)
}

/// The open work of one project as its runs take it: each run with the tasks it holds and the
/// queue it takes, then the started and queued tasks no run takes. `all` is every task of the
/// project the chart may draw.
#[allow(clippy::too_many_arguments)]
fn lanes<'a>(
    p: &'a Project,
    all: &[&'a Task],
    runs: &'a [Run],
    now: f64,
    from: f64,
    slot: f64,
    length: f64,
    gap: f64,
) -> (Vec<(&'a Run, Vec<Item<'a>>)>, Vec<Item<'a>>) {
    // When each open task ends, and whether it is stuck behind a person.
    let mut ends: HashMap<String, Ends> = p
        .tasks
        .iter()
        .filter(|t| matches!(t.state, TaskState::Blocked | TaskState::InProgress))
        .map(|t| (t.id.clone(), Ends { bar: now, due: now, held: t.state == TaskState::Blocked || t.more.needs_host.is_some() }))
        .collect();
    let mut lanes = Vec::new();
    let mut taken = HashSet::new();
    // The project's own loop takes the queue; a fork takes the tasks it was given.
    let mut queue_taken = false;
    for r in runs.iter().filter(|r| r.project == p.name) {
        let fork = r.name.strip_prefix("fork ");
        let mine = |t: &Task| t.run(&p.name, runs).is_some_and(|held| held.id == r.id) || (fork.is_some() && t.fork.as_deref() == fork);
        let mut items: Vec<Item> = all
            .iter()
            .copied()
            .filter(|t| matches!(t.state, TaskState::InProgress | TaskState::Blocked) && mine(t))
            .map(|t| open_item(p, t, now))
            .collect();
        let queue: Vec<&Task> = match r.kind {
            RunKind::Loop if !queue_taken => {
                queue_taken = true;
                all.iter().copied().filter(|t| t.state == TaskState::Todo && t.fork.is_none()).collect()
            }
            RunKind::Fork => all.iter().copied().filter(|t| t.state == TaskState::Todo && mine(t)).collect(),
            _ => Vec::new(),
        };
        items.extend(plan(p, queue, true, now, from, slot, length, gap, &mut ends));
        taken.extend(items.iter().map(|i| i.t.id.clone()));
        lanes.push((r, items));
    }
    let rest: Vec<&Task> = all.iter().copied().filter(|t| !taken.contains(&t.id)).collect();
    let mut queued: Vec<Item> = rest.iter().copied().filter(|t| t.state == TaskState::InProgress).map(|t| open_item(p, t, now)).collect();
    queued.extend(plan(p, rest.iter().copied().filter(|t| t.state == TaskState::Todo).collect(), false, now, from, slot, length, gap, &mut ends));
    (lanes, queued)
}

/// The started and queued tasks no run takes, each under the name the board gives its column, so
/// a task in progress that nothing works is never listed as Todo.
fn by_state(queued: Vec<Item<'_>>) -> [(&'static str, Vec<Item<'_>>, usize); 2] {
    let (started, todo) = queued.into_iter().partition(|i| i.t.state == TaskState::InProgress);
    [(TaskState::InProgress.label(), started, 0), (TaskState::Todo.label(), todo, 0)]
}

/// When the last task a running loop, fork or agent has taken or will take is due. The tasks no
/// run works keep their planned slots on the chart, but nothing empties a queue nobody works:
/// with nothing running there is no time.
fn worked_end<'a>(lanes: impl IntoIterator<Item = &'a Item<'a>>) -> Option<f64> {
    lanes.into_iter().filter(|i| !i.t.more.backlog).filter_map(|i| i.due).fold(None, |best: Option<f64>, end| Some(best.map_or(end, |b| b.max(end))))
}

pub fn render(shell: &Shell, w: &World, projects: &[&Project], shown: &[(&Project, &Task)], tall: f32, cx: &mut Context<Shell>) -> Div {
    shell.timeline_queue.borrow_mut().clear();
    let now = day_frac(SystemTime::now());
    let span = span(shell);
    // With a panel open the chart is half as wide: shorter titles.
    let narrow = shell.task.is_some() || shell.creating || !shell.picked.is_empty();
    let titles = if narrow { 210. } else { 300. };
    let area = shell.timeline_box.get();
    let width = if area.size.width > px(40.) { f32::from(area.size.width) } else { 900. };
    let total = span * (1.0 + AHEAD);
    let start = now - span + shell.timeline_pan;
    let end = start + total;
    let x = move |d: f64| ((d - start) / total) as f32 * width;
    // A queued task has no length yet. It gets a slot wide enough to read at any zoom.
    let length = typical_length(shell, projects);
    let slot = length.max(46.0 * total / width as f64);
    let gap = 8.0 * total / width as f64;

    // The tasks the filters leave, by project, in one pass.
    let mut visible_in: HashMap<&str, std::collections::HashSet<&str>> = HashMap::new();
    for (q, t) in shown.iter().filter(|(_, t)| !t.more.backlog) {
        visible_in.entry(q.name.as_str()).or_default().insert(t.id.as_str());
    }
    // Use the same commits for the completion date of older tasks and the marks on their rows.
    let mut by_task: HashMap<(&str, &str), Vec<&Shipped>> = HashMap::new();
    for c in w.shipped.iter().chain(&w.unlanded) {
        by_task.entry((c.project.as_str(), c.task.as_str())).or_default().push(c);
    }
    let mut lines: Vec<Line> = Vec::new();
    // Grouped by state, fork or label, the tasks of every project go to their groups.
    let grouped = shell.timeline_by != TaskGroup::Project;
    let mut pool: Vec<Item> = Vec::new();
    let mut queue_end: Option<f64> = None;
    let mut visible_projects: Vec<&Project> = Vec::new();
    for p in projects {
        let Some(visible) = visible_in.get(p.name.as_str()) else { continue };
        // A filter hides rows, never the work ahead of them.
        let open: Vec<_> = p.tasks.iter().filter(|t| t.state != TaskState::Done).collect();
        let shown = |item: &Item| visible.contains(item.t.id.as_str());
        let (lanes, queued) = lanes(p, &open, &w.runs, now, now + gap * 2.0, slot, length, gap);
        let mut body: Vec<Line> = Vec::new();
        let taken: HashSet<&str> = lanes.iter().flat_map(|(_, items)| items.iter().map(|i| i.t.id.as_str())).collect();
        for (r, mut items) in lanes {
            items.retain(shown);
            queue_end = worked_end(&items).into_iter().chain(queue_end).reduce(f64::max);
            if items.is_empty() {
                continue;
            }
            if grouped {
                pool.extend(items);
                continue;
            }
            body.push(Line::Run(r, items.len()));
            body.extend(items.into_iter().map(Line::Task));
        }
        let mut blocked: Vec<Item> = open
            .iter()
            .copied()
            .filter(|t| t.state == TaskState::Blocked && !taken.contains(t.id.as_str()))
            .map(|t| open_item(p, t, now))
            .collect();
        // Keep the selected task in date order even when its bar is outside the window.
        let mut done: Vec<Item> = p
            .tasks
            .iter()
            .filter(|t| t.state == TaskState::Done && visible.contains(t.id.as_str()) && !taken.contains(t.id.as_str()))
            .filter_map(|t| {
                let commits = by_task.get(&(p.name.as_str(), t.id.as_str())).map_or(&[][..], Vec::as_slice);
                let closed = closed_at(t, commits).map(day_frac)?;
                let selected = shell.task.as_ref().is_some_and(|(pr, id)| *pr == p.name && *id == t.id);
                if closed < start && !selected {
                    return None;
                }
                // The id gives only the day a task was filed. Its estimated time cannot follow completion.
                let filed = filed_of(t)?.min(closed);
                (selected || filed <= end).then_some(Item { p, t, filed, begin: filed, end: closed, due: None, kind: Kind::Done })
            })
            .collect();
        // Grouped rows sort once, after pooling the projects.
        if !grouped {
            done.sort_by(newest_done_first);
        }
        // What waits for the person, the longest wait first.
        let since = |t: &Task| waiting_since(t).unwrap_or(now);
        blocked.sort_by(|a, b| since(a.t).total_cmp(&since(b.t)));
        let [started, queued] = by_state(queued);
        for (name, mut items, more) in [started, queued, (TaskState::Blocked.label(), blocked, 0), (TaskState::Done.label(), done, 0)] {
            if name != TaskState::Done.label() {
                items.retain(shown);
            }
            if grouped {
                pool.extend(items);
                continue;
            }
            if !items.is_empty() {
                // A group counts its rows, a task that waits for its time included.
                body.push(Line::Group(name, items.len() + more));
                body.extend(items.into_iter().map(Line::Task));
            }
        }
        if grouped {
            if pool.last().is_some_and(|i| std::ptr::eq(i.p, *p)) {
                visible_projects.push(p);
            }
            continue;
        }
        if body.is_empty() {
            continue;
        }
        let visible_open = open.iter().copied().filter(|t| visible.contains(t.id.as_str()));
        let live = visible_open.clone().filter(|t| t.run(&p.name, &w.runs).is_some() || t.worker.is_some()).count();
        let open = visible_open.filter(|t| t.more.not_before.is_none()).count();
        visible_projects.push(p);
        lines.push(Line::Head(p, open, live));
        lines.extend(body);
    }
    if grouped {
        lines = sets(shell.timeline_by, pool, shown, &shell.timeline_open);
    }
    if lines.is_empty() {
        return page_state(empty_state(Glyph::Tasks, "Nothing in this time range", "No task ran or is planned in the time shown."));
    }

    // The numbers for what the chart shows, from its left edge to now.
    let shipped: Vec<&Shipped> = w.shipped.iter().filter(|c| !c.task.is_empty() && projects.iter().any(|p| p.name == c.project) && day_frac(c.at) >= start && day_frac(c.at) <= now).collect();
    let mut finished: Vec<(&str, &str)> = shipped.iter().map(|c| (c.project.as_str(), c.task.as_str())).collect();
    finished.sort();
    finished.dedup();
    let (mut took, mut sent_back, mut spent, mut recorded): (Vec<f64>, usize, f32, usize) = (Vec::new(), 0, 0.0, 0);
    for (project, task) in &finished {
        let Some(segs) = shell.histories.get(*project).and_then(|h| h.by_task.get(*task)).filter(|s| !s.is_empty()) else { continue };
        recorded += 1;
        took.push(segs.last().map_or(0.0, |s| s.end) - segs[0].begin);
        sent_back += usize::from(segs.iter().any(|s| s.sent_back));
        spent += segs.iter().map(|s| s.cost).sum::<f32>();
    }
    took.sort_by(f64::total_cmp);
    // Each figure: its value, its words, and what its tooltip says.
    let mut shown: Vec<(String, &'static str, &'static str, gpui::Hsla)> = Vec::new();
    if let Some(days) = took.get(took.len() / 2).copied() {
        shown.push((fmt_dur((days * 86_400.0) as u64), "start to done", "The typical time from an agent’s first step on a task to its last, for the tasks finished in view.", theme::text()));
    }
    if recorded > 0 {
        shown.push((format!("{sent_back} of {recorded}"), "sent back by review", "Finished tasks in view whose final review sent the work back at least once.", theme::text()));
    }
    if recorded > 0 && spent > 0.0 {
        shown.push((format!("${:.2}", spent / recorded as f32), "a task", "What the agents’ steps cost per finished task in view.", theme::text()));
    }
    if let Some(end) = queue_end {
        shown.push((clock(end, now), "queue empties", "When the last queued task is expected to end, from how long finished tasks took. Tasks that wait for you are not counted.", theme::text()));
    }
    let face = |value: &str, label: &'static str, tint: gpui::Hsla| {
        let label = div().type_sm().line_height(px(theme::line_beside(theme::SANS, theme::TEXT_SM, (theme::SANS, theme::TEXT_MD, theme::LINE_MD)))).text_color(theme::muted()).child(label); // shares the figure's baseline
        div().flex().flex_none().items_start().gap(px(theme::SPACE_6)).child(num(value.to_string()).type_md().font_weight(FontWeight::MEDIUM).text_color(tint)).child(label)
    };
    // The figures wrap onto a second line in a narrow window, never cut in a word.
    let figures = div()
        .relative()
        .flex_none()
        .when(!shown.is_empty(), |d| d.min_h(px(34.)).py(px(theme::SPACE_6)))
        .px(px(theme::SPACE_4))
        .flex()
        .items_center()
        .gap_x(px(theme::SPACE_24))
        .child(
            div()
                .flex_1()
                .min_w_0()
                .flex()
                .flex_wrap()
                .items_center()
                .gap_x(px(theme::SPACE_24))
                .gap_y(px(theme::SPACE_4))
                .children(shown.iter().map(|(value, label, says, tint)| face(value, label, *tint).id(*label).tipped(*says))),
        );

    // Where each task's bar sits, to draw an arrow from a task to the one that waits on it.
    // A task of a folded group has no row: it is at its group's row, a queued one at the slot
    // that stands for all the group's queued tasks. A row of its own, in an open group, wins.
    let mut bars: HashMap<(&str, &str), (usize, f32, f32, Kind)> = HashMap::new();
    // Every drawn task with the row it is on, to join each to what it waits on.
    let mut spots: Vec<(usize, &Item, f32)> = Vec::new();
    // The rows that repeat a task drawn above, as a task with two labels is under both.
    let mut repeats: Vec<bool> = vec![false; lines.len()];
    // The tasks each folded group's row stands for. A task with two labels is on two rows, and
    // one that waits on it from either row is on its row.
    let mut folded: HashSet<(usize, &str, &str)> = HashSet::new();
    for (i, line) in lines.iter().enumerate() {
        let Line::Set(set) = line else { continue };
        let queued = || set.items.iter().filter(|it| matches!(it.kind, Kind::Plan { .. }));
        let slot = queued().map(|it| x(it.begin)).reduce(f32::min).zip(queued().map(|it| x(it.end)).reduce(f32::max));
        let slot = slot.map(|(from, to)| (from, to.max(from + SET_SLOT)));
        for it in set.items.iter().filter(|_| !set.open) {
            let (left, right) = slot.filter(|_| matches!(it.kind, Kind::Plan { .. })).unwrap_or((x(it.begin), x(it.end)));
            bars.entry((it.p.name.as_str(), it.t.id.as_str())).or_insert((i, left, right, it.kind));
            folded.insert((i, it.p.name.as_str(), it.t.id.as_str()));
            spots.push((i, it, left));
        }
    }
    let mut rowed: HashSet<(&str, &str)> = HashSet::new();
    for (i, line) in lines.iter().enumerate() {
        if let Line::Task(it) = line {
            let key = (it.p.name.as_str(), it.t.id.as_str());
            repeats[i] = !rowed.insert(key);
            if !repeats[i] {
                bars.insert(key, (i, x(it.begin), x(it.end), it.kind));
            }
            spots.push((i, it, x(it.begin)));
        }
    }
    *shell.timeline_starts.borrow_mut() = bars
        .iter()
        .filter(|(_, b)| matches!(b.3, Kind::Plan { .. }))
        .map(|((project, id), b)| ((project.to_string(), id.to_string()), b.1))
        .collect();
    let selected = shell.task.clone();
    // Moving through time adds and drops rows above the open task. Its row stays where it
    // was on screen: the rows scroll by as much as they moved.
    let at = selected.as_ref().and_then(|(pr, id)| bars.get(&(pr.as_str(), id.as_str())).map(|b| b.0));
    let key = selected.as_ref().map(|(pr, id)| format!("{pr}\t{id}"));
    // The rows' height as last laid out, or the window's before the first layout.
    let handle = shell.scroll("timeline").handle;
    let laid = Some(f32::from(handle.bounds().size.height)).filter(|h| *h > 0.).unwrap_or(tall);
    if let (Some(key), Some(now_at)) = (&key, at)
        && let Some((_, was_at)) = shell.timeline_anchor.take().filter(|(k, _)| k == key)
        && was_at != now_at
    {
        let off = handle.offset();
        let lowest = px(-(lines.len() as f32 * ROW + 24. - laid).max(0.));
        handle.set_offset(point(off.x, (off.y - px((now_at as f32 - was_at as f32) * ROW)).clamp(lowest, px(0.))));
    }
    shell.timeline_anchor.replace(key.zip(at));
    let mut joins: Vec<charts::Join> = Vec::new();
    let mut joined: HashSet<(usize, usize, i32, i32)> = HashSet::new();
    for &(row, it, left) in &spots {
        let Some(on) = it.t.more.waits_on.as_deref() else { continue };
        let Some(other) = bars.get(&(it.p.name.as_str(), on)) else { continue };
        let me = (row, left);
        // A blocker that closed holds nothing back any more, and neither does one on the same
        // row: a folded group's tasks that wait on each other.
        if other.3 == Kind::Done || it.kind == Kind::Done || other.0 == row || folded.contains(&(row, it.p.name.as_str(), on)) {
            continue;
        }
        // Several tasks of a folded group that wait on one task share one arrow.
        if !joined.insert((other.0, row, other.2 as i32, left as i32)) {
            continue;
        }
        let picked = selected.as_ref().is_some_and(|(project, id)| *project == it.p.name && (*id == it.t.id || id == on));
        let color = match (other.3, it.kind) {
            (Kind::Blocked, _) => alpha(theme::attention(), if picked { 1.0 } else { 0.75 }),
            // Held back by another task: it waits, but not for the person.
            (_, Kind::Plan { held: true, .. }) => alpha(theme::muted(), if picked { 1.0 } else { 0.7 }),
            _ => alpha(theme::cyan(), if picked { 1.0 } else { 0.7 }),
        };
        joins.push(charts::Join {
            from: (other.2.clamp(-20., width + 20.), other.0 as f32 * ROW + ROW / 2.),
            to: (me.1.clamp(-20., width + 20.), me.0 as f32 * ROW + ROW / 2.),
            color,
            width: if picked { 2.0 } else { 1.5 },
        });
    }

    // The axis: hours when a day is wide enough to hold them, else days.
    let day_px = width / total as f32;
    let step = if day_px >= 520. {
        1.0 / 24.0
    } else if day_px >= 220. {
        0.125
    } else if day_px >= 96. {
        0.25
    } else {
        1.0
    };
    let every = (64.0 / day_px).ceil().max(1.0) as i64;
    // (when, label, the day is a weekend, the tick starts a day)
    let mut ticks: Vec<(f64, String, bool, bool)> = Vec::new();
    let mut tick = (start / step).ceil() * step;
    while tick < end {
        let day = (tick + 1e-6).floor() as i64;
        let hour = ((tick - day as f64) * 24.0).round() as i64;
        let (name, weekday) = fmt_daynum(day);
        let label = if hour == 0 {
            if day.rem_euclid(every) == 0 { name } else { String::new() }
        } else if day_px * step as f32 >= 46. {
            format!("{hour:02}:00")
        } else {
            String::new()
        };
        ticks.push((tick, label, hour == 0 && weekday >= 5, hour == 0));
        tick += step;
    }

    // The releases in view, of every project, each once: projects that share a history share
    // their tags. Labels that would overlap become one, at the newest tag's line.
    let release = alpha(theme::body(), 0.32);
    let mut tags: Vec<(f32, (&str, &Tag))> = Vec::new();
    // A worktree has its repository's tags and none of its tasks: the repository's come first,
    // so a label picks the release where its tasks are.
    let repos = visible_projects.iter().filter(|p| p.worktree_of.is_empty());
    let worktrees = visible_projects.iter().filter(|p| !p.worktree_of.is_empty());
    for p in repos.chain(worktrees) {
        for t in &p.releases {
            let at = x(day_frac(t.at));
            if (0.0..=width).contains(&at) && !tags.iter().any(|(_, (_, o))| o.name == t.name && o.at == t.at) {
                tags.push((at, (p.name.as_str(), t)));
            }
        }
    }
    tags.sort_by(|a, b| a.0.total_cmp(&b.0));
    let projects = tags.iter().map(|(_, (p, _))| *p).collect::<HashSet<_>>().len();
    let marks: Vec<(f32, &str)> = tags.iter().map(|(at, (_, t))| (*at, t.name.as_str())).collect();
    let releases: Vec<(f32, Vec<(&str, &Tag)>)> =
        merge_labels(&marks).into_iter().map(|g| (tags[g[g.len() - 1]].0, g.iter().map(|&k| tags[k].1).collect())).collect();
    *shell.timeline_releases.borrow_mut() = releases.iter().map(|(at, group)| (*at, group[group.len() - 1].1.name.clone(), group.len() - 1)).collect();
    // The dates, and under them the release labels when one is in view.
    let axis_h = if releases.is_empty() { AXIS } else { AXIS + RELEASE_STRIP };
    // The labels are one Tab stop: Left and Right move between them, Return picks one.
    let labels = crate::controls::strip(crate::controls::Strip::Chips, || releases.iter().enumerate().map(|(k, (at, group))| {
        let (project, newest) = group[group.len() - 1];
        let pick = ReleasePick::Tag(project.to_string(), newest.name.clone());
        let facts = release_facts(group, projects > 1);
        let seen = shell.release_card.clone();
        let (several, name) = (group.len() > 1, newest.name.clone());
        let in_group = group.iter().any(|(p, t)| shell.task_release.as_ref() == Some(&ReleasePick::Tag(p.to_string(), t.name.clone())));
        let says = if several { "Lists these releases".to_string() } else { facts.lines().join("\n") };
        crate::controls::mark(div().id(("release", k)), &gpui::ElementId::from(("release", k)), says)
            .absolute()
            .top(px(AXIS + 2.))
            .left(px(*at))
            .h(px(18.))
            .px(px(theme::SPACE_6))
            .flex()
            .items_center()
            .gap(px(theme::SPACE_4))
            .rounded_r(px(theme::RADIUS_4))
            .border_1()
            .border_color(release)
            .bg(theme::bg())
            .type_xs()
            .text_color(theme::body())
            .whitespace_nowrap()
            .cursor_pointer()
            .hover(|s| s.text_color(theme::text()))
            .when(in_group, |d| d.border_color(theme::cyan()).text_color(theme::cyan()))
            // A label that stands for several says it all in the list a click opens.
            .when(!several, |d| {
                d.tooltip(fact_tip(move || {
                    *seen.borrow_mut() = Some(facts.lines());
                    facts.clone()
                }))
            })
            .when(several, |d| d.tooltip(tip("Lists these releases")))
            // keys: a member of the labels' strip, above
            .on_click(cx.listener(move |this, _, _, cx| {
                if several {
                    // A label that stands for several opens the list of them.
                    this.release_group = name.clone();
                    this.toggle_run_menu("release-group", "", cx);
                } else if this.task_release.as_ref() == Some(&pick) {
                    this.pick_release(None, None, cx);
                } else {
                    this.pick_release(Some(pick.clone()), None, cx);
                }
            }))
            .child(newest.name.clone())
            .when(group.len() > 1, |d| d.child(div().text_color(theme::muted()).child(format!("+{}", group.len() - 1))))
    }).collect::<Vec<_>>());
    // The releases of the label that stands for several, newest first: a click picks one.
    let group_menu = (shell.run_menu == Some("release-group"))
        .then(|| releases.iter().find(|(_, g)| g.len() > 1 && g[g.len() - 1].1.name == shell.release_group))
        .flatten()
        .map(|(at, group)| {
            let rows = group.iter().rev().enumerate().map(|(i, (project, t))| {
                let pick = ReleasePick::Tag(project.to_string(), t.name.clone());
                let name = if projects > 1 { format!("{project} {}", t.name) } else { t.name.clone() };
                let mut does = format!("{} {}", fmt_ago(t.at), weekday_time(t.at));
                if let Some(holds) = t.holds() {
                    does = format!("{does} · {holds}");
                }
                let on = shell.task_release.as_ref() == Some(&pick);
                crate::controls::probe(crate::controls::menu_choice(("release-group-row", i), name, does, None), move || format!("release group row {i}"))
                    .when(on, |d| d.bg(theme::wash_control_hover()))
                    .on_click(cx.listener(move |this, _, _, cx| this.pick_release(Some(pick.clone()), None, cx)))
            }).collect::<Vec<_>>();
            gpui::deferred(menu_card("menu-release-group", theme::MENU_LIST, cx).top(px(AXIS + 22.)).left(px(titles + *at)).children(rows))
                .with_priority(2)
        });
    // Each label's line, from under it to the rows, where the line goes on.
    let stems = releases.iter().map(|(at, _)| div().absolute().top(px(AXIS + 20.)).bottom_0().left(px(*at)).w(px(1.)).bg(release));
    let at = x(now) - 17.;
    let (off_left, off_right) = (at < 2., width > 60. && at > width - 44.);
    let badge_left = if off_left {
        2.
    } else if off_right {
        width - 56.
    } else {
        at
    };
    let badge_width = if off_left || off_right { 48. } else { 36. };
    let area_cell = shell.timeline_box.clone();
    let axis = div()
        .id("timeline-axis")
        .relative()
        .children(group_menu)
        .h(px(axis_h))
        .flex_none()
        .flex()
        .border_b_1()
        .border_color(theme::rule())
        .on_scroll(cx.listener(|this, ev: &ScrollEvent, _, cx| this.timeline_wheel(ev, cx)))
        .on_pinch(cx.listener(|this, ev: &PinchEvent, _, cx| this.timeline_pinch(ev, cx)))
        .child(div().w(px(titles)).flex_none())
        .child(
            div()
                .relative()
                .flex_1()
                .h_full()
                .overflow_hidden()
                .child(
                    canvas(
                        move |bounds, window, _| {
                            if area_cell.get() != bounds {
                                area_cell.set(bounds);
                                window.refresh();
                            }
                        },
                        |_, _, _, _| {},
                    )
                    .absolute()
                    .size_full(),
                )
                .children(ticks.iter().filter(|t| !t.1.is_empty() && tick_fits(x(t.0), width, badge_left, badge_width)).map(
                    |(at, label, _, major)| {
                        div()
                            .absolute()
                            .top(px(7.))
                            .left(px(x(*at)))
                            .pl(px(theme::SPACE_6))
                            .type_xs()
                            .text_color(if *major { theme::muted() } else { theme::faint() })
                            .whitespace_nowrap()
                            .child(label.clone())
                    },
                ))
                .children(stems)
                .children(labels)
                // The Now mark stays at the edge it was scrolled past, with an arrow, and a click on
                // it brings the chart back to now.
                .child({
                    action("timeline-now")
                        .absolute()
                        .top(px(5.))
                        .left(px(badge_left))
                        .w(px(badge_width))
                        .justify_center()
                        .h(px(18.))
                        .px(px(theme::SPACE_6))
                        .flex()
                        .items_center()
                        .gap(px(theme::SPACE_2))
                        .rounded_full()
                        .bg(theme::cyan())
                        .type_xs()
                        .font_weight(FontWeight::SEMIBOLD)
                        .text_color(theme::bg())
                        .occlude()
                        .when(off_left, |d| d.child(icon(Glyph::Back, theme::ICON_XS, theme::bg())))
                        .child("Now")
                        .when(off_right, |d| d.child(icon(Glyph::GoTo, theme::ICON_XS, theme::bg())))
                        .on_click(cx.listener(|this, _, _, cx| {
                            (this.timeline_scale, this.timeline_pan) = (1.0, 0.0);
                            cx.notify();
                        }))
                }),
        );

    // Behind the rows: day lines, weekends, the line for now, and the arrows between tasks.
    let mut under = div().absolute().top_0().bottom_0().left(px(titles)).right_0().overflow_hidden();
    for (at, _, weekend, major) in &ticks {
        if *weekend {
            under = under.child(div().absolute().top_0().bottom_0().left(px(x(*at))).w(px(x(*at + 1.0) - x(*at))).bg(theme::white(0.018))); // wash: a weekend's band behind the timeline
        }
        under = under.child(div().absolute().top_0().bottom_0().left(px(x(*at))).w(px(1.)).bg(theme::white(if *major {
            0.055
        } else {
            0.022
        })));
    }
    // Each release in view: a line through every row, from under its label below the dates.
    for (at, _) in &tags {
        under = under.child(div().absolute().top_0().bottom_0().left(px(*at)).w(px(1.)).bg(release));
    }
    under = under
        .child(div().absolute().top_0().bottom_0().left(px(x(now))).w(px(1.5)).bg(alpha(theme::cyan(), 0.55)))
        .child(charts::joins(joins, ROW).absolute().size_full());

    // What a run, a group or a bar says sits just past now, or at the chart's left edge when
    // now is off to the left.
    let pinned = (x(now) + 14.).clamp(10., (width - 240.).max(10.));
    // The commits that carry each task's trailer, by row: the middle of the filled mark when it
    // reached main, of the ring when it was written apart from that mark or off main, and whether
    // it waits in a fork. A fork's commit that has not landed is among them, though not among what shipped.
    let at = |d: f64| x(d).clamp(-12., width + 12.);
    let commits: Vec<Vec<CommitMark<'_>>> = lines
        .iter()
        .map(|line| {
            let Line::Task(it) = line else { return Vec::new() };
            let mine = by_task.get(&(it.p.name.as_str(), it.t.id.as_str())).into_iter().flatten();
            mine.map(|c| (c.landed_at().map(day_frac), day_frac(c.authored), *c))
                .filter(|c| c.0.into_iter().chain([c.1]).any(|d| d >= start && d <= end))
                .map(|(landed, written, c)| {
                    let dot = landed.map(at);
                    let ring = Some(at(written)).filter(|r| dot.is_none_or(|d| (d - r).abs() > 10.));
                    (dot, ring, matches!(c.landed, Some(Landed::Fork(_))), c)
                })
                .collect()
        })
        .collect();
    *shell.timeline_marks.borrow_mut() =
        commits.iter().enumerate().flat_map(|(i, row)| row.iter().map(move |(dot, ring, waiting, _)| (i, *dot, *ring, *waiting))).collect();
    // Only the rows in view, and a few past each edge, are built; a gap stands for the rest.
    // The offset and height are the last layout's: the window may have grown since, so the larger
    // of the list's and the window's height is drawn.
    let top = (-f32::from(handle.offset().y)).max(0.);
    let seen = laid.max(tall);
    let count = lines.len();
    let (first, last) = rows_in_view(top, seen, count);
    let gap = |rows: usize| div().flex_none().h(px(ROW * rows as f32));
    let rows = lines.into_iter().zip(commits).enumerate().take(last).skip(first).map(|(i, (line, commits))| match line {
        Line::Head(p, open, live) => div()
            .id(("timeline-head", i))
            .relative()
            .h(px(ROW))
            .flex_none()
            .flex()
            .items_center()
            .gap(px(theme::SPACE_8))
            .px(px(theme::SPACE_4))
            .child(div().size(px(8.)).rounded(px(theme::RADIUS_4)).bg(theme::muted()))
            .child(div().font_weight(FontWeight::MEDIUM).text_color(theme::text()).child(p.name.clone()))
            .child(num(format!("{open} open")).type_sm().text_color(theme::muted()))
            .when(live > 0, |d| d.child(num(format!("{live} running")).type_sm().text_color(theme::working())))
            // While a queued task is dragged: the forks it can be dropped on, and a new one.
            .when(cx.has_active_drag(), |d| {
                let chip = |id: (&'static str, usize), label: String| {
                    div().id(id).ml(px(theme::SPACE_6)).h(px(22.)).px(px(theme::SPACE_8)).flex().flex_none().items_center().gap(px(theme::SPACE_6)).rounded(px(theme::RADIUS_6)).border_1().border_dashed().border_color(alpha(theme::cyan(), 0.5)).type_sm().text_color(theme::body()).drag_over::<DragRow>(|s, _, _, _| s.bg(alpha(theme::cyan(), 0.18)).text_color(theme::text())).child(icon(Glyph::Fork, theme::ICON_SM, theme::cyan())).child(label)
                };
                let owner = p.name.clone();
                d.child(div().ml(px(theme::SPACE_8)).type_sm().text_color(theme::muted()).child("Drop on"))
                    .children(p.forks.iter().enumerate().map(|(k, f)| {
                        let (dir, name, generation) = (p.path.clone(), f.name.clone(), f.task_generation.clone());
                        chip(("fork-drop", i * 64 + k), f.name.clone()).on_drop(cx.listener(move |this, d: &DragRow, _, cx| this.drop_on_fork(d, &dir, &name, &generation, cx)))
                    }))
                    .child(chip(("fork-drop-new", i), "a new fork".to_string()).on_drop(cx.listener(move |this, d: &DragRow, _, cx| {
                        if d.project != owner {
                            return this.warn(format!("Choose a fork in {}.", d.project), cx);
                        }
                        this.run_task(&d.project, &d.id, true, cx);
                    })))
            }),
        Line::Run(r, count) => {
            let name = match r.kind {
                RunKind::Loop => "Loop".to_string(),
                RunKind::Fork => format!("Fork {}", r.name.strip_prefix("fork ").unwrap_or(&r.name)),
                RunKind::Editor => "Editor session".to_string(),
                RunKind::Run | RunKind::Task => r.kind.label().to_string(),
            };
            div()
                .id(("timeline-run", i))
                .h(px(ROW))
                .flex_none()
                .flex()
                .items_center()
                .child(
                    div()
                        .w(px(titles))
                        .flex_none()
                        .pl(px(theme::SPACE_16))
                        .pr(px(theme::SPACE_12))
                        .flex()
                        .items_center()
                        .gap(px(theme::SPACE_8))
                        .child(agent_icon(&r.agent, r.kind, theme::ICON_SM, theme::text()))
                        .child(
                            div().min_w_0().type_base().font_weight(FontWeight::MEDIUM).text_color(theme::text()).clipped(name),
                        )
                        .child(num(count.to_string()).type_xs().text_color(theme::muted()))
                        .child(div().flex_1())
                        .when_some(r.started, |d, at| d.child(num(fmt_dur(elapsed(at))).type_xs().text_color(theme::working()))),
                )
                .child(
                    div().relative().flex_1().h_full().overflow_hidden().child(
                        // Who works and at which step, ending at now; from the chart's edge when now is too near it.
                        div()
                            .absolute()
                            .top(px(7.))
                            .map(|d| {
                                if x(now).min(width) > 380. {
                                    d.left_0().w(px(x(now).min(width) - 12.)).flex().justify_end()
                                } else {
                                    d.left(px(pinned)).max_w(px((width - pinned - 6.).max(0.)))
                                }
                            })
                            .child(super::overview::facts(1000 + i, r)),
                    ),
                )
        }
        Line::Group(name, count) => div()
            .id(("timeline-group", i))
            .h(px(ROW))
            .flex_none()
            .flex()
            .items_end()
            .pb(px(theme::SPACE_8))
            .pl(px(theme::SPACE_20))
            .child(section_label(name, Some(count.to_string()))),
        Line::Set(set) => {
            let cl = |d: f64| x(d).clamp(-12., width + 12.);
            let kind = |want: fn(Kind) -> bool| -> Vec<&Item> { set.items.iter().filter(|it| want(it.kind)).collect() };
            let (opens, blocked, dones) = (kind(|k| k == Kind::Open), kind(|k| k == Kind::Blocked), kind(|k| k == Kind::Done));
            let plans = kind(|k| matches!(k, Kind::Plan { .. }));
            let run_of = |it: &Item| it.t.run(&it.p.name, &w.runs);
            let working: Vec<&Item> = opens.iter().copied().filter(|it| it.t.worker.is_some() || run_of(it).is_some()).collect();
            let stages_of = |it: &Item| shell.histories.get(&it.p.name).and_then(|h| h.by_task.get(&it.t.id));
            let cost_of = |it: &Item| it.t.more.cost.or_else(|| stages_of(it).map(|s| s.iter().map(|x| x.cost).sum::<f32>()).filter(|c| *c > 0.0));
            let tokens_of = |it: &Item| it.t.more.tokens.or_else(|| stages_of(it).map(|s| s.iter().map(|x| x.tokens).sum::<u64>()).filter(|n| *n > 0));
            // Where the lane's parts are: the tasks in progress as one bar to now, those that wait
            // for the person as one, the queued ones as one slot over all their slots.
            let now_x = cl(now);
            let open_left = opens.iter().map(|it| cl(it.begin)).reduce(f32::min);
            let wait_left = blocked.iter().map(|it| cl(waiting_since(it.t).unwrap_or(it.begin))).reduce(f32::min);
            let slot = plans.iter().map(|it| (cl(it.begin), cl(it.end))).reduce(|a, b| (a.0.min(b.0), a.1.max(b.1)));
            // Wide enough to say how many it stands for, as a task's slot is to hold its number.
            let slot = slot.map(|(from, to)| (from, to.max(from + SET_SLOT)));
            let landed = || dones.iter().map(|it| cl(it.end));
            let active = !opens.is_empty() || !blocked.is_empty();
            let first = landed().chain(open_left).chain(wait_left).chain(plans.iter().map(|it| cl(it.filed))).reduce(f32::min);
            let last = landed().chain(active.then_some(now_x)).chain(slot.map(|s| s.1)).reduce(f32::max);
            // What the group adds up to: only what coop counted for the tasks drawn.
            let spent: f32 = set.items.iter().filter_map(|it| cost_of(it)).sum();
            let used: u64 = set.items.iter().filter_map(|it| tokens_of(it)).sum();
            let (added, removed) = dones.iter().filter_map(|it| proof(w, &it.p.name, it.t)).fold((0u32, 0u32), |sum, c| (sum.0 + c.added, sum.1 + c.removed));
            // A queued task held back with no date leaves the group with no expected end.
            let due = plans.iter().map(|it| it.due).collect::<Option<Vec<f64>>>().and_then(|d| d.into_iter().reduce(f64::max));
            // The other groups that hold what this group's queued tasks wait on.
            let mut waits_for: Vec<String> = Vec::new();
            for it in &plans {
                let on = it.t.more.waits_on.as_deref().and_then(|on| it.p.tasks.iter().find(|t| t.id == on));
                for (_, name) in on.into_iter().filter(|t| t.state != TaskState::Done).flat_map(|t| set_names(shell.timeline_by, t)) {
                    if name != set.name && !waits_for.iter().any(|n| n == name.as_ref()) {
                        waits_for.push(name.into_owned());
                    }
                }
            }
            let agent_of = |it: &Item| {
                run_of(it)
                    .map(|r| r.agent.clone())
                    .filter(|a| !a.is_empty())
                    .or_else(|| it.t.worker.as_ref().map(|who| who.split(" · ").next().unwrap_or("").to_string()))
                    .unwrap_or_default()
            };
            let mut agents: Vec<String> = working.iter().map(|it| agent_of(it)).filter(|a| !a.is_empty()).collect();
            agents.sort();
            agents.dedup();
            let pair = |label: &str, value: String| Fact::Pair(label.into(), vec![FactText::Text(value)]);
            let changes = |added: u32, removed: u32| Fact::Pair("Changes".into(), vec![FactText::Added(added), FactText::Removed(removed)]);
            // A group of the tasks in one state has no share of them done.
            let counted = shell.timeline_by != TaskGroup::State;
            // The group's card: what its row draws, counted.
            let mut facts: Vec<Fact> = Vec::new();
            if counted {
                facts.push(pair("Done", format!("{} of {}", set.done, set.total)));
            }
            if !opens.is_empty() {
                let count = opens.len().to_string();
                facts.push(pair("In progress", if working.is_empty() { count } else { format!("{count}, {} working", working.len()) }));
            }
            if !plans.is_empty() {
                facts.push(pair("Queued", plans.len().to_string()));
            }
            if !blocked.is_empty() {
                facts.push(pair("Waiting for you", blocked.len().to_string()));
            }
            if let Some(filed) = set.items.iter().map(|it| it.filed).reduce(f64::min) {
                facts.push(pair("First filed", fmt_daynum(filed.floor() as i64).0));
            }
            if let Some(due) = due {
                facts.push(pair("Expected done", format!("about {}", clock(due, now))));
            }
            if added + removed > 0 {
                facts.push(changes(added, removed));
            }
            if spent > 0.0 {
                facts.push(pair("Cost", format!("${spent:.2}")));
            }
            if used > 0 {
                facts.push(pair("Tokens", fmt_tokens(used)));
            }
            let set_tip = || bar_tip(set.name.clone(), facts.clone(), Vec::new(), shell.span_card.clone());
            // Thousands of completed tasks can fit on one lane. Only the
            // hovered mark needs a formatted history and a card.
            let task_tip = |it: &Item| {
                let (project, path, id) = (it.p.name.clone(), it.t.path.clone(), it.t.id.clone());
                let tasks = it.p.tasks.clone();
                let (filed, end) = (it.filed, it.end);
                let history = shell.histories.get(&project).cloned();
                let show_project = super::review::shown_label(w, &shell.scope, project.clone()).is_some();
                let (cost, tokens) = (cost_of(it), tokens_of(it));
                let shared = shell.shared().clone();
                let seen = shell.span_card.clone();
                fact_tip(move || {
                    let w = shared.world.lock().unwrap_or_else(|e| e.into_inner());
                    let Some(p) = w.project(&project).filter(|p| p.tasks.same(&tasks)) else { return Facts::default() };
                    let Some(t) = tasks.iter().find(|t| t.id == id && t.path == path) else { return Facts::default() };
                    let item = Item { p, t, filed, begin: filed, end, due: None, kind: Kind::Done };
                    let stages = history.as_ref().and_then(|h| h.by_task.get(&id)).map(Vec::as_slice);
                    let (mut facts, _) = span_facts(&item, now, None, t.run(&project, &w.runs), stages);
                    let mut rows = vec![pair("Task", t.title.clone())];
                    if show_project {
                        rows.push(pair("Project", project.clone()));
                    }
                    rows.append(&mut facts.rows);
                    rows.extend(proof(&w, &project, t).map(|c| changes(c.added, c.removed)));
                    rows.extend(cost.map(|cost| pair("Cost", format!("${cost:.2}"))));
                    rows.extend(tokens.map(|tokens| pair("Tokens", fmt_tokens(tokens))));
                    facts.rows = rows;
                    *seen.borrow_mut() = Some(facts.lines());
                    facts
                })
            };
            // Each task of a merged part by its title, with what its own row would say of it.
            let listed = |title: String, items: &[&Item], says: &dyn Fn(&Item) -> String| {
                let mut rows: Vec<Fact> = items.iter().take(12).map(|it| Fact::Item(it.t.title.clone(), vec![vec![FactText::Quiet(says(it))]])).collect();
                if items.len() > 12 {
                    rows.push(Fact::Line(vec![FactText::Quiet(format!("and {} more", items.len() - 12))]));
                }
                bar_tip(title, rows, Vec::new(), shell.span_card.clone())
            };
            let queued_says = |it: &Item| match (super::tasks::waits_line(it.p, it.t), it.due) {
                (Some(what), _) => what,
                (None, Some(due)) => format!("Expected done about {}", clock(due, now)),
                (None, None) => "Waits for another task".to_string(),
            };
            let waiting_says = |it: &Item| if it.t.needs_answer { "Needs your answer" } else { "Blocked" }.to_string();
            let asks = blocked.iter().filter(|it| it.t.needs_answer).count();
            let waiting_title = match (blocked.len(), asks == blocked.len()) {
                (1, true) => "1 needs your answer".to_string(),
                (n, true) => format!("{n} need your answer"),
                (n, false) => format!("{n} blocked"),
            };
            let (cyan, todo) = (state_color(TaskState::InProgress), if due.is_some() { state_color(TaskState::Todo) } else { theme::muted() });
            let says = div()
                .flex()
                .min_w_0()
                .items_center()
                .gap(px(theme::SPACE_6))
                .type_xs()
                .whitespace_nowrap()
                .text_color(theme::muted())
                .children(agents.iter().map(|a| agent_icon(a, RunKind::Loop, theme::ICON_SM, theme::text())))
                .when(!working.is_empty(), |d| d.child(div().text_color(theme::success()).child(format!("{} working", working.len()))))
                // Started and worked by nothing now, as such a task's own row says. With an agent at work the card counts both.
                .when(working.is_empty() && !opens.is_empty(), |d| d.child(format!("{} in progress", opens.len())))
                .when(!blocked.is_empty(), |d| {
                    d.child(icon(if asks == blocked.len() { Glyph::Asks } else { Glyph::Blocked }, theme::ICON_SM, theme::attention()))
                        .child(div().text_color(theme::attention()).child(waiting_title.clone()))
                })
                .when(!waits_for.is_empty(), |d| {
                    d.child(icon(Glyph::Waits, theme::ICON_SM, theme::muted()))
                        .child(div().min_w_0().max_w(px(220.)).clipped(format!("Waits for {}", waits_for.join(", "))))
                })
                .when_some(due, |d, due| d.child("expected").child(num(clock(due, now)).text_color(theme::body())))
                .when(added + removed > 0, |d| {
                    d.child(icon(Glyph::Commit, theme::ICON_SM, theme::muted()))
                        .child(big_num("lines-added", "+", added.into()).text_color(theme::success()))
                        .child(big_num("lines-removed", "−", removed.into()).text_color(theme::danger()))
                })
                .when(spent > 0.0, |d| d.child(num(format!("${spent:.2}"))));
            let part = |id: (&'static str, usize), from: f32, to: f32| {
                div().id(id).absolute().top(px(11.)).h(px(14.)).left(px(from)).w(px((to - from).max(5.))).rounded(px(theme::RADIUS_4))
            };
            let lane = div()
                .relative()
                .flex_1()
                .h_full()
                .overflow_hidden()
                // One thin line from the group's first task to its last.
                .when_some(first.zip(last), |d, (from, to)| {
                    d.child(
                        part(("set-lane", i), from, to)
                            .tooltip(set_tip())
                            .child(div().absolute().top(px(6.25)).h(px(1.5)).left_0().right_0().bg(alpha(theme::muted(), 0.3))),
                    )
                })
                .when_some(open_left, |d, from| {
                    d.child(part(("set-open", i), from, now_x).tooltip(set_tip()).bg(linear_gradient(
                        90.,
                        linear_color_stop(alpha(cyan, 0.14), 0.),
                        linear_color_stop(alpha(cyan, 0.42), 1.),
                    )))
                })
                .when_some(wait_left, |d, from| {
                    d.child(
                        part(("set-waits", i), from, now_x)
                            .bg(alpha(theme::attention(), 0.55))
                            .tooltip(listed(waiting_title.clone(), &blocked, &waiting_says)),
                    )
                })
                .when_some(slot, |d, (from, to)| {
                    let count = format!("{} queued", plans.len());
                    d.child(
                        part(("set-slot", i), from, to)
                            .bg(alpha(todo, 0.10))
                            .border_1()
                            .border_dashed()
                            .border_color(alpha(todo, 0.5))
                            .flex()
                            .items_center()
                            .justify_center()
                            .overflow_hidden()
                            .child(
                                num(count)
                                    .type_xs()
                                    .line_height(px(theme::LINE_MARK)) // tighter: the count fits inside a 14-point bar with its border
                                    .text_color(alpha(todo, 0.9)),
                            )
                            .tooltip(listed(format!("{} queued", plans.len()), &plans, &queued_says)),
                    )
                })
                // Each done task where it closed: the mark a commit that landed has on a task's row.
                .children(dones.iter().enumerate().filter(|(_, it)| it.end >= start && it.end <= end).map(|(k, it)| {
                    let (project, id) = (it.p.name.clone(), it.t.id.clone());
                    crate::controls::mark(div().id(("set-done", i * 4096 + k)), &gpui::ElementId::from(("set-done", i * 4096 + k)), it.t.title.clone())
                        .absolute()
                        .top(px(13.))
                        .left(px(cl(it.end) - 5.))
                        .size(px(10.))
                        .rounded_full()
                        .border_2()
                        .bg(theme::success())
                        .border_color(theme::rail())
                        .cursor_pointer()
                        .tooltip(task_tip(it))
                        // keys: a mark of the row's strip of marks; the open group lists the task as a row
                        .on_click(cx.listener(move |this, _, _, cx| {
                            cx.stop_propagation();
                            this.open_task(&project, &id, cx)
                        }))
                }))
                .when(!working.is_empty() && x(now) >= 0. && x(now) <= width, |d| {
                    d.child(div().absolute().top(px(9.)).left(px(now_x - 9.)).child(charts::pulse(theme::working()).size(px(theme::ICON_LG))))
                })
                .child(
                    div()
                        .absolute()
                        .top(px(9.))
                        .left(px(if active || slot.is_some() { last.unwrap_or(now_x).max(pinned - 14.) + 12. } else { last.unwrap_or(now_x) + 12. }))
                        .right(px(6.))
                        .overflow_hidden()
                        .h(px(18.))
                        .flex()
                        .items_center()
                        .child(says),
                );
            let ring = shell.step_row(ListStep::Set(set.name.clone()), TIMELINE_LIST, i);
            // Left and Right step over a task row's parts: a group's row has none.
            if ring.ring {
                (shell.timeline_part.set(None), shell.timeline_parts.set(0));
                *shell.timeline_part_row.borrow_mut() = None;
            }
            let name = set.name.clone();
            crate::controls::ring_row(action(("timeline-set", i)), &ring)
                .h(px(ROW))
                .flex_none()
                .flex()
                .items_center()
                .rounded(px(theme::RADIUS_6))
                .hover(|s| s.bg(theme::wash_hover()))
                .on_click(cx.listener(move |this, _, _, cx| {
                    // The end of a drag over the chart is not a click on the row under it.
                    if std::mem::take(&mut this.timeline_moved) {
                        return;
                    }
                    this.timeline_fold(&name);
                    cx.notify();
                }))
                .child(
                    div()
                        .id(("timeline-set-title", i))
                        .w(px(titles))
                        .flex_none()
                        .pl(px(theme::SPACE_4))
                        .pr(px(theme::SPACE_12))
                        .flex()
                        .items_center()
                        .gap(px(theme::SPACE_8))
                        .child(icon(if set.open { Glyph::OpensBelow } else { Glyph::Right }, theme::ICON_SM, theme::muted()))
                        .child(div().min_w_0().type_base().font_weight(FontWeight::MEDIUM).text_color(theme::text()).clipped(set.name.clone()))
                        .map(|d| {
                            if !counted {
                                return d.child(num(set.total.to_string()).flex_none().type_xs().text_color(theme::muted()));
                            }
                            d.child(num(format!("{} open", set.total - set.done)).flex_none().type_sm().text_color(theme::muted()))
                                .child(div().flex_1())
                                // The share done, as a card of the board shows a task's subtasks.
                                .when(!narrow, |d| d.child(meter(set.done as f32 / set.total.max(1) as f32, theme::white(0.5)).w(px(56.)).flex_none())) // wash: the neutral fill of the subtasks meter
                                .child(num(format!("{}/{}", set.done, set.total)).flex_none().type_xs().text_color(theme::muted()))
                        }),
                )
                .child(lane)
        }
        Line::Task(it) => {
            let (p, t) = (it.p, it.t);
            let run = t.run(&p.name, &w.runs);
            let working = t.worker.is_some() || run.is_some();
            let stuck = t.stuck(working);
            let done = it.kind == Kind::Done;
            let held = matches!(it.kind, Kind::Plan { held: true, .. });
            let color = if stuck.is_some() { theme::attention() } else if held { theme::muted() } else { state_color(t.state) };
            let (left, right) = (x(it.begin).clamp(-12., width + 12.), x(it.end).clamp(-12., width + 12.));
            let cut = x(it.begin) < 0.0;
            let on = selected.as_ref().is_some_and(|(project, id)| *project == p.name && *id == t.id);
            let (project, id) = (p.name.clone(), t.id.clone());
            // What the task cost and used: as coop reports it, else the sum of its recorded stages.
            let stages = shell.histories.get(&p.name).and_then(|h| h.by_task.get(&t.id));
            let spent = t.more.cost.or_else(|| stages.map(|s| s.iter().map(|x| x.cost).sum::<f32>()).filter(|c| *c > 0.0));
            let used = t.more.tokens.or_else(|| stages.map(|s| s.iter().map(|x| x.tokens).sum::<u64>()).filter(|n| *n > 0));
            let periods = intervals(t, now);
            let progress = duration_in(&periods, TaskState::InProgress)
                .map(|time| if complete_history(t) { format!("{time} in progress") } else { format!("{time} recorded") })
                .or_else(|| recorded_work(stages?).map(|time| format!("{time} work")));
            // What the bar says about itself, to its right.
            let says: Div = {
                let line = div().flex().min_w_0().items_center().gap(px(theme::SPACE_6)).type_xs().whitespace_nowrap();
                match it.kind {
                    _ if t.more.needs_host.is_some() => line
                        .text_color(theme::attention())
                        .child(icon(Glyph::Console, theme::ICON_SM, theme::attention()))
                        .child(div().min_w_0().clipped("Needs to run outside a box")),
                    Kind::Plan { held: true, .. } => line
                        .text_color(theme::muted())
                        .child(icon(Glyph::Waits, theme::ICON_SM, theme::muted()))
                        .child(div().min_w_0().max_w(px(220.)).clipped(super::tasks::waits_line(p, t).unwrap_or_else(|| "Waits for another task".into()))),
                    Kind::Plan { order, led, .. } => {
                        let days = (now - it.filed).floor() as i64;
                        line.text_color(theme::muted()).map(|d| match super::tasks::waits_line(p, t) {
                            Some(what) => d.child(icon(Glyph::Waits, theme::ICON_SM, theme::muted())).child(div().min_w_0().max_w(px(220.)).clipped(what)),
                            None if led && order == 0 => d.text_color(theme::body()).child("Next"),
                            None => d.child(if days < 1 { "Queued today".to_string() } else { format!("Queued {}", fmt_dur(days.max(0) as u64 * 86_400)) }),
                        })
                    }
                    Kind::Blocked => line
                        .text_color(theme::attention())
                        .child(icon(if t.needs_answer { Glyph::Asks } else { Glyph::Blocked }, theme::ICON_SM, theme::attention()))
                        .child(if t.needs_answer { "Needs your answer" } else { "Blocked" }),
                    Kind::Done => {
                        let c = proof(w, &p.name, t);
                        line.text_color(theme::muted())
                            .when_some(progress, |d, time| d.child(num(time)))
                            .when_some(c, |d, c| {
                                d.child(icon(Glyph::Commit, theme::ICON_SM, theme::muted()))
                                    .child(big_num("lines-added", "+", c.added.into()).text_color(theme::success()))
                                    .child(big_num("lines-removed", "−", c.removed.into()).text_color(theme::danger()))
                            })
                            .when_some(spent, |d, cost| d.child(num(format!("${cost:.2}"))))
                            .when_some(used, |d, tokens| d.child(num(format!("{} tok", fmt_tokens(tokens)))))
                    }
                    Kind::Open => match stuck.clone() {
                        Some(why) => {
                            line.text_color(theme::attention()).child(icon(Glyph::Warning, theme::ICON_SM, theme::attention())).child(div().min_w_0().clipped(why))
                        }
                        None if working => {
                            let agent = run
                                .map(|r| r.agent.clone())
                                .filter(|a| !a.is_empty())
                                .or_else(|| t.worker.as_ref().map(|who| who.split(" · ").next().unwrap_or("").to_string()))
                                .unwrap_or_default();
                            let stage = run.map(|r| step_word(&r.step)).filter(|s| !s.is_empty());
                            let since = run.and_then(|r| r.started).map(|at| fmt_dur(elapsed(at)));
                            // "Claude · work", as every running line says it.
                            let who = run.map(|r| super::overview::run_who(r).0).filter(|w| !w.is_empty());
                            let who = who.unwrap_or_else(|| crate::setup::agent_name(&agent));
                            line.text_color(theme::success())
                                .child(agent_icon(&agent, RunKind::Loop, theme::ICON_SM, theme::text()))
                                .child(div().text_color(theme::text()).child(who))
                                .when_some(stage, |d, s| d.child(s))
                                .when_some(since, |d, s| d.child(num(s)))
                        }
                        None => line.text_color(theme::muted()).child("In progress").when_some(spent, |d, cost| d.child(num(format!("${cost:.2}")))),
                    },
                }
            };
            // What the loops did on it, stage by stage: each attempt, each review. A task being
            // worked now also has the attempts of the run it is in that finished nothing yet.
            let hist = shell.histories.get(&p.name);
            let mut segs: Vec<crate::history::Seg> = hist.and_then(|h| h.by_task.get(&t.id)).cloned().unwrap_or_default();
            if let (Some(h), true) = (hist, run.is_some()) {
                let lane = h.lanes.iter().find(|l| match &t.fork {
                    Some(fork) => l.fork && l.name == *fork,
                    None => !l.fork,
                });
                segs.extend(lane.into_iter().flat_map(|l| l.open.iter().cloned()));
            }
            segs.retain(|s| s.phase != crate::history::Phase::Other && s.end >= start && s.begin <= end);
            let recorded = !segs.is_empty();
            // When it waited for the person before, and since when it waits now.
            let (ended, asked) = waits(t, now);
            // The part of the bar an agent is on right now.
            let live = run
                .filter(|_| it.kind == Kind::Open)
                .and_then(|r| current_since(t).or(r.started))
                .map(|at| (x(day_frac(at)).clamp(left, right), right));
            // What the bar says when the pointer rests on it. The stages and waits drawn over it say their own.
            let (span_says, span_rest) = span_facts(&it, now, stuck.clone(), run, stages.map(Vec::as_slice));
            let bar = div()
                .id(("timeline-bar", i))
                .absolute()
                .top(px(11.))
                .h(px(14.))
                .left(px(left))
                .w(px((right - left).max(5.)))
                .rounded(px(theme::RADIUS_4))
                .tooltip(bar_tip(span_says.title.clone().unwrap_or_default(), span_says.rows.clone(), Vec::new(), shell.span_card.clone()));
            // A row is a step for the arrows, as a card of the board is: Return opens it, Space
            // picks it, Option with an arrow moves a queued one, Control-Return opens its menu.
            let step = ListStep::Task(p.name.clone(), t.id.clone());
            // A task listed above is stepped to there: the arrows pass a row that repeats it.
            let repeat = repeats[i];
            let menu = (!repeat && shell.run_menu == Some(ROW_MENU) && shell.board_cursor.as_ref() == Some(&step)).then(|| row_menu(p, t, i, matches!(it.kind, Kind::Plan { .. }) && !grouped, cx));
            let ring = if repeat { crate::controls::RowMark::new(false, false) } else { shell.step_row(step.clone(), TIMELINE_LIST, i) };
            // Left and Right on the row the arrows are on step over the parts drawn on its bar
            // (each state, wait and stage), and the part's card shows in place of the bar's.
            let on_row = ring.ring;
            if on_row {
                if shell.timeline_part_row.borrow().as_ref() != Some(&step) {
                    shell.timeline_part.set(None);
                    *shell.timeline_part_row.borrow_mut() = Some(step.clone());
                }
                shell.timeline_parts.set(0);
            }
            let part = |el: gpui::Stateful<Div>, says: String| {
                if !on_row {
                    return el;
                }
                let n = shell.timeline_parts.get();
                shell.timeline_parts.set(n + 1);
                if shell.timeline_part.get() != Some(n) {
                    return el;
                }
                let key = format!("timeline-part {i} {n}");
                crate::controls::row_part_says(says, key.clone());
                crate::controls::placed(el.shadow(crate::controls::focus_ring()), key)
            };
            // A queue is one project's, in its order: grouped, the row above may be later in
            // it or in another project's, so rows are moved in the chart grouped by project.
            let moves = matches!(it.kind, Kind::Plan { .. }) && !grouped;
            if moves && !repeat {
                shell.timeline_queue.borrow_mut().push((p.name.clone(), t.id.clone(), t.title.clone(), i));
            }
            // The keyboard's card is the bar's: the task's state, its dates and its agent.
            crate::controls::ring_row_says(action(("timeline-row", i)), &ring, format!("timeline-says {i}"), || span_says.lines().join("\n"))
                .relative()
                .children(menu.map(|menu| gpui::deferred(menu).with_priority(2)))
                .h(px(ROW))
                .flex_none()
                .flex()
                .items_center()
                .rounded(px(theme::RADIUS_6))
                .when(on, |d| d.bg(alpha(theme::cyan(), 0.08)))
                .hover(|s| s.bg(theme::wash_hover()))
                .on_click(cx.listener(move |this, ev: &gpui::ClickEvent, _, cx| {
                    // The end of a drag over the chart is not a click on the row under it.
                    if std::mem::take(&mut this.timeline_moved) {
                        return;
                    }
                    // With Command or Shift held it joins the selection, to run several in one fork.
                    if ev.modifiers().platform || ev.modifiers().shift {
                        this.pick_task(&project, &id, cx)
                    } else {
                        this.open_task(&project, &id, cx)
                    }
                }))
                // A queued task takes another dropped on it: the dropped one moves toward it.
                .when(moves, |d| {
                    let (owner, target) = (p.name.clone(), t.id.clone());
                    d.drag_over::<DragRow>(|s, _, _, _| s.bg(alpha(theme::cyan(), 0.10)))
                        .on_drop(cx.listener(move |this, dragged: &DragRow, _, cx| {
                            if owner != dragged.project {
                                return this.warn("Reorder tasks within the same project.", cx);
                            }
                            this.drop_on_row(dragged, &target, i, cx);
                        }))
                })
                .child(
                    div()
                        .id(("timeline-title", i))
                        .w(px(titles))
                        .flex_none()
                        .pl(px(theme::SPACE_20))
                        .pr(px(theme::SPACE_12))
                        .flex()
                        .items_center()
                        .gap(px(theme::SPACE_8))
                        // A queued task is picked up by its title: onto another to move it in the
                        // queue, or onto a fork in the project's first row.
                        .when(moves, |d| {
                            let drag = DragRow { project: p.name.clone(), id: t.id.clone(), title: t.title.clone(), row: i };
                            d.on_drag(drag, |drag, _, _, cx| cx.new(|_| DragRowView(drag.title.clone())))
                        })
                        .child(div().size(px(6.)).flex_none().rounded_full().bg(color))
                        .child(
                            div()
                                .flex_1()
                                .min_w_0()
                                .type_md()
                                .text_color(if done { theme::muted() } else { theme::text() })
                                .clipped(t.title.clone()),
                        )
                        .when(t.total > 0 && !done, |d| {
                            d.child(num(format!("{}/{}", t.done, t.total)).flex_none().type_xs().text_color(theme::muted()))
                        }),
                )
                .child(
                    div()
                        .relative()
                        .flex_1()
                        .h_full()
                        .overflow_hidden()
                        .map(|d| match it.kind {
                            Kind::Plan { order, .. } => d
                                // How long it has waited: a hair from the day it was filed to its place in the queue.
                                .child(
                                    div()
                                        .absolute()
                                        .top(px(17.5))
                                        .h(px(1.))
                                        .left(px(x(it.filed).max(-12.)))
                                        .w(px((left - x(it.filed).max(-12.)).max(0.)))
                                        .bg(alpha(color, 0.16)),
                                )
                                .child(
                                    bar.bg(alpha(color, 0.10))
                                        .border_1()
                                        .border_dashed()
                                        .border_color(alpha(color, 0.5))
                                        .flex()
                                        .items_center()
                                        .justify_center()
                                        .child(
                                            num((order + 1).to_string())
                                                .type_xs()
                                                .line_height(px(theme::LINE_MARK)) // tighter: the order number fits inside a 14-point bar with its border
                                                .text_color(alpha(color, 0.9)),
                                        ),
                                ),
                            // With its stages recorded the bar is the time it existed, drawn faint under them.
                            _ if !periods.is_empty() || recorded || asked.is_some() || !ended.is_empty() => {
                                d.child(bar.when(cut, |d| d.rounded_l(px(0.))).bg(alpha(color, 0.10)))
                            }
                            _ => d.child(bar.when(cut, |d| d.rounded_l(px(0.))).bg(linear_gradient(
                                90.,
                                linear_color_stop(alpha(color, if cut { 0.04 } else { 0.14 }), 0.),
                                linear_color_stop(alpha(color, if done { 0.30 } else { 0.42 }), 1.),
                            ))),
                        })
                        // Show the actual queue states independently of execution stages and forecasts.
                        .children(periods.iter().enumerate().filter(|(_, (_, a, b))| *b >= start && *a <= end).map(
                            |(k, &(state, a, b))| {
                                let (from, to) = (x(a).clamp(-12., width + 12.), x(b).clamp(-12., width + 12.));
                                let title = format!("{} · {}", state.label(), duration(b - a));
                                let when = format!("{}\u{a0}– {}", clock(a, now), if b == now { "now".into() } else { clock(b, now) });
                                let kept = span_rest.iter().filter(|f| !matches!(f, Fact::Pair(l, _) if l == state.label())).cloned().collect();
                                part(div().id(("task-period", i * 65536 + k)), format!("{title}\n{when}"))
                                    .absolute()
                                    .top(px(11.))
                                    .h(px(14.))
                                    .left(px(from))
                                    .w(px((to - from).max(2.)))
                                    .rounded(px(theme::RADIUS_2))
                                    .bg(alpha(state_color(state), if state == TaskState::Todo { 0.25 } else { 0.68 }))
                                    .tooltip(bar_tip(title, vec![Fact::Line(vec![FactText::Text(when)])], kept, shell.span_card.clone()))
                            },
                        ))
                        // Each wait for the person, from when a question was asked: those that ended,
                        // then the one under way.
                        .children(ended.into_iter().map(|w| (w, false)).chain(asked.map(|w| (w, true))).enumerate().map(
                            |(k, ((at, until), open))| {
                                let (a, b) = (x(at).clamp(-12., width + 12.), x(until).clamp(-12., width + 12.));
                                let waited = fmt_dur(((until - at).max(0.0) * 86_400.0) as u64);
                                let says =
                                    if open { format!("Waiting for you for {waited}") } else { format!("Waited for you for {waited}") };
                                part(div().id(("waits", i * 64 + k)), says.clone())
                                    .absolute()
                                    .top(px(11.))
                                    .h(px(14.))
                                    .left(px(a))
                                    .w(px((b - a).max(4.)))
                                    .rounded(px(theme::RADIUS_4))
                                    .bg(alpha(theme::attention(), 0.55))
                                    .tooltip(bar_tip(says, Vec::new(), span_rest.clone(), shell.span_card.clone()))
                            },
                        ))
                        // Each stage: work green, a failed attempt red, a review blue.
                        .children(segs.iter().enumerate().map(|(k, s)| {
                            let (a, b) = (x(s.begin).clamp(-12., width + 12.), x(s.end).clamp(-12., width + 12.));
                            let tint = match (s.phase, s.ok) {
                                (crate::history::Phase::Work, true) => theme::success(),
                                (crate::history::Phase::Work, false) => theme::danger(),
                                _ => theme::cyan(),
                            };
                            let took = fmt_dur((s.minutes() * 60.0) as u64);
                            let cost = if s.cost > 0.0 { format!(" · ${:.2}", s.cost) } else { String::new() };
                            part(div().id(("stage", i * 4096 + k)), format!("{} · {took} · {}{cost}", s.name(), s.agent))
                                .absolute()
                                .top(px(if periods.is_empty() { 11. } else { 21. }))
                                .h(px(if periods.is_empty() { 14. } else { 4. }))
                                .left(px(a))
                                .w(px((b - a).max(3.)))
                                .rounded(px(theme::RADIUS_2))
                                .bg(alpha(tint, if done { 0.62 } else { 0.85 }))
                                .tooltip(bar_tip(
                                    format!("{} · {took} · {}{cost}", s.name(), s.agent),
                                    Vec::new(),
                                    span_rest.iter().filter(|f| !matches!(f, Fact::Pair(l, _) if l == "Agent")).cloned().collect(),
                                    shell.span_card.clone(),
                                ))
                                // A review that sent the work back ends in a mark of its own.
                                .when(s.sent_back, |d| d.child(div().absolute().top(px(-3.)).right(px(-4.)).size(px(8.)).rounded(px(theme::RADIUS_2)).bg(theme::warning()).border_1().border_color(theme::rail())))
                        }))
                        // Each commit of the task: a filled mark when it reached main, and a ring when it was
                        // written, drawn when it is apart from the filled mark or off main. The line between
                        // is how long it waited to land, and a dashed line to now that it still waits in a fork.
                        .children(commits.iter().flat_map(|(dot, ring, waiting, _)| {
                            let mark = |middle: f32| div().absolute().top(px(13.)).left(px(middle - 5.)).size(px(10.)).rounded_full();
                            let mark = |middle: f32| mark(middle).border_2();
                            let (green, rail) = (theme::success(), theme::rail());
                            let line = dot.zip(*ring).map(|(d, r)| {
                                let line = div().absolute().top(px(17.25)).h(px(1.5)).left(px(d.min(r))).w(px((d - r).abs()));
                                line.bg(green).into_any_element()
                            });
                            let line = line.or_else(|| {
                                let (r, to) = (ring.filter(|_| *waiting)?, x(now).min(width + 12.));
                                let line = div().absolute().top(px(17.25)).h(px(0.)).left(px(r)).w(px((to - r).max(0.)));
                                Some(line.border_t(px(1.5)).border_dashed().border_color(green).into_any_element())
                            });
                            let ring = ring.map(|r| mark(r).bg(rail).border_color(green).into_any_element());
                            let dot = dot.map(|d| mark(d).bg(green).border_color(rail).into_any_element());
                            [line, ring, dot].into_iter().flatten()
                        }))
                        // Over the marks, one target for each run of marks too close to point at one alone: its
                        // tooltip lists every commit in it, and a press opens the newest, or the fork that holds it.
                        .children(crate::controls::strip(crate::controls::Strip::Chips, || stacks(&commits).into_iter().enumerate().map(|(k, (from, to, picked))| {
                            let list: Vec<&Shipped> = picked.iter().map(|n| commits[*n].3).collect();
                            let newest = picked.iter().copied().max_by_key(|n| commits[*n].3.at).unwrap_or(picked[0]);
                            let (_, _, waiting, c) = commits[newest];
                            let (project, sha, fork) = (p.name.clone(), c.sha.clone(), c.fork.clone().filter(|_| waiting));
                            // What the keyboard resting on the mark shows: the subjects, newest first.
                            let mut says: Vec<String> = if list.len() > 1 { vec![format!("{} commits", list.len())] } else { Vec::new() };
                            let mut newest_first = list.clone();
                            newest_first.sort_by_key(|c| std::cmp::Reverse(c.at));
                            says.extend(newest_first.iter().take(8).map(|c| c.subject.clone()));
                            let spot = crate::controls::mark(div().id(("commit-spot", i * 64 + k)), &gpui::ElementId::from(("commit-spot", i * 64 + k)), says.join("\n"))
                                .absolute()
                                .top(px(13.))
                                .left(px(from - 5.))
                                .w(px(to - from + 10.))
                                .h(px(10.))
                                .cursor_pointer()
                                // keys: a member of the row's strip of marks, above
                                .on_click(cx.listener(move |this, _, _, cx| {
                                    cx.stop_propagation();
                                    match &fork {
                                        Some(fork) => this.open_fork(&project, fork, cx),
                                        None => this.open_commit(&project, &sha, cx),
                                    }
                                }));
                            match list[..] {
                                [one] => spot.tooltip(commit_tip(one, shell.commit_card.clone())),
                                _ => spot.tooltip(commits_tip(&list, shell.stack_card.clone())),
                            }
                        }).collect::<Vec<_>>()))
                        .when(done && w.closing_commit(&p.name, t).is_none(), |d| {
                            d.child(div().absolute().top(px(14.5)).left(px(right - 4.)).size(px(7.)).rounded(px(theme::RADIUS_4)).bg(theme::success()))
                        })
                        .when_some(live, |d, (from, to)| {
                            d.child(div().absolute().top(px(11.)).h(px(14.)).left(px(from)).w(px((to - from).max(8.))).rounded(px(theme::RADIUS_4)).bg(
                                linear_gradient(
                                    90.,
                                    linear_color_stop(alpha(theme::working(), 0.55), 0.),
                                    linear_color_stop(theme::working(), 1.),
                                ),
                            ))
                            .child(
                                div()
                                    .absolute()
                                    .top(px(9.))
                                    .left(px(to - 9.))
                                    .child(charts::pulse(theme::working()).size(px(theme::ICON_LG))),
                            )
                        })
                        .child(
                            div()
                                .absolute()
                                .top(px(9.))
                                .left(px(if done || matches!(it.kind, Kind::Plan { .. }) {
                                    right + 12.
                                } else {
                                    right.max(pinned - 14.) + 12.
                                }))
                                .right(px(6.))
                                .overflow_hidden()
                                .h(px(18.))
                                .flex()
                                .items_center()
                                .child(says),
                        ),
                )
        }
    });
    // Built now: a row's menu is made with the window's context, which the page below borrows.
    let rows: Vec<gpui::Stateful<Div>> = rows.collect();

    div().flex_1().min_h_0().flex().flex_col().child(
        div()
            .id("timeline-chart")
            .flex_1()
            .min_h_0()
            .flex()
            .flex_col()
            // keys: none, the timeline is panned by a drag
            .on_mouse_down(MouseButton::Left, cx.listener(|this, ev: &MouseDownEvent, _, _| this.timeline_press(ev)))
            .on_mouse_move(cx.listener(|this, ev: &MouseMoveEvent, _, cx| this.timeline_move(ev, cx)))
            // keys: none, the timeline is panned by a drag
            .on_mouse_up(MouseButton::Left, cx.listener(|this, _: &MouseUpEvent, _, _| this.timeline_drag = None))
            .child(figures)
            .child(axis)
            .child(
                shell
                    .list_root(crate::panels::List::Main, div().id("timeline"))
                    // keys: Left and Right step over the parts of the row the arrows are on
                    .on_action(cx.listener(|this, _: &crate::StepLeft, _, cx| this.timeline_part_step(-1, cx)))
                    .on_action(cx.listener(|this, _: &crate::StepRight, _, cx| this.timeline_part_step(1, cx)))
                    .flex_1()
                    .min_h_0()
                    .overflow_y_scroll()
                    .child(
                        div()
                            .id("timeline-rows")
                            .relative()
                            .min_h_full()
                            .flex()
                            .flex_col()
                            .pb(px(theme::SPACE_24))
                            .on_scroll(cx.listener(|this, ev: &ScrollEvent, _, cx| this.timeline_wheel(ev, cx)))
                            .on_pinch(cx.listener(|this, ev: &PinchEvent, _, cx| this.timeline_pinch(ev, cx)))
                            .child(under)
                            .child(gap(first))
                            .children(rows)
                            .child(gap(count - last)),
                    )
                    .scrolled(&shell.scroll("timeline")),
            ),
    )
}

/// The runs of a row's commit marks drawn too close to point at one alone, left to right: where the
/// first and last mark's middle is, and the commits whose marks are in it, each once. A mark is 10
/// points wide, so two whose middles are nearer than that overlap.
fn stacks(commits: &[CommitMark<'_>]) -> Vec<(f32, f32, Vec<usize>)> {
    let mut marks: Vec<(f32, usize)> =
        commits.iter().enumerate().flat_map(|(n, c)| c.0.into_iter().chain(c.1).map(move |x| (x, n))).collect();
    marks.sort_by(|a, b| a.0.total_cmp(&b.0));
    let mut runs: Vec<(f32, f32, Vec<usize>)> = Vec::new();
    for (x, n) in marks {
        match runs.last_mut() {
            Some(run) if x - run.1 < 10. => {
                run.1 = x;
                if !run.2.contains(&n) {
                    run.2.push(n);
                }
            }
            _ => runs.push((x, x, vec![n])),
        }
    }
    runs
}

fn current_since(t: &Task) -> Option<SystemTime> {
    t.more.state_periods.last().filter(|p| p.until.is_none() && p.state == t.state).map(|p| p.since)
}

fn closed_at(t: &Task, commits: &[&Shipped]) -> Option<SystemTime> {
    current_since(t)
        .or_else(|| commits.iter().filter_map(|c| c.landed_at()).max())
        .or_else(|| commits.iter().map(|c| c.at).max())
        .or(t.more.changed)
}

fn newest_done_first(a: &Item<'_>, b: &Item<'_>) -> std::cmp::Ordering {
    b.end.total_cmp(&a.end).then_with(|| b.t.more.changed.cmp(&a.t.more.changed)).then_with(|| b.t.id.cmp(&a.t.id))
}

fn complete_history(t: &Task) -> bool {
    t.more.state_periods.first().is_some_and(|p| p.filed)
        && current_since(t).is_some()
        && t.more.state_periods.windows(2).all(|w| w[0].until == Some(w[1].since))
}

type Interval = (TaskState, f64, f64);

fn intervals(t: &Task, now: f64) -> Vec<Interval> {
    t.more
        .state_periods
        .iter()
        .filter_map(|p| {
            let (a, b) = (day_frac(p.since), p.until.map(day_frac).unwrap_or(now).min(now));
            (b > a && (p.state != TaskState::Done || p.until.is_some())).then_some((p.state, a, b))
        })
        .collect()
}

fn duration(days: f64) -> String {
    fmt_dur((days * 86400.).round() as u64)
}

fn duration_in(periods: &[Interval], state: TaskState) -> Option<String> {
    let days: f64 = periods.iter().filter(|p| p.0 == state).map(|p| p.2 - p.1).sum();
    (days > 0.).then(|| duration(days))
}

/// Older logs only have execution stages. Count overlapping attempts once and
/// label that measurement separately from the task's time in progress.
fn recorded_work(stages: &[crate::history::Seg]) -> Option<String> {
    let mut spans: Vec<_> = stages.iter().filter(|s| s.phase == crate::history::Phase::Work && s.end > s.begin).collect();
    spans.sort_by(|a, b| a.begin.total_cmp(&b.begin));
    let (mut last, mut total) = (f64::NEG_INFINITY, 0.);
    for s in spans {
        total += (s.end - s.begin.max(last)).max(0.);
        last = last.max(s.end);
    }
    (total > 0.).then(|| duration(total))
}

/// What a task's bar says in its tooltip: its state over when it was filed and when it closed,
/// started or is expected to finish; then, apart, what the stages and waits drawn over the bar
/// repeat under their own titles: how long it spent in each state, and the agent on it, or the
/// agent of its last recorded stage.
fn span_facts(it: &Item, now: f64, stuck: Option<String>, run: Option<&Run>, stages: Option<&[crate::history::Seg]>) -> (Facts, Vec<Fact>) {
    let t = it.t;
    let pair = |label: &str, value: String| Fact::Pair(label.into(), vec![FactText::Text(value)]);
    let filed = pair("Filed", fmt_daynum(it.filed.floor() as i64).0);
    let (title, when) = match it.kind {
        _ if t.more.needs_host.is_some() => ("Needs to run outside a box".to_string(), vec![filed]),
        Kind::Done => ("Done".to_string(), vec![filed, pair("Closed", clock(it.end, now))]),
        Kind::Open => {
            let started = current_since(t).map(|at| pair("Started", clock(day_frac(at), now)));
            (stuck.unwrap_or_else(|| "In progress".to_string()), std::iter::once(filed).chain(started).collect())
        }
        Kind::Blocked => {
            let since = waiting_since(t).map(|at| pair("Waiting since", clock(at, now)));
            let state = if t.needs_answer { "Needs your answer" } else { "Blocked" };
            (state.to_string(), std::iter::once(filed).chain(since).collect())
        }
        Kind::Plan { held: true, .. } => {
            (format!("Queued. {}", super::tasks::waits_line(it.p, t).unwrap_or_else(|| "Waits for another task".into())), vec![filed])
        }
        Kind::Plan { order, .. } => {
            let due = it.due.map(|due| pair("Expected done", format!("about {}", clock(due, now))));
            (format!("Queued, number {} in line", order + 1), std::iter::once(filed).chain(due).collect())
        }
    };
    let mut rest = Vec::new();
    let periods = intervals(t, now);
    let full = complete_history(t);
    if let Some(time) = duration_in(&periods, TaskState::InProgress) {
        rest.push(pair("In progress", format!("{time}{}", if full { "" } else { " recorded" })));
    } else if let Some(time) = stages.and_then(recorded_work) {
        rest.push(pair("Recorded work", time));
    } else if !full && !matches!(it.kind, Kind::Plan { .. }) {
        rest.push(pair("In progress", "not recorded".into()));
    }
    if let Some(time) = duration_in(&periods, TaskState::Todo) {
        rest.push(pair("Queued", time));
    }
    if let Some(time) = duration_in(&periods, TaskState::Blocked) {
        rest.push(pair("Blocked", time));
    }
    let agent = run
        .map(|r| r.agent.clone())
        .filter(|a| !a.is_empty())
        .or_else(|| t.worker.as_ref().map(|who| who.split(" · ").next().unwrap_or("").to_string()).filter(|a| !a.is_empty()))
        .or_else(|| stages?.iter().rev().find(|s| !s.agent.is_empty()).map(|s| s.agent.clone()));
    rest.extend(agent.map(|a| pair("Agent", a)));
    let mut facts = Facts::titled(title);
    facts.rows = when.into_iter().chain(rest.iter().cloned()).collect();
    (facts, rest)
}

/// A card of the task's bar: `title`, its own rows, then the bar's rows it keeps, and what it
/// showed kept for the window's self-test.
fn bar_tip(
    title: String,
    own: Vec<Fact>,
    kept: Vec<Fact>,
    seen: std::rc::Rc<std::cell::RefCell<Option<Vec<String>>>>,
) -> impl Fn(&mut gpui::Window, &mut gpui::App) -> gpui::AnyView + 'static {
    fact_tip(move || {
        let mut facts = Facts::titled(title.clone());
        facts.rows = own.iter().chain(&kept).cloned().collect();
        *seen.borrow_mut() = Some(facts.lines());
        facts
    })
}

/// Whether the chart can zoom further in and further out.
pub fn can_zoom(shell: &Shell) -> (bool, bool) {
    let days = span(shell);
    (days > SPAN.0 * 1.001, days < SPAN.1 * 0.999)
}

/// The chart's own controls: the ranges, then zoom. A
/// range goes back to its whole view.
pub fn range_controls(shell: &Shell, cx: &mut Context<Shell>) -> Div {
    let (more, less) = can_zoom(shell);
    div()
        .flex()
        .flex_none()
        .items_center()
        .gap(px(theme::SPACE_8))
        .children(crate::controls::strip(crate::controls::Strip::Chips, || RANGES.iter().map(|(label, days)| {
            let days = *days;
            toggle_chip(range_id(days), *label, None, shell.timeline_days == days && shell.timeline_scale == 1.0, theme::cyan()).on_click(cx.listener(
                move |this, _, _, cx| {
                    this.timeline_days = days;
                    (this.timeline_scale, this.timeline_pan) = (1.0, 0.0);
                    cx.notify();
                },
            ))
        }).collect::<Vec<_>>()))
        .child(
            div()
                .flex()
                .flex_none()
                .items_center()
                .gap(px(theme::SPACE_2))
                .child(
                    icon_button_if("timeline-zoom-out", Glyph::Less, "Zooms out\u{a0}\u{a0}⌘\u{a0}scroll or pinch", less, "Zoomed out as far as the chart goes")
                        .when(less, |d| d.on_click(cx.listener(|this, _, _, cx| this.timeline_zoom(1.0 / 1.5, cx)))),
                )
                .child(
                    icon_button_if("timeline-zoom-in", Glyph::Add, "Zooms in\u{a0}\u{a0}⌘\u{a0}scroll or pinch", more, "Zoomed in as far as the chart goes")
                        .when(more, |d| d.on_click(cx.listener(|this, _, _, cx| this.timeline_zoom(1.5, cx)))),
                ),
        )
}

/// The ranges the timeline offers, as (label, days).
pub const RANGES: [(&str, u32); 3] = [("24h", 1), ("7d", 7), ("30d", 30)];

/// A range's chip id.
pub fn range_id(days: u32) -> SharedString {
    SharedString::from(format!("range-{days}"))
}

// Leave the grid intact, even when a date or time would run under the floating Now button.
fn tick_fits(x: f32, width: f32, badge: f32, badge_width: f32) -> bool {
    let left = x + 6.;
    let right = left + 40.;
    left >= 0. && right <= width && (right + 4. <= badge || left >= badge + badge_width + 4.)
}

#[test]
fn option_arrows_move_a_queued_row_to_its_neighbour_and_stop_at_the_ends() {
    assert_eq!(queue_neighbour(1, -1, 3), Some(0));
    assert_eq!(queue_neighbour(1, 1, 3), Some(2));
    assert_eq!(queue_neighbour(0, -1, 3), None);
    assert_eq!(queue_neighbour(2, 1, 3), None);
}

#[test]
fn a_pinch_zooms_about_the_pointer_within_the_limits() {
    // The moment under a share of the chart, counted from now, as `render` places it.
    let moment = |span: f64, pan: f64, at: f64| -span + pan + at * span * (1.0 + AHEAD);
    let span_of = |scale: f64| scale * 7.0;
    let near = |a: f64, b: f64| (a - b).abs() < 1e-9;
    for (delta, at) in [(0.25f32, 0.2), (-0.2, 0.8), (0.5, 0.5)] {
        let (scale, pan) = zoomed(7.0, 0.0, 7, pinch_by(delta), at);
        assert!(near(moment(span_of(scale), pan, at), moment(7.0, 0.0, at)), "the moment under the pointer stays at {at}");
        assert_eq!(span_of(scale) < 7.0, delta > 0.0, "spreading the fingers comes closer");
    }
    // A pinch of zero changes nothing.
    let (scale, pan) = zoomed(7.0, 1.5, 7, pinch_by(0.0), 0.3);
    assert!(near(scale, 1.0) && near(pan, 1.5));
    // The limits are the buttons': never closer than SPAN.0 nor farther than SPAN.1, and a step
    // that reports more than the whole picture still zooms out, never through zero.
    assert!(near(span_of(zoomed(0.3, 0.0, 7, pinch_by(5.0), 0.5).0), SPAN.0));
    assert!(near(span_of(zoomed(150.0, 0.0, 7, pinch_by(-3.0), 0.5).0), SPAN.1));
    assert!(pinch_by(-3.0) > 0.0);
}

#[test]
fn timeline_labels_clear_the_viewport_and_now_button() {
    assert!(tick_fits(10., 240., 60., 36.));
    assert!(!tick_fits(15., 240., 60., 36.));
    assert!(!tick_fits(0., 240., 2., 48.));
    assert!(tick_fits(94., 240., 60., 36.));
    assert!(!tick_fits(196., 240., 60., 36.));
}

#[test]
fn a_grouped_chart_has_one_row_a_group_and_lists_a_task_under_each_of_its_labels() {
    let (tasks, _) = crate::live::tasks_from(&serde_json::json!({"tasks":[
        {"id":"a","state":"in_progress","labels":["ui","api"]},{"id":"b","state":"todo","labels":["api"]},
        {"id":"c","state":"done","labels":["api"]},{"id":"old","state":"done","labels":["api"]},{"id":"d","state":"blocked"}
    ]}));
    let p = Project { tasks: tasks.into(), ..Default::default() };
    let now = day_frac(SystemTime::now());
    let kind = |t: &Task| match t.state {
        TaskState::Done => Kind::Done,
        TaskState::Blocked => Kind::Blocked,
        TaskState::Todo => Kind::Plan { order: 0, held: false, led: false },
        TaskState::InProgress => Kind::Open,
    };
    // "old" closed before the time shown: the chart does not draw it, and the label still counts it.
    let pool: Vec<Item> = (p.tasks.iter().filter(|t| t.id != "old")).map(|t| Item { p: &p, t, filed: now - 1., begin: now - 1., end: now, due: None, kind: kind(t) }).collect();
    let shown: Vec<(&Project, &Task)> = p.tasks.iter().map(|t| (&p, t)).collect();
    let says = |lines: Vec<Line>| -> Vec<String> {
        lines
            .iter()
            .map(|line| match line {
                Line::Set(set) => format!("{} {}/{}", set.name, set.done, set.total),
                Line::Task(it) => format!("  {}", it.t.id),
                Line::Group(name, count) => format!("  {name} {count}"),
                _ => "?".into(),
            })
            .collect()
    };
    let open = HashSet::from(["api".to_string()]);
    assert_eq!(says(sets(TaskGroup::Label, pool.clone(), &shown, &open)), ["api 2/4", "  a", "  b", "  Done 1", "  c", "ui 0/1", "No label 0/1"]);
    // Folded, a group is its one row.
    assert_eq!(says(sets(TaskGroup::Label, pool.clone(), &shown, &HashSet::new())), ["api 2/4", "ui 0/1", "No label 0/1"]);
    // By state the groups come in the board's order, and a group of done tasks has no Done heading.
    let open = HashSet::from(["Done".to_string()]);
    assert_eq!(says(sets(TaskGroup::State, pool, &shown, &open)), ["Todo 0/1", "In progress 0/1", "Blocked 0/1", "Done 2/2", "  c"]);
}

#[test]
fn many_finished_tasks_are_counted_and_only_rows_in_view_are_built() {
    // 5,000 rows, 20 in view: about 28 are built wherever the view is, and never past the end.
    let (first, last) = rows_in_view(100. * ROW, 20. * ROW, 5000);
    assert_eq!((first, last), (96, 124));
    assert_eq!(rows_in_view(0., 20. * ROW, 5000), (0, 24));
    assert_eq!(rows_in_view(4980. * ROW, 20. * ROW, 5000), (4976, 5000));
    assert_eq!(rows_in_view(0., 20. * ROW, 3), (0, 3));
    // Scrolled to row 220, then a shorter range leaves 20 rows: their end is built, not nothing.
    assert_eq!(rows_in_view(220. * ROW, 20. * ROW, 20), (0, 20));
    assert_eq!(rows_in_view(220. * ROW, 10. * ROW, 100), (86, 100));
}

#[test]
fn release_labels_that_would_overlap_merge_into_the_newest() {
    let width = label_width("v1.0.0", 0) + LABEL_GAP;
    // Apart: two labels. Close: one, and a third close to that one joins it too.
    assert_eq!(merge_labels(&[(10., "v1.0.0"), (10. + width, "v1.1.0")]), vec![vec![0], vec![1]]);
    assert_eq!(merge_labels(&[(10., "v1.0.0"), (10. + width - 1., "v1.1.0")]), vec![vec![0, 1]]);
    let more = label_width("v1.1.0", 1) + LABEL_GAP;
    let three = [(10., "v1.0.0"), (20., "v1.1.0"), (20. + more - 1., "v1.2.0"), (300., "v2.0.0")];
    assert_eq!(merge_labels(&three), vec![vec![0, 1, 2], vec![3]]);
    // A group's label grows with its "+N", and the next tag is measured against that.
    assert!(label_width("v1.1.0", 1) > label_width("v1.1.0", 0));
    assert!(merge_labels(&[]).is_empty());
}

#[test]
fn priority_does_not_make_ready_work_wait_for_a_timer_or_a_cycle() {
    let (mut tasks, _) = crate::live::tasks_from(&serde_json::json!({"tasks":[
        {"id":"later","state":"todo"},{"id":"ordinary","state":"todo"},{"id":"urgent","state":"todo"},
        {"id":"host","state":"todo","needs_host":"Needs local login"},{"id":"child","state":"todo","waits_on":"host"},
        {"id":"a","state":"todo","waits_on":"b"},{"id":"b","state":"todo","waits_on":"a"}
    ]}));
    for t in &mut tasks {
        match t.id.as_str() {
            "later" => t.more.not_before = Some(SystemTime::now() + std::time::Duration::from_secs(86400)),
            "urgent" => t.more.priority = "high".into(),
            _ => {}
        }
    }
    let p = Project { tasks: tasks.into(), ..Default::default() };
    let now = day_frac(SystemTime::now());
    let bars = plan(&p, p.tasks.iter().collect(), true, now, now, 0.1, 0.1, 0.01, &mut HashMap::new());
    assert_eq!(bars[..3].iter().map(|i| i.t.id.as_str()).collect::<Vec<_>>(), ["urgent", "ordinary", "later"]);
    assert!(bars[3..].iter().all(|i| matches!(i.kind, Kind::Plan { held: true, .. })));
}

#[test]
fn a_queued_task_starts_when_it_can_and_the_estimate_ignores_the_zoom() {
    let (mut tasks, _) = crate::live::tasks_from(&serde_json::json!({"tasks":[
        {"id":"first","state":"todo"},{"id":"second","state":"todo"},{"id":"third","state":"todo","waits_on":"first"},
        {"id":"timed","state":"todo"},{"id":"host","state":"todo","needs_host":"Needs local login"}
    ]}));
    let now = day_frac(SystemTime::now());
    let at = SystemTime::now() + std::time::Duration::from_secs(2 * 86400);
    tasks.iter_mut().find(|t| t.id == "timed").unwrap().more.not_before = Some(at);
    let p = Project { tasks: tasks.into(), ..Default::default() };
    // The same queue at two zooms: a bar is wider and the gaps longer when more days are shown.
    let near = plan(&p, p.tasks.iter().collect(), false, now, now + 0.002, 0.125, 0.125, 0.001, &mut HashMap::new());
    let far = plan(&p, p.tasks.iter().collect(), false, now, now + 0.2, 4.0, 0.125, 0.1, &mut HashMap::new());
    for (bars, from, slot, gap) in [(&near, now + 0.002, 0.125, 0.001), (&far, now + 0.2, 4.0, 0.1)] {
        let bar = |id: &str| bars.iter().find(|i| i.t.id == id).unwrap();
        assert_eq!(bars.iter().map(|i| i.t.id.as_str()).collect::<Vec<_>>(), ["first", "second", "third", "timed", "host"]);
        assert_eq!((bar("first").begin, bar("second").begin), (from, from), "ready tasks start together");
        // text: a test's message
        assert_eq!(bar("third").begin, bar("first").end + gap * 2.5, "a dependent starts after its dependency's bar");
        assert_eq!(bar("first").end, from + slot);
        assert_eq!(bar("timed").begin, day_frac(at), "a timed task starts at its time");
        assert_eq!(bar("host").begin, from, "a task that waits for a person has no date");
        assert!(matches!(bar("host").kind, Kind::Plan { held: true, .. }) && bar("host").due.is_none());
    }
    // Three tasks one after another, then the timed one from its time.
    let due = |bars: &[Item]| bars.iter().filter_map(|i| i.due).fold(0.0, f64::max);
    assert_eq!(due(&near), due(&far));
    assert_eq!(due(&near), day_frac(at) + 0.125);
    assert_eq!(near.iter().find(|i| i.t.id == "third").unwrap().due, Some(now + 3.0 * 0.125));
}

#[test]
fn a_task_in_progress_that_no_run_takes_is_listed_as_in_progress_not_todo() {
    let (tasks, _) = crate::live::tasks_from(&serde_json::json!({"tasks":[
        {"id":"started","state":"in_progress"},{"id":"next","state":"todo"},{"id":"later","state":"todo"}
    ]}));
    let p = Project { tasks: tasks.into(), ..Default::default() };
    let all: Vec<&Task> = p.tasks.iter().collect();
    let now = day_frac(SystemTime::now());
    let (taken, queued) = lanes(&p, &all, &[], now, now, 0.125, 0.125, 0.0);
    assert!(taken.is_empty());
    let ids = |items: &[Item]| items.iter().map(|i| i.t.id.clone()).collect::<Vec<_>>();
    let [(started, s, _), (todo, t, _)] = by_state(queued);
    assert_eq!((started, ids(&s)), ("In progress", vec!["started".to_string()]));
    assert_eq!((todo, ids(&t)), ("Todo", vec!["later".to_string(), "next".to_string()]));
    // With nothing left in progress the group is empty, and the chart draws no header for it.
    let waiting: Vec<&Task> = all.iter().copied().filter(|t| t.state == TaskState::Todo).collect();
    let (_, queued) = lanes(&p, &waiting, &[], now, now, 0.125, 0.125, 0.0);
    assert!(by_state(queued)[0].1.is_empty());
}

#[test]
fn the_queue_empties_figure_is_the_same_at_any_zoom() {
    let (tasks, _) = crate::live::tasks_from(&serde_json::json!({"tasks":[
        {"id":"first","state":"todo"},{"id":"second","state":"todo","waits_on":"first"},{"id":"host","state":"todo","needs_host":"Needs local login"}
    ]}));
    let p = Project { tasks: tasks.into(), ..Default::default() };
    let all: Vec<&Task> = p.tasks.iter().collect();
    let now = day_frac(SystemTime::now());
    let looping = [Run {
        id: "l".into(),
        project: p.name.clone(),
        kind: RunKind::Loop,
        name: "loop".into(),
        agent: String::new(),
        title: String::new(),
        step: String::new(),
        target: String::new(),
        started: None,
        tokens: None,
        cost: None,
        last: String::new(),
        progress: None,
        egress: String::new(),
        task: String::new(),
        peers: Vec::new(),
        load: Default::default(),
        loading: false,
    }];
    let end = |runs: &[Run], slot: f64, gap: f64| {
        let (lanes, _) = lanes(&p, &all, runs, now, now + gap * 2.0, slot, 0.125, gap);
        worked_end(lanes.iter().flat_map(|l| &l.1))
    };
    // The figure is the same with no gap and a bar as long as a task as at any zoom.
    assert_eq!(end(&looping, 0.125, 0.0), end(&looping, 4.0, 0.1));
    assert_eq!(end(&looping, 0.125, 0.0), Some(now + 2.0 * 0.125), "two tasks one after another; the one that waits for a person has no date");
    // Nothing runs: the queue keeps its planned slots but nothing empties it, so there is no time.
    assert_eq!(end(&[], 0.125, 0.0), None);
    let (_, queued) = lanes(&p, &all, &[], now, now, 0.125, 0.125, 0.0);
    assert!(queued.iter().any(|i| i.due.is_some()));
    // An agent on something else in another project does not work this one's queue.
    let elsewhere = [Run { project: "other".into(), ..looping[0].clone() }];
    assert_eq!(end(&elsewhere, 0.125, 0.0), None);
}

#[test]
fn every_blocked_period_is_a_wait_and_counts_toward_the_share() {
    let (tasks, _) = crate::live::tasks_from(&serde_json::json!({"tasks":[
        {"id":"asked-twice","state":"blocked","decisions":[{"question":"a","answered":true},{"question":"b","answered":false}],
         "standing":{"section":"needs_you","since":"2026-12-11T12:00:00Z"},"updated_at":"2026-12-11T13:00:00Z",
         "blocked_periods":[{"question":1,"since":"2026-12-10T08:00:00Z","until":"2026-12-10T14:00:00Z"},{"question":2,"since":"2026-12-11T12:00:00Z"}]},
        {"id":"answered","state":"todo","blocked_periods":[{"question":1,"since":"2026-12-10T08:00:00Z","until":"2026-12-10T14:00:00Z"}]},
        {"id":"all-answered","state":"blocked","decisions":[{"question":"a","answered":true}],
         "blocked_periods":[{"question":1,"since":"2026-12-10T08:00:00Z","until":"2026-12-10T14:00:00Z"},{"question":1,"since":"2026-12-11T12:00:00Z"}]},
        {"id":"blocked-before-periods","state":"blocked","decisions":[{"question":"a","answered":false}],
         "standing":{"section":"needs_you","since":"2026-12-11T18:00:00Z"}},
        {"id":"never-blocked","state":"in_progress"}
    ]}));
    let task = |id: &str| tasks.iter().find(|t| t.id == id).unwrap();
    let day = |at: &str| day_frac(parse_time(at).unwrap());
    let now = day("2026-12-12T00:00:00Z");
    let first = (day("2026-12-10T08:00:00Z"), day("2026-12-10T14:00:00Z"));
    // A closed and an open period: the open one runs to now from its own start.
    assert_eq!(waits(task("asked-twice"), now), (vec![first], Some((day("2026-12-11T12:00:00Z"), now))));
    // Only the part of a wait inside the chart counts.
    // Answered and back in the queue: the past wait is drawn and still counts.
    assert_eq!(waits(task("answered"), now), (vec![first], None));
    // Every question answered: the open period is drawn, but only the past wait was for the person.
    assert_eq!(waits(task("all-answered"), now).1, Some((day("2026-12-11T12:00:00Z"), now)));
    // Blocked before coop recorded periods: the current wait from its standing, as before.
    assert_eq!(waits(task("blocked-before-periods"), now), (vec![], Some((day("2026-12-11T18:00:00Z"), now))));
    assert_eq!(waits(task("never-blocked"), now), (vec![], None));
}

#[cfg(test)]
fn timeline_commit(sha: &str, at: SystemTime) -> Shipped {
    Shipped {
        also: Vec::new(),
        sha: sha.into(),
        project: "p".into(),
        at,
        subject: sha.into(),
        task: "t".into(),
        files: 0,
        added: 0,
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
fn done_uses_the_latest_landing_until_the_queue_records_completion() {
    let (tasks, _) = crate::live::tasks_from(&serde_json::json!({"tasks":[
        {"id":"2026-12-01-older","state":"done"},
        {"id":"2026-12-02-newer","state":"done","state_periods":[{"state":"done","since":"2026-12-03T10:00:00Z"}]}
    ]}));
    let p = Project { tasks: tasks.into(), ..Default::default() };
    let written = parse_time("2026-12-01T12:00:00Z").unwrap();
    let landed = parse_time("2026-12-03T11:00:00Z").unwrap();
    let a = Shipped { landed: Some(Landed::Main(landed)), ..timeline_commit("a", written) };
    let b = timeline_commit("b", parse_time("2026-12-02T12:00:00Z").unwrap());
    let mut rows: Vec<_> = p
        .tasks
        .iter()
        .map(|t| {
            let filed = filed_of(t).unwrap();
            let end = day_frac(closed_at(t, &[&b, &a]).unwrap());
            Item { p: &p, t, filed, begin: filed, end, due: None, kind: Kind::Done }
        })
        .collect();
    rows.sort_by(newest_done_first);
    assert_eq!(rows[0].t.id, "2026-12-01-older");
    assert_eq!(rows[0].end, day_frac(landed));
    assert_eq!(rows[1].end, day_frac(parse_time("2026-12-03T10:00:00Z").unwrap()));
}

#[test]
fn commit_marks_too_close_to_point_at_one_share_one_target_listing_each_commit() {
    let at = SystemTime::now();
    let c = |sha: &str| timeline_commit(sha, at);
    let (a, b, d, e) = (c("a"), c("b"), c("d"), c("e"));
    // a's mark and b's ring overlap, and b's mark is 9 points from that: one run of a and b. d's
    // mark alone, 10 points on, and e's ring and mark far apart: a run each.
    let marks = [
        (Some(100.), None, false, &a),
        (Some(113.), Some(104.), false, &b),
        (Some(123.), None, false, &d),
        (Some(300.), Some(200.), false, &e),
    ];
    assert_eq!(stacks(&marks), vec![(100., 113., vec![0, 1]), (123., 123., vec![2]), (200., 200., vec![3]), (300., 300., vec![3])]);
    assert!(stacks(&[]).is_empty());
}

#[test]
fn every_bar_says_its_state_its_dates_and_its_agent() {
    let (tasks, _) = crate::live::tasks_from(&serde_json::json!({"tasks":[
        {"id":"2026-12-01-shipped","state":"done"},{"id":"2026-12-02-asks","state":"blocked"},{"id":"2026-12-03-next","state":"todo"}
    ]}));
    let p = Project { tasks: tasks.into(), ..Default::default() };
    let now = day_of("2026-12-04").unwrap() as f64 + 0.5;
    let item = |id: &str, kind: Kind, end: f64, due: Option<f64>| {
        let t = p.tasks.iter().find(|t| t.id == id).unwrap();
        Item { p: &p, t, filed: filed_of(t).unwrap(), begin: filed_of(t).unwrap(), end, due, kind }
    };
    let done = item("2026-12-01-shipped", Kind::Done, day_of("2026-12-02").unwrap() as f64 + 0.25, None);
    let stage = crate::history::Seg {
        phase: crate::history::Phase::Work,
        stage: "work".into(),
        begin: 0.0,
        end: 0.0,
        ok: true,
        agent: "claude:fable".into(),
        cost: 0.0,
        tokens: 0,
        sent_back: false,
        task: None,
    };
    let says = span_facts(&done, now, None, None, Some(&[stage])).0.lines();
    assert_eq!(says, ["Done", "Filed Dec 1", "Closed Dec 2 06:00", "In progress not recorded", "Agent claude:fable"]);
    let blocked = item("2026-12-02-asks", Kind::Blocked, now, None);
    assert_eq!(span_facts(&blocked, now, None, None, None).0.lines()[..1], ["Blocked"]);
    let next = item("2026-12-03-next", Kind::Plan { order: 1, held: false, led: true }, now + 0.1, Some(now + 0.25));
    let says = span_facts(&next, now, None, None, None).0.lines();
    assert_eq!(says, ["Queued, number 2 in line", "Filed Dec 3", "Expected done about 18:00"]);
}

#[test]
fn status_durations_sum_repeated_claims_and_exclude_waits() {
    let (tasks, _) = crate::live::tasks_from(&serde_json::json!({"tasks":[
        {"id":"2026-12-01-work", "state":"done", "state_periods":[
            {"state":"todo","filed":true,"since":"2026-12-01T08:00:00Z","until":"2026-12-01T09:00:00Z"},
            {"state":"in_progress","since":"2026-12-01T09:00:00Z","until":"2026-12-01T09:15:00Z"},
            {"state":"blocked","since":"2026-12-01T09:15:00Z","until":"2026-12-01T11:15:00Z"},
            {"state":"in_progress","since":"2026-12-01T11:15:00Z","until":"2026-12-01T11:25:00Z"},
            {"state":"done","since":"2026-12-01T11:25:00Z"}
        ]}
    ]}));
    let t = &tasks[0];
    let now = day_frac(parse_time("2026-12-03T00:00:00Z").unwrap());
    let periods = intervals(t, now);
    assert_eq!(periods.len(), 4);
    assert_eq!(duration_in(&periods, TaskState::InProgress).as_deref(), Some("25m"));
    assert_eq!(duration_in(&periods, TaskState::Blocked).as_deref(), Some("2h"));
    assert_eq!(current_since(t), parse_time("2026-12-01T11:25:00Z"));
}

#[cfg(test)]
mod part_tests {
    #[test]
    fn left_and_right_step_over_a_bars_parts_and_back_to_the_bar() {
        assert_eq!(super::part_step(None, 3, 1), Some(0));
        assert_eq!(super::part_step(Some(0), 3, 1), Some(1));
        assert_eq!(super::part_step(Some(2), 3, 1), None, "past the last part is the whole bar again");
        assert_eq!(super::part_step(None, 3, -1), Some(2));
        assert_eq!(super::part_step(Some(0), 3, -1), None);
        assert_eq!(super::part_step(None, 0, 1), None, "a bar with no parts stays the bar");
    }
}
