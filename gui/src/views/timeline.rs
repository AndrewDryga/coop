//! The Tasks page as a Gantt chart. The past is what happened: a task is drawn from the day it
//! was filed to the moment it closed, or to now while it is open. The future is the queue: each
//! task that has not started is drawn in the order it will be taken, after the task it waits
//! on. Tasks an agent holds sit under that agent's loop, fork or session.
//!
//! The chart pans and zooms: a scroll or a drag over it moves through time, and a scroll with
//! Command held zooms about the pointer. Over the titles a scroll moves through the rows.

use std::collections::HashMap;
use std::time::SystemTime;

use gpui::{
    Context, Div, FontWeight, MouseButton, MouseDownEvent, MouseMoveEvent, MouseUpEvent, ScrollEvent, SharedString, canvas, div,
    linear_color_stop, linear_gradient, point, prelude::*, px,
};

use super::tasks::{proof, state_color};
use crate::charts;
use crate::model::*;
use crate::theme::{self, alpha};
use crate::ui::*;

/// The most finished tasks a project lists at once, of those in the window.
const CLOSED_SHOWN: usize = 40;
const ROW: f32 = 36.;
/// How much of the chart lies past now, as a share of the days before it.
const AHEAD: f64 = 0.6;
/// The widest and narrowest the chart zooms: days before now.
const SPAN: (f64, f64) = (0.2, 180.0);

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

struct Item<'a> {
    p: &'a Project,
    t: &'a Task,
    /// The day it was filed.
    filed: f64,
    /// Where its bar starts and ends.
    begin: f64,
    end: f64,
    kind: Kind,
}

enum Line<'a> {
    Head(&'a Project, usize, usize),
    /// A loop, fork or session and the tasks it holds.
    Run(&'a Run, usize),
    /// The rest of a project, by what they wait for.
    Group(&'static str, usize),
    Task(Item<'a>),
}

/// A day's filing time is not recorded, only its date: a task is drawn from that morning.
fn filed_of(t: &Task) -> Option<f64> {
    day_of(t.date()).map(|d| d as f64 + 0.375)
}

/// The days before now the chart shows.
pub fn span(shell: &Shell) -> f64 {
    (shell.timeline_days.max(1) as f64 * shell.timeline_scale).clamp(SPAN.0, SPAN.1)
}

/// Places the tasks of one queue after `from`, in the order a loop takes them: one at a time,
/// passing over a task whose blocker has not finished. `ends` is when each open task of the
/// project ends and whether it is stuck behind a person; the placed tasks are added to it.
fn plan<'a>(
    p: &'a Project,
    queue: Vec<&'a Task>,
    led: bool,
    from: f64,
    slot: f64,
    gap: f64,
    ends: &mut HashMap<String, (f64, bool)>,
) -> Vec<Item<'a>> {
    let mut placed: Vec<Item> = Vec::new();
    let mut held: Vec<&Task> = Vec::new();
    let mut waiting = queue;
    waiting.sort_by_key(|t| t.priority_order());
    let mut cursor = from;
    while !waiting.is_empty() {
        // A high-priority task scheduled for tomorrow must not delay a
        // ready task today. Equal start times keep priority and queue order.
        let mut next: Option<(usize, f64)> = None;
        for (index, t) in waiting.iter().enumerate() {
            if t.more.needs_host.is_some() {
                continue;
            }
            let mut begin = cursor;
            if let Some(on) = &t.more.waits_on {
                // Completed dependencies are cleared at ingestion. A missing
                // or blocked dependency cannot supply an estimated start.
                let Some(&(end, false)) = ends.get(on) else { continue };
                begin = begin.max(end + gap * 2.5);
            }
            if let Some(at) = t.more.not_before {
                begin = begin.max(day_frac(at));
            }
            if next.is_none_or(|(_, best)| begin < best) {
                next = Some((index, begin));
                if begin == cursor {
                    break;
                }
            }
        }
        let Some((index, begin)) = next else {
            held = waiting;
            break;
        };
        let t = waiting.remove(index);
        ends.insert(t.id.clone(), (begin + slot, false));
        placed.push(Item {
            p,
            t,
            filed: filed_of(t).unwrap_or(begin),
            begin,
            end: begin + slot,
            kind: Kind::Plan { order: placed.len(), held: false, led },
        });
        cursor = cursor.max(begin + slot + gap);
    }
    // What a blocked task holds back comes last: nothing takes it until a person answers.
    for t in held {
        ends.insert(t.id.clone(), (cursor + slot, true));
        placed.push(Item {
            p,
            t,
            filed: filed_of(t).unwrap_or(cursor),
            begin: cursor,
            end: cursor + slot,
            kind: Kind::Plan { order: placed.len(), held: true, led },
        });
        cursor += slot + gap;
    }
    placed
}

fn open_item<'a>(p: &'a Project, t: &'a Task, now: f64) -> Item<'a> {
    let filed = filed_of(t).unwrap_or(now).min(now - 0.01);
    Item { p, t, filed, begin: filed, end: now, kind: if t.state == TaskState::Blocked { Kind::Blocked } else { Kind::Open } }
}

/// The button that returns the timeline to now. Its arrow points to the side now is on.
impl Shell {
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
            let now = day_frac(SystemTime::now());
            let at = (f32::from(ev.position.x - area.origin.x) / width) as f64;
            let under = now - old + self.timeline_pan + at * old * (1.0 + AHEAD);
            let new = (old * (-(dy as f64) * 0.004).exp()).clamp(SPAN.0, SPAN.1);
            self.timeline_scale = new / self.timeline_days.max(1) as f64;
            self.timeline_pan = under - at * new * (1.0 + AHEAD) - now + new;
        } else {
            self.timeline_pan = (self.timeline_pan - dx as f64 / width as f64 * old * (1.0 + AHEAD)).clamp(-720.0, 720.0);
        }
        cx.stop_propagation();
        cx.notify();
    }

    fn timeline_press(&mut self, ev: &MouseDownEvent) {
        self.timeline_moved = false;
        if ev.position.x >= self.timeline_box.get().origin.x {
            self.timeline_drag = Some((ev.position, self.timeline_pan, self.scroll("timeline").handle.offset()));
        }
    }

    /// A drag moves the chart with the pointer: through time sideways, through the rows up and down.
    fn timeline_move(&mut self, ev: &MouseMoveEvent, cx: &mut Context<Self>) {
        let Some((from, pan, rows)) = self.timeline_drag else { return };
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
        let handle = self.scroll("timeline").handle;
        let lowest = -handle.max_offset().y;
        handle.set_offset(point(rows.x, (rows.y + px(dy)).clamp(lowest.min(px(0.)), px(0.))));
        cx.notify();
    }
}

