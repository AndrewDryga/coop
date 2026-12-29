use gpui::{AnyElement, Context, Div, FontWeight, IntoElement, SharedString, div, prelude::*, px, relative};

use crate::charts;
use crate::model::*;
use crate::theme::{self, MONO};
use crate::ui::*;

fn head(label: &str, w: f32, right: bool) -> Div {
    div()
        .w(px(w))
        .flex_none()
        .type_sm()
        .font_weight(FontWeight::SEMIBOLD)
        .text_color(theme::muted())
        .when(right, |d| d.text_align(gpui::TextAlign::Right))
        .child(label.to_string())
}

const TABLE_PAD: f32 = 28.;
const MIN_TABLE: f32 = 850.;
/// The narrowest page that still shows the four summary tiles in one row without cutting a figure.
const TILES_IN_A_ROW: f32 = 600.;
const ROW_PAD: f32 = 16.;
const RATE: f32 = 72.;
const PROCS: f32 = 40.;
const STOP: f32 = 26.;
/// The CPU percent and the memory figure: fixed widths, so the figures line up on their right edge.
const PERCENT: f32 = 44.;
const AMOUNT: f32 = 64.;
/// Between a chart and its figure, and at least between the CPU figure and the memory meter.
const CHART_GAP: f32 = 10.;
const BETWEEN_FIGURES: f32 = 12.;
/// A narrower memory meter cannot show a fraction, so it is left out and the figure stays.
const MIN_METER: f32 = 40.;
const COMPACT_GAP: f32 = 6.;

// Header and data share widths. Give nested labels room before growing the charts.
#[derive(Clone, Copy)]
struct Columns {
    role: f32,
    uptime: f32,
    graph: f32,
    meter: f32,
    gap: f32,
}

impl Columns {
    fn for_table(width: f32) -> Self {
        let compact = Self { role: 136., uptime: 76., graph: 32., meter: 16., gap: COMPACT_GAP };
        let wide = Self { role: 176., uptime: 92., graph: 100., meter: 60., gap: 14. };
        let extra = width - compact.fixed_width() - 320.;
        let grow = (extra / (wide.fixed_width() - compact.fixed_width())).clamp(0., 1.);
        let scale = |a: f32, b: f32| a + grow * (b - a);
        Self {
            role: scale(compact.role, wide.role),
            uptime: scale(compact.uptime, wide.uptime),
            graph: scale(compact.graph, wide.graph),
            meter: scale(compact.meter, wide.meter),
            gap: scale(compact.gap, wide.gap),
        }
    }

    fn fixed_width(self) -> f32 {
        let metrics = self.uptime + self.cpu() + self.memory() + 2. * RATE + PROCS + STOP;
        2. + 2. * ROW_PAD + self.role + metrics + 8. * self.gap
    }

    /// The sparkline, then the percent.
    fn cpu(self) -> f32 {
        self.graph + CHART_GAP + PERCENT
    }
    /// The space that keeps the memory meter apart from the CPU figure, then the meter, then the
    /// figure. A dropped meter keeps its space, so a wider window never narrows the names.
    fn memory(self) -> f32 {
        self.lead() + self.meter + CHART_GAP + AMOUNT
    }
    /// What the narrowest column gap lacks of `BETWEEN_FIGURES`, kept at every width so that widening
    /// the window only ever adds to the names.
    fn lead(self) -> f32 {
        BETWEEN_FIGURES - COMPACT_GAP
    }
    fn meter(self) -> Option<f32> {
        (self.meter >= MIN_METER).then_some(self.meter)
    }
    /// A narrow table: a name cell keeps two lines, and the container's id moves to its tooltip.
    fn compact(self) -> bool {
        self.meter().is_none()
    }
}

/// The samples a row's CPU sparkline shows.
const ROW_SPARK: usize = 40;

/// Sessions include their helpers. The filter observes the box's own network traffic.
fn totals<'a>(first: &'a BoxStat, rest: impl Iterator<Item = &'a BoxStat>) -> BoxStat {
    let mut sum = first.without_history();
    let group: Vec<_> = std::iter::once(first).chain(rest).collect();
    sum.stats_missing = group.iter().any(|b| b.stats_missing);
    sum.cpu = group.iter().map(|b| b.cpu).sum();
    sum.mem = group.iter().map(|b| b.mem).sum();
    sum.mem_limit = if group.iter().any(|b| b.mem_limit == 0) { 0 } else { group.iter().map(|b| b.mem_limit).sum() };
    sum.pids = group.iter().map(|b| b.pids).sum();
    sum.rx_rate = group.iter().filter(|b| b.role != "network filter").map(|b| b.rx_rate).sum();
    sum.tx_rate = group.iter().filter(|b| b.role != "network filter").map(|b| b.tx_rate).sum();
    sum.cpu_hist.pts = sum_tail(group.iter().map(|b| &b.cpu_hist), ROW_SPARK, f64::INFINITY).into();
    sum
}

/// How a row stands in the table: a container on its own, a session with the helpers coop
/// runs for it added in (open or not), or one of the containers under an open session.
#[derive(Clone, Copy, PartialEq)]
enum Place {
    Alone,
    Total(bool),
    Part,
    /// A box of an editor session, under the session's row: its sum, open or shut.
    SubTotal(bool),
    /// A container of such a box.
    SubPart,
}

/// A service state's word and the sentence that explains it.
fn state_words(state: ServiceState) -> (&'static str, &'static str) {
    use ServiceState::*;
    match state {
        Healthy => ("Ready", "The container’s health check passed."),
        Reachable => ("Ready", "All configured TCP ports accepted a connection on this Mac. Application health is unknown."),
        Starting => ("Starting", "Waiting for the service to finish starting."),
        Unhealthy => ("Unhealthy", "The container failed its health check or is paused or restarting."),
        Unreachable => ("Unhealthy", "A published TCP port is unavailable on this Mac."),
        Running => ("Running", "The container is running. Its health is unknown."),
        Stopped => ("Stopped", "The service is not running."),
        Unknown => ("Unknown", "Waiting for the container list."),
    }
}

/// A container's state by shape as well as color, with its word on hover: a dot while it runs, a
/// check once its health check passes, a clock while it starts, an x when it fails, and a hollow
/// ring when it is stopped or unknown. One meaning for boxes and services; high CPU stays on the
/// CPU figure. A service's row shows its state only here, so its hover also explains the word.
fn box_mark(key: &str, state: ServiceState, service: bool) -> gpui::Stateful<Div> {
    use ServiceState::*;
    let dot = || div().size(px(theme::SPACE_6)).flex_none().rounded_full();
    let mark = match state {
        Running => dot().bg(theme::success()).into_any_element(),
        Healthy | Reachable => icon(Glyph::Passed, theme::ICON_XS, theme::success()).into_any_element(),
        Starting => charts::working(Glyph::Boxes, theme::ICON_XS, theme::working()).into_any_element(),
        Unhealthy | Unreachable => icon(Glyph::Failed, theme::ICON_XS, theme::danger()).into_any_element(),
        Stopped => dot().border_1().border_color(theme::muted()).into_any_element(),
        Unknown => dot().border_1().border_color(theme::muted()).into_any_element(),
    };
    div()
        .id(SharedString::from(format!("box-mark-{key}")))
        .size(px(theme::ICON_XS))
        .flex_none()
        .flex()
        .items_center()
        .justify_center()
        .child(mark)
        .tipped(mark_says(state, service))
}

