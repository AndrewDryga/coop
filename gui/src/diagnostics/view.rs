use crate::controls::Reveals as _;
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

    fn look(&self) -> (Glyph, gpui::Hsla) {
        match self.outcome() {
            Outcome::Failed => (Glyph::Failed, theme::danger()),
            Outcome::Warning => (Glyph::Warning, theme::warning()),
            Outcome::Done => (Glyph::Passed, theme::success()),
            Outcome::Info => crate::ui::Tone::Info.look(),
        }
    }

    // The final phase and the startup total share the same outcome. Only the
    // total belongs in the activity and failure counts.
    fn is_phase(&self) -> bool {
        self.phase
    }

    /// The Result column: the sentence the window showed, while this session lasts, else how
    /// the event ended.
    fn result(&self) -> &str {
        self.said.as_deref().unwrap_or(&self.detail)
    }

    fn outcome(&self) -> Outcome {
        let detail = self.detail.as_str();
        if detail.starts_with("Failed") || detail.contains("failed") || detail.contains("error") {
            Outcome::Failed
        } else if ["High", "No output", "Incomplete", "Helper unavailable", "Warning"].iter().any(|s| detail.starts_with(s)) {
            Outcome::Warning
        } else if matches!(detail, "Ready" | "Normal" | "Confirmed" | "Finished" | "Step finished") {
            Outcome::Done
        } else {
            Outcome::Info
        }
    }

    fn matches(&self, query: &str) -> bool {
        query.is_empty() || [self.step.as_str(), &self.project, self.result()].iter().any(|field| field.to_lowercase().contains(query))
    }

    fn duration(&self) -> String {
        match self.seconds {
            s if s <= 0. => "—".into(),
            s if s < 0.001 => "<1ms".into(),
            s if s < 1. => format!("{:.0}ms", s * 1000.),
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
            scroll: UniformListScrollHandle::new(),
        }
    }

    pub fn close(&mut self) {
        self.open = false;
    }

    fn top(&mut self) {
        self.expanded = None;
        self.scroll.0.borrow().base_handle.set_offset(Default::default());
    }

    /// Empties the search, when it holds something.
    pub fn clear_search(&mut self, cx: &mut Context<Shell>) -> bool {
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
    div().flex().items_center().w_full().px(px(theme::SPACE_16)).gap(px(theme::SPACE_12))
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
            (false, _) => (Order::Recent, "Newest first"),
        };
        let ascending = matches!(order, Order::Oldest | Order::Shortest);
        action(label)
            .w(px(width))
            .flex_none()
            .h_full()
            .flex()
            // Time leads the row and reads from the left; Duration ends at its numbers' right edge.
            .when(duration, |d| d.justify_end())
            .items_center()
            .gap(px(theme::SPACE_6))
            .hover(|s| s.text_color(theme::text()))
            .tooltip(tip(hint))
            .when(active && duration, |d| d.child(icon(if ascending { Glyph::SortAscending } else { Glyph::SortDescending }, theme::ICON_SM, theme::muted())))
            .child(label)
            .when(active && !duration, |d| d.child(icon(if ascending { Glyph::SortAscending } else { Glyph::SortDescending }, theme::ICON_SM, theme::muted())))
            .on_click(cx.listener(move |shell, _, _, cx| {
                shell.diagnostics.order = next;
                shell.diagnostics.top();
                cx.notify();
            }))
    };
    line()
        .flex_none()
        .h(px(38.))
        .type_sm()
        .font_weight(FontWeight::SEMIBOLD)
        .text_color(theme::muted())
        .border_b_1()
        .border_color(theme::rule())
        .child(sort("Time", false, TIME))
        .child(event_column().child("Event"))
        .child(column().child("Project"))
        .child(result_column().child("Result"))
        .child(sort("Duration", true, DURATION))
        .child(div().w(px(24.)).flex_none())
}

