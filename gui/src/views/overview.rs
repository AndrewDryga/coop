use gpui::{AnyElement, Context, Div, FontWeight, IntoElement, SharedString, Stateful, Window, div, prelude::*, px};

use crate::charts::{self, Line};
use crate::controls::ClippedLabel;
use crate::setup::{count, noun};
use crate::model::*;
use crate::theme::{self, MONO};
use crate::ui::*;

/// Where a loop or a fork is in its cycle, and what that step means.
fn step_of(step: &str) -> (usize, gpui::Hsla, &'static str) {
    match step {
        "work" => (1, theme::text(), "the agent is making the change"),
        "gate" => (2, theme::working(), "the project’s checks are running"),
        "review" => (3, theme::cyan(), "a reviewer is reading the diff"),
        _ => (0, theme::text(), ""),
    }
}

/// A run's facts as one pill: what kind it is and which step it is on, the
/// roles its preset gave it, and the model and account it runs as. Each
/// section explains itself when the pointer rests on it.
///
/// A role's name is whatever its preset calls it, so the name is never what
/// picks an icon. The icon is the role's mode, which coop defines: an eye for
/// one that only reads, a pencil for one that may edit. The name is in the
/// tooltip, and beside the icon while that role works.
pub fn facts(ix: usize, r: &Run) -> Div {
    let (at, color, meaning) = step_of(&r.step);
    let kind_icon = match r.kind {
        RunKind::Loop => Glyph::Loop,
        RunKind::Fork => Glyph::Fork,
        RunKind::Editor => Glyph::Editor,
        RunKind::Run | RunKind::Task => Glyph::Run,
    };
    let about_step = match (at, r.kind) {
        (0, RunKind::Editor) => format!("Editor session, {}", r.step),
        (0, _) if r.step.is_empty() => r.kind.label().to_string(),
        (0, _) => format!("{} · {}", r.kind.label(), step_word(&r.step)),
        _ => format!("{} · step {at} of 3, {}: {meaning}", r.kind.label(), step_word(&r.step)),
    };
    let busy = r.peers.iter().filter(|p| p.busy).count();
    let (who, about) = run_who(r);

    joined()
        .child(
            section(("step", ix), true, if at > 1 { Some(color) } else { None })
                .tipped(about_step)
                // A loop at work moves its mark: the task in hand goes round its track.
                .child(if r.kind == RunKind::Loop && !r.step.is_empty() {
                    crate::charts::working(kind_icon, theme::ICON_SM, if at > 1 { color } else { theme::muted() }).into_any_element()
                } else {
                    icon(kind_icon, theme::ICON_SM, if at > 1 { color } else { theme::muted() }).into_any_element()
                })
                // Three pips: working, checking, reviewing. The lit ones are done or under way.
                .when(at > 0, |d| {
                    d.child(div().flex().items_center().gap(px(theme::SPACE_2)).children(
                        (1..=3).map(|i| div().w(px(4.)).h(px(4.)).rounded(px(1.)).bg(if i <= at { color } else { theme::white(0.18) })), // scale: 2 would make a 4-point square a dot // wash: an unlit step pip
                    ))
                })
                .when(!r.step.is_empty(), |d| {
                    d.child(
                        div()
                            .font_weight(FontWeight::MEDIUM)
                            .text_color(if at > 1 { color } else { theme::text() })
                            .whitespace_nowrap()
                            .child(step_word(&r.step)),
                    )
                }),
        )
        .when(!r.peers.is_empty(), |d| {
            // Short of room a busy role's name ends in an ellipsis, never cut by the pill's edge.
            d.child(section(("advisers", ix), false, if busy > 0 { Some(theme::cyan()) } else { None }).min_w_0().gap(px(theme::SPACE_6)).children(
                r.peers.iter().enumerate().map(|(k, p)| {
                    div()
                        .id(SharedString::from(format!("adviser-{ix}-{k}")))
                        .flex()
                        .map(|d| if p.busy { d.min_w_0() } else { d.flex_none() })
                        .items_center()
                        .gap(px(theme::SPACE_4))
                        .tipped(format!(
                            "{} · {} · {} · {}",
                            p.role,
                            if p.busy { "working now" } else { "idle" },
                            p.mode.means(),
                            p.target
                        ))
                        .child(icon(p.mode.icon(), theme::ICON_SM, if p.busy { theme::cyan() } else { theme::glyph_idle() }))
                        .when(p.busy, |d| {
                            d.child(
                                div().min_w_0().font_weight(FontWeight::MEDIUM).text_color(theme::cyan()).clipped(p.role.clone()),
                            )
                        })
                }),
            ))
        })
        .when(!who.is_empty(), |d| {
            d.child(
                section(("model", ix), false, None)
                    .min_w_0()
                    .when(!about.is_empty(), |d| d.tipped(about))
                    .child(div().min_w_0().text_color(theme::body()).clipped(who)),
            )
        })
}

/// The task a run works on, when its project lists it.
pub fn run_task<'a>(w: &'a World, r: &Run) -> Option<&'a Task> {
    let p = w.project(&r.project)?;
    p.tasks.iter().find(|t| if r.task.is_empty() { !r.title.is_empty() && t.title == r.title } else { t.id == r.task })
}

/// Who a run is, in plain words, and the rest for its tooltip: ("Claude · work", "Model
/// fable-5.2, effort high"). The agent's mark beside it is drawn from coop's agent name, never
/// from a name a person chose. The text is empty when the run names no agent and no account.
pub fn run_who(r: &Run) -> (String, String) {
    let target = Target::parse(&r.target);
    let agent = if r.agent.is_empty() { target.agent.clone() } else { r.agent.clone() };
    let name = if agent.is_empty() { String::new() } else { crate::setup::agent_name(&agent) };
    let who = [name, target.account.clone()].into_iter().filter(|s| !s.is_empty()).collect::<Vec<_>>().join(" · ");
    let about = match (target.model.is_empty(), target.effort.is_empty()) {
        (false, false) => format!("Model {}, effort {}", target.model, effort_name(&target.effort)),
        (false, true) => format!("Model {}", target.model),
        (true, false) => format!("Effort {}", effort_name(&target.effort)),
        (true, true) => String::new(),
    };
    (who, about)
}

/// What a run is doing, in plain words, and the file action behind it for the tooltip. With
/// subtasks it is the one the agent is on and how many are ticked, "Write the failing test · 1/5";
/// without, what it did last.
pub fn run_doing(w: &World, r: &Run) -> (String, String) {
    // coop lists a task's subtasks; a task read from its files has them in its task.md.
    let parsed;
    let subtasks = match run_task(w, r) {
        Some(t) if !t.subtasks.is_empty() => &t.subtasks[..],
        Some(t) => {
            parsed = t.docs.as_ref().map(|d| subtasks_of(&d.task)).unwrap_or_default();
            &parsed[..]
        }
        _ => &[],
    };
    if subtasks.is_empty() {
        return (r.last.clone(), String::new());
    }
    // The first one not ticked; when all are, the last.
    let at = subtasks.iter().position(|s| !s.0).unwrap_or(subtasks.len() - 1);
    (format!("{} · {}/{}", subtasks[at].1, subtasks.iter().filter(|s| s.0).count(), subtasks.len()), r.last.clone())
}