fn mark_says(state: ServiceState, service: bool) -> String {
    let (word, why) = state_words(state);
    if service { format!("{word}. {why}") } else { word.to_string() }
}

fn consumers(w: &World, owner: &str) -> Vec<String> {
    let Some(p) = w.project(owner).filter(|p| !p.path.is_empty()) else { return Vec::new() };
    let mut names: Vec<_> =
        w.projects.iter().filter(|c| c.name != owner && c.auto_service_projects.contains(&p.path)).map(|c| c.name.clone()).collect();
    names.sort();
    names.dedup();
    names
}

fn session_idle(shell: &Shell, w: &World, b: &BoxStat) -> Option<String> {
    let session = b.session.as_ref()?;
    if !is_super_agent_label(&b.session_label)
        || !b.session_fork.is_empty()
        || w.boxes.iter().any(|other| {
            other.group == b.group && other.session != b.session && is_super_agent_label(&other.session_label)
        })
    {
        return None;
    }
    let thread = shell.project_threads.get(&b.group)?;
    if session.is_empty() || session.starts_with("editor:") || thread.state() != crate::acp::State::Waiting {
        return None;
    }
    let minutes = ((f64::from(shell.preferences.idle_minutes) * 60.0 - thread.quiet_for()) / 60.0).ceil().max(0.) as u64;
    Some(if minutes == 0 { "Idle · stopping soon".into() } else { format!("Idle · stops in {}", crate::model::fmt_dur(minutes * 60)) })
}

fn ownership(shell: &Shell, w: &World, b: &BoxStat, place: Place) -> Option<String> {
    let top = matches!(place, Place::Total(_) | Place::Alone);
    if top && b.is_dev_server() {
        let projects = consumers(w, &b.group);
        return Some(if projects.is_empty() { "Project dev server".into() } else { format!("Dependency of {}", projects.join(", ")) });
    }
    if top && b.is_service() {
        // A project's own service says so in the Role column: only a session's is named here.
        return b.dir.is_empty().then(|| "Session service".into());
    }
    if top && b.session.is_some() {
        if let Some(expiry) = session_idle(shell, w, b) {
            return Some(expiry);
        }
        let parked = w.boxes.iter().filter(|other| other.group == b.group && other.session == b.session && other.role == "standby").count();
        return Some(if parked > 0 { format!("Editor session · {parked} on standby") } else { "Editor session".into() });
    }
    if b.role == "standby" {
        return Some("Ready to switch agents".into());
    }
    if top
        && let Some(run) = w.runs.iter().find(|r| b.run.as_ref() == Some(&r.id) && r.project == b.group)
        && let Some(task) = w.project(&b.group).and_then(|p| p.find_task(&run.task))
    {
        return Some(format!("Task · {}", task.title));
    }
    None
}