fn event_row(row: &Row, events: &VecDeque<Entry>, peak: f64, shell: &Shell, cx: &mut Context<Shell>) -> gpui::Stateful<Div> {
    let i = row.index;
    let event = &events[i];
    let id = event.id;
    let order = shell.diagnostics.order;
    let (symbol, tint) = event.look();
    let glyph = match event.step.as_str() {
        "Memory pressure" => Glyph::Memory,
        "Box build" | "Service startup" | "Stop services" => Glyph::Boxes,
        "Agent startup" | "Agent response" | "Agent switch" | "ACP connection" => Glyph::Agent,
        _ if event.is_phase() => Glyph::Bolt,
        _ => Glyph::Console,
    };
    let at = event.time();
    let timestamp = event.timestamp();
    let duration = event.duration();
    let copy = format!("{timestamp} · {} · {} · {} · {duration}", event.project, event.step, event.result());
    // Only a row whose output co:op still keeps opens anything: the table shows all the rest.
    let base = crate::controls::probe(line().id(("diagnostic-row", id)), || format!("diagnostic row {}", event.step));
    let base = match kept(shell, event) {
        Some(output) => interactive(base)
            .hover(|s| s.bg(theme::wash_hover()))
            .tooltip(tip("Shows the output of this step."))
            .on_click(cx.listener(move |this, _, _, cx| output.open(this, cx))),
        None => base,
    };
    base.group("diagnostic-row")
        .h(px(HEIGHT))
        .border_b_1()
        .border_color(theme::rule())
        .child(num(fmt_ago(at)).w(px(TIME)).flex_none().text_color(theme::muted()).id(("event-time", id)).tooltip(tip(timestamp)))
        .child(
            event_column()
                .flex()
                .items_center()
                .gap(px(theme::SPACE_8))
                .child(icon(glyph, theme::ICON_MD, theme::muted()).flex_none())
                .child(div().min_w_0().font_weight(FontWeight::MEDIUM).text_color(theme::text()).clipped(event.step.clone()))
                .when(row.repeats > 1, |d| {
                    let oldest = if order == Order::Oldest { event.id } else { events[i + row.repeats - 1].id };
                    let open = row.expanded;
                    d.child(
                        ButtonSize::SMALL
                            .ghost(("readings", id), num(format!("×{}", row.repeats)), open)
                            .child(icon(if open { Glyph::OpensBelow } else { Glyph::Right }, theme::ICON_SM, theme::muted()))
                            .tooltip(tip(if open { "Collapse readings" } else { "Show each reading" }))
                            .on_click(cx.listener(move |this, _, _, cx| {
                                cx.stop_propagation();
                                this.diagnostics.expanded = (!open).then_some(oldest);
                                cx.notify();
                            })),
                    )
                }),
        )
        .child(column().clipped(event.project.clone()))
        .child(
            result_column().flex().items_center().gap(px(theme::SPACE_6)).child(icon(symbol, theme::ICON_SM, tint).flex_none()).child(
                div()
                    .min_w_0()
                    .when(matches!(event.outcome(), Outcome::Failed | Outcome::Warning), |d| d.text_color(tint))
                    .clipped(event.result().to_string()),
            ),
        )
        .child(
            div()
                .w(px(DURATION))
                .flex_none()
                .flex()
                .items_center()
                .justify_end()
                .gap(px(theme::SPACE_8))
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
            IconSize::SMALL
                .quiet(("copy-event", id), Glyph::Copy, "Copy event", "diagnostic-row")
                .on_click(cx.listener(move |shell, _, _, cx| {
                    cx.stop_propagation();
                    cx.write_to_clipboard(ClipboardItem::new_string(copy.clone()));
                    shell.say("Event copied", cx);
                })),
        )
}

/// What co:op still keeps of an event beyond its row: a command's output, an agent's startup
/// steps or a branch action's log. Only this session's events can have it.
#[derive(Clone)]
enum Kept {
    Console(Arc<Console>),
    Startup(Arc<crate::acp::Thread>, std::time::Instant, String),
    Operation(Arc<crate::model::Op>),
}

impl Kept {
    fn open(&self, shell: &mut Shell, cx: &mut Context<Shell>) {
        match self {
            Kept::Console(tab) => shell.show_console(tab.clone(), cx),
            Kept::Startup(agent, started, project) => {
                if agent.is_startup(*started) {
                    shell.show_startup_log(agent, project, cx);
                }
            }
            Kept::Operation(op) => shell.show_operation_log(op, cx),
        }
    }
}