/// What a running row says while this Mac is offline.
pub const WAITING_FOR_NETWORK: &str = "Waiting for the network";

/// Why a run may need the person: it failed, it stopped, or its task has not
/// changed for a long time. None for a run that works as it should.
pub fn run_trouble(w: &World, r: &Run) -> Option<String> {
    if matches!(r.step.as_str(), "Failed" | "Merge conflict") {
        return Some(r.step.clone());
    }
    let task = run_task(w, r);
    if task.is_some_and(|t| t.state == TaskState::Blocked) {
        return Some("Blocked".into());
    }
    if w.offline {
        return Some(WAITING_FOR_NETWORK.into());
    }
    // As if nobody worked on it: a run that has not changed its task for hours reads as stalled.
    task?.stuck(false)
}

/// One running agent: whose mark it carries, what it works on, what it did
/// last, and how long and how much so far. A run in trouble says why.
fn run_row(ix: usize, r: &Run, cost: Option<f32>, trouble: Option<String>, (doing, action): (String, String)) -> Div {
    div()
        .flex_none()
        .min_h(px(76.))
        .px(px(theme::SPACE_16))
        .py(px(theme::SPACE_8))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_12))
        .when(ix > 0, |d| d.border_t_1().border_color(theme::rule()))
        .child(
            div()
                .relative()
                .size(px(32.))
                .flex_none()
                .flex()
                .items_center()
                .justify_center()
                .rounded(px(theme::RADIUS_8))
                .bg(theme::fill_control())
                .child(agent_icon(&r.agent, r.kind, theme::ICON_MD, theme::text()))
                .child(
                    div()
                        .absolute()
                        .right(px(-4.))
                        .bottom(px(-4.))
                        .size(px(14.))
                        .child(charts::pulse(theme::working()).size_full()),
                ),
        )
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
                        .gap(px(theme::SPACE_12))
                        .child(
                            div()
                                .id(("run-title", ix))
                                .min_w_0()
                                .flex_1()
                                .type_lg()
                                .font_weight(FontWeight::MEDIUM)
                                .text_color(theme::text())
                                .clipped(r.title.clone()),
                        )
                        // Offline is not the person's to fix: it waits in a quiet color.
                        .when_some(trouble, |d, why| {
                            if why == WAITING_FOR_NETWORK {
                                d.child(
                                    div()
                                        .id(("run-offline", ix))
                                        .flex_none()
                                        .role(gpui::Role::Label)
                                        .aria_value(WAITING_FOR_NETWORK)
                                        .tipped(WAITING_FOR_NETWORK)
                                        .child(icon(Glyph::Network, theme::ICON_SM, theme::muted())),
                                )
                            } else {
                                d.child(status(why, theme::warning()))
                            }
                        })
                        .when_some(r.started, |d, at| {
                            d.child(num(fmt_dur(elapsed(at))).flex_none().text_color(theme::text()).font_weight(FontWeight::MEDIUM))
                        }),
                )
                .child(
                    div()
                        .flex()
                        .items_center()
                        .gap(px(theme::SPACE_8))
                        .type_base()
                        .child(div().id(("run-project", ix)).flex_none().max_w(gpui::relative(0.36)).text_color(theme::body()).clipped(r.project.clone()))
                        .child(facts(ix, r)),
                )
                .child(
                    div()
                        .flex()
                        .items_center()
                        .gap(px(theme::SPACE_12))
                        .child(
                            div()
                                .id(("run-last", ix))
                                .min_w_0()
                                .flex_1()
                                .type_sm()
                                .text_color(theme::muted())
                                // A file action is code; the subtask the agent is on is plain words, with the action behind it.
                                .when(action.is_empty(), |d| d.font_family(MONO))
                                .when(!action.is_empty(), |d| d.tipped(action))
                                .when(!doing.is_empty(), |d| d.clipped(doing.clone()))
                                .when(doing.is_empty() && r.loading, |d| d.child(scramble(40, ix))),
                        )
                        .when(r.loading && r.egress.is_empty() && r.tokens.is_none() && r.progress.is_none(), |d| {
                            d.child(scramble(6, ix + 40).type_sm())
                        })
                        .child(
                            num(match (r.tokens, cost) {
                                (Some(t), Some(c)) => format!("{} tok · ${c:.2}", fmt_tokens(t)),
                                (Some(t), None) => format!("{} tok", fmt_tokens(t)),
                                (None, Some(c)) => format!("${c:.2}"),
                                // The subtask line counts the subtasks.
                                _ => r.egress.clone(),
                            })
                            .type_sm()
                            .max_w(gpui::relative(0.5))
                            .text_color(theme::muted()),
                        ),
                ),
        )
}