/// One container. A click opens the end of its log, which changes nothing. A session's row
/// carries the sum of its containers, and a click shows them.
fn row(cols: Columns, shell: &Shell, w: &World, b: &BoxStat, place: Place, cx: &mut Context<Shell>) -> AnyElement {
    let top = matches!(place, Place::Alone | Place::Total(_) | Place::SubTotal(_)) && !b.is_service() && !b.internal;
    let armed = top && shell.delete_waits(&format!("box:{}", b.container));
    let busy = b.cpu > 150.0;
    let hue = if busy { theme::warning() } else { theme::success() };
    let mem_frac = if b.mem_limit > 0 { b.mem as f32 / b.mem_limit as f32 } else { 0.0 };
    let figure = |value: String| if b.stats_missing { "—".to_string() } else { value };
    let rate = |v: f32| {
        num(figure(fmt_rate(v as f64))).w(px(RATE)).flex_none().text_align(gpui::TextAlign::Right).text_color(if v > 1.0 {
            theme::body()
        } else {
            theme::muted()
        })
    };
    let on = !matches!(place, Place::Total(_) | Place::SubTotal(_))
        && (shell.tail.as_ref().is_some_and(|t| t.container == b.container) || shell.shows_log_of(&b.container));
    let log_role = if b.role.is_empty() || b.is_dev_server() { b.group.clone() } else { b.role.clone() };
    let (container, cli) = (b.container.clone(), b.runtime_cli.clone());
    let total = matches!(place, Place::Total(_) | Place::SubTotal(_));
    let nested = matches!(place, Place::Part | Place::SubTotal(_) | Place::SubPart);
    let part = matches!(place, Place::Part | Place::SubPart);
    let server = b.is_dev_server() && !part;
    let why = ownership(shell, w, b, place);
    let service = (server || b.is_service()) && !part;
    // A helper's role often repeats its label. Let the name use that empty cell,
    // keeping Up and everything to its right aligned with the header.
    let role = if b.is_dev_server() || (part && b.role == b.label) {
        ""
    } else if b.role.strip_prefix("service: ") == Some(b.label.as_str()) {
        "service"
    } else {
        b.role.as_str()
    };
    let state = if w.runtime_down { ServiceState::Unknown } else { b.service_state };
    // A box that is not a service is listed because it runs.
    let mark = box_mark(&format!("{total}-{}", b.container), if service || w.runtime_down { state } else { ServiceState::Running }, service);
    // A refresh can reorder rows between a press and its release. Keep focus and
    // the pending click with their container, distinguishing its total from its log.
    // The self-test presses a row where it was drawn, by the same name.
    let id = format!("box-{total}-{container}");
    // The table is one Tab stop: the arrows move through its rows and Return does what a click does.
    shell.box_rows.borrow_mut().insert(id.clone(), (container.clone(), log_role.clone(), cli.clone(), total));
    let ring = shell.step_row(crate::ui::ListStep::Box(id.clone()), "", 0);
    let lit = ring.ring;
    // A row that asks whether to stop its box keeps that question's buttons in the Tab order.
    let _asking = armed.then(|| crate::controls::row_stops(true));
    crate::controls::probe(crate::controls::row(div().id(SharedString::from(id.clone()))), || id)
        .when(lit, |d| d.shadow(crate::controls::focus_ring()).child(shell.reveal_stepped("boxes")))
        .h(px(if why.is_some() { 56. } else { 44. }))
        .flex_none()
        .px(px(ROW_PAD))
        .flex()
        .items_center()
        .gap(px(cols.gap))
        .border_b_1()
        .border_color(theme::rule())
        .when(server, |d| d.tipped(b.container.clone()))
        .when(!server && cols.compact() && b.label != b.container, |d| d.tipped(b.name.clone()))
        .when(nested, |d| d.bg(theme::white(0.015))) // wash: a box nested under another, a step off the page
        .when(on, |d| d.bg(theme::wash_selected()))
        .when(!on, |d| d.hover(|s| s.bg(theme::wash_hover())))
        // keys: the arrows on Boxes, and Return does what the click does
        .on_click(cx.listener(move |this, _, _, cx| {
            if total {
                if !this.box_open.remove(&container) {
                    this.box_open.insert(container.clone());
                }
                cx.notify();
            } else {
                this.open_log(&container, &log_role, &cli, cx)
            }
        }))
        // What it is, in a person's words; then the container's own name, for the terminal.
        .child(
            div()
                .flex_1()
                .min_w_0()
                .flex()
                .items_center()
                .gap(px(theme::SPACE_8))
                // A level in is one chevron and its gap, so a part's name sits under its group's.
                .when(matches!(place, Place::SubTotal(_) | Place::Part), |d| d.pl(px(theme::ICON_SM + theme::SPACE_8)))
                .when(place == Place::SubPart, |d| d.pl(px(2. * (theme::ICON_SM + theme::SPACE_8))))
                .when_some(
                    Some(place).and_then(|p| if let Place::Total(open) | Place::SubTotal(open) = p { Some(open) } else { None }),
                    |d, open| d.child(icon(if open { Glyph::OpensBelow } else { Glyph::Right }, theme::ICON_SM, theme::muted())),
                )
                .child(mark)
                .when(!b.agent.is_empty() && !part, |d| d.child(agent_icon(&b.agent, RunKind::Run, theme::ICON_SM, theme::text())))
                .child(
                    div()
                        .min_w_0()
                        .flex()
                        .flex_col()
                        // Only the count or raw ID wraps. The label and idle time each
                        // have the full width, even when a long ID needs its own line.
                        .child(
                            div()
                                .flex()
                                .flex_wrap()
                                .items_start()
                                .gap_x(px(theme::SPACE_8))
                                .child(
                                    div()
                                        .min_w_0()
                                        .type_md()
                                        .font_weight(FontWeight::MEDIUM)
                                        .text_color(if part { theme::body() } else { theme::text() })
                                        .clipped(b.display_label().to_string()),
                                )
                                .when(!server && !cols.compact() && b.label != b.container, |d| {
                                    d.child(div().min_w_0().font_family(MONO).type_xs().line_height(px(theme::line_beside(MONO, theme::TEXT_XS, (theme::SANS, theme::TEXT_MD, theme::LINE_MD)))).text_color(theme::muted()).clipped(b.name.clone())) // shares the label's baseline
                                }),
                        )
                        .when_some(why, |d, why| d.child(div().type_xs().text_color(theme::muted()).clipped(why))),
                )
                .when(server && !b.runtime_cli.is_empty(), |d| d.child(shell.main_log_button("boxes", b, cx))),
        )
        .children((service || !role.is_empty() || !b.ports.is_empty()).then(|| {
            div()
                .w(px(cols.role))
                .flex_none()
                .flex()
                .flex_col()
                .justify_center()
                .gap(px(theme::SPACE_4))
                .type_base()
                .text_color(theme::body())
                .when(!role.is_empty(), |d| d.child(div().min_w_0().clipped(role.to_owned())))
                .when_some(b.ports.first(), |d, first| {
                    let project = w.project(&b.group).filter(|_| b.is_dev_server());
                    let first = PortLink::new(first, project);
                    let link = crate::controls::probe(action(SharedString::from(format!("port-{}-0", b.container))), || format!("port {}", b.container))
                        .min_w_0()
                        .font_family(MONO)
                        .type_xs()
                        .text_color(theme::cyan())
                        .hover(|s| s.underline())
                        .tipped(first.hint())
                        .clipped(first.label.clone())
                        .on_click(cx.listener(move |this, _, _, cx| {
                            cx.stop_propagation();
                            first.open(this, cx)
                        }));
                    // The column holds one address. A "+N" opens a menu of all of them.
                    let more = (b.ports.len() > 1).then(|| {
                        let open = shell.run_menu == Some("ports") && shell.ports_of.as_deref() == Some(b.container.as_str());
                        let key = b.container.clone();
                        let rows = |cx: &mut Context<Shell>| {
                            b.ports
                                .iter()
                                .enumerate()
                                .map(|(i, port)| {
                                    let link = PortLink::new(port, project);
                                    let name = link.name.clone().unwrap_or_else(|| port.clone());
                                    let url = link.name.as_ref().map(|_| link.url.clone());
                                    menu_row(SharedString::from(format!("ports-{}-{i}", b.container)), None, name, url, false)
                                        .font_family(MONO)
                                        .text_color(theme::cyan())
                                        .tipped(link.hint())
                                        .on_click(cx.listener(move |this, _, _, cx| {
                                            cx.stop_propagation();
                                            this.shut_run_menu(cx);
                                            link.open(this, cx)
                                        }))
                                })
                                .collect::<Vec<_>>()
                        };
                        div().relative().flex_none().child(
                            action(SharedString::from(format!("ports-{}", b.container)))
                                .px(px(theme::SPACE_6))
                                .rounded(px(theme::RADIUS_6))
                                .bg(if open { theme::wash_control_hover() } else { theme::fill_control() })
                                .hover(|s| s.bg(theme::wash_control_hover()))
                                .type_xs()
                                .font_features(theme::tnum())
                                .text_color(theme::body())
                                .child(format!("+{}", b.ports.len() - 1))
                                .on_click(cx.listener(move |this, _, _, cx| {
                                    cx.stop_propagation();
                                    this.ports_of = Some(key.clone());
                                    this.toggle_run_menu("ports", "", cx)
                                }))
                                .when(open, |d| {
                                    let menu = crate::pieces::menu_card("menu-ports", if project.is_some() { theme::MENU_LIST } else { theme::MENU_PICKER }, cx)
                                        .top(relative(1.))
                                        .right_0()
                                        .below_gap(4.);
                                    d.child(gpui::deferred(menu.children(rows(cx))))
                                }),
                        )
                    });
                    d.child(div().min_w_0().flex().items_center().gap(px(theme::SPACE_6)).child(link).children(more))
                })
        }))
        .child(div().w(px(cols.uptime)).flex_none().type_base().text_color(theme::muted()).clipped(b.uptime.clone()))
        .child(
            div()
                .w(px(cols.cpu()))
                .flex_none()
                .flex()
                .items_center()
                .gap(px(CHART_GAP))
                .child(div().w(px(cols.graph)).h(px(22.)).child(charts::sparkline(b.cpu_hist.tail(ROW_SPARK), hue).size_full()))
                .child(num(figure(format!("{:.0}%", b.cpu))).w(px(PERCENT)).flex_none().text_align(gpui::TextAlign::Right).text_color(
                    if busy { theme::warning() } else { theme::body() },
                )),
        )
        .child(
            div()
                .w(px(cols.memory()))
                .flex_none()
                .pl(px(cols.lead()))
                .flex()
                .items_center()
                .justify_end()
                .gap(px(CHART_GAP))
                .when_some(cols.meter(), |d, w| d.child(meter(mem_frac, theme::body()).w(px(w)).flex_none()))
                .child(num(figure(fmt_bytes(b.mem as f64))).w(px(AMOUNT)).flex_none().text_align(gpui::TextAlign::Right).text_color(theme::body())),
        )
        .child(rate(b.rx_rate))
        .child(rate(b.tx_rate).when(armed, |d| d.invisible()))
        .child(
            num(figure(b.pids.to_string()))
                .when(armed, |d| d.invisible())
                .w(px(PROCS))
                .flex_none()
                .text_align(gpui::TextAlign::Right)
                .text_color(theme::muted()),
        )
        // A box's own row can stop it. The first press offers Stop and Kill; one of them does it.
        .child({
            let cell = div().relative().w(px(STOP)).flex_none().flex().justify_end();
            if !top {
                cell
            } else {
                let how = shell.box_stop(w, b);
                // What coop calls the boxes of this row: one box, or every box of an editor session.
                let mut ids: Vec<String> = match b.container.strip_prefix("session:") {
                    Some(session) => {
                        w.boxes.iter().filter(|x| x.session.as_deref() == Some(session)).filter_map(|x| x.exec.clone()).collect()
                    }
                    None => b.exec.clone().into_iter().collect(),
                };
                ids.dedup();
                let key = b.container.clone();
                let able = how.is_some() || !ids.is_empty();
                let choice = |name: &'static str, kill: bool, about: String, cx: &mut Context<Shell>| {
                    let (project, how, ids) = (b.group.clone(), how.clone(), ids.clone());
                    let confirm = format!("box:{}", b.container);
                    let id = if kill { "box-kill" } else { "box-halt" };
                    if kill { ButtonSize::SMALL.ghost_danger(id, name) } else { ButtonSize::SMALL.button(id, name, false) }
                        .tipped(about)
                        .on_click(cx.listener(move |this, _, _, cx| {
                            cx.stop_propagation();
                            if this.delete_waits(&confirm) {
                                this.stop_box(&project, how.clone(), ids.clone(), kill, cx);
                            }
                        }))
                };
                let gentle = match &how {
                    Some(crate::ui::BoxStop::Loop) => "Stops the loop now. Its task stays in progress.".to_string(),
                    Some(crate::ui::BoxStop::Fork(name)) => format!("Stops fork {name}’s loop. Its work is kept."),
                    Some(_) => "Stops this agent. Your next message starts it again.".to_string(),
                    None if super::preview::serves(w, b) => match b.role.strip_prefix("fork ") {
                        Some(name) => format!("Stops fork {name}’s dev server, not its loop."),
                        None => format!("Stops {}’s dev server.", b.group),
                    },
                    None if ids.len() > 1 => format!("Asks each of its {} boxes to stop and waits up to 15 seconds for each.", ids.len()),
                    None => "Asks the box to stop and waits up to 15 seconds.".to_string(),
                };
                cell.child(crate::controls::probe(
                    IconSize::SMALL
                        .button_if(
                            "box-stop",
                            Glyph::Stop.at(if armed { State::Armed } else { State::Rest }),
                            "Stop or kill this box",
                            able,
                            "co:op does not list this box, so it cannot be stopped from here.",
                        )
                        .when(armed, |d| d.bg(theme::wash_control_hover()))
                        .on_click(cx.listener(move |this, _, _, cx| {
                            cx.stop_propagation();
                            if able {
                                this.arm_box(&key, cx);
                            }
                        })),
                    || format!("box-stop {}", b.container),
                ))
                .when(armed, |d| {
                    d.child(
                        float_card()
                            .absolute()
                            .right(px(30.))
                            .top(px(-5.))
                            .occlude()
                            .id("box-stop-choices")
                            .on_click(|_, _, cx| cx.stop_propagation())
                            .flex()
                            .items_center()
                            .gap(px(theme::SPACE_6))
                            .p(px(theme::SPACE_4))
                            .child(choice("Stop", false, gentle, cx))
                            .when(!ids.is_empty(), |d| {
                                d.child(choice(
                                    "Kill",
                                    true,
                                    "Ends its process at once and removes its containers.".to_string(),
                                    cx,
                                ))
                            }),
                    )
                })
            }
        })
        .into_any_element()
}