fn kept(shell: &Shell, event: &Entry) -> Option<Kept> {
    let printed = |text: &std::sync::Mutex<crate::live::ConsoleText>| {
        text.try_lock().is_ok_and(|t| t.lines.iter().any(|l| !l.trim().is_empty()) || !t.partial.trim().is_empty())
    };
    Some(match event.source.as_ref()? {
        Source::Terminal(output) => {
            let tab = shell.consoles.iter().find(|c| output.ptr_eq(&Arc::downgrade(&c.text)))?;
            if !printed(&tab.text) {
                return None;
            }
            Kept::Console(tab.clone())
        }
        Source::Startup { thread, started } => {
            let agent = shell
                .threads
                .values()
                .chain(shell.fork_threads.values())
                .chain(shell.project_threads.values())
                .find(|a| a.key() == *thread && a.is_startup(*started))?;
            if !printed(&agent.startup_output) {
                return None;
            }
            Kept::Startup(agent.clone(), *started, event.project.clone())
        }
        Source::Operation(source) => {
            if let Some(tab) = shell.operation_console(source) {
                return Some(Kept::Console(tab));
            }
            let op = source.upgrade()?;
            if op.state.try_lock().ok()?.lines.is_empty() {
                return None;
            }
            Kept::Operation(op)
        }
    })
}

/// What runs or waits now, above the history: the history has only what ended. A running row
/// opens its output.
fn now(shell: &Shell, w: &crate::model::World, query: &str, cx: &mut Context<Shell>) -> Option<Div> {
    let rows = shell.work_now(w);
    let query = query.to_lowercase();
    let rows: Vec<_> = rows.into_iter().filter(|(what, project, says, ..)| query.is_empty() || [what, project, says].iter().any(|t| t.to_lowercase().contains(&query))).collect();
    (!rows.is_empty()).then(|| {
        panel().flex_none().children(rows.into_iter().enumerate().map(|(i, (what, project, says, started, work))| {
            let running = started.is_some();
            let took = started.and_then(|at| at.elapsed().ok()).map(|d| crate::model::fmt_dur(d.as_secs())).unwrap_or_else(|| "—".into());
            let base = line().id(("diagnostic-now", i)).h(px(HEIGHT)).when(i > 0, |d| d.border_t_1().border_color(theme::rule()));
            let base = match work {
                Some(work) => interactive(base)
                    .hover(|s| s.bg(theme::wash_hover()))
                    .tooltip(tip("Shows its output."))
                    .on_click(cx.listener(move |this, _, _, cx| work.open(this, cx))),
                None => base,
            };
            base.child(div().w(px(TIME)).flex_none().type_sm().text_color(if running { theme::working() } else { theme::muted() }).child(if running { "Now" } else { "Waiting" }))
                .child(
                    event_column()
                        .flex()
                        .items_center()
                        .gap(px(theme::SPACE_8))
                        .child(if running { crate::charts::working(Glyph::Background, theme::ICON_MD, theme::working()).into_any_element() } else { icon(Glyph::Waits, theme::ICON_MD, theme::muted()).flex_none().into_any_element() })
                        .child(div().min_w_0().font_weight(FontWeight::MEDIUM).text_color(theme::text()).clipped(what)),
                )
                .child(column().clipped(project))
                .child(result_column().text_color(if running { theme::working() } else { theme::body() }).clipped(says))
                .child(num(took).w(px(DURATION)).flex_none().text_align(gpui::TextAlign::Right).text_color(theme::muted()))
                .child(div().w(px(24.)).flex_none())
        }))
    })
}