/// The throughput chart for a scope, with its axis. Each blocked attempt in
/// view is a dotted red line at the moment it happened, and each use of a secret,
/// an MCP server or an SSH server a green one. Pointing at one shows what was blocked or used.
pub fn throughput(shell: &Shell, w: &World, window: &Window, t: &Throughput, height: f32, window_s: f64) -> Div {
    let end = charts::time_edge(t.newest(), t.lag);
    // A history younger than the window fills the plot: the window is as long as what was
    // measured, and never shorter than a few samples, so the lines start at the left edge.
    let oldest = t.rx.first().into_iter().chain(t.tx.first()).map(|p| p.0).fold(f64::INFINITY, f64::min);
    let window_s = if oldest.is_finite() { window_s.min((end - oldest).max(10.0)) } else { window_s };
    let start = end - window_s;
    let peak = t.rx.iter().chain(t.tx.iter()).filter(|p| p.0 > start).map(|p| p.1).fold(0.0f32, f32::max);
    let max = charts::nice_max(peak.max(1000.0) * 1.15);
    let axis = |v: f32| div().type_sm().text_color(theme::muted()).font_features(theme::tnum()).child(fmt_rate(v as f64));

    let place = shell.chart_box.get();
    let (x0, width) = (f32::from(place.origin.x), f32::from(place.size.width));
    // Attempts a few pixels apart share one line, so a burst of them is one
    // mark and not a red wall.
    let mut groups: Vec<(f64, f32, Vec<&NetEvent>)> = Vec::new();
    for e in w.net.blocks.iter().rev().filter(|e| !e.aside && e.t >= start && e.t <= end && shell.scope.has_run(&e.project, &e.run)) {
        let x = x0 + ((e.t - start) / window_s) as f32 * width;
        match groups.last_mut() {
            Some(g) if (x - g.1).abs() < 4.0 => g.2.push(e),
            _ => groups.push((e.t, x, vec![e])),
        }
    }
    let mouse = window.mouse_position();
    let mx = f32::from(mouse.x);
    let hover = shell.chart_hover.clone();
    // With the keyboard on the chart, Left and Right choose the mark, and the pointer chooses none.
    let keyed = shell.chart_focus.is_focused(window) && crate::controls::keys_in_use();
    let at = shell.chart_key.get().filter(|_| keyed);
    let hot = if keyed {
        at.and_then(|t| groups.iter().position(|g| g.0 == t))
    } else if hover.get() && width > 0.0 && place.contains(&mouse) {
        groups
            .iter()
            .enumerate()
            .filter(|(_, g)| (g.1 - mx).abs() < 7.0)
            .min_by(|a, b| (a.1.1 - mx).abs().total_cmp(&(b.1.1 - mx).abs()))
            .map(|(i, _)| i)
    } else {
        None
    };
    shell.hovered_blocks.set(hot.map(|i| groups[i].2.len()).unwrap_or(0));
    // The moments something of this scope's loadout was used, oldest first.
    let only = shell.scope.project.as_deref();
    let mut moments: Vec<&crate::views::secrets::UseMark> = shell.use_marks.iter().filter(|m| m.t >= start && m.t <= end && super::loadout::mark_shown(w, only, m)).collect();
    moments.sort_by(|a, b| a.t.total_cmp(&b.t));
    let mut used: Vec<(f64, f32, Vec<&crate::views::secrets::UseMark>)> = Vec::new();
    for m in moments {
        let x = x0 + ((m.t - start) / window_s) as f32 * width;
        // One mark per kind, in its own colour, however close another kind's is.
        match used.iter_mut().rev().take_while(|g| (x - g.1).abs() < 4.0).find(|g| g.2[0].kind == m.kind) {
            Some(g) => g.2.push(m),
            None => used.push((m.t, x, vec![m])),
        }
    }
    // A blocked try under the pointer comes first; a use is shown when none is.
    let hot_use = if keyed {
        at.filter(|_| hot.is_none()).and_then(|t| used.iter().position(|g| g.0 == t))
    } else if hot.is_none() && hover.get() && width > 0.0 && place.contains(&mouse) {
        used.iter().enumerate().filter(|(_, g)| (g.1 - mx).abs() < 7.0).min_by(|a, b| (a.1.1 - mx).abs().total_cmp(&(b.1.1 - mx).abs())).map(|(i, _)| i)
    } else {
        None
    };
    // Every mark's time, oldest first, for Left and Right; and where the chosen one's card goes.
    let mut times: Vec<f64> = groups.iter().map(|g| g.0).chain(used.iter().map(|g| g.0)).collect();
    times.sort_by(|a, b| a.total_cmp(b));
    let card_at = match (hot.map(|i| groups[i].1), hot_use.map(|i| used[i].1)) {
        (Some(x), _) | (None, Some(x)) if keyed => gpui::point(px(x + 14.), place.origin.y + px(16.)),
        _ => gpui::point(mouse.x + px(14.), mouse.y + px(16.)),
    };
    let mut marks: Vec<charts::Mark> = groups.iter().enumerate().map(|(i, g)| charts::Mark { t: g.0, hot: hot == Some(i), color: theme::danger() }).collect();
    marks.extend(used.iter().enumerate().map(|(i, g)| charts::Mark { t: g.0, hot: hot_use == Some(i), color: g.2[0].kind.color() }));
    let use_popup = hot_use.map(|i| {
        // Marks of other kinds that nearly touch this one are under the same pointer.
        let moments: Vec<_> = used.iter().filter(|g| (g.1 - used[i].1).abs() < 4.0).flat_map(|g| &g.2).collect();
        // One line per secret or server under its kind, with how many requests or sign-ins.
        use super::loadout::Kind;
        let kinds = [(Kind::Secrets, "Secret used"), (Kind::Mcp, "MCP request"), (Kind::Ssh, "SSH sign-in")];
        let parts = kinds.into_iter().filter_map(|(kind, title)| {
            let mut names: Vec<(&str, u64)> = Vec::new();
            for m in moments.iter().filter(|m| m.kind == kind) {
                match names.iter_mut().find(|n| n.0 == m.name) {
                    Some(n) => n.1 += m.uses,
                    None => names.push((&m.name, m.uses)),
                }
            }
            let first = moments.iter().find(|m| m.kind == kind)?;
            let head = div()
                .flex()
                .items_center()
                .gap(px(theme::SPACE_8))
                .child(status(title, kind.color()))
                .child(num(crate::model::clock(first.at)).type_sm().text_color(theme::muted()));
            let rows = names.into_iter().map(|(name, n)| {
                div()
                    .flex()
                    .items_center()
                    .gap(px(theme::SPACE_8))
                    .child(div().flex_1().min_w_0().font_family(MONO).type_base().text_color(theme::text()).clipped(name.to_string()))
                    .when(n > 1, |d| d.child(num(format!("{n}×")).flex_none().type_sm().text_color(theme::muted())))
            });
            Some(div().flex().flex_col().gap(px(theme::SPACE_4)).child(head).children(rows))
        });
        float_card().occlude().w(px(300.)).p(px(theme::SPACE_12)).flex().flex_col().gap(px(theme::SPACE_12)).children(parts)
    });

    let popup = hot.map(|i| {
        let events = &groups[i].2;
        // One line per host, with how many times it was tried.
        let mut hosts: Vec<(&NetEvent, usize)> = Vec::new();
        for e in events {
            match hosts.iter_mut().find(|h| h.0.host == e.host && h.0.source == e.source) {
                Some(h) => h.1 += 1,
                None => hosts.push((e, 1)),
            }
        }
        let more = hosts.len().saturating_sub(4);
        float_card()
            .occlude()
            .w(px(300.))
            .p(px(theme::SPACE_12))
            .flex()
            .flex_col()
            .gap(px(theme::SPACE_8))
            .child(
                div()
                    .flex()
                    .items_center()
                    .gap(px(theme::SPACE_8))
                    .child(status("Blocked", theme::danger()))
                    .child(num(crate::model::clock(events[0].at)).type_sm().text_color(theme::muted()))
                    .when(events.len() > 1, |d| {
                        d.child(num(count(events.len(), "try")).type_sm().text_color(theme::muted()))
                    }),
            )
            .children(hosts.iter().take(4).map(|(e, n)| {
                div()
                    .flex()
                    .flex_col()
                    .gap(px(theme::SPACE_1))
                    .child(
                        div()
                            .flex()
                            .items_center()
                            .gap(px(theme::SPACE_8))
                            .child(
                                div()
                                    .flex_1()
                                    .min_w_0()
                                    .font_family(MONO)
                                    .type_base()
                                    .text_color(theme::text())
                                    .clipped(e.host.clone()),
                            )
                            .when(*n > 1, |d| d.child(num(format!("{n}×")).flex_none().type_sm().text_color(theme::muted()))),
                    )
                    .child(div().type_sm().text_color(theme::muted()).clipped(if e.note.is_empty() {
                        e.source.clone()
                    } else {
                        format!("{} · {}", e.source, e.note)
                    }))
            }))
            .when(more > 0, |d| d.child(div().type_sm().text_color(theme::muted()).child(format!("and {more} more"))))
    });

    div()
        .h(px(height))
        .flex()
        .gap(px(theme::SPACE_8))
        .child(
            div()
                .w(px(62.))
                .flex_none()
                .flex()
                .flex_col()
                .justify_between()
                .items_end()
                .child(axis(max))
                .child(axis(max / 2.0))
                .child(axis(0.0)),
        )
        .child(
            div()
                .id("throughput-plot")
                .on_hover(move |over, _, _| hover.set(*over))
                // One Tab stop: Left and Right go to the mark before and the mark after.
                .track_focus(&shell.chart_focus)
                .tab_index(0)
                .ringed(|s| s.shadow(crate::controls::focus_ring()))
                .on_action({
                    let (key, times) = (shell.chart_key.clone(), times.clone());
                    move |_: &crate::StepLeft, window, _| {
                        key.set(mark_step(&times, key.get(), -1));
                        window.refresh();
                    }
                })
                .on_action({
                    let (key, times) = (shell.chart_key.clone(), times.clone());
                    move |_: &crate::StepRight, window, _| {
                        key.set(mark_step(&times, key.get(), 1));
                        window.refresh();
                    }
                })
                .flex_1()
                .min_w_0()
                .py(px(theme::SPACE_8))
                .child(
                charts::time_chart(
                    vec![
                        Line { pts: t.rx.clone(), color: theme::cyan(), fill: 0.16 },
                        Line { pts: t.tx.clone(), color: theme::amber(), fill: 0.0 },
                    ],
                    marks,
                    window_s,
                    end,
                    max,
                    2,
                    shell.chart_box.clone(),
                )
                .size_full(),
            ),
        )
        // The popup floats above everything, beside the pointer.
        .when_some(popup.or(use_popup), |d, popup| {
            d.child(
                gpui::deferred(gpui::anchored().position(card_at).snap_to_window().child(popup))
                    .with_priority(1),
            )
        })
}