/// An address a box publishes on this Mac, as the container runtime reports it, named after the
/// project's serve port when it is one. The Boxes rows and every Open preview open these alone.
#[derive(Clone)]
pub(crate) struct PortLink {
    pub(crate) label: String,
    pub(crate) name: Option<String>,
    pub(crate) url: String,
    websocket: bool,
}

impl PortLink {
    pub(crate) fn new(address: &str, project: Option<&Project>) -> Self {
        let Some(port) = project.and_then(|p| p.serve_ports.iter().find(|p| p.address == address)) else {
            return Self { label: address.into(), name: None, url: port_url(address), websocket: false };
        };
        let name = if port.name.is_empty() { format!("Port {}", port.port) } else { port.name.clone() };
        let label = format!("{name} · {}", address.trim_start_matches("localhost:"));
        let url = format!("{}://{address}", port.scheme);
        let websocket = matches!(port.scheme.as_str(), "ws" | "wss");
        Self { label, name: Some(name), url, websocket }
    }

    pub(crate) fn hint(&self) -> String {
        let action = if self.websocket { "Copy" } else { "Open" };
        format!("{action} {}", self.url)
    }

    pub(crate) fn open(&self, shell: &mut Shell, cx: &mut Context<Shell>) {
        if self.websocket {
            shell.copy(&self.url, cx);
        } else {
            cx.open_url(&self.url);
        }
    }
}

/// Where a published port opens in the browser: on this Mac, and the first port of a range
/// ("0.0.0.0:8000-8010" opens port 8000).
fn port_url(port: &str) -> String {
    let port = port.replace("0.0.0.0:", "localhost:");
    let first = match port.rsplit_once(':') {
        Some((host, range)) => format!("{host}:{}", range.split('-').next().unwrap_or(range)),
        None => port,
    };
    format!("http://{first}")
}