fn recovery(shell: &Shell, cx: &mut Context<Shell>) -> Option<gpui::Stateful<Div>> {
    let mut actions = Vec::new();
    let item = |text: String| line().h(px(44.)).child(icon(Glyph::Warning, theme::ICON_MD, theme::warning())).child(column().clipped(text));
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
            button(("quiet-command", index), "Show the output", false).on_click(cx.listener(move |this, _, _, cx| {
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

pub fn render(shell: &mut Shell, w: &crate::model::World, cx: &mut Context<Shell>) -> Div {
    let view = &shell.diagnostics;
    let events = LOG.lock().unwrap_or_else(|e| e.into_inner()).clone();
    let (items, counts) = rows(&events, view.filter, &view.query, view.order, view.expanded);
    let mut tabs = tab_bar();
    for (filter, label) in
        [(Filter::Activity, "Activity"), (Filter::Failures, "Failures"), (Filter::Warnings, "Warnings"), (Filter::Steps, "Startup steps")]
    {
        let count = counts[filter as usize];
        tabs = tabs.child(
            tab(("diagnostic-filter", filter as usize), label, Some(count.to_string()), Mark::None, view.filter == filter)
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
        .px(px(theme::SPACE_28))
        .pb(px(theme::SPACE_20))
        .gap(px(theme::SPACE_16))
        .children(recovery(shell, cx))
        .child(tabs.child(div().flex_1()).child(search_field("diagnostic-clear", &view.search, cx).w(px(SUB_PAGE_SEARCH))));
    let page = page.children(now(shell, w, &view.query, cx).filter(|_| view.filter == Filter::Activity));
    let total = items.len();
    if total == 0 {
        let (glyph, title, hint) = if events.is_empty() {
            (Glyph::Console, "No events recorded", "Recent events on this Mac appear here.")
        } else if !view.query.is_empty() {
            (Glyph::Search, "No matching events", "Try another event, project or result.")
        } else {
            match view.filter {
                Filter::Failures => (Glyph::Passed, "No recent failures", ""),
                Filter::Warnings => (Glyph::Passed, "No recent warnings", ""),
                Filter::Steps => (Glyph::Bolt, "No startup steps recorded", ""),
                Filter::Activity => (Glyph::Console, "No recent activity", ""),
            }
        };
        return page.child(div().flex_1().flex().items_center().child(empty_state(glyph, title, hint)));
    }
    let peak = items.iter().map(|r| events[r.index].seconds).fold(0., f64::max);
    let list = uniform_list(
        "diagnostics-history",
        total,
        cx.processor(move |this: &mut Shell, range: std::ops::Range<usize>, _, cx| {
            range.map(|i| event_row(&items[i], &events, peak, this, cx)).collect()
        }),
    )
    .track_scroll(&view.scroll)
    .reveals_uniform(&view.scroll);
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
}

#[cfg(test)]
mod tests {
    use super::*;

    fn event(at: u64, step: &str, detail: &str, seconds: f64) -> Entry {
        Entry { id: at as usize, source: None, at, project: "Atlas".into(), step: step.into(), detail: detail.into(), seconds, phase: false, said: None }
    }

    fn phase(at: u64, step: &str, detail: &str, seconds: f64) -> Entry {
        Entry { phase: true, ..event(at, step, detail, seconds) }
    }

    #[test]
    fn count_startup_failures_once_and_keep_the_last_phase_searchable() {
        let events = VecDeque::from([
            event(5, "Agent startup", "Startup failed", 8.),
            phase(5, "Connecting", "Startup failed", 6.),
            phase(4, "Preparing", "Step finished", 2.),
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
    fn a_failure_the_window_showed_counts_by_its_kind_and_shows_its_sentence_this_session() {
        let shown = |at, step, detail: &str, said: &str| Entry { said: Some(said.into()), ..event(at, step, detail, 0.) };
        let events = VecDeque::from([
            shown(4, "Create task", "Failed", "Could not create the task"),
            shown(3, "App message", "Warning", "The loop is running"),
            phase(2, "Preparing the box", "Failed", 1.),
            // After a restart: the word alone.
            event(1, "Create task", "Failed", 0.),
        ]);
        // A bare "Failed" is a failure; only a startup step's own end counts as a step.
        let (failed, counts) = rows(&events, Filter::Failures, "", Order::Recent, None);
        assert_eq!(counts, [3, 2, 1, 1]);
        assert_eq!(failed.iter().map(|r| r.index).collect::<Vec<_>>(), [0, 3]);
        assert_eq!((events[0].result(), events[3].result()), ("Could not create the task", "Failed"));
        assert_eq!(rows(&events, Filter::Warnings, "loop is running", Order::Recent, None).0.len(), 1);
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
        assert_eq!(events[1].duration(), "2ms");
    }
}
