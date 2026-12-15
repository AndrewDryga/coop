use gpui::{AnyElement, Context, Div, FontWeight, IntoElement, SharedString, div, prelude::*, px, relative};

use crate::charts;
use crate::model::*;
use crate::theme::{self, MONO};
use crate::ui::*;

fn head(label: &str, w: f32, right: bool) -> Div {
    div()
        .w(px(w))
        .flex_none()
        .text_size(px(12.))
        .font_weight(FontWeight::SEMIBOLD)
        .text_color(theme::muted())
        .when(right, |d| d.text_align(gpui::TextAlign::Right))
        .child(label.to_string())
}

// Header and data share widths so the name can shrink without colliding with the role.
#[derive(Clone, Copy)]
struct Columns {
    role: f32,
    uptime: f32,
    graph: f32,
    meter: f32,
    gap: f32,
}

impl Columns {
    fn cpu(self) -> f32 {
        self.graph + 64.
    }
    fn memory(self) -> f32 {
        self.meter + 90.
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

/// One container. A click opens the end of its log, which changes nothing. A session's row
/// carries the sum of its containers, and a click shows them.
fn row(cols: Columns, shell: &Shell, w: &World, b: &BoxStat, place: Place, cx: &mut Context<Shell>) -> AnyElement {
    let busy = b.cpu > 150.0;
    let hue = if busy { theme::amber() } else { theme::success() };
    let mem_frac = if b.mem_limit > 0 { b.mem as f32 / b.mem_limit as f32 } else { 0.0 };
    let figure = |value: String| if b.stats_missing { "—".to_string() } else { value };
    let rate = |v: f32| {
        num(figure(fmt_rate(v as f64))).w(px(78.)).flex_none().text_align(gpui::TextAlign::Right).text_color(if v > 1.0 {
            theme::body()
        } else {
            theme::muted()
        })
    };
    let on = !matches!(place, Place::Total(_) | Place::SubTotal(_))
        && (shell.tail.as_ref().is_some_and(|t| t.container == b.container) || shell.shows_log_of(&b.container));
    let (container, role, cli) = (b.container.clone(), b.role.clone(), b.runtime_cli.clone());
    let total = matches!(place, Place::Total(_) | Place::SubTotal(_));
    let nested = matches!(place, Place::Part | Place::SubTotal(_) | Place::SubPart);
    let part = matches!(place, Place::Part | Place::SubPart);
    // A refresh can reorder rows between a press and its release. Keep focus and
    // the pending click with their container, distinguishing its total from its log.
    action(SharedString::from(format!("box-{total}-{container}")))
        .h(px(44.))
        .flex_none()
        .px(px(16.))
        .flex()
        .items_center()
        .gap(px(cols.gap))
        .border_b_1()
        .border_color(theme::rule())
        .when(cols.graph < 100., |d| d.tooltip(tip(b.container.clone())))
        .when(on, |d| d.bg(theme::white(0.05)))
        .when(!on, |d| d.hover(|s| s.bg(theme::white(0.025))))
        .when(nested, |d| d.bg(theme::white(0.015)))
        .on_click(cx.listener(move |this, _, _, cx| {
            if total {
                if !this.box_open.remove(&container) {
                    this.box_open.insert(container.clone());
                }
                cx.notify();
            } else {
                this.open_log(&container, &role, &cli, cx)
            }
        }))
        // What it is, in a person's words; then the container's own name, for the terminal.
        .child(
            div()
                .flex_1()
                .min_w_0()
                .flex()
                .items_center()
                .gap(px(10.))
                .when(matches!(place, Place::SubTotal(_)), |d| d.child(div().w(px(23.)).flex_none()))
                .when(place == Place::SubPart, |d| d.child(div().w(px(46.)).flex_none()))
                .when_some(
                    Some(place).and_then(|p| if let Place::Total(open) | Place::SubTotal(open) = p { Some(open) } else { None }),
                    |d, open| d.child(icon(if open { "chevron-down" } else { "right" }, 13., theme::muted())),
                )
                .when(place == Place::Part, |d| d.child(div().w(px(23.)).flex_none()))
                .child(div().size(px(6.)).flex_none().rounded(px(3.)).bg(hue))
                .when(!b.agent.is_empty() && !part, |d| d.child(agent_icon(&b.agent, RunKind::Run, 14., theme::text())))
                .child(
                    div()
                        .min_w_0()
                        .max_w(px(260.))
                        .truncate()
                        .text_size(px(13.))
                        .font_weight(FontWeight::MEDIUM)
                        .text_color(if part { theme::body() } else { theme::text() })
                        .child(b.label.clone()),
                )
                // A container coop did not start is called by its own name, said once.
                .when(b.label != b.container && cols.graph >= 100., |d| {
                    d.child(
                        div()
                            .min_w_0()
                            .truncate()
                            .font_family(MONO)
                            .text_size(px(11.5))
                            .text_color(theme::white(0.3))
                            .child(b.name.clone()),
                    )
                }),
        )
        .child({
            // A service's name is already in front, so its role is one word. After it, where
            // the container answers on this Mac.
            let role = if part && b.role == b.label {
                String::new()
            } else if b.role.strip_prefix("service: ") == Some(b.label.as_str()) {
                "service".to_string()
            } else {
                b.role.clone()
            };
            div()
                .w(px(cols.role))
                .flex_none()
                .flex()
                .items_center()
                .gap(px(8.))
                .text_size(px(12.5))
                .text_color(theme::body())
                .child(div().flex_none().child(role))
                .when_some(b.ports.first(), |d, first| {
                    // Each address opens in the browser. The click stays here: it does not open the log.
                    let first_url = port_url(first);
                    let link = action(SharedString::from(format!("port-{}-0", b.container)))
                        .min_w_0()
                        .truncate()
                        .font_family(MONO)
                        .text_size(px(11.5))
                        .text_color(theme::cyan())
                        .hover(|s| s.underline())
                        .on_click(move |_, _, cx| {
                            cx.stop_propagation();
                            cx.open_url(&first_url)
                        })
                        .child(first.clone());
                    // The column holds one address. A "+N" opens a menu of all of them.
                    let more = (b.ports.len() > 1).then(|| {
                        let open = shell.run_menu == Some("ports") && shell.ports_of.as_deref() == Some(b.container.as_str());
                        let key = b.container.clone();
                        let rows = |cx: &mut Context<Shell>| b.ports.iter().enumerate().map(|(i, port)| {
                            let url = port_url(port);
                            menu_row(SharedString::from(format!("ports-{}-{i}", b.container)), None, port.clone(), None, false)
                                .font_family(MONO)
                                .text_color(theme::cyan())
                                .on_click(cx.listener(move |this, _, _, cx| {
                                    cx.stop_propagation();
                                    this.shut_run_menu(cx);
                                    cx.open_url(&url)
                                }))
                        }).collect::<Vec<_>>();
                        div().relative().flex_none().child(
                            action(SharedString::from(format!("ports-{}", b.container)))
                                .px(px(6.))
                                .rounded(px(5.))
                                .bg(theme::white(if open { 0.14 } else { 0.08 }))
                                .hover(|s| s.bg(theme::white(0.14)))
                                .font_family(MONO)
                                .text_size(px(11.5))
                                .text_color(theme::body())
                                .child(format!("+{}", b.ports.len() - 1))
                                .on_click(cx.listener(move |this, _, _, cx| {
                                    cx.stop_propagation();
                                    this.ports_of = Some(key.clone());
                                    this.toggle_run_menu("ports", "", cx)
                                }))
                                .when(open, |d| {
                                    let menu = super::tasks::menu_card("menu-ports", 220., cx).top(relative(1.)).right_0().mt(px(4.));
                                    d.child(gpui::deferred(menu.children(rows(cx))))
                                }),
                        )
                    });
                    d.child(div().min_w_0().flex().items_center().gap(px(6.)).child(link).children(more))
                })
        })
        .child(div().w(px(cols.uptime)).flex_none().text_size(px(12.5)).text_color(theme::muted()).truncate().child(b.uptime.clone()))
        .child(
            div()
                .w(px(cols.cpu()))
                .flex_none()
                .flex()
                .items_center()
                .gap(px(10.))
                .child(div().w(px(cols.graph)).h(px(22.)).child(charts::sparkline(b.cpu_hist.tail(ROW_SPARK), hue).size_full()))
                .child(num(figure(format!("{:.0}%", b.cpu))).flex_1().text_align(gpui::TextAlign::Right).text_color(if busy {
                    theme::amber()
                } else {
                    theme::body()
                })),
        )
        .child(
            div()
                .w(px(cols.memory()))
                .flex_none()
                .flex()
                .items_center()
                .gap(px(10.))
                .child(meter(mem_frac, theme::body()).w(px(cols.meter)).flex_none())
                .child(num(figure(fmt_bytes(b.mem as f64))).text_color(theme::body())),
        )
        .child(rate(b.rx_rate))
        .child(rate(b.tx_rate))
        .child(num(figure(b.pids.to_string())).w(px(44.)).flex_none().text_align(gpui::TextAlign::Right).text_color(theme::muted()))
        // A box's own row can stop it. The first press offers Stop and Kill; one of them does it.
        .child({
            let top = matches!(place, Place::Alone | Place::Total(_) | Place::SubTotal(_)) && !b.is_service() && !b.internal;
            let cell = div().relative().w(px(26.)).flex_none().flex().justify_end();
            if !top {
                cell
            } else {
                let how = shell.box_stop(w, &b.group, &b.role, &b.session_label);
                // What coop calls the boxes of this row: one box, or every box of an editor session.
                let mut ids: Vec<String> = match b.container.strip_prefix("session:") {
                    Some(session) => {
                        w.boxes.iter().filter(|x| x.session.as_deref() == Some(session)).filter_map(|x| x.exec.clone()).collect()
                    }
                    None => b.exec.clone().into_iter().collect(),
                };
                ids.dedup();
                let armed = shell.delete_waits(&format!("box:{}", b.container));
                let key = b.container.clone();
                let able = how.is_some() || !ids.is_empty();
                let choice = |name: &'static str, kill: bool, about: String, cx: &mut Context<Shell>| {
                    let (project, how, ids) = (b.group.clone(), how.clone(), ids.clone());
                    let confirm = format!("box:{}", b.container);
                    action(if kill { "box-kill" } else { "box-halt" })
                        .h(px(24.))
                        .px(px(9.))
                        .flex()
                        .items_center()
                        .rounded(px(6.))
                        .text_size(px(12.))
                        .font_weight(FontWeight::MEDIUM)
                        .text_color(if kill { theme::danger() } else { theme::text() })
                        .bg(if kill { theme::alpha(theme::danger(), 0.14) } else { theme::white(0.08) })
                        .hover(|s| s.bg(if kill { theme::alpha(theme::danger(), 0.26) } else { theme::white(0.16) }))
                        .tooltip(tip(about))
                        .child(name)
                        .on_click(cx.listener(move |this, _, _, cx| {
                            cx.stop_propagation();
                            if this.delete_waits(&confirm) {
                                this.stop_box(&project, how.clone(), ids.clone(), kill, cx);
                            }
                        }))
                };
                let gentle = match &how {
                    Some(crate::ui::BoxStop::Loop) => "Stops the loop now. Its task stays in progress.".to_string(),
                    Some(crate::ui::BoxStop::Fork(name)) => format!("Stops fork {name}'s loop. Its work is kept."),
                    Some(_) => "Stops this agent. Your next message starts it again.".to_string(),
                    None if ids.len() > 1 => format!("Asks each of its {} boxes to stop and waits up to 15 seconds for each.", ids.len()),
                    None => "Asks the box to stop and waits up to 15 seconds.".to_string(),
                };
                cell.child(
                    action_if("box-stop", able)
                        .size(px(22.))
                        .flex()
                        .items_center()
                        .justify_center()
                        .rounded(px(5.))
                        .when(armed, |d| d.bg(theme::white(0.10)))
                        .when(able && !armed, |d| d.opacity(0.45).hover(|s| s.opacity(1.0).bg(theme::white(0.10))))
                        .when(!able, |d| d.opacity(0.2))
                        .tooltip(tip(if able {
                            "Stop or kill this box"
                        } else {
                            "coop does not list this box, so it cannot be stopped from here."
                        }))
                        .child(icon(if armed { "x" } else { "power" }, 13., theme::muted()))
                        .on_click(cx.listener(move |this, _, _, cx| {
                            cx.stop_propagation();
                            if able {
                                this.arm_box(&key, cx);
                            }
                        })),
                )
                .when(armed, |d| {
                    d.child(
                        div()
                            .absolute()
                            .right(px(30.))
                            .top(px(-1.))
                            .occlude()
                            .id("box-stop-choices")
                            .on_click(|_, _, cx| cx.stop_propagation())
                            .flex()
                            .items_center()
                            .gap(px(6.))
                            .p(px(3.))
                            .rounded(px(8.))
                            .bg(theme::surface())
                            .border_1()
                            .border_color(theme::white(0.10))
                            .child(choice("Stop", false, gentle, cx))
                            .when(!ids.is_empty(), |d| {
                                d.child(choice(
                                    "Kill",
                                    true,
                                    "Ends its process at once, without waiting, and removes its containers.".to_string(),
                                    cx,
                                ))
                            }),
                    )
                })
            }
        })
        .into_any_element()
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
    for name in boxes
        .iter()
        .filter(|b| !b.internal)
        .map(|b| b.group.as_str())
        .chain(w.projects.iter().filter(|p| scope.has_project(&p.name) && (p.compose || p.auto_services)).map(|p| p.name.as_str()))
    {
        if !groups.contains(&name) {
            groups.push(name);
        }
    }
    groups
}

fn group_row() -> Div {
    div()
        .h(px(40.))
        .flex_none()
        .px(px(16.))
        .flex()
        .items_center()
        .gap(px(10.))
        .bg(theme::white(0.02))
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
        .border_color(theme::white(0.10))
        .child(
            div()
                .flex_none()
                .px(px(28.))
                .pt(px(12.))
                .pb(px(10.))
                .flex()
                .items_center()
                .gap(px(10.))
                .border_b_1()
                .border_color(theme::rule())
                .child(
                    div()
                        .flex_1()
                        .min_w_0()
                        .flex()
                        .flex_col()
                        .gap(px(2.))
                        .child(
                            div().truncate().font_family(MONO).text_size(px(13.)).text_color(theme::text()).child(tail.container.clone()),
                        )
                        .child(div().text_size(px(12.5)).text_color(theme::muted()).child(format!(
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
                        .gap(px(7.))
                        .child(charts::pulse(theme::success(), 0.0).size(px(12.)))
                        .child(div().text_size(px(12.)).font_weight(FontWeight::SEMIBOLD).text_color(theme::success()).child("Following"))
                        .into_any_element()
                })
                .child(icon_button("close-log", "x", "Close log").on_click(cx.listener(|this, _, _, cx| {
                    this.close_log();
                    cx.notify();
                }))),
        )
        .child(
            div().flex_1().min_h_0().relative().flex().flex_col().child(
            div()
                .id("container-log")
                .track_scroll(&shell.tail_scroll)
                .flex_1()
                .min_h_0()
                .overflow_y_scroll()
                .px(px(28.))
                .py(px(10.))
                .flex()
                .flex_col()
                .font_family(MONO)
                .text_size(px(12.))
                .line_height(px(19.))
                .when(!lines.is_empty(), |d| d.child(shell.output("container-log", lines.iter(), total, 0, cx)))
                .when(lines.is_empty(), |d| {
                    d.child(div().font_family(theme::SANS).text_color(theme::muted()).child("This container has printed nothing yet."))
                })
                .scrolled(&scroll),
            )
            .children(scroll.log_arrows(2, total, cx)),
        )
}

pub fn render(shell: &Shell, w: &World, window: &gpui::Window, cx: &mut Context<Shell>) -> impl IntoElement {
    let cols = if f32::from(window.viewport_size().width) < 1400. {
        Columns { role: 134., uptime: 76., graph: 40., meter: 20., gap: 8. }
    } else {
        Columns { role: 176., uptime: 92., graph: 100., meter: 60., gap: 14. }
    };
    let boxes: Vec<&BoxStat> = w.boxes_in(&shell.scope).collect();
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
    let net_hist = tail(sum_tail(own().flat_map(|b| [&b.rx_hist, &b.tx_hist]), 60, f64::INFINITY));

    let tiles = div()
        .flex()
        .flex_none()
        .gap(px(16.))
        .child(stat_tile(
            "boxes",
            "Containers",
            boxes.len().to_string(),
            format!(
                "{} yours · {} of coop's own",
                boxes.iter().filter(|b| !b.internal).count(),
                boxes.iter().filter(|b| b.internal).count()
            ),
            div(),
        ))
        .child(stat_tile(
            "gauge",
            "CPU",
            total(format!("{cpu:.0}%")),
            "100% is one core".to_string(),
            charts::sparkline(cpu_hist, theme::success()).size_full(),
        ))
        .child(stat_tile("layers", "Memory", total(fmt_bytes(mem as f64)), "resident, all containers".to_string(), div()))
        .child(stat_tile(
            "network",
            "Container traffic",
            total(fmt_rate((rx + tx) as f64)),
            if incomplete { "Some readings unavailable".into() } else { format!("{} in · {} out", fmt_rate(rx as f64), fmt_rate(tx as f64)) },
            charts::sparkline(net_hist, theme::cyan()).size_full(),
        ));

    let header = div()
        .h(px(38.))
        .flex_none()
        .px(px(16.))
        .flex()
        .items_center()
        .gap(px(cols.gap))
        .border_b_1()
        .border_color(theme::rule())
        .child(div().flex_1().min_w_0().text_size(px(12.)).font_weight(FontWeight::SEMIBOLD).text_color(theme::muted()).child("Container"))
        .child(head("Role", cols.role, false))
        .child(head("Up", cols.uptime, false))
        .child(head("CPU", cols.cpu(), false))
        .child(head("Memory", cols.memory(), false))
        .child(head("In", 78., true))
        .child(head("Out", 78., true))
        .child(head("Procs", 44., true))
        .child(div().w(px(26.)).flex_none());

    let groups = project_groups(w, &shell.scope, &boxes);
    let mut rows: Vec<AnyElement> = Vec::new();
    for (gi, g) in groups.iter().enumerate() {
        let members: Vec<&BoxStat> = boxes.iter().filter(|b| !b.internal && b.group == *g).copied().collect();
        // A private service goes away with its box. Only a persistent service
        // supplies the checkout for coop down.
        let stop = members.iter().find(|b| b.is_service() && !b.dir.is_empty()).map(|b| b.dir.clone());
        let start = w.project(g).filter(|p| stop.is_none() && (p.compose || p.auto_services));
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
            group_row().child(div().min_w_0().truncate().font_weight(FontWeight::SEMIBOLD).text_color(theme::text()).child(name.clone()));
        if count != 0 {
            let summary = format!("{count} {} · {}", if count == 1 { "container" } else { "containers" }, memory);
            header = header.child(num(summary).text_size(px(12.5)).text_color(theme::muted()));
        }
        if let Some(p) = start {
            let note = if p.compose { "Services stopped" } else { "Services from other projects" };
            header = header.child(div().text_size(px(12.5)).text_color(theme::muted()).child(note));
        }
        let action = stop.map(|dir| (dir, false)).or_else(|| start.map(|p| (p.path.clone(), true)));
        if let Some((dir, up)) = action {
            let (id, label, hint) = if up {
                ("up", "Start services", "Starts this project's services and its automatic dependencies.")
            } else {
                ("down", "Stop services", "Stops this project's services, and its dev server when another project started it. Sessions you started and saved data stay in place.")
            };
            header = header.child(div().flex_1()).child(
                button(SharedString::from(format!("{id}-{gi}")), label, false)
                    .h(px(26.))
                    .tooltip(tip(hint))
                    .on_click(cx.listener(move |this, _, _, cx| this.services(&name, &dir, up, cx))),
            );
        }
        rows.push(header.into_any_element());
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
                .hover(|s| s.bg(theme::white(0.04)))
                .on_click(cx.listener(|this, _, _, cx| {
                    this.show_helpers = !this.show_helpers;
                    cx.notify();
                }))
                .child(div().flex_none().font_weight(FontWeight::SEMIBOLD).text_color(theme::body()).child("coop's own helpers"))
                .child(
                    num(if helpers.iter().any(|b| b.stats_missing) {
                        format!("{} containers · Some readings unavailable", helpers.len())
                    } else {
                        format!("{} containers · {} · {load:.0}% CPU", helpers.len(), fmt_bytes(memory as f64))
                    })
                        .text_size(px(12.5))
                        .text_color(theme::muted()),
                )
                .child(div().flex_1())
                .child(icon(if open { "chevron-up" } else { "chevron-down" }, 15., theme::muted()))
                .into_any_element(),
        );
        if open {
            for b in &helpers {
                rows.push(row(cols, shell, w, b, Place::Alone, cx));
            }
        }
    }

    let table = div()
        .id("boxes")
        .flex_1()
        .min_h_0()
        .w_full()
        .overflow_y_scroll()
        .px(px(28.))
        .pb(px(28.))
        .flex()
        .flex_col()
        .gap(px(16.))
        .child(tiles)
        .child(
            div().id("box-columns").flex_none().overflow_x_scroll().child(
                panel()
                    .min_w(px(850.))
                    .flex()
                    .flex_col()
                    .child(header)
                    .children(rows)
                    .when(boxes.is_empty() && groups.is_empty(), |d| d
                        .child(empty_state("boxes", "No box is running", "A box starts when an agent or a loop runs."))),
            ),
        )
        .children(super::overview::notes(w, cx))
        .scrolled(&shell.scroll("boxes"));

    div().flex_1().min_h_0().flex().flex_col().child(table).when_some(shell.tail.clone(), |d, tail| d.child(log_panel(shell, &tail, cx)))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn project_headers_keep_starts_visible_without_duplicating_sessions() {
        let mut w = World::default();
        w.projects = vec![
            Project { name: "api".into(), compose: true, ..Default::default() },
            Project { name: "web".into(), auto_services: true, ..Default::default() },
            Project { name: "worker".into(), ..Default::default() },
        ];
        let session = BoxStat { group: "api".into(), role: "session".into(), ..Default::default() };
        let helper = BoxStat { group: "This Mac".into(), internal: true, ..Default::default() };
        assert_eq!(project_groups(&w, &Scope::default(), &[&session, &helper]), ["api", "web"]);
        let web = Scope { project: Some("web".into()), ..Default::default() };
        assert_eq!(project_groups(&w, &web, &[]), ["web"]);
        assert!(project_groups(&w, &Scope { project: Some("worker".into()), ..Default::default() }, &[]).is_empty());
    }

    #[test]
    fn a_port_opens_on_this_mac_and_a_range_at_its_first_port() {
        assert_eq!(port_url("localhost:31372"), "http://localhost:31372");
        assert_eq!(port_url("0.0.0.0:4310"), "http://localhost:4310");
        assert_eq!(port_url("0.0.0.0:8000-8010"), "http://localhost:8000");
        assert_eq!(port_url("192.168.1.5:9000-9001"), "http://192.168.1.5:9000");
    }
}