/// The mark Left (`by` -1) or Right (1) goes to among `times`, oldest first, from the one at
/// `at`. With none chosen, or one that has left the chart, Left starts at the newest and Right at
/// the oldest; at an end it stays.
pub fn mark_step(times: &[f64], at: Option<f64>, by: isize) -> Option<f64> {
    let last = times.len().checked_sub(1)?;
    let to = match at.and_then(|t| times.iter().position(|x| *x == t)) {
        Some(i) => (i as isize + by).clamp(0, last as isize) as usize,
        None if by < 0 => last,
        None => 0,
    };
    Some(times[to])
}

/// A short dashed line in a legend: the mark of a moment on the chart.
fn dash(color: gpui::Hsla) -> AnyElement {
    div().flex_none().w(px(12.)).h(px(0.)).border_t_2().border_dashed().border_color(color).into_any_element()
}

/// The chart's legend, with the marks of a blocked try and of a use.
pub fn legend(t: &Throughput) -> Div {
    use super::loadout::Kind;
    let (rx, tx) = t.now();
    // On a narrow card each part gives way: its words end in an ellipsis inside the card, and
    // hovering shows them whole.
    let item = |mark: AnyElement, text: String| {
        div().flex().items_center().gap(px(theme::SPACE_6)).min_w_0().child(mark).child(
            div().min_w_0().font_features(theme::tnum()).type_base().text_color(theme::body()).clipped(text),
        )
    };
    div()
        .flex()
        .items_center()
        .justify_end()
        .gap(px(theme::SPACE_12))
        .min_w_0()
        .overflow_hidden()
        .child(item(dash(theme::danger()), "Blocked".into()))
        .children([(Kind::Secrets, "Secret"), (Kind::Mcp, "MCP"), (Kind::Ssh, "SSH")].map(|(kind, name)| item(dash(kind.color()), name.into())))
        .child(item(icon(Glyph::Fetch, theme::ICON_SM, theme::cyan()).into_any_element(), format!("{} received", fmt_rate(rx as f64))))
        .child(item(icon(Glyph::Push, theme::ICON_SM, theme::amber()).into_any_element(), format!("{} sent", fmt_rate(tx as f64))))
}

/// How often, at most, a live window writes the time of the last input to its file.
const KEEP_EVERY: std::time::Duration = std::time::Duration::from_secs(60);

/// The one thing the window keeps for this: the time of its last input, in seconds since 1970.
fn last_active_file() -> std::path::PathBuf {
    crate::live::state_dir().join("last-active.txt")
}

/// The last key press, click, scroll or pointer move the window received, whether or not it was
/// in front. Wall-clock time, so a Mac that slept through the night reads as the night away.
#[derive(Debug, Default)]
pub struct Presence {
    last: Option<std::time::SystemTime>,
    kept: Option<std::time::SystemTime>,
}

impl Presence {
    /// An input at `now`.
    pub fn input(&mut self, now: std::time::SystemTime) {
        self.last = Some(now);
    }

    /// The last input, when the file does not hold it yet; the window writes it at most once a
    /// minute while input goes on, and at once when it goes behind.
    fn unkept(&mut self, now: std::time::SystemTime, at_once: bool) -> Option<std::time::SystemTime> {
        let last = self.last?;
        let due = self.kept.is_none_or(|kept| kept < last && (at_once || now.duration_since(kept).is_ok_and(|d| d >= KEEP_EVERY)));
        due.then(|| {
            self.kept = Some(last);
            last
        })
    }
}

/// A live window starts from the last input of its previous run: the needs that came after it are
/// unread. With no earlier run, the needs that come after this start are.
pub fn load_presence(shell: &mut Shell) {
    if shell.mode != Mode::Live {
        return;
    }
    let last = std::fs::read_to_string(last_active_file()).ok().and_then(|t| t.trim().parse::<u64>().ok());
    let last = last.map(|s| std::time::UNIX_EPOCH + std::time::Duration::from_secs(s));
    shell.presence = Presence { last, kept: last };
    shell.unread_after = Some(last.unwrap_or_else(std::time::SystemTime::now));
}

/// Writes the last input's time when it is due. Only a live window writes it: a simulated one
/// never touches this Mac's state.
pub fn keep_presence(shell: &mut Shell, now: std::time::SystemTime, at_once: bool) {
    if shell.mode != Mode::Live {
        return;
    }
    let Some(last) = shell.presence.unkept(now, at_once) else { return };
    let file = last_active_file();
    if let Some(dir) = file.parent() {
        let _ = std::fs::create_dir_all(dir);
    }
    let _ = std::fs::write(file, format!("{}\n", unix(last)));
}

/// An input reached the window: the person is here.
pub fn input_seen(shell: &mut Shell, now: std::time::SystemTime) {
    shell.presence.input(now);
    keep_presence(shell, now, false);
}