pub fn render(shell: &Shell, w: &World, projects: &[&Project], shown: &[(&Project, &Task)], cx: &mut Context<Shell>) -> Div {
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
    let slot = (3.0 / 24.0f64).max(46.0 * total / width as f64);
    let gap = 8.0 * total / width as f64;

    // A project may have years of archived cards. Index the newest closing
    // commit once, before deciding which bars fall inside the visible dates.
    let mut closed_at = HashMap::new();
    for c in &w.shipped {
        closed_at.entry((c.project.as_str(), c.task.as_str())).or_insert(c.at);
    }
    let mut lines: Vec<Line> = Vec::new();
    for p in projects {
        let visible: std::collections::HashSet<&str> =
            shown.iter().filter(|(q, t)| q.name == p.name && !t.more.backlog).map(|(_, t)| t.id.as_str()).collect();
        if visible.is_empty() {
            continue;
        }
        // A filter hides rows, never the work ahead of them.
        let all: Vec<_> = p.tasks.iter().filter(|t| t.state != TaskState::Done || visible.contains(t.id.as_str())).collect();
        let shown = |item: &Item| visible.contains(item.t.id.as_str());
        // When each open task ends, and whether it is stuck behind a person.
        let mut ends: HashMap<String, (f64, bool)> = p
            .tasks
            .iter()
            .filter(|t| matches!(t.state, TaskState::Blocked | TaskState::InProgress))
            .map(|t| (t.id.clone(), (now, t.state == TaskState::Blocked || t.more.needs_host.is_some())))
            .collect();
        let mut body: Vec<Line> = Vec::new();
        let mut taken: Vec<String> = Vec::new();
        // The project's own loop takes the queue; a fork takes the tasks it was given.
        let mut queue_taken = false;
        for r in w.runs.iter().filter(|r| r.project == p.name) {
            let fork = r.name.strip_prefix("fork ");
            let mine =
                |t: &Task| t.run(&p.name, &w.runs).is_some_and(|held| held.id == r.id) || (fork.is_some() && t.fork.as_deref() == fork);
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
            items.extend(plan(p, queue, true, now + gap * 2.0, slot, gap, &mut ends));
            taken.extend(items.iter().map(|i| i.t.id.clone()));
            items.retain(shown);
            if items.is_empty() {
                continue;
            }
            body.push(Line::Run(r, items.len()));
            body.extend(items.into_iter().map(Line::Task));
        }
        let rest: Vec<&Task> = all.iter().copied().filter(|t| !taken.contains(&t.id)).collect();
        let mut queued: Vec<Item> =
            rest.iter().copied().filter(|t| t.state == TaskState::InProgress).map(|t| open_item(p, t, now)).collect();
        queued.extend(plan(
            p,
            rest.iter().copied().filter(|t| t.state == TaskState::Todo).collect(),
            false,
            now + gap * 2.0,
            slot,
            gap,
            &mut ends,
        ));
        let blocked: Vec<Item> = rest.iter().copied().filter(|t| t.state == TaskState::Blocked).map(|t| open_item(p, t, now)).collect();
        let mut done: Vec<Item> = rest
            .iter()
            .copied()
            .filter(|t| t.state == TaskState::Done)
            .filter_map(|t| {
                let closed = closed_at.get(&(p.name.as_str(), t.id.as_str())).copied().or(t.more.changed).map(day_frac)?;
                // The id gives only the day a task was filed, and the chart puts that at mid-morning.
                // A task closed earlier that day was filed before it closed, never after.
                let filed = filed_of(t)?.min(closed - 0.02);
                Some(Item { p, t, filed, begin: filed, end: closed, kind: Kind::Done })
            })
            .collect();
        // The finished tasks are the ones whose bars are in the window, so moving back in
        // time brings up older ones.
        done.retain(|i| i.end >= start && i.begin <= start + total);
        done.sort_by(|a, b| b.end.total_cmp(&a.end).then(a.t.id.cmp(&b.t.id)));
        done.truncate(CLOSED_SHOWN);
        for (name, mut items) in [("Queue", queued), ("Blocked", blocked), ("Done", done)] {
            items.retain(shown);
            if !items.is_empty() {
                body.push(Line::Group(name, items.len()));
                body.extend(items.into_iter().map(Line::Task));
            }
        }
        if body.is_empty() {
            continue;
        }
        let open = all.iter().filter(|t| visible.contains(t.id.as_str()) && t.state != TaskState::Done).count();
        let live = all
            .iter()
            .filter(|t| {
                visible.contains(t.id.as_str()) && t.state != TaskState::Done && (t.run(&p.name, &w.runs).is_some() || t.worker.is_some())
            })
            .count();
        lines.push(Line::Head(p, open, live));
        lines.extend(body);
    }
    if lines.is_empty() {
        return div().flex_1().child(empty("Nothing in this window", ""));
    }

    // Where each task's bar sits, to draw an arrow from a task to the one that waits on it.
    let mut bars: HashMap<(&str, &str), (usize, f32, f32, Kind)> = HashMap::new();
    for (i, line) in lines.iter().enumerate() {
        if let Line::Task(it) = line {
            bars.insert((it.p.name.as_str(), it.t.id.as_str()), (i, x(it.begin), x(it.end), it.kind));
        }
    }
    let selected = shell.task.clone();
    let mut joins: Vec<charts::Join> = Vec::new();
    for line in &lines {
        let Line::Task(it) = line else { continue };
        let Some(on) = it.t.more.waits_on.as_deref() else { continue };
        let (Some(me), Some(other)) = (bars.get(&(it.p.name.as_str(), it.t.id.as_str())), bars.get(&(it.p.name.as_str(), on))) else {
            continue;
        };
        // A blocker that closed holds nothing back any more.
        if other.3 == Kind::Done || it.kind == Kind::Done {
            continue;
        }
        let picked = selected.as_ref().is_some_and(|(project, id)| *project == it.p.name && (*id == it.t.id || id == on));
        let color = match (other.3, it.kind) {
            (Kind::Blocked, _) | (_, Kind::Plan { held: true, .. }) => alpha(theme::amber(), if picked { 1.0 } else { 0.75 }),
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

    let area_cell = shell.timeline_box.clone();
    let axis = div()
        .id("timeline-axis")
        .h(px(30.))
        .flex_none()
        .flex()
        .border_b_1()
        .border_color(theme::rule())
        .on_scroll(cx.listener(|this, ev: &ScrollEvent, _, cx| this.timeline_wheel(ev, cx)))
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
                .children(ticks.iter().filter(|t| !t.1.is_empty()).map(|(at, label, _, major)| {
                    div()
                        .absolute()
                        .top(px(7.))
                        .left(px(x(*at)))
                        .pl(px(6.))
                        .text_size(px(11.))
                        .text_color(if *major { theme::muted() } else { alpha(theme::muted(), 0.6) })
                        .whitespace_nowrap()
                        .child(label.clone())
                }))
                // The Now mark stays at the edge it was scrolled past, with an arrow, and a click on
                // it brings the chart back to now.
                .child({
                    let at = x(now) - 17.;
                    let (off_left, off_right) = (at < 2., width > 60. && at > width - 44.);
                    action("timeline-now")
                        .absolute()
                        .top(px(5.))
                        .left(px(if off_left {
                            2.
                        } else if off_right {
                            width - 56.
                        } else {
                            at
                        }))
                        .h(px(18.))
                        .px(px(6.))
                        .flex()
                        .items_center()
                        .gap(px(3.))
                        .rounded(px(9.))
                        .bg(theme::cyan())
                        .text_size(px(10.5))
                        .font_weight(FontWeight::SEMIBOLD)
                        .text_color(theme::bg())
                        .occlude()
                        .when(off_left, |d| d.child(icon("arrow-left", 10., theme::bg())))
                        .child("Now")
                        .when(off_right, |d| d.child(icon("arrow", 10., theme::bg())))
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
            under = under.child(div().absolute().top_0().bottom_0().left(px(x(*at))).w(px(x(*at + 1.0) - x(*at))).bg(theme::white(0.018)));
        }
        under = under.child(div().absolute().top_0().bottom_0().left(px(x(*at))).w(px(1.)).bg(theme::white(if *major {
            0.055
        } else {
            0.022
        })));
    }
    under = under
        .child(div().absolute().top_0().bottom_0().left(px(x(now))).w(px(1.5)).bg(alpha(theme::cyan(), 0.55)))
        .child(charts::joins(joins, ROW).absolute().size_full());

    // What a run, a group or a bar says sits just past now, or at the chart's left edge when
    // now is off to the left.
    let pinned = (x(now) + 14.).clamp(10., (width - 240.).max(10.));
    let rows = lines.into_iter().enumerate().map(|(i, line)| match line {
        Line::Head(p, open, live) => div()
            .id(("timeline-head", i))
            .h(px(ROW))
            .flex_none()
            .flex()
            .items_center()
            .gap(px(8.))
            .px(px(4.))
            .child(div().size(px(7.)).rounded(px(4.)).bg(theme::amber()))
            .child(div().font_weight(FontWeight::SEMIBOLD).text_color(theme::text()).child(p.name.clone()))
            .child(div().text_size(px(12.)).text_color(theme::muted()).child(format!("{open} open")))
            .when(live > 0, |d| d.child(div().text_size(px(12.)).text_color(theme::success()).child(format!("{live} running")))),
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
                        .pl(px(17.))
                        .pr(px(14.))
                        .flex()
                        .items_center()
                        .gap(px(7.))
                        .child(agent_icon(&r.agent, r.kind, 13., theme::text()))
                        .child(
                            div()
                                .min_w_0()
                                .truncate()
                                .text_size(px(12.5))
                                .font_weight(FontWeight::SEMIBOLD)
                                .text_color(theme::text())
                                .child(name),
                        )
                        .child(num(count.to_string()).text_size(px(11.5)).text_color(theme::muted()))
                        .child(div().flex_1())
                        .when_some(r.started, |d, at| d.child(num(fmt_dur(elapsed(at))).text_size(px(11.5)).text_color(theme::success()))),
                )
                .child(
                    div().relative().flex_1().h_full().overflow_hidden().child(
                        // Who works and at which step, ending at now; from the chart's edge when now is too near it.
                        div()
                            .absolute()
                            .top(px(7.))
                            .map(|d| if x(now) > 380. { d.left_0().w(px(x(now) - 12.)).flex().justify_end() } else { d.left(px(pinned)) })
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
            .pb(px(7.))
            .pl(px(19.))
            .gap(px(7.))
            .text_size(px(11.5))
            .child(div().font_weight(FontWeight::SEMIBOLD).text_color(theme::muted()).child(name))
            .child(num(count.to_string()).text_color(alpha(theme::muted(), 0.7))),
        Line::Task(it) => {
            let (p, t) = (it.p, it.t);
            let run = t.run(&p.name, &w.runs);
            let working = t.worker.is_some() || run.is_some();
            let stuck = t.stuck(working);
            let done = it.kind == Kind::Done;
            let held = matches!(it.kind, Kind::Plan { held: true, .. });
            let color = if stuck.is_some() || held { theme::amber() } else { state_color(t.state) };
            let (left, right) = (x(it.begin).clamp(-12., width + 12.), x(it.end).clamp(-12., width + 12.));
            let cut = x(it.begin) < 0.0;
            let on = selected.as_ref().is_some_and(|(project, id)| *project == p.name && *id == t.id);
            let (project, id) = (p.name.clone(), t.id.clone());
            // What the bar says about itself, to its right.
            let says: Div = {
                let line = div().flex().items_center().gap(px(5.)).text_size(px(11.5)).whitespace_nowrap();
                match it.kind {
                    _ if t.more.needs_host.is_some() => {
                        line.text_color(theme::amber()).child(icon("alert", 12., theme::amber())).child("Needs a host session")
                    }
                    Kind::Plan { held: true, .. } => {
                        line.text_color(theme::amber()).child(icon("ban", 12., theme::amber())).child("Waiting on a dependency")
                    }
                    Kind::Plan { order, led, .. } => {
                        let after = t
                            .more
                            .waits_on
                            .as_deref()
                            .and_then(|on| p.find_task(on))
                            .filter(|b| b.state != TaskState::Done)
                            .map(|b| b.title.clone());
                        let days = (now - it.filed).floor() as i64;
                        line.text_color(theme::muted()).map(|d| match (after, t.waits.clone()) {
                            (Some(title), _) => d
                                .child(icon("clock", 12., theme::muted()))
                                .child(div().max_w(px(220.)).truncate().child(format!("After {title}"))),
                            (None, Some(what)) => d.child(icon("clock", 12., theme::muted())).child(format!("Waits {what}")),
                            (None, None) if led && order == 0 => d.text_color(theme::body()).child("Next"),
                            (None, None) => d.child(if days < 1 { "Queued today".to_string() } else { format!("Queued {days}d") }),
                        })
                    }
                    Kind::Blocked => line
                        .text_color(theme::amber())
                        .child(icon(if t.needs_answer { "question" } else { "ban" }, 12., theme::amber()))
                        .child(if t.needs_answer { "Needs your answer" } else { "Blocked" }),
                    Kind::Done => {
                        let c = proof(w, &p.name, t);
                        line.text_color(theme::muted())
                            .when_some(c, |d, c| {
                                d.child(icon("commit", 12., theme::success()))
                                    .child(div().text_color(theme::success()).child(format!("+{}", c.added)))
                                    .child(div().text_color(theme::danger()).child(format!("−{}", c.removed)))
                            })
                            .when_some(t.more.cost, |d, cost| d.child(num(format!("${cost:.2}"))))
                    }
                    Kind::Open => match stuck.clone() {
                        Some(why) => line.text_color(theme::amber()).child(icon("alert", 12., theme::amber())).child(why),
                        None if working => {
                            let agent = run
                                .map(|r| r.agent.clone())
                                .filter(|a| !a.is_empty())
                                .or_else(|| t.worker.as_ref().map(|who| who.split(" · ").next().unwrap_or("").to_string()))
                                .unwrap_or_default();
                            let stage = run.map(|r| r.step.clone()).filter(|s| !s.is_empty());
                            let since = run.and_then(|r| r.started).map(|at| fmt_dur(elapsed(at)));
                            line.text_color(theme::success())
                                .child(agent_icon(&agent, RunKind::Loop, 12., theme::text()))
                                .child(div().text_color(theme::text()).child(agent))
                                .when_some(stage, |d, s| d.child(s))
                                .when_some(since, |d, s| d.child(num(s)))
                        }
                        None => line.text_color(theme::muted()).child("In progress"),
                    },
                }
            };
            // The part of the bar an agent is on right now.
            let live = run.filter(|_| it.kind == Kind::Open).and_then(|r| r.started).map(|at| (x(day_frac(at)).clamp(left, right), right));
            let bar = div().absolute().top(px(11.)).h(px(14.)).left(px(left)).w(px((right - left).max(5.))).rounded(px(5.));
            action(("timeline-row", i))
                .h(px(ROW))
                .flex_none()
                .flex()
                .items_center()
                .rounded(px(7.))
                .when(on, |d| d.bg(alpha(theme::cyan(), 0.08)))
                .hover(|s| s.bg(theme::white(0.04)))
                .on_click(cx.listener(move |this, _, _, cx| {
                    // The end of a drag over the chart is not a click on the row under it.
                    if !std::mem::take(&mut this.timeline_moved) {
                        this.open_task(&project, &id, cx)
                    }
                }))
                .child(
                    div()
                        .w(px(titles))
                        .flex_none()
                        .pl(px(19.))
                        .pr(px(14.))
                        .flex()
                        .items_center()
                        .gap(px(8.))
                        .child(div().size(px(6.)).flex_none().rounded(px(3.)).bg(color))
                        .child(
                            div()
                                .flex_1()
                                .min_w_0()
                                .truncate()
                                .text_size(px(13.))
                                .text_color(if done { theme::muted() } else { theme::text() })
                                .child(t.title.clone()),
                        )
                        .when(t.total > 0 && !done, |d| {
                            d.child(num(format!("{}/{}", t.done, t.total)).flex_none().text_size(px(11.)).text_color(theme::muted()))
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
                                                .text_size(px(10.))
                                                .line_height(px(12.))
                                                .text_color(alpha(color, 0.9)),
                                        ),
                                ),
                            _ => d.child(bar.when(cut, |d| d.rounded_l(px(0.))).bg(linear_gradient(
                                90.,
                                linear_color_stop(alpha(color, if cut { 0.04 } else { 0.14 }), 0.),
                                linear_color_stop(alpha(color, if done { 0.30 } else { 0.42 }), 1.),
                            ))),
                        })
                        .when(done, |d| {
                            d.child(div().absolute().top(px(14.5)).left(px(right - 4.)).size(px(7.)).rounded(px(4.)).bg(theme::success()))
                        })
                        .when_some(live, |d, (from, to)| {
                            d.child(div().absolute().top(px(11.)).h(px(14.)).left(px(from)).w(px((to - from).max(8.))).rounded(px(5.)).bg(
                                linear_gradient(
                                    90.,
                                    linear_color_stop(alpha(theme::success(), 0.55), 0.),
                                    linear_color_stop(theme::success(), 1.),
                                ),
                            ))
                            .child(
                                div()
                                    .absolute()
                                    .top(px(9.))
                                    .left(px(to - 9.))
                                    .child(charts::pulse(theme::success(), i as f32 * 0.31).size(px(18.))),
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
                                .h(px(18.))
                                .flex()
                                .items_center()
                                .child(says),
                        ),
                )
        }
    });

    div().flex_1().min_h_0().flex().flex_col().child(
        div()
            .id("timeline-chart")
            .flex_1()
            .min_h_0()
            .flex()
            .flex_col()
            .on_mouse_down(MouseButton::Left, cx.listener(|this, ev: &MouseDownEvent, _, _| this.timeline_press(ev)))
            .on_mouse_move(cx.listener(|this, ev: &MouseMoveEvent, _, cx| this.timeline_move(ev, cx)))
            .on_mouse_up(MouseButton::Left, cx.listener(|this, _: &MouseUpEvent, _, _| this.timeline_drag = None))
            .child(axis)
            .child(
                div()
                    .id("timeline")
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
                            .pb(px(24.))
                            .on_scroll(cx.listener(|this, ev: &ScrollEvent, _, cx| this.timeline_wheel(ev, cx)))
                            .child(under)
                            .children(rows),
                    )
                    .scrolled(&shell.scroll("timeline")),
            ),
    )
}

/// The ranges the timeline offers, as (label, days).
pub const RANGES: [(&str, u32); 3] = [("24h", 1), ("7d", 7), ("30d", 30)];

/// A range's chip id.
pub fn range_id(days: u32) -> SharedString {
    SharedString::from(format!("range-{days}"))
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
    let bars = plan(&p, p.tasks.iter().collect(), true, day_frac(SystemTime::now()), 0.1, 0.01, &mut HashMap::new());
    assert_eq!(bars[..3].iter().map(|i| i.t.id.as_str()).collect::<Vec<_>>(), ["urgent", "ordinary", "later"]);
    assert!(bars[3..].iter().all(|i| matches!(i.kind, Kind::Plan { held: true, .. })));
}
