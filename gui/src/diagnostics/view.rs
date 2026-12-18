use super::{Entry, LOG, Source};
use crate::{
    input::{Nudge, TextInput},
    model::{clock, fmt_ago, iso_day, local_day},
    theme,
    ui::*,
};
use gpui::{ClipboardItem, Context, Div, Entity, FontWeight, UniformListScrollHandle, div, prelude::*, px, uniform_list};
use std::{
    collections::VecDeque,
    sync::Arc,
    time::{Duration, UNIX_EPOCH},
};

#[derive(Clone, Copy, PartialEq, Eq)]
enum Filter {
    Activity,
    Failures,
    Warnings,
    Steps,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Order {
    Recent,
    Oldest,
    Longest,
    Shortest,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Outcome {
    Failed,
    Warning,
    Done,
    Info,
}

impl Entry {
    fn time(&self) -> std::time::SystemTime {
        UNIX_EPOCH.checked_add(Duration::from_secs(self.at)).unwrap_or(UNIX_EPOCH)
    }

    fn timestamp(&self) -> String {
        let at = self.time();
        format!("{} {}", iso_day(local_day(at)), clock(at))
    }

    fn look(&self) -> (&'static str, gpui::Hsla) {
        match self.outcome() {
            Outcome::Failed => ("x-circle", theme::danger()),
            Outcome::Warning => ("alert", theme::warning()),
            Outcome::Done => ("check-circle", theme::success()),
            Outcome::Info => ("ring", theme::muted()),
        }
    }

    // The final phase and the startup total share the same outcome. Only the
    // total belongs in the activity and failure counts.
    fn is_phase(&self) -> bool {
        self.detail == "Step finished"
            || (self.step != "Agent startup" && matches!(self.detail.as_str(), "Ready" | "Stopped" | "Startup failed" | "Failed"))
    }

    fn outcome(&self) -> Outcome {
        let detail = self.detail.as_str();
        if detail.starts_with("Failed") || detail.contains("failed") || detail.contains("error") {
            Outcome::Failed
        } else if ["High", "No output", "Incomplete", "Helper unavailable"].iter().any(|s| detail.starts_with(s)) {
            Outcome::Warning
        } else if matches!(detail, "Ready" | "Normal" | "Confirmed" | "Finished" | "Step finished") {
            Outcome::Done
        } else {
            Outcome::Info
        }
    }

    fn matches(&self, query: &str) -> bool {
        query.is_empty() || [&self.step, &self.project, &self.detail].iter().any(|field| field.to_lowercase().contains(query))
    }

    fn duration(&self) -> String {
        match self.seconds {
            s if s <= 0. => "—".into(),
            s if s < 0.001 => "<1 ms".into(),
            s if s < 1. => format!("{:.0} ms", s * 1000.),
            s => format!("{s:.2}s"),
        }
    }
}

pub struct View {
    pub open: bool,
    filter: Filter,
    pub(crate) search: Entity<TextInput>,
    query: String,
    order: Order,
    expanded: Option<usize>,
    selected: Option<usize>,
    scroll: UniformListScrollHandle,
}

impl View {
    pub fn new(cx: &mut Context<Shell>) -> Self {
        let search = cx.new(|cx| TextInput::new("Search events or projects", cx).bare());
        cx.subscribe(&search, |shell: &mut Shell, _, nudge: &Nudge, cx| {
            if *nudge == Nudge::Escape && shell.diagnostics.open {
                shell.dismiss(cx);
            }
        })
        .detach();
        cx.observe(&search, |shell, input, cx| {
            let query = input.read(cx).content.trim().to_lowercase();
            if query != shell.diagnostics.query {
                shell.diagnostics.query = query;
                shell.diagnostics.top();
                cx.notify();
            }
        })
        .detach();
        Self {
            open: false,
            filter: Filter::Activity,
            search,
            query: String::new(),
            order: Order::Recent,
            expanded: None,
            selected: None,
            scroll: UniformListScrollHandle::new(),
        }
    }

    pub fn close(&mut self) {
        self.open = false;
        self.selected = None;
    }

    pub fn clear_selection(&mut self) -> bool {
        self.selected.take().is_some()
    }

    fn top(&mut self) {
        self.selected = None;
        self.expanded = None;
        self.scroll.0.borrow().base_handle.set_offset(Default::default());
    }

    pub fn dismiss_detail(&mut self, cx: &mut Context<Shell>) -> bool {
        if self.clear_selection() {
            cx.notify();
            return true;
        }
        if self.search.read(cx).content.is_empty() {
            return false;
        }
        self.search.update(cx, |input, cx| input.set_text("", cx));
        true
    }
}

struct Row {
    index: usize,
    repeats: usize,
    expanded: bool,
}

// Group only adjacent, identical memory readings. Filtering must never
// join readings separated by a recovery or hide distinct commands.
fn rows(events: &VecDeque<Entry>, filter: Filter, query: &str, order: Order, expanded: Option<usize>) -> (Vec<Row>, [usize; 4]) {
    let mut counts = [0; 4];
    let mut rows = Vec::new();
    let mut i = 0;
    while i < events.len() {
        let event = &events[i];
        let start = i;
        i += 1;
        if !event.matches(query) {
            continue;
        }
        if event.step == "Memory pressure" {
            while let Some(next) = events.get(i)
                && next.step == event.step
                && next.project == event.project
                && next.detail == event.detail
            {
                i += 1;
            }
        }
        let n = i - start;
        let phase = event.is_phase();
        let outcome = event.outcome();
        let included = [!phase, !phase && outcome == Outcome::Failed, !phase && outcome == Outcome::Warning, phase];
        for (count, yes) in counts.iter_mut().zip(included) {
            if yes {
                *count += n;
            }
        }
        if included[filter as usize] {
            let open = n > 1 && expanded == Some(events[i - 1].id);
            let first = if order == Order::Oldest { i - 1 } else { start };
            if open {
                rows.extend((start..i).map(|index| Row { index, repeats: if index == first { n } else { 1 }, expanded: true }));
            } else {
                rows.push(Row { index: first, repeats: n, expanded: false });
            }
        }
    }
    match order {
        Order::Recent => {}
        Order::Oldest => rows.reverse(),
        Order::Longest => rows.sort_by(|a, b| events[b.index].seconds.total_cmp(&events[a.index].seconds)),
        Order::Shortest => {
            let key = |s: f64| if s > 0. { s } else { f64::INFINITY };
            rows.sort_by(|a, b| key(events[a.index].seconds).total_cmp(&key(events[b.index].seconds)));
        }
    }
    (rows, counts)
}

const HEIGHT: f32 = 44.;
const DURATION: f32 = 122.;
const TIME: f32 = 74.;

fn line() -> Div {
    div().flex().items_center().w_full().px(px(16.)).gap(px(12.))
}

fn column() -> Div {
    div().min_w_0().flex_1()
}

fn event_column() -> Div {
    column().min_w(px(200.))
}

fn result_column() -> Div {
    column().min_w(px(222.))
}

fn titles(order: Order, cx: &mut Context<Shell>) -> Div {
    let sort = |label: &'static str, duration: bool, width| {
        let active = matches!(order, Order::Longest | Order::Shortest) == duration;
        let (next, hint) = match (duration, order) {
            (true, Order::Longest) => (Order::Shortest, "Shortest first"),
            (true, _) => (Order::Longest, "Longest first"),
            (false, Order::Recent) => (Order::Oldest, "Oldest first"),
            (false, _) => (Order::Recent, "Most recent first"),
        };
        let up = matches!(order, Order::Oldest | Order::Shortest);
        action(label)
            .w(px(width))
            .flex_none()
            .h_full()
            .flex()
            .justify_end()
            .items_center()
            .gap(px(5.))
            .hover(|s| s.text_color(theme::text()))
            .tooltip(tip(hint))
            .when(active, |d| d.child(icon(if up { "up" } else { "down" }, 12., theme::muted())))
            .child(label)
            .on_click(cx.listener(move |shell, _, _, cx| {
                shell.diagnostics.order = next;
                shell.diagnostics.top();
                cx.notify();
            }))
    };
    line()
        .flex_none()
        .h(px(38.))
        .text_size(px(12.))
        .font_weight(FontWeight::SEMIBOLD)
        .text_color(theme::muted())
        .border_b_1()
        .border_color(theme::rule())
        .child(event_column().child("Event"))
        .child(column().child("Project"))
        .child(result_column().child("Result"))
        .child(sort("Duration", true, DURATION))
        .child(sort("Time", false, TIME))
        .child(div().w(px(24.)).flex_none())
}

fn event_row(position: usize, row: &Row, events: &VecDeque<Entry>, peak: f64, view: &View, cx: &mut Context<Shell>) -> gpui::Stateful<Div> {
    let i = row.index;
    let event = &events[i];
    let id = event.id;
    let selected = view.selected == Some(id);
    let order = view.order;
    let (symbol, tint) = event.look();
    let glyph = match event.step.as_str() {
        "Memory pressure" => "chip",
        "Box build" | "Service startup" | "Stop services" => "boxes",
        "Agent startup" | "Agent response" | "Agent switch" | "ACP connection" => "bot",
        _ if event.is_phase() => "clock",
        _ => "terminal",
    };
    let at = event.time();
    let timestamp = event.timestamp();
    let duration = event.duration();
    let copy = format!("{timestamp} · {} · {} · {} · {duration}", event.project, event.step, event.detail);
    interactive(line().id(("diagnostic-row", id)))
        .group("diagnostic-row")
        .when(selected, |d| d.bg(theme::white(0.065)))
        .on_click(cx.listener(move |shell, _, _, cx| {
            let view = &mut shell.diagnostics;
            view.selected = (!selected).then_some(id);
            if !selected {
                view.scroll.scroll_to_item(position, gpui::ScrollStrategy::Nearest);
            }
            cx.notify();
        }))
        .h(px(HEIGHT))
        .border_b_1()
        .border_color(theme::rule())
        .when(!selected, |d| d.hover(|s| s.bg(theme::white(0.035))))
        .child(
            event_column()
                .flex()
                .items_center()
                .gap(px(9.))
                .child(icon(glyph, 15., theme::muted()).flex_none())
                .child(div().min_w_0().font_weight(FontWeight::MEDIUM).text_color(theme::text()).clipped(event.step.clone()))
                .when(row.repeats > 1, |d| {
                    let oldest = if order == Order::Oldest { event.id } else { events[i + row.repeats - 1].id };
                    let open = row.expanded;
                    d.child(
                        action(("readings", id))
                            .flex_none()
                            .flex()
                            .items_center()
                            .gap(px(3.))
                            .rounded(px(5.))
                            .px(px(5.))
                            .h(px(22.))
                            .bg(theme::white(0.055))
                            .text_size(px(12.))
                            .hover(|s| s.bg(theme::white(0.10)))
                            .child(num(format!("×{}", row.repeats)))
                            .child(icon(if open { "chevron-up" } else { "chevron-down" }, 12., theme::body()))
                            .tooltip(tip(if open { "Collapse readings" } else { "Show each reading" }))
                            .on_click(cx.listener(move |this, _, _, cx| {
                                cx.stop_propagation();
                                this.diagnostics.selected = None;
                                this.diagnostics.expanded = (!open).then_some(oldest);
                                cx.notify();
                            })),
                    )
                }),
        )
        .child(column().clipped(event.project.clone()))
        .child(
            result_column().flex().items_center().gap(px(7.)).child(icon(symbol, 14., tint).flex_none()).child(
                div()
                    .min_w_0()
                    .when(matches!(event.outcome(), Outcome::Failed | Outcome::Warning), |d| d.text_color(tint))
                    .clipped(event.detail.clone()),
            ),
        )
        .child(
            div()
                .w(px(DURATION))
                .flex_none()
                .flex()
                .items_center()
                .justify_end()
                .gap(px(10.))
                .when(event.seconds > 0., |d| {
                    d.child(div().flex_1().child(meter((event.seconds / peak) as f32, theme::alpha(theme::cyan(), 0.68))))
                })
                .child(
                    num(duration)
                        .min_w(px(60.))
                        .text_align(gpui::TextAlign::Right)
                        .when(event.seconds == 0., |d| d.text_color(theme::muted())),
                ),
        )
        .child(
            num(fmt_ago(at))
                .w(px(TIME))
                .flex_none()
                .text_align(gpui::TextAlign::Right)
                .text_color(theme::muted())
                .id(("event-time", id))
                .tooltip(tip(timestamp)),
        )
        .child(
            icon_button(("copy-event", id), "copy", "Copy event")
                .size(px(24.))
                .opacity(0.)
                .group_hover("diagnostic-row", |s| s.opacity(1.))
                .on_click(cx.listener(move |shell, _, _, cx| {
                    cx.stop_propagation();
                    cx.write_to_clipboard(ClipboardItem::new_string(copy.clone()));
                    shell.say("Event copied", cx);
                })),
        )
}

fn log_button(shell: &Shell, event: &Entry, cx: &mut Context<Shell>) -> Option<gpui::Stateful<Div>> {
    let button = button("diagnostic-log", "View log", false);
    Some(match event.source.as_ref()? {
        Source::Terminal(output) => {
            let tab = shell.consoles.iter().find(|c| output.ptr_eq(&Arc::downgrade(&c.text)))?.clone();
            button.on_click(cx.listener(move |this, _, _, cx| this.show_console(tab.clone(), cx)))
        }
        Source::Startup { thread, started } => {
            let started = *started;
            let agent = shell
                .threads
                .values()
                .chain(shell.fork_threads.values())
                .chain(shell.project_threads.values())
                .find(|a| a.key() == *thread && a.is_startup(started))?
                .clone();
            let project = event.project.clone();
            button.on_click(cx.listener(move |this, _, _, cx| {
                if agent.is_startup(started) {
                    this.show_startup_log(&agent, &project, cx);
                }
            }))
        }
        Source::Operation(source) => {
            if let Some(tab) = shell.operation_console(source) {
                return Some(button.on_click(cx.listener(move |this, _, _, cx| this.show_console(tab.clone(), cx))));
            }
            let op = source.upgrade()?;
            if op.state.try_lock().ok()?.lines.is_empty() {
                return None;
            }
            button.on_click(cx.listener(move |this, _, _, cx| this.show_operation_log(&op, cx)))
        }
    })
}

fn inspector(index: usize, events: &VecDeque<Entry>, shell: &Shell, cx: &mut Context<Shell>) -> Div {
    let event = &events[index];
    let (symbol, tint) = event.look();
    let mut meta = format!("{}   ·   {}", event.project, event.timestamp());
    if event.seconds > 0. {
        meta.push_str(&format!("   ·   {}", event.duration()));
    }
    let mut body = div()
        .flex_1()
        .min_w_0()
        .flex()
        .flex_col()
        .gap(px(5.))
        .child(
            div()
                .flex()
                .items_center()
                .gap(px(9.))
                .child(icon(symbol, 15., tint).flex_none())
                .child(div().font_weight(FontWeight::SEMIBOLD).text_color(theme::text()).child(event.step.clone()))
                .child(div().child(event.detail.clone())),
        )
        .child(div().text_size(px(12.)).text_color(theme::muted()).child(meta));
    if event.step == "Memory pressure" {
        let memory = |e: &&Entry| e.step == event.step && e.project == event.project;
        let prev = events.range(index + 1..).find(memory);
        let next = events.range(..index).rev().find(memory);
        let nearby = [("Previous", prev), ("Next", next)]
            .into_iter()
            .filter_map(|(label, adjacent)| {
                let reading = adjacent?;
                let level = reading.detail.split(" · ").next()?;
                Some(format!("{label}   {level} at {}", reading.timestamp()))
            })
            .collect::<Vec<_>>();
        if !nearby.is_empty() {
            body = body.child(div().text_size(px(12.)).child(nearby.join("      ")));
        }
    }
    panel().flex().items_center().gap(px(10.)).px(px(16.)).py(px(12.)).child(body).children(log_button(shell, event, cx)).child(
        icon_button("diagnostic-close", "x", "Close details  Esc").on_click(cx.listener(|this, _, _, cx| {
            this.diagnostics.clear_selection();
            cx.notify();
        })),
    )
}

fn recovery(shell: &Shell, cx: &mut Context<Shell>) -> Option<gpui::Stateful<Div>> {
    let mut actions = Vec::new();
    let item = |text: String| line().h(px(44.)).child(icon("alert", 15., theme::warning())).child(column().clipped(text));
    for (index, (to, queue)) in shell.queues.lines().enumerate() {
        use crate::queue::To;
        if queue.paused.is_none() || queue.items.is_empty() {
            continue;
        }
        let (project, task, target) = match to {
            To::Agent(project) => (project.clone(), String::new(), "Super Agent".to_string()),
            To::Fork(project, fork) => (project.clone(), format!("fork:{fork}"), format!("Fork · {fork}")),
            To::Task(project, task) => (project.clone(), task.clone(), format!("Task · {task}")),
        };
        let qty = queue.items.len();
        actions.push(item(format!("{project} · {qty} queued · paused · {target}")).child(
            button(("recovered-chat", index), "Review messages", false).on_click(cx.listener(move |this, _, _, cx| {
                this.diagnostics.close();
                this.open_talk(&project, &task, cx);
            })),
        ));
    }
    for (index, command) in shell.consoles.iter().enumerate() {
        if !command.text.try_lock().is_ok_and(|t| t.quiet_reported && t.exit.is_none()) {
            continue;
        }
        let command = command.clone();
        actions.push(item(format!("{} · no recent output", command.label)).child(
            button(("quiet-command", index), "View terminal", false).on_click(cx.listener(move |this, _, _, cx| {
                this.show_console(command.clone(), cx);
            })),
        ));
    }
    (!actions.is_empty()).then(|| {
        panel()
            .max_h(px(134.))
            .id("diagnostic-recovery")
            .overflow_y_scroll()
            .children(actions)
            .scrolled(&shell.scroll("diagnostic-recovery"))
    })
}

pub fn render(shell: &mut Shell, cx: &mut Context<Shell>) -> Div {
    let view = &mut shell.diagnostics;
    let events = LOG.lock().unwrap_or_else(|e| e.into_inner()).clone();
    let (items, counts) = rows(&events, view.filter, &view.query, view.order, view.expanded);
    // A new reading can regroup the selected row or evict it from the history.
    let selected = view.selected.and_then(|id| items.iter().find(|r| events[r.index].id == id).map(|r| r.index));
    view.selected = selected.map(|i| events[i].id);
    let view = &shell.diagnostics;
    let mut tabs = tab_bar();
    for (filter, label) in
        [(Filter::Activity, "Activity"), (Filter::Failures, "Failures"), (Filter::Warnings, "Warnings"), (Filter::Steps, "Startup steps")]
    {
        let count = counts[filter as usize];
        tabs = tabs.child(
            tab_button(("diagnostic-filter", filter as usize), view.filter == filter)
                .h(px(40.))
                .child(label)
                .child(num(count.to_string()).text_size(px(12.)).text_color(theme::muted()))
                .on_click(cx.listener(move |this, _, _, cx| {
                    this.diagnostics.filter = filter;
                    this.diagnostics.top();
                    cx.notify();
                })),
        );
    }
    let page = div()
        .flex_1()
        .min_h_0()
        .flex()
        .flex_col()
        .px(px(28.))
        .pb(px(20.))
        .gap(px(14.))
        .children(recovery(shell, cx))
        .child(tabs.child(div().flex_1()).child(search_field("diagnostic-clear", &view.search, cx).w(px(244.)).mb(px(8.))));
    let total = items.len();
    if total == 0 {
        let (glyph, title, hint) = if events.is_empty() {
            ("clock", "No events recorded", "Recent events on this device will appear here.")
        } else if !view.query.is_empty() {
            ("search", "No matching events", "Try another event, project or result.")
        } else {
            match view.filter {
                Filter::Failures => ("check-circle", "No recent failures", ""),
                Filter::Warnings => ("check-circle", "No recent warnings", ""),
                Filter::Steps => ("clock", "No startup steps recorded", ""),
                Filter::Activity => ("clock", "No recent activity", ""),
            }
        };
        return page.child(div().flex_1().flex().items_center().child(empty_state(glyph, title, hint)));
    }
    let peak = items.iter().map(|r| events[r.index].seconds).fold(0., f64::max);
    let detail = selected.map(|i| inspector(i, &events, shell, cx));
    let list = uniform_list(
        "diagnostics-history",
        total,
        cx.processor(move |this: &mut Shell, range: std::ops::Range<usize>, _, cx| {
            range.map(|i| event_row(i, &items[i], &events, peak, &this.diagnostics, cx)).collect()
        }),
    )
    .track_scroll(&view.scroll);
    page.child(
        panel()
            .flex_1()
            .min_h_0()
            .max_h(px(total as f32 * HEIGHT + 40.))
            .flex()
            .flex_col()
            .overflow_hidden()
            .child(titles(view.order, cx))
            .child(
                div()
                    .flex_1()
                    .min_h_0()
                    .relative()
                    .child(list.size_full())
                    .child(shell.scroll("diagnostics-history").uniform_bar(&view.scroll)),
            ),
    )
    .children(detail)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn event(at: u64, step: &str, detail: &str, seconds: f64) -> Entry {
        Entry { id: at as usize, source: None, at, project: "Atlas".into(), step: step.into(), detail: detail.into(), seconds }
    }

    #[test]
    fn count_startup_failures_once_and_keep_the_last_phase_searchable() {
        let events = VecDeque::from([
            event(5, "Agent startup", "Startup failed", 8.),
            event(5, "Connecting", "Startup failed", 6.),
            event(4, "Preparing", "Step finished", 2.),
            event(3, "Agent startup", "Started", 0.),
            event(2, "Box build", "Failed · exit 1", 3.),
            event(1, "ACP connection", "ACP returned an error", 4.),
        ]);
        let (failed, counts) = rows(&events, Filter::Failures, "atlas", Order::Recent, None);
        assert_eq!(counts, [4, 3, 0, 2]);
        assert_eq!(failed.iter().map(|r| r.index).collect::<Vec<_>>(), [0, 4, 5]);
        let (phases, counts) = rows(&events, Filter::Steps, "connecting", Order::Recent, None);
        assert_eq!(counts, [0, 0, 0, 1]);
        assert_eq!(phases[0].index, 1);
        assert_eq!(rows(&events, Filter::Failures, "exit 1", Order::Recent, None).1, [1, 1, 0, 0]);
        assert!(rows(&events, Filter::Activity, "other", Order::Recent, None).0.is_empty());
    }

    #[test]
    fn filters_cannot_merge_warnings_across_a_recovery_or_drop_individual_readings() {
        let high = |at| event(at, "Memory pressure", "High · pausing spare agents", 0.);
        let events = VecDeque::from([
            high(6),
            high(5),
            event(4, "Memory pressure", "Normal", 0.),
            high(3),
            event(2, "Dev server", "No output · review terminal", 90.),
            event(1, "Docker recovery", "Helper unavailable · retry on next agent start", 1.),
        ]);
        let (warnings, counts) = rows(&events, Filter::Warnings, "", Order::Recent, None);
        assert_eq!(counts, [6, 0, 5, 0]);
        assert_eq!(warnings.iter().map(|r| r.repeats).collect::<Vec<_>>(), [2, 1, 1, 1]);
        let group = |order, expanded| rows(&events, Filter::Warnings, "high", order, expanded).0;
        let open = group(Order::Recent, Some(5));
        assert_eq!(open.iter().map(|r| r.index).collect::<Vec<_>>(), [0, 1, 3]);
        assert!(open[0].expanded && open[1].expanded && !open[2].expanded);
        assert_eq!(group(Order::Oldest, None)[1].index, 1);
        assert_eq!(group(Order::Oldest, Some(5))[1].repeats, 2);
    }

    #[test]
    fn sort_timed_commands_first_without_grouping_repeated_commands() {
        let build = |at, seconds| event(at, "Box build", "Finished", seconds);
        let events = VecDeque::from([event(4, "Agent startup", "Started", 0.), build(3, 0.002), build(2, 3.), build(1, 3.)]);
        let sorted = |order| rows(&events, Filter::Activity, "", order, None).0.iter().map(|r| r.index).collect::<Vec<_>>();
        assert_eq!(sorted(Order::Recent), [0, 1, 2, 3]);
        assert_eq!(sorted(Order::Oldest), [3, 2, 1, 0]);
        assert_eq!(sorted(Order::Longest), [2, 3, 1, 0]);
        assert_eq!(sorted(Order::Shortest), [1, 2, 3, 0]);
        assert_eq!(events[1].duration(), "2 ms");
    }
}