pub fn render(shell: &Shell, w: &World, window: &Window, cx: &mut Context<Shell>) -> impl IntoElement {
    let scope = &shell.scope;
    let runs: Vec<&Run> = w.runs_in(scope).collect();
    let needs = super::needs::in_order(w, scope);
    // Counted in the rows Needs you lists: two questions on one task are one row.
    let need_rows = super::needs::row_count(&needs);

    let mut parts = Vec::new();
    for (kind, one) in [(RunKind::Loop, "loop"), (RunKind::Fork, "fork"), (RunKind::Editor, "editor session"), (RunKind::Run, "box"), (RunKind::Task, "task")] {
        let n = runs.iter().filter(|r| r.kind == kind).count();
        if n > 0 {
            parts.push(count(n, one));
        }
    }
    let running_caption = parts.join(" · ");
    let oldest = needs.iter().filter_map(|n| n.since).min();
    let needs_caption = match (needs.len(), oldest) {
        // Nothing waiting is said by the 0 above: a line that only says nothing is wrong is not drawn.
        (0, _) => String::new(),
        (_, Some(at)) if needs.iter().any(|n| n.since.is_none()) => format!("oldest known {}", fmt_ago(at)),
        (_, Some(at)) => format!("oldest {}", fmt_ago(at)),
        _ => "waiting for you".to_string(),
    };
    let shipped = w.shipped_in(scope);
    let today = shipped.last().copied().unwrap_or(0);
    let total: u32 = shipped.iter().sum();
    let traffic = w.throughput(scope);
    let (rx, tx) = traffic.now();
    let sources = w.sources_in(scope);
    let counts = w.network_counts(scope, &sources);
    let cpu: Vec<f32> = sum_tail(w.boxes_in(scope).map(|b| &b.cpu_hist), 60, f64::INFINITY).iter().map(|p| p.1).collect();
    let rx_tail: Vec<f32> = traffic.rx.iter().rev().take(80).rev().map(|p| p.1).collect();

    let mut kinds: Vec<NeedKind> = Vec::new();
    for n in &needs {
        if !kinds.contains(&n.kind) {
            kinds.push(n.kind);
        }
    }
    let (drawn, more) = tile_marks(kinds.len());
    let need_marks = div().size_full().flex().items_end().justify_end().gap(px(theme::SPACE_6)).children(kinds.into_iter().take(drawn).map(|kind| {
        let (glyph, color) = need_look(kind);
        div()
            .size(px(26.))
            .flex()
            .items_center()
            .justify_center()
            .rounded(px(theme::RADIUS_6))
            .bg(theme::alpha(color, 0.10))
            .child(icon(glyph, theme::ICON_SM, color))
    }))
    .when(more > 0, |d| d.child(more_mark(more)));

    let fresh = runs.is_empty() && needs.is_empty() && total == 0;
    let tile = |id: &'static str, page: Page, tile: Div, cx: &mut Context<Shell>| {
        crate::controls::probe(interactive(tile.id(id)), || id)
            .hover(|s| s.border_color(theme::border_hover()))
            .on_click(cx.listener(move |this, _, _, cx| this.go(page, cx)))
    };
    let running_tile = tile(
        "tile-running",
        Page::Boxes,
        stat_tile(
            Glyph::Agent,
            "Agents running",
            runs.len().to_string(),
            running_caption,
            charts::sparkline(cpu, theme::working()).size_full(),
        ),
        cx,
    );
    let needs_tile = tile("tile-needs", Page::Needs, stat_tile(Glyph::NeedsYou.at(if need_rows == 0 { State::Empty } else { State::Rest }), "Needs you", need_rows.to_string(), needs_caption, need_marks), cx);
    let shipped_tile = tile(
        "tile-shipped",
        // The board's Done column lists the tasks this tile counts.
        Page::Tasks,
        stat_tile(
            Glyph::TaskDone,
            "Tasks done today",
            today.to_string(),
            format!("{total} in the last {}", count(shipped.len(), "day")),
            charts::bars(shipped, theme::white(0.16), theme::success()).size_full(), // wash: a chart's bars for past days
        ),
        cx,
    );
    let network_tile = tile(
        "tile-network",
        Page::Network,
        stat_tile(
            Glyph::Network,
            "Network",
            fmt_rate((rx + tx) as f64),
            // With no box behind the filter nothing was allowed or blocked: the rate above says 0 too.
            match sources.is_empty() {
                true => "0 allowed · 0 blocked".into(),
                false => format!("{} allowed · {} blocked", counts.allowed, counts.attempts),
            },
            charts::sparkline(rx_tail, theme::cyan()).size_full(),
        ),
        cx,
    );
    // Beside a side panel at the smallest window the page is too narrow for two columns: the
    // tiles stand two by two and the panels one under another, so no card cuts its text.
    let side = if shell.start_review_here() && super::network::services_panel_open(shell) { crate::controls::PANEL_WIDTH } else { 0. };
    let stacked = f32::from(window.viewport_size().width) - RAIL - 2. * theme::SPACE_28 - side < TWO_COLUMNS;
    let row = || div().flex().flex_none().items_stretch().gap(px(theme::SPACE_16));
    let pair = |left: Stateful<Div>, right: Stateful<Div>| row().child(left).child(right);
    let tiles = if stacked {
        div().flex().flex_col().flex_none().gap(px(theme::SPACE_16)).child(pair(running_tile, needs_tile)).child(pair(shipped_tile, network_tile))
    } else {
        row().child(running_tile).child(needs_tile).child(shipped_tile).child(network_tile)
    };
    let panels = |left: Div, right: Div| if stacked { div().flex().flex_col().flex_none().gap(px(theme::SPACE_16)) } else { row() }.child(left).child(right);

    // Keep Running in the same column as the last request clears.
    let needs_panel = crate::controls::probe(panel(), || "overview needs")
        .flex_1()
        .min_w_0()
        .flex()
        .flex_col()
        .child(panel_head("Needs you", div().when(need_rows > 0, |d| {
            d.child(page_link("all-needs", format!("All {need_rows}"), Page::Needs, cx))
        })))
        .when(needs.is_empty(), |d| d.child(
            div().flex_1().min_h(px(theme::SPACE_32)).pb(px(theme::SPACE_12)).flex().items_center().justify_center()
                .type_base().text_color(theme::muted())
                .child(super::needs::EMPTY_TITLE)
        ))
        .children(super::needs::rows(shell, w, &needs, 5, cx));

    // What stalled, failed or sat idle comes first, so it is never past the fifth row.
    let mut runs: Vec<(&Run, Option<String>)> = runs.iter().map(|r| (*r, run_trouble(w, r))).collect();
    runs.sort_by_key(|(_, trouble)| matches!(trouble.as_deref(), None | Some(WAITING_FOR_NETWORK)));
    let projects: Vec<&Project> = w.projects.iter().filter(|p| scope.has_project(&p.name)).collect();
    let running = crate::controls::probe(panel(), || "overview running")
        .flex_1()
        .min_w_0()
        .flex()
        .flex_col()
        .child(panel_head("Running", page_link("all-running", all_of(runs.len(), "Boxes"), Page::Boxes, cx)))
        .children(if runs.is_empty() {
            vec![
                empty_state(Glyph::Start, "Nothing is running", "")
                    .child(
                        div().mt(px(theme::SPACE_12)).child(
                            button("running-new-task", "New task", true)
                                .on_click(cx.listener(|this, _, window, cx| this.start_task(window, cx))),
                        ),
                    )
                    .into_any_element(),
            ]
        } else {
            runs.into_iter()
                .take(5)
                .enumerate()
                .map(|(i, (r, trouble))| run_row(i, r, shell.run_cost(w, r), trouble, shell.run_doing(w, r)).into_any_element())
                .collect()
        });

    // What may need the person first: approvals that hold work back, then the sites that were
    // refused. The traffic chart is the panel's small picture under them.
    let asks = super::network::pending_access(w, scope).count();
    let blocked_sites = format!("{} {}", counts.hosts, noun(counts.host_count, "site"));
    let network = panel()
        .flex_1()
        .min_w_0()
        .flex()
        .flex_col()
        .child(panel_head(
            "Network",
            page_link("to-network", "Network", Page::Network, cx),
        ))
        // A line with nothing in it is left out: the chart alone says all is quiet.
        .children((asks > 0).then(|| figure_line(
            ("net-line", 0),
            Glyph::ApprovalWaits,
            "Waiting for approval",
            asks.to_string(),
            theme::warning(),
            Page::Network,
            cx,
        )))
        .children(counts.has_blocks.then(|| figure_line(
            ("net-line", 1),
            Glyph::Blocked,
            "Blocked",
            blocked_sites,
            theme::danger(),
            Page::Network,
            cx,
        )))
        .child(div().px(px(theme::SPACE_16)).pt(px(theme::SPACE_12)).border_t_1().border_color(theme::rule()).child(throughput(shell, w, window, &traffic, 84., 90.0)))
        .child(div().px(px(theme::SPACE_16)).py(px(theme::SPACE_12)).flex().items_center().justify_end().min_w_0().child(legend(&traffic)));

    // Accounts are this Mac's, not a project's, so the scope does not narrow
    // them. The ones that stop work come first: a lost sign-in, then the
    // fullest limit.
    let mut accounts: Vec<(&str, &Account)> =
        w.providers.iter().flat_map(|p| p.accounts.iter().map(move |a| (p.name.as_str(), a))).collect();
    let fullness = |a: &Account| if a.ok { a.tightest().and_then(|l| l.used).unwrap_or(-1.0) } else { f32::MAX };
    accounts.sort_by(|a, b| fullness(b.1).partial_cmp(&fullness(a.1)).unwrap_or(std::cmp::Ordering::Equal));
    let limits = panel()
        .flex_1()
        .min_w_0()
        .flex()
        .flex_col()
        .child(panel_head("Account limits", page_link("all-accounts", format!("All {}", accounts.len()), Page::Accounts, cx)))
        .children(if accounts.is_empty() && !w.usage_loaded {
            vec![shell.loading_state("Reading accounts…").py(px(theme::SPACE_24)).into_any_element()]
        } else if accounts.is_empty() {
            vec![super::accounts::sign_in_offer(cx).into_any_element()]
        } else {
            accounts
                .iter()
                .take(4)
                .enumerate()
                .map(|(i, (provider, a))| limit_line(i, provider, a, w.usage_loaded, cx).into_any_element())
                .collect()
        });

    div()
        .id("overview")
        .flex_1()
        .min_h_0()
        .overflow_y_scroll()
        // Start preview's review stands beside the page.
        .mr(px(side))
        .px(px(theme::SPACE_28))
        .pb(px(theme::SPACE_28))
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_16))
        // A project with nothing running, waiting or shipped yet is new: four zero
        // figures would only fill the space above the panels that say what to do.
        .when(!fresh, |d| d.child(tiles))
        // Problems first: they are never below the fold.
        .children(disk_notice(w, cx))
        .children(notes(w, cx))
        .children(projects.iter().filter_map(|p| super::preview::failed_notice(shell, w, p, None, cx)))
        .children(scope.project.is_none().then(|| super::preview::running_list(shell, w, cx)).flatten())
        .child(panels(needs_panel, running))
        .child(panels(network, limits))
        .scrolled(&shell.scroll("overview"))
}