// A project stays in the table once, even when its services stop while a
// session keeps running. Include consumers with no local containers at all.
fn project_groups<'a>(w: &'a World, scope: &Scope, boxes: &[&'a BoxStat]) -> Vec<&'a str> {
    let mut groups = Vec::new();
    for name in boxes.iter().filter(|b| !b.internal).map(|b| b.group.as_str()).chain(
        w.projects.iter().filter(|p| scope.has_project(&p.name) && (p.dev_server || p.compose || p.auto_services)).map(|p| p.name.as_str()),
    ) {
        if !groups.contains(&name) {
            groups.push(name);
        }
    }
    if let Some(selected) = scope.project.as_deref()
        && let Some(i) = groups.iter().position(|name| *name == selected)
    {
        groups[..=i].rotate_right(1);
    }
    groups
}

fn start_action(p: &Project, server_running: bool, compose_running: bool) -> Option<ServiceAction> {
    if p.dev_server {
        return (!server_running).then_some(ServiceAction::Serve);
    }
    (!compose_running && (p.compose || p.auto_services)).then_some(ServiceAction::Start)
}

fn group_row() -> Div {
    div()
        .h(px(40.))
        .flex_none()
        .px(px(theme::SPACE_16))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        .bg(theme::white(0.02)) // wash: a group header's band
        .border_b_1()
        .border_color(theme::rule())
}

/// The end of a container's log, in a drawer under the table. Log lines are
/// long, so the drawer takes the page's full width and the table keeps its own.
fn log_panel(shell: &Shell, tail: &LogTail, cx: &mut Context<Shell>) -> Div {
    let lines = tail.lines.lock().unwrap_or_else(|e| e.into_inner());
    let total = tail.completed.load(std::sync::atomic::Ordering::Relaxed).max(lines.len());
    let scroll = shell.scroll_on("container-log", &shell.tail_scroll);
    div()
        .h(px(340.))
        .flex_none()
        .w_full()
        .flex()
        .flex_col()
        .bg(theme::rail())
        .border_t_1()
        .border_color(theme::ring())
        .child(
            div()
                .flex_none()
                .px(px(theme::SPACE_28))
                .pt(px(theme::SPACE_12))
                .pb(px(theme::SPACE_12))
                .flex()
                .items_center()
                .gap(px(theme::SPACE_12))
                .border_b_1()
                .border_color(theme::rule())
                .child(
                    div()
                        .flex_1()
                        .min_w_0()
                        .flex()
                        .flex_col()
                        .gap(px(theme::SPACE_2))
                        .child(div().font_family(MONO).type_md().text_color(theme::text()).clipped(tail.container.clone()))
                        .child(div().type_base().text_color(theme::muted()).child(format!(
                            "{} · the last {} lines of its log",
                            tail.role,
                            lines.len()
                        ))),
                )
                // At the end of the log the view stays there as lines arrive. Scrolled up, it
                // holds still, and this button goes back to the end.
                .child(if scroll.paused_source().is_some() {
                    div().into_any_element()
                } else {
                    div()
                        .flex()
                        .flex_none()
                        .items_center()
                        .gap(px(theme::SPACE_6))
                        .child(charts::pulse(theme::working()).size(px(theme::ICON_XS)))
                        .child(div().type_sm().font_weight(FontWeight::SEMIBOLD).text_color(theme::working()).child("Following"))
                        .into_any_element()
                })
                .child(icon_button("close-log", Glyph::Close, "Closes the log").on_click(cx.listener(|this, _, _, cx| {
                    this.close_log();
                    cx.notify();
                }))),
        )
        .child(
            div().flex_1().min_h_0().relative().flex().flex_col().child(scroll.keyed(
            div()
                .id("container-log")
                .track_scroll(&shell.tail_scroll)
                .flex_1()
                .min_h_0()
                .overflow_y_scroll()
                .px(px(theme::SPACE_28))
                .py(px(theme::SPACE_12))
                .flex()
                .flex_col()
                .font_family(MONO)
                .type_sm()
                .line_height(px(theme::LINE_MD)) // looser: log output reads line by line
                .when(!lines.is_empty(), |d| d.child(crate::controls::probe(shell.output("container-log", lines.iter(), total, 0, cx), || "container log text")))
                .when(lines.is_empty(), |d| {
                    d.child(div().font_family(theme::SANS).text_color(theme::muted()).child("This container has printed nothing yet."))
                })
                .scrolled(&scroll),
                &shell.scroll_stop("container-log", cx),
                shell.output_field("container-log"),
                cx,
            ))
            .children(scroll.log_arrows(2, total, cx)),
        )
}

pub fn render(shell: &Shell, w: &World, window: &gpui::Window, cx: &mut Context<Shell>) -> impl IntoElement {
    // Start services' review sits beside the page, as Network's panels do, so the table takes the
    // width left of it and scrolls sideways when that is less than the table needs.
    let beside = super::network::services_panel_open(shell) || shell.project_panel_here();
    let side = if beside { PANEL_WIDTH } else { 0. };
    let room = f32::from(window.viewport_size().width) - RAIL - side - 2. * TABLE_PAD;
    let table_width = room.max(MIN_TABLE);
    let cols = Columns::for_table(table_width);
    let boxes: Vec<&BoxStat> = w.service_boxes_in(&shell.scope).collect();
    // The ports menu's box is gone or has one port left: the menu has no chip to hang from.
    let held = |b: &&BoxStat| shell.ports_of.as_deref() == Some(b.container.as_str()) && b.ports.len() > 1;
    if shell.run_menu == Some("ports") && !boxes.iter().any(held) {
        let shell = cx.entity();
        cx.defer(move |cx| shell.update(cx, |this, cx| this.shut_run_menu(cx)));
    }
    let incomplete = boxes.iter().any(|b| b.stats_missing);
    let total = |value: String| if incomplete { "—".to_string() } else { value };
    // An empty sum of floats is negative zero, which prints as -0.
    let cpu: f32 = boxes.iter().map(|b| b.cpu).sum::<f32>() + 0.0;
    let mem: u64 = boxes.iter().map(|b| b.mem).sum();
    // The filter carries every box's traffic a second time, so it is left
    // out of the totals.
    let own = || boxes.iter().filter(|b| b.role != "network filter");
    let rx: f32 = own().map(|b| b.rx_rate).sum::<f32>() + 0.0;
    let tx: f32 = own().map(|b| b.tx_rate).sum::<f32>() + 0.0;
    // A helper that serves one session is listed with that session. The rest are coop's own.
    let sessions: Vec<&Option<String>> = boxes.iter().filter(|b| !b.internal && b.exec.is_some()).map(|b| &b.exec).collect();
    let attached: Vec<&BoxStat> = boxes.iter().filter(|b| b.internal && sessions.contains(&&b.exec)).copied().collect();
    let helpers: Vec<&BoxStat> = boxes.iter().filter(|b| b.internal && !sessions.contains(&&b.exec)).copied().collect();
    let tail = |points: Vec<(f64, f32)>| -> Vec<f32> { points.into_iter().map(|p| p.1).collect() };
    let cpu_hist = tail(sum_tail(boxes.iter().map(|b| &b.cpu_hist), 60, f64::INFINITY));
    let mem_hist = tail(sum_tail(boxes.iter().map(|b| &b.mem_hist), 60, f64::INFINITY));
    let net_hist = tail(sum_tail(own().flat_map(|b| [&b.rx_hist, &b.tx_hist]), 60, f64::INFINITY));

    // Each figure split between your containers and coop's helpers, in the tile's caption.
    let split = |figure: &dyn Fn(&BoxStat) -> f64, show: &dyn Fn(f64) -> String| {
        let part = |internal: bool| -> Option<String> {
            let selected: Vec<&&BoxStat> = boxes.iter().filter(|b| b.internal == internal).collect();
            (!selected.iter().any(|b| b.stats_missing)).then(|| show(selected.iter().map(|b| figure(b)).sum::<f64>() + 0.0))
        };
        match (part(false), part(true)) {
            (Some(yours), Some(helpers)) => format!("{yours} yours · {helpers} co:op’s helpers"),
            _ if !w.boxes_loaded => "—".into(),
            _ => "Some readings unavailable".into(),
        }
    };
    let [containers, cpu_tile, memory, traffic] = [
        stat_tile(
            Glyph::Boxes,
            "Containers",
            boxes.len().to_string(),
            format!(
                "{} yours · {} co:op’s helpers",
                boxes.iter().filter(|b| !b.internal).count(),
                boxes.iter().filter(|b| b.internal).count()
            ),
            div(),
        )
        .id("boxes-containers")
        .when_some(w.checkout_storage, |tile, storage| {
            tile.tipped(format!(
                "Private checkouts across all projects\n{}\nShared disk blocks can make these estimates high.",
                storage.summary()
            ))
        })
        .into_any_element(),
        stat_tile(
            Glyph::Usage,
            "CPU",
            total(format!("{cpu:.0}%")),
            split(&|b| b.cpu as f64, &|v| format!("{v:.0}%")),
            charts::sparkline(cpu_hist, theme::success()).size_full(),
        )
        .id("boxes-cpu")
        .tipped("100% is one core")
        .into_any_element(),
        stat_tile(
            Glyph::Memory,
            "Memory",
            total(fmt_bytes(mem as f64)),
            split(&|b| b.mem as f64, &|v| fmt_bytes(v)),
            charts::sparkline(mem_hist, theme::cyan()).size_full(),
        )
        .into_any_element(),
        stat_tile(
            Glyph::Network,
            "Container traffic",
            total(fmt_rate((rx + tx) as f64)),
            if incomplete && !w.boxes_loaded {
                "—".into()
            } else if incomplete {
                "Some readings unavailable".into()
            } else {
                format!("{} in · {} out", fmt_rate(rx as f64), fmt_rate(tx as f64))
            },
            charts::sparkline(net_hist, theme::cyan()).size_full(),
        )
        .into_any_element(),
    ];
    // Keep every figure inside its tile beside a review, even at the minimum window size.
    let tile_row = || div().flex().flex_none().gap(px(theme::SPACE_16));
    let tiles = if room < TILES_IN_A_ROW / 2. {
        tile_row().flex_col().children([containers, cpu_tile, memory, traffic].map(|tile| tile_row().child(tile)))
    } else if room < TILES_IN_A_ROW {
        div().flex().flex_col().flex_none().gap(px(theme::SPACE_16)).child(tile_row().child(containers).child(cpu_tile)).child(tile_row().child(memory).child(traffic))
    } else {
        tile_row().child(containers).child(cpu_tile).child(memory).child(traffic)
    };

    let header = div()
        .h(px(38.))
        .flex_none()
        .px(px(ROW_PAD))
        .flex()
        .items_center()
        .gap(px(cols.gap))
        .border_b_1()
        .border_color(theme::rule())
        .child(div().flex_1().min_w_0().type_sm().font_weight(FontWeight::SEMIBOLD).text_color(theme::muted()).child("Container"))
        .child(head("Role", cols.role, false))
        .child(head("Up", cols.uptime, false))
        .child(head("CPU", cols.cpu(), true))
        .child(head("Memory", cols.memory(), true))
        .child(head("In", RATE, true))
        .child(head("Out", RATE, true))
        .child(head("Procs", PROCS, true))
        .child(div().w(px(STOP)).flex_none());

    let groups = project_groups(w, &shell.scope, &boxes);
    // With a single consumer in view, its dependency rows can sit directly underneath it.
    let single_consumer = groups.iter().filter(|g| shell.scope.has_project(g)).count() == 1;
    let mut rows: Vec<AnyElement> = Vec::new();
    for (gi, g) in groups.iter().enumerate() {
        let members: Vec<&BoxStat> = boxes.iter().filter(|b| !b.internal && b.group == *g).copied().collect();
        // A private service goes away with its box. Only a persistent service
        // supplies the checkout for coop down.
        let stop = members.iter().find(|b| b.is_service() && !b.dir.is_empty()).map(|b| b.dir.clone());
        let related = !shell.scope.has_project(g);
        let project = w.project(g).filter(|_| !related);
        // The project's preview, as Overview reads it.
        let server_running = super::preview::running(w, g, None);
        let with: Vec<&BoxStat> = attached.iter().filter(|h| members.iter().any(|b| b.exec == h.exec)).copied().collect();
        let group = members.iter().chain(with.iter());
        let memory = if group.clone().any(|b| b.stats_missing) {
            "—".to_string()
        } else {
            fmt_bytes(group.map(|b| b.mem).sum::<u64>() as f64)
        };
        let count = members.len() + with.len();
        let name = g.to_string();
        let mut header =
            group_row().child(div().min_w_0().font_weight(FontWeight::MEDIUM).text_color(theme::text()).clipped(name.clone()));
        if count != 0 {
            let summary = format!("{count} {} · {}", if count == 1 { "container" } else { "containers" }, memory);
            let helper_memory = if with.iter().any(|h| h.stats_missing) {
                "memory unknown".to_string()
            } else {
                fmt_bytes(with.iter().map(|h| h.mem).sum::<u64>() as f64)
            };
            let ownership = format!("{} project containers · {} co:op’s helpers using {helper_memory}", members.len(), with.len());
            header = header.child(num(summary).type_base().text_color(theme::muted()).id(("usage", gi)).tipped(ownership));
        }
        if project.is_some() {
            let (at, on) = (name.clone(), shell.project_panel_here() && shell.project_form.as_ref().is_some_and(|f| f.project == name));
            header = header.child(
                crate::controls::small_icon_button(("box-settings", gi))
                    .when(on, |d| d.bg(theme::wash_control_hover()))
                    .tipped("Box settings: memory, CPU, network access and variables")
                    .child(icon(Glyph::Options, theme::ICON_SM, if on { theme::text() } else { theme::muted() }))
                    .on_click(cx.listener(move |this, _, _, cx| {
                        cx.stop_propagation();
                        if on {
                            this.close_project_form(cx);
                        } else {
                            this.open_settings_form(&at, super::project_settings::Place::Box, cx);
                        }
                    })),
            );
        }
        header = header.child(crate::controls::probe(div().relative().flex_1(), || format!("group space {g}")));
        if let Some(p) = project {
            let active = shell.active_console(&crate::start::console_label(&name, None), &p.path);
            // Start services' review, while coop reads it or the panel beside the page asks.
            let reviewing = shell.start_review.as_ref().filter(|s| s.project == name && s.fork.is_none() && s.done().is_none());
            // A terminal may be preparing the launch before the runtime has its first row.
            let missing = (p.dev_server && !server_running) || (!p.dev_server && p.compose && stop.is_none());
            // The button beside it says the rest: a Start button that nothing runs, the output's
            // moving mark that the services are starting.
            let unknown = missing
                && active.is_none()
                && reviewing.is_none()
                && (w.runtime_down
                    || (!w.demo && !w.boxes_loaded)
                    || p.status_problems.iter().any(|s| s.starts_with("containers:"))
                    || shell.scope.run.is_some()
                    || w.runs.iter().any(|r| r.project == name && r.name == "Dev server"));
            if unknown {
                let (word, why) = state_words(ServiceState::Unknown);
                let place = format!("services unknown {name}");
                header = header.child(crate::controls::probe(chip(word, theme::muted()).id(("services-unknown", gi)).tipped(why), || place));
            }
            if reviewing.is_some_and(|s| s.review().working == Some(crate::start::READING)) {
                header = header.child(ButtonSize::SMALL.busy(SharedString::from(format!("up-{gi}")), "Reading…"));
            } else if let Some(console) = active {
                let id = SharedString::from(format!("services-terminal-{gi}"));
                let (button, says) = if missing {
                    (ButtonSize::SMALL.working(Glyph::Boxes).button(id, "Show the output", false), "The services are starting. Shows what they print.")
                } else {
                    (ButtonSize::SMALL.button(id, "Show the output", false), "Shows what the services print.")
                };
                let place = format!("services output {name}");
                header = header.child(crate::controls::probe(
                    button.tipped(says).on_click(cx.listener(move |this, _, _, cx| this.show_console(console.clone(), cx))),
                    || place,
                ));
            } else if let Some(action) = start_action(p, server_running, stop.is_some()) {
                let (label, hint) = if action == ServiceAction::Serve {
                    ("Start dev server", "Starts this project’s dev server and its dependencies in the console.")
                } else {
                    ("Start services", "Starts this project’s services and its automatic dependencies.")
                };
                let (project, dir) = (name.clone(), p.path.clone());
                let place = format!("start-services {name}");
                header = header.child(crate::controls::probe(
                    ButtonSize::SMALL.button(SharedString::from(format!("up-{gi}")), label, false)
                        .tipped(hint)
                        .on_click(cx.listener(move |this, _, _, cx| this.services(&project, &dir, action, cx))),
                    || place,
                ));
            }
        }
        if let Some(dir) = stop.filter(|_| !related) {
            let place = format!("stop-services {name}");
            header = header.child(crate::controls::probe(
                ButtonSize::SMALL.button(SharedString::from(format!("down-{gi}")), "Stop services", false)
                    .tipped("Stops persistent services and any dev server another project started here. Keeps saved data.")
                    .on_click(cx.listener(move |this, _, _, cx| this.services(&name, &dir, ServiceAction::Stop, cx))),
                || place,
            ));
        }
        if !related || !single_consumer {
            rows.push(header.into_any_element());
        }
        // One box with the containers coop runs for it (its network guard and controller, and
        // the one that serves its files), which are counted with it. `sub` puts it under an
        // editor session's row.
        let one = |b: &BoxStat, sub: bool, rows: &mut Vec<AnyElement>, cx: &mut Context<Shell>| {
            let parts: Vec<&BoxStat> = attached.iter().filter(|h| h.exec.is_some() && h.exec == b.exec).copied().collect();
            if parts.is_empty() {
                rows.push(row(cols, shell, w, b, if sub { Place::SubPart } else { Place::Alone }, cx));
                return;
            }
            let open = shell.box_open.contains(&b.container);
            let mut sum = totals(b, parts.iter().copied());
            sum.name = format!("{} containers", parts.len() + 1);
            rows.push(row(cols, shell, w, &sum, if sub { Place::SubTotal(open) } else { Place::Total(open) }, cx));
            if open {
                let mut own = b.clone();
                if b.is_dev_server() || b.is_service() {
                    // The aggregate row keeps the links while the individual containers are visible.
                    own.ports.clear();
                }
                if !b.is_service() {
                    own.label = if b.agent.is_empty() && b.role == "session" { "command" } else { "agent" }.into();
                    own.role = String::new();
                }
                for part in std::iter::once(&own).chain(parts.iter().copied()) {
                    rows.push(row(cols, shell, w, part, if sub { Place::SubPart } else { Place::Part }, cx));
                }
            }
        };
        let mut told: Vec<&str> = Vec::new();
        for b in members.iter().copied() {
            let Some(session) = b.session.as_deref() else {
                one(b, false, &mut rows, cx);
                continue;
            };
            if told.contains(&session) {
                continue;
            }
            told.push(session);
            // An editor session: one row for everything it keeps, the box in use first.
            let mut kept: Vec<&BoxStat> = members.iter().copied().filter(|m| m.session.as_deref() == Some(session)).collect();
            kept.sort_by_key(|m| m.role == "standby");
            let parts: Vec<&BoxStat> =
                attached.iter().filter(|h| h.exec.is_some() && kept.iter().any(|m| m.exec == h.exec)).copied().collect();
            let key = format!("session:{session}");
            let open = shell.box_open.contains(&key);
            let lead = kept[0];
            let mut sum = totals(lead, kept.iter().skip(1).chain(parts.iter()).copied());
            sum.container = key;
            sum.label = if !lead.session_label.is_empty() {
                lead.session_label.clone()
            } else if lead.session_fork.is_empty() {
                "Editor session".into()
            } else {
                format!("Editor session in fork {}", lead.session_fork)
            };
            sum.agent = String::new();
            sum.name = if kept.len() == 1 { "1 agent".into() } else { format!("{} agents", kept.len()) };
            // Who is in use says more than the word for the row's kind.
            sum.role = match kept.iter().find(|m| m.role != "standby") {
                Some(m) => m.label.clone(),
                None => "standby".into(),
            };
            rows.push(row(cols, shell, w, &sum, Place::Total(open), cx));
            if open {
                for m in kept {
                    one(m, true, &mut rows, cx);
                }
            }
        }
    }
    // coop's own helpers are one line. coop starts and removes them itself,
    // so there is nothing to do with them but look.
    if !helpers.is_empty() {
        let memory: u64 = helpers.iter().map(|b| b.mem).sum();
        let load: f32 = helpers.iter().map(|b| b.cpu).sum::<f32>() + 0.0;
        let open = shell.show_helpers;
        rows.push(
            interactive(group_row().id("helpers"))
                .hover(|s| s.bg(theme::wash_hover()))
                .on_click(cx.listener(|this, _, _, cx| {
                    this.show_helpers = !this.show_helpers;
                    cx.notify();
                }))
                .child(div().flex_none().font_weight(FontWeight::MEDIUM).text_color(theme::body()).child("co:op’s helpers"))
                .child(
                    num(if !w.boxes_loaded && !w.demo {
                        format!("{} containers", helpers.len())
                    } else if helpers.iter().any(|b| b.stats_missing) {
                        format!("{} containers · some readings unavailable", helpers.len())
                    } else {
                        format!("{} containers · {} · {load:.0}% CPU", helpers.len(), fmt_bytes(memory as f64))
                    })
                        .type_base()
                        .text_color(theme::muted()),
                )
                .child(div().flex_1())
                .child(icon(if open { Glyph::OpensBelow } else { Glyph::Right }, theme::ICON_MD, theme::muted()))
                .into_any_element(),
        );
        if open {
            for b in &helpers {
                rows.push(row(cols, shell, w, b, Place::Alone, cx));
            }
        }
    }

    let mut notes = Vec::new();
    for p in w.projects.iter().filter(|p| shell.scope.has_project(&p.name)) {
        for problem in &p.status_problems {
            if problem.starts_with("uses:") || problem.starts_with("containers:") {
                crate::live::push_status_problem(&mut notes, &p.name, problem, w.runtime_down);
            }
        }
    }
    let table = shell.list_root(crate::panels::List::Main, div().id("boxes"))
        .flex_1()
        .min_h_0()
        .w_full()
        .overflow_y_scroll()
        .px(px(TABLE_PAD))
        .pb(px(theme::SPACE_28))
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_16))
        .child(tiles)
        .child({
            let columns = shell.scroll("box-columns");
            div()
                .id("box-columns")
                .flex_none()
                .overflow_x_scroll()
                .child(panel().min_w(px(MIN_TABLE)).flex().flex_col().child(header).children(rows).when(
                    boxes.is_empty() && groups.is_empty(),
                    |d| d.child(empty_state(Glyph::Boxes, "No box is running", "A box starts when an agent or a loop runs.")),
                ))
                .scrolled_sideways(&columns)
        })
        .children(super::overview::read_notices(w, &notes, cx))
        .scrolled(&shell.scroll("boxes"));

    div()
        .flex_1()
        .min_h_0()
        .flex()
        .flex_col()
        .mr(px(side))
        .child(table)
        .when_some(shell.tail.clone(), |d, tail| d.child(log_panel(shell, &tail, cx)))
}

impl Shell {
    /// How the Boxes page can stop a row's box: a loop and a fork's loop through coop, and an
    /// agent this window started by ending its conversation's agent. `None` for a box some
    /// other program keeps, which coop has no command to stop.
    pub fn box_stop(&self, w: &World, b: &BoxStat) -> Option<BoxStop> {
        let (project, session) = (b.group.as_str(), b.session_label.as_str());
        if let Some(name) = session.strip_prefix("Fork: ").and_then(|_| {
            self.fork_threads.keys().find(|(p, name)| p == project && session_label("Fork", name) == session).map(|(_, name)| name.clone())
        }) {
            return Some(BoxStop::ForkTalk(name));
        }
        if let Some(task) = self.run_talk(w, project, session) {
            return Some(BoxStop::Talk(task));
        }
        coop_box_stop(w, b)
    }

    /// The first press on a row's stop button: it offers Stop and Kill for six seconds.
    pub fn arm_box(&mut self, key: &str, cx: &mut Context<Self>) {
        let key = format!("box:{key}");
        if self.delete_waits(&key) {
            self.delete_armed = None;
            return cx.notify();
        }
        self.arm(key, cx);
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    /// A service's row shows its state only as the mark, so the mark's hover has both the word and
    /// its explanation; a box's mark keeps the word alone.
    #[test]
    fn a_services_mark_explains_its_state() {
        use ServiceState::*;
        let says = [Healthy, Reachable, Starting, Unhealthy, Unreachable, Running, Stopped, Unknown].map(|s| mark_says(s, true));
        assert_eq!(says[0], "Ready. The container’s health check passed.");
        assert_eq!(says[1], "Ready. All configured TCP ports accepted a connection on this Mac. Application health is unknown.");
        assert_eq!(says[4], "Unhealthy. A published TCP port is unavailable on this Mac.");
        assert_eq!(says.iter().collect::<std::collections::HashSet<_>>().len(), says.len(), "each state keeps its own sentence");
        assert_eq!(mark_says(Running, false), "Running");
    }

    #[test]
    fn widening_the_window_never_takes_space_from_container_names() {
        let mut previous = 0.;
        for window in 1180..=1800 {
            let table = window as f32 - RAIL - 2. * TABLE_PAD;
            let cols = Columns::for_table(table);
            let name = table - cols.fixed_width();
            assert!(name >= 190. && name + 0.01 >= previous, "{window}: {previous} -> {name}");
            if window >= 1320 {
                assert!(name >= 319.99, "{window}: {name}");
            }
            previous = name;
        }
        assert_eq!(Columns::for_table(1400.).graph, 100.);
    }

    /// At every width: 12pt or more between the CPU figure and the memory meter, and no meter too
    /// narrow to show a fraction; a narrow table drops it and keeps the figure.
    #[test]
    fn the_cpu_figure_and_the_memory_meter_stay_apart_at_every_width() {
        for window in 1000..=1800 {
            let cols = Columns::for_table((window as f32 - RAIL - 2. * TABLE_PAD).max(MIN_TABLE));
            assert!(cols.gap + cols.lead() >= BETWEEN_FIGURES - 0.01, "{window}");
            assert!(cols.meter().is_none_or(|m| m >= MIN_METER), "{window}");
            assert_eq!(cols.compact(), cols.meter().is_none());
        }
        assert!(Columns::for_table(1180. - RAIL - 2. * TABLE_PAD).compact());
        assert!(!Columns::for_table(1440. - RAIL - 2. * TABLE_PAD).compact());
    }

    #[test]
    fn project_headers_keep_starts_visible_without_duplicating_sessions() {
        let w = World {
            projects: vec![
                Project { name: "api".into(), compose: true, ..Default::default() },
                Project { name: "web".into(), auto_services: true, ..Default::default() },
                Project { name: "worker".into(), ..Default::default() },
            ],
            ..Default::default()
        };
        let session = BoxStat { group: "api".into(), role: "session".into(), ..Default::default() };
        let helper = BoxStat { group: "This Mac".into(), internal: true, ..Default::default() };
        assert_eq!(project_groups(&w, &Scope::default(), &[&session, &helper]), ["api", "web"]);
        let web = Scope { project: Some("web".into()), ..Default::default() };
        assert_eq!(project_groups(&w, &web, &[]), ["web"]);
        assert!(project_groups(&w, &Scope { project: Some("worker".into()), ..Default::default() }, &[]).is_empty());
    }

    #[test]
    fn consumer_sees_only_its_producers_dev_server_and_helpers() {
        let mut w = World {
            projects: vec![
                Project {
                    name: "web".into(),
                    dev_server: true,
                    auto_services: true,
                    auto_service_projects: vec!["/api".into()],
                    ..Default::default()
                },
                Project { name: "api".into(), path: "/api".into(), ..Default::default() },
            ],
            ..Default::default()
        };
        let server = BoxStat {
            group: "api".into(),
            label: "Dev server".into(),
            role: "session".into(),
            exec: Some("dev".into()),
            ..Default::default()
        };
        let helper = BoxStat { internal: true, role: "network filter".into(), ..server.clone() };
        let other = BoxStat { label: "Command".into(), exec: Some("cmd".into()), ..server.clone() };
        w.boxes = vec![server, helper, other];
        let scope = Scope { project: Some("web".into()), ..Default::default() };
        let shown: Vec<_> = w.service_boxes_in(&scope).collect();
        assert_eq!(shown.iter().map(|b| b.role.as_str()).collect::<Vec<_>>(), ["session", "network filter"]);
        assert_eq!(project_groups(&w, &scope, &shown), ["web", "api"]);
        assert_eq!(w.service_boxes_in(&Scope::default()).count(), 3);
        assert_eq!(w.boxes_in(&scope).count(), 0);
        assert_eq!(consumers(&w, "api"), ["web"]);
        assert!(consumers(&w, "web").is_empty());
        let web = w.project("web").unwrap();
        assert_eq!(start_action(web, w.dev_server_runs("web").next().is_some(), false), Some(ServiceAction::Serve));
        assert_eq!(start_action(web, false, true), Some(ServiceAction::Serve));
        assert_eq!(start_action(web, true, false), None);
        assert_eq!(start_action(&Project { compose: true, ..Default::default() }, false, false), Some(ServiceAction::Start));
    }

    #[test]
    fn a_port_opens_on_this_mac_and_a_range_at_its_first_port() {
        assert_eq!(port_url("localhost:31372"), "http://localhost:31372");
        assert_eq!(port_url("0.0.0.0:4310"), "http://localhost:4310");
        assert_eq!(port_url("0.0.0.0:8000-8010"), "http://localhost:8000");
        assert_eq!(port_url("192.168.1.5:9000-9001"), "http://192.168.1.5:9000");
    }
}