/// The narrowest page that still holds two panels side by side with their rows whole.
const TWO_COLUMNS: f32 = 720.;

/// A panel's link: "All 9", or the page's name when there is nothing to count.
fn all_of(n: usize, page: &str) -> String {
    if n == 0 { page.to_string() } else { format!("All {n}") }
}

/// One figure of a panel: what it counts, and how many. The row opens the page that lists them.
fn figure_line(
    id: (&'static str, usize),
    glyph: Glyph,
    label: impl Into<SharedString>,
    value: String,
    color: gpui::Hsla,
    page: Page,
    cx: &mut Context<Shell>,
) -> Stateful<Div> {
    action(id)
        .h(px(40.))
        .flex_none()
        .px(px(theme::SPACE_16))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        .hover(|s| s.bg(theme::wash_hover()))
        .border_t_1()
        .border_color(theme::rule())
        .on_click(cx.listener(move |this, _, _, cx| this.go(page, cx)))
        .child(icon(glyph, theme::ICON_SM, color))
        .child(div().flex_1().min_w_0().type_base().text_color(theme::text()).clipped(label.into()))
        .child(num(value).flex_none().type_base().font_weight(FontWeight::MEDIUM).text_color(color))
}

/// One account: the limit that will stop it first, and when that limit
/// resets. The row opens the Accounts page, which lists every limit.
fn limit_line(ix: usize, provider: &str, a: &Account, loaded: bool, cx: &mut Context<Shell>) -> Stateful<Div> {
    let name = format!("{}@{}", provider.to_lowercase(), a.name);
    let tight = a.tightest();
    let (color, word) = limit_look(tight.and_then(|l| l.used));
    let about = match tight {
        _ if !a.ok => "Agents skip it".to_string(),
        Some(l) if l.detail().is_empty() => l.label.clone(),
        Some(l) => format!("{} · {}", l.label, l.detail()),
        None if !a.limits.is_empty() => "Usage unknown".into(),
        None if loaded => {
            a.facts.iter().find(|(k, _)| k == "Limits").map(|(_, v)| v.clone()).unwrap_or_else(|| "No limits reported".into())
        }
        None => "Reading limits…".to_string(),
    };
    let hint = if !a.ok {
        format!("{name} is {}. Agents skip it until you sign in.", SIGNED_OUT.to_lowercase())
    } else if a.limits.is_empty() {
        format!("{name}: {}", about.to_lowercase())
    } else {
        a.limits
            .iter()
            .map(|l| {
                let used = l.used.map(|u| format!("{u:.0}% used")).unwrap_or_else(|| "usage unknown".into());
                if l.detail().is_empty() { format!("{}: {used}", l.label) } else { format!("{}: {used}, {}", l.label, l.detail()) }
            })
            .collect::<Vec<_>>()
            .join("\n")
    };
    // A signed-out account signs in from its row, as its card on Accounts does.
    let target = (!a.ok).then(|| a.command.as_deref().and_then(|c| login_target(&words(c))).unwrap_or_else(|| name.clone()));
    crate::controls::probe(action(("limit", ix)), || format!("limit line {ix}"))
        .h(px(40.))
        .flex_none()
        .px(px(theme::SPACE_16))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        .hover(|s| s.bg(theme::wash_hover()))
        .when(ix > 0, |d| d.border_t_1().border_color(theme::rule()))
        .on_click(cx.listener(|this, _, _, cx| this.go(Page::Accounts, cx)))
        .tipped(hint)
        .child(agent_icon(provider, RunKind::Run, theme::ICON_SM, theme::text()))
        .child(div().flex_none().max_w(px(230.)).type_base().text_color(theme::text()).clipped(name))
        .child(div().flex_1().min_w_0().type_sm().text_color(theme::muted()).clipped(about))
        .when_some(target, |d, target| {
            let place = format!("overview sign-in {target}");
            d.child(status(SIGNED_OUT, theme::attention())).child(crate::controls::probe(
                ButtonSize::SMALL
                    .button(("limit-sign-in", ix), "Sign in", false)
                    .tipped(format!("Opens the sign-in for {target} in the panel below."))
                    .on_click(cx.listener(move |this, _, _, cx| {
                        // The row under it opens Accounts; this press only signs in.
                        cx.stop_propagation();
                        this.sign_in(&target, cx);
                    })),
                || place,
            ))
        })
        .when_some(tight.filter(|_| a.ok), |d, l| {
            let used = l.used.unwrap_or(0.0);
            d.child(meter(used / 100.0, color).w(px(56.)).flex_none()).child(
                div()
                    .w(px(58.))
                    .flex_none()
                    .text_align(gpui::TextAlign::Right)
                    .type_base()
                    .font_weight(FontWeight::MEDIUM)
                    .text_color(if word.is_empty() { theme::text() } else { color })
                    .map(|d| if used >= 99.5 { d.child(word) } else { d.child(num(format!("{used:.0}%"))) }),
            )
        })
}

/// The warning that this Mac's disk is nearly full, in the words of its Needs-you item, with the
/// way to see what fills it. Keep the estimate separate from free space because copied files can share blocks.
fn disk_notice(w: &World, cx: &mut Context<Shell>) -> Option<Div> {
    let need = low_disk_need(w.free_disk)?;
    let mut detail = format!("{}.", need.detail);
    if let Some(storage) = w.checkout_storage.filter(|s| s.saved > 0 || s.reclaimable > 0) {
        detail.push_str(&format!("  Private checkouts · {}", storage.summary()));
    }
    Some(notice(Tone::Warn, need.title, detail).items_center().child(
        button("disk-storage", need.action, false)
            .tipped("Opens this Mac’s storage settings, which show what fills the disk.")
            .on_click(cx.listener(|this, _, _, cx| this.open_storage_settings(cx))),
    ))
}

pub fn notes(w: &World, cx: &mut Context<Shell>) -> Option<Div> {
    read_notices(w, &w.notes, cx)
}

/// The notes as a notice shows them. A note is "<project> · <reason>": one whose reason is empty
/// says nothing and is dropped, and a missing project leaves no leading dot.
fn readable(notes: &[String]) -> Vec<String> {
    notes
        .iter()
        .map(|n| n.trim())
        .filter(|n| !n.ends_with('·'))
        .map(|n| n.trim_start_matches('·').trim().to_string())
        .filter(|n| !n.is_empty())
        .collect()
}

pub(super) fn read_notices(w: &World, notes: &[String], cx: &mut Context<Shell>) -> Option<Div> {
    let notes = &readable(notes);
    let issue = w.runtime_issue.filter(|i| w.runtime_down || *i == RuntimeIssue::Unsupported)
        .or_else(|| (w.runtime_down && w.runtime_cli.is_empty()).then_some(RuntimeIssue::Missing));
    if notes.is_empty() && !w.runtime_down && issue.is_none() {
        return None;
    }
    // The runtime being down has its own line, with the way to start it.
    let runtime = (w.runtime_down || issue.is_some()).then(|| {
        if let Some(issue) = issue {
            let missing = matches!(issue, RuntimeIssue::Missing | RuntimeIssue::MissingContainer | RuntimeIssue::MissingDocker);
            return runtime_notice(issue, cx).items_center().when(missing, |d| {
                d.child(
                    button("runtime-settings", "Settings", false)
                        .on_click(cx.listener(|this, _, window, cx| this.open_sheet(Sheet::Settings, window, cx))),
                )
            });
        }
        if crate::live::is_apple(&w.runtime_cli) {
            return notice(Tone::Warn, "Apple Container is unavailable", "This page refreshes when Apple Container answers.")
                .items_center()
                .child(
                    button("runtime-start", "Start Apple Container", false)
                        .on_click(cx.listener(|this, _, _, cx| this.setup_start_apple(cx))),
                );
        }
        let app = crate::setup::runtime_app();
        notice(Tone::Warn, "Waiting for Docker", "This page refreshes when Docker answers.").items_center().when_some(app, |d, (name, _)| {
            let label = if name == "OrbStack" { "Start OrbStack" } else { "Start Docker Desktop" };
            d.child(button("runtime-start", label, false).on_click(cx.listener(|this, _, _, cx| this.setup_start_runtime(cx))))
        })
    });
    // One box for what else could not be read just now, a line each.
    let rest = (!notes.is_empty()).then(|| {
        if notes.len() == 1 {
            return notice(Tone::Warn, notes[0].clone(), String::new());
        }
        let mut summary = notes[..notes.len().min(3)].join("\n");
        if notes.len() > 3 {
            summary.push_str(&format!("\n{} more", notes.len() - 3));
        }
        notice(Tone::Warn, format!("co:op could not read {} sources", notes.len()), summary).when(notes.len() > 3, |d| {
            d.child(button("read-details", "Copy details", false).on_click({
                let all = notes.join("\n");
                cx.listener(move |this, _, _, cx| this.copy(&all, cx))
            }))
        })
    });
    Some(div().flex_none().flex().flex_col().gap(px(theme::SPACE_8)).children(runtime).children(rest))
}

impl Shell {
    /// The start review is open beside this page.
    pub fn start_review_here(&self) -> bool {
        self.start_review.is_some() && self.page == self.start_page
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn run_on(task: &str, step: &str) -> Run {
        Run {
            id: "b1".into(),
            project: "app".into(),
            kind: RunKind::Loop,
            name: "loop".into(),
            agent: "claude".into(),
            title: String::new(),
            step: step.into(),
            target: String::new(),
            started: None,
            tokens: None,
            cost: None,
            last: String::new(),
            progress: None,
            egress: String::new(),
            task: task.into(),
            peers: Vec::new(),
            load: Series::default(),
            loading: false,
        }
    }

    #[test]
    fn a_failed_blocked_or_idle_run_says_why_and_a_working_one_says_nothing() {
        let (mut tasks, _) = crate::live::tasks_from(&serde_json::json!({"tasks":[
            {"id":"busy","state":"in_progress"},{"id":"held","state":"blocked"},{"id":"idle","state":"in_progress"}
        ]}));
        let hours_ago = |h: u64| Some(std::time::SystemTime::now() - std::time::Duration::from_secs(h * 3600));
        for t in tasks.iter_mut() {
            t.more.changed = if t.id == "idle" { hours_ago(3) } else { hours_ago(0) };
        }
        let mut w = World::default();
        w.projects.push(Project { name: "app".into(), tasks: tasks.into(), ..Default::default() });
        assert_eq!(run_trouble(&w, &run_on("busy", "work")), None);
        assert_eq!(run_trouble(&w, &run_on("held", "work")).as_deref(), Some("Blocked"));
        assert!(run_trouble(&w, &run_on("idle", "work")).is_some_and(|why| why.starts_with("No change for 3h")));
        assert_eq!(run_trouble(&w, &run_on("", "Failed")).as_deref(), Some("Failed"));
        // A run whose task is not known is not called stalled.
        assert_eq!(run_trouble(&w, &run_on("gone", "work")), None);
        // Offline suppresses inferred stalls, never known failures.
        w.offline = true;
        assert_eq!(run_trouble(&w, &run_on("held", "work")).as_deref(), Some("Blocked"));
        assert_eq!(run_trouble(&w, &run_on("", "Failed")).as_deref(), Some("Failed"));
        assert_eq!(run_trouble(&w, &run_on("", "Merge conflict")).as_deref(), Some("Merge conflict"));
        assert_eq!(run_trouble(&w, &run_on("busy", "work")).as_deref(), Some(WAITING_FOR_NETWORK));
        assert_eq!(run_trouble(&w, &run_on("idle", "work")).as_deref(), Some(WAITING_FOR_NETWORK));
    }

    #[test]
    fn a_running_agent_is_named_in_words_with_its_step_and_the_file_behind_it() {
        let mut r = run_on("t", "work");
        r.target = "claude:fable-5.2/xhigh@work".into();
        assert_eq!(run_who(&r), ("Claude · work".to_string(), "Model fable-5.2, effort extra high".to_string()));
        // A fork's agent as coop prints it: the agent and the account, no model.
        r.agent = String::new();
        r.target = "codex@personal".into();
        assert_eq!(run_who(&r), ("Codex · personal".to_string(), String::new()));
        assert_eq!(Target::parse("fable-5.2/high@work"), Target { model: "fable-5.2".into(), effort: "high".into(), account: "work".into(), ..Default::default() });
        r.target = String::new();
        assert_eq!(run_who(&r).0, "");

        let (mut tasks, _) = crate::live::tasks_from(&serde_json::json!({"tasks":[{"id":"t","state":"in_progress"},{"id":"bare","state":"in_progress"}]}));
        tasks.iter_mut().find(|t| t.id == "t").unwrap().subtasks = vec![(true, "Write the failing test".into()), (false, "Make the change".into()), (false, "Cover the failure path".into())];
        let mut w = World::default();
        w.projects.push(Project { name: "app".into(), tasks: tasks.into(), ..Default::default() });
        r.last = "Edit internal/deliver.go".into();
        assert_eq!(run_doing(&w, &r), ("Make the change · 1/3".to_string(), "Edit internal/deliver.go".to_string()));
        // With no subtasks the line is what the agent did last, with no tooltip.
        r.task = "bare".into();
        assert_eq!(run_doing(&w, &r), ("Edit internal/deliver.go".to_string(), String::new()));
    }

    #[test]
    fn a_need_is_unread_until_opened_whether_or_not_it_is_settled() {
        use std::time::{Duration, SystemTime};
        let ago = |h: u64| Some(SystemTime::now() - Duration::from_secs(h * 3600));
        let need = |title: &str, since| Need {
            kind: NeedKind::Decision,
            title: title.into(),
            project: "app".into(),
            detail: String::new(),
            since,
            action: "Answer",
            argv: Vec::new(),
            task: Some(title.into()),
            fork: None,
        };
        let (new, old, untimed) = (need("new", ago(1)), need("old", ago(30)), need("untimed", None));
        let after = ago(5);
        let mut seen = std::collections::HashSet::new();
        // Only what came after the last input of the previous run is unread; a need with no time
        // is never called new, and with no line drawn (a simulated window) nothing is.
        assert!(crate::ui::need_unread(after, &seen, &new));
        assert!(!crate::ui::need_unread(after, &seen, &old));
        assert!(!crate::ui::need_unread(after, &seen, &untimed));
        assert!(!crate::ui::need_unread(None, &seen, &new));
        // Opened is read: the need is still there, unsettled, and no longer marked.
        seen.insert(crate::ui::need_key(&new));
        assert!(!crate::ui::need_unread(after, &seen, &new));
        // Another need on the same task is its own: opening one does not read the other.
        let other = Need { title: "other".into(), ..new.clone() };
        assert!(crate::ui::need_unread(after, &seen, &other));
    }

    #[test]
    fn the_last_input_is_kept_at_most_once_a_minute_and_at_once_when_behind() {
        use std::time::{Duration, UNIX_EPOCH};
        let at = |secs: u64| UNIX_EPOCH + Duration::from_secs(1_800_000_000 + secs);
        // The file gets the last input at most once a minute while input goes on, and at once
        // when the window goes behind; nothing new, nothing written.
        let mut p = Presence::default();
        p.input(at(0));
        assert_eq!(p.unkept(at(0), false), Some(at(0)));
        p.input(at(30));
        assert_eq!(p.unkept(at(30), false), None);
        assert_eq!(p.unkept(at(30), true), Some(at(30)));
        assert_eq!(p.unkept(at(300), true), None);
        p.input(at(120));
        assert_eq!(p.unkept(at(120), false), Some(at(120)));
    }

    #[test]
    fn a_note_with_no_reason_shows_no_notice_and_no_dangling_dot() {
        assert_eq!(crate::live::plain_problem("soak", ""), "");
        assert_eq!(crate::live::plain_problem("soak", "  "), "");
        assert_eq!(crate::live::plain_problem("", "co:op did not answer"), "co:op did not answer");
        assert_eq!(crate::live::plain_problem("app", "co:op did not answer"), "app · co:op did not answer");
        let notes = ["soak ·".to_string(), " · ".into(), String::new(), "· the queue could not be read".into(), "app · it failed".into()];
        assert_eq!(readable(&notes), ["the queue could not be read", "app · it failed"]);
    }
}

#[cfg(test)]
mod mark_step_tests {
    use super::mark_step;

    /// Left and Right walk the marks in time order and stay at the ends.
    #[test]
    fn left_and_right_walk_the_marks() {
        let times = [1., 5., 9.];
        assert_eq!(mark_step(&times, None, -1), Some(9.));
        assert_eq!(mark_step(&times, None, 1), Some(1.));
        assert_eq!(mark_step(&times, Some(5.), -1), Some(1.));
        assert_eq!(mark_step(&times, Some(5.), 1), Some(9.));
        assert_eq!(mark_step(&times, Some(9.), 1), Some(9.));
        // A mark that scrolled off the chart is as none chosen; a chart with no mark has none.
        assert_eq!(mark_step(&times, Some(0.5), -1), Some(9.));
        assert_eq!(mark_step(&[], None, 1), None);
    }
}
