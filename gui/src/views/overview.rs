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
        "gate" => (2, theme::working(), "the project's checks are running"),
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
        RunKind::Loop => "loop",
        RunKind::Fork => "branch",
        RunKind::Editor => "editor",
        RunKind::Run | RunKind::Task => "boxes",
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
                .tooltip(tip(about_step))
                .child(icon(kind_icon, theme::ICON_SM, if at > 1 { color } else { theme::muted() }))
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
                        .tooltip(tip(format!(
                            "{} · {} · {} · {}",
                            p.role,
                            if p.busy { "working now" } else { "idle" },
                            p.mode.means(),
                            p.target
                        )))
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
                    .when(!about.is_empty(), |d| d.tooltip(tip(about)))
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
/// subtasks it is the one the agent is on and the count, "Write the failing test · 2 of 5";
/// without, what it did last.
pub fn run_doing(w: &World, r: &Run) -> (String, String) {
    // coop lists a task's subtasks; a task read from its files has them in its task.md.
    let subtasks = match run_task(w, r) {
        Some(t) if !t.subtasks.is_empty() => t.subtasks.clone(),
        Some(t) => t.docs.as_ref().map(|d| subtasks_of(&d.task)).unwrap_or_default(),
        None => Vec::new(),
    };
    if subtasks.is_empty() {
        return (r.last.clone(), String::new());
    }
    // The first one not ticked; when all are, the last.
    let at = subtasks.iter().position(|s| !s.0).unwrap_or(subtasks.len() - 1);
    (format!("{} · {} of {}", subtasks[at].1, at + 1, subtasks.len()), r.last.clone())
}

/// What a running row says while this Mac is offline.
pub const WAITING_FOR_NETWORK: &str = "Waiting for the network";

/// Why a run may need the person: it failed, it stopped, or its task has not
/// changed for a long time. None for a run that works as it should.
pub fn run_trouble(w: &World, r: &Run) -> Option<String> {
    if w.offline {
        return Some(WAITING_FOR_NETWORK.into());
    }
    if matches!(r.step.as_str(), "Failed" | "Merge conflict") {
        return Some(r.step.clone());
    }
    let t = run_task(w, r)?;
    if t.state == TaskState::Blocked {
        return Some("Blocked".into());
    }
    // As if nobody worked on it: a run that has not changed its task for hours reads as stalled.
    t.stuck(false)
}

/// One running agent: whose mark it carries, what it works on, what it did
/// last, and how long and how much so far. A run in trouble says why.
pub fn run_row(ix: usize, r: &Run, trouble: Option<String>, (doing, action): (String, String)) -> Div {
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
                .child(agent_icon(&r.agent, r.kind, 16., theme::text()))
                .child(
                    div()
                        .absolute()
                        .right(px(-4.))
                        .bottom(px(-4.))
                        .size(px(14.))
                        .child(charts::pulse(theme::working(), ix as f32 * 0.31).size_full()),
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
                                .text_size(px(theme::TEXT_LG))
                                .font_weight(FontWeight::MEDIUM)
                                .text_color(theme::text())
                                .clipped(r.title.clone()),
                        )
                        // Offline is not the person's to fix: it waits in a quiet color.
                        .when_some(trouble, |d, why| {
                            let color = if why == WAITING_FOR_NETWORK { theme::muted() } else { theme::warning() };
                            d.child(status(why, color))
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
                        .text_size(px(theme::TEXT_BASE))
                        .child(div().flex_none().max_w(gpui::relative(0.36)).text_color(theme::body()).clipped(r.project.clone()))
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
                                .text_size(px(theme::TEXT_SM))
                                .text_color(theme::muted())
                                // A file action is code; the subtask the agent is on is plain words, with the action behind it.
                                .when(action.is_empty(), |d| d.font_family(MONO))
                                .when(!action.is_empty(), |d| d.tooltip(tip(action)))
                                .when(!doing.is_empty(), |d| d.clipped(doing.clone()))
                                .when(doing.is_empty() && r.loading, |d| d.child(scramble(40, ix))),
                        )
                        .when(r.loading && r.egress.is_empty() && r.tokens.is_none() && r.progress.is_none(), |d| {
                            d.child(scramble(6, ix + 40).text_size(px(theme::TEXT_SM)))
                        })
                        .child(
                            num(match (r.tokens, r.cost) {
                                (Some(t), Some(c)) => format!("{} tok · ${c:.2}", fmt_tokens(t)),
                                (Some(t), None) => format!("{} tok", fmt_tokens(t)),
                                (None, Some(c)) => format!("${c:.2}"),
                                _ => match r.progress {
                                    Some((d, n)) => format!("{d} of {}", count(n as usize, "subtask")),
                                    None => r.egress.clone(),
                                },
                            })
                            .text_size(px(theme::TEXT_SM))
                            .max_w(gpui::relative(0.5))
                            .text_color(theme::muted()),
                        ),
                ),
        )
}

/// The throughput chart for a scope, with its axis. Each blocked attempt in
/// view is a dotted red line at the moment it happened. Pointing at one shows
/// what was blocked.
pub fn throughput(shell: &Shell, w: &World, window: &Window, t: &Throughput, height: f32, window_s: f64) -> Div {
    let peak = t.rx.iter().chain(t.tx.iter()).filter(|p| p.0 > now() - window_s - t.lag).map(|p| p.1).fold(0.0f32, f32::max);
    let max = charts::nice_max(peak.max(1000.0) * 1.15);
    let axis = |v: f32| div().text_size(px(theme::TEXT_SM)).text_color(theme::muted()).font_features(theme::tnum()).child(fmt_rate(v as f64));

    let end = now() - t.lag;
    let start = end - window_s;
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
    let hot = if hover.get() && width > 0.0 && place.contains(&mouse) {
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
    let marks = groups.iter().enumerate().map(|(i, g)| charts::Mark { t: g.0, hot: hot == Some(i) }).collect();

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
                    .child(num(crate::model::clock(events[0].at)).text_size(px(theme::TEXT_SM)).text_color(theme::muted()))
                    .when(events.len() > 1, |d| {
                        d.child(num(count(events.len(), "try")).text_size(px(theme::TEXT_SM)).text_color(theme::muted()))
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
                                    .text_size(px(theme::TEXT_BASE))
                                    .text_color(theme::text())
                                    .clipped(e.host.clone()),
                            )
                            .when(*n > 1, |d| d.child(num(format!("{n}×")).flex_none().text_size(px(theme::TEXT_SM)).text_color(theme::muted()))),
                    )
                    .child(div().text_size(px(theme::TEXT_SM)).text_color(theme::muted()).clipped(if e.note.is_empty() {
                        e.source.clone()
                    } else {
                        format!("{} · {}", e.source, e.note)
                    }))
            }))
            .when(more > 0, |d| d.child(div().text_size(px(theme::TEXT_SM)).text_color(theme::muted()).child(format!("and {more} more"))))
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
            div().id("throughput-plot").on_hover(move |over, _, _| hover.set(*over)).flex_1().min_w_0().py(px(theme::SPACE_8)).child(
                charts::time_chart(
                    vec![
                        Line { pts: t.rx.clone(), color: theme::cyan(), fill: 0.16 },
                        Line { pts: t.tx.clone(), color: theme::amber(), fill: 0.0 },
                    ],
                    marks,
                    window_s,
                    t.lag,
                    max,
                    2,
                    shell.chart_box.clone(),
                )
                .size_full(),
            ),
        )
        // The popup floats above everything, beside the pointer.
        .when_some(popup, |d, popup| {
            d.child(
                gpui::deferred(gpui::anchored().position(gpui::point(mouse.x + px(14.), mouse.y + px(16.))).snap_to_window().child(popup))
                    .with_priority(1),
            )
        })
}

pub fn legend(t: &Throughput) -> Div {
    let (rx, tx) = t.now();
    // On a narrow card each part gives way: its words end in an ellipsis inside the card, and
    // hovering shows them whole.
    let item = |mark: AnyElement, text: String| {
        div().flex().items_center().gap(px(theme::SPACE_6)).min_w_0().child(mark).child(
            div().min_w_0().font_features(theme::tnum()).text_size(px(theme::TEXT_BASE)).text_color(theme::body()).clipped(text),
        )
    };
    div()
        .flex()
        .items_center()
        .justify_end()
        .gap(px(theme::SPACE_12))
        .min_w_0()
        .overflow_hidden()
        .child(item(div().flex_none().size(px(theme::SPACE_6)).rounded_full().bg(theme::danger()).into_any_element(), "Blocked try".into()))
        .child(item(icon("down", theme::ICON_SM, theme::cyan()).into_any_element(), format!("{} received", fmt_rate(rx as f64))))
        .child(item(icon("up", theme::ICON_SM, theme::amber()).into_any_element(), format!("{} sent", fmt_rate(tx as f64))))
}

/// How long the window goes without input before Overview sums up what happened meanwhile.
pub const AWAY_AFTER: std::time::Duration = std::time::Duration::from_secs(4 * 3600);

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
    /// An input at `now`. When the one before it came `AWAY_AFTER` or more earlier, returns that
    /// earlier time: the person was away since then.
    pub fn input(&mut self, now: std::time::SystemTime) -> Option<std::time::SystemTime> {
        let away = self.last.filter(|last| now.duration_since(*last).is_ok_and(|gap| gap >= AWAY_AFTER));
        self.last = Some(now);
        away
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

/// A live window starts from the last input of its previous run.
pub fn load_presence(shell: &mut Shell) {
    if shell.mode != Mode::Live {
        return;
    }
    let last = std::fs::read_to_string(last_active_file()).ok().and_then(|t| t.trim().parse::<u64>().ok());
    let last = last.map(|s| std::time::UNIX_EPOCH + std::time::Duration::from_secs(s));
    shell.presence = Presence { last, kept: last };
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

/// An input reached the window. After `AWAY_AFTER` without any, Overview sums up what happened
/// since the input before the gap, until the person dismisses it. Returns whether it appeared.
pub fn input_seen(shell: &mut Shell, now: std::time::SystemTime) -> bool {
    let away = shell.presence.input(now);
    keep_presence(shell, now, false);
    if let Some(since) = away {
        shell.away = Some(since);
    }
    away.is_some()
}

/// What happened in scope since `since`, from what the window already reads.
#[derive(Debug, Default, PartialEq)]
pub struct Away {
    pub done: usize,
    pub forks: usize,
    pub failed: usize,
    pub needs: usize,
    /// What the finished tasks cost, when coop reports it for any of them.
    pub cost: Option<f32>,
}

impl Away {
    pub fn anything(&self) -> bool {
        self.done + self.forks + self.failed + self.needs > 0
    }
}

pub fn away_summary(w: &World, scope: &Scope, since: std::time::SystemTime) -> Away {
    let after = |at: Option<std::time::SystemTime>| at.is_some_and(|at| at > since);
    let mut away = Away::default();
    for p in w.projects.iter().filter(|p| scope.has_project(&p.name)) {
        for t in p.tasks.iter() {
            // When it entered the state it is in; a task coop gives no periods for has its files' time.
            let entered = t.more.state_periods.last().filter(|s| s.state == t.state).map(|s| s.since).or(t.more.changed);
            let stopped = t.more.standing.as_ref().filter(|s| s.section == "stopped");
            if t.state == TaskState::Done && after(entered) {
                away.done += 1;
                if let Some(c) = t.more.cost {
                    *away.cost.get_or_insert(0.0) += c;
                }
            } else if (t.state == TaskState::Blocked && after(entered)) || stopped.is_some_and(|s| after(s.since.or(t.more.changed))) {
                away.failed += 1;
            }
        }
        away.forks += p.forks.iter().filter(|f| f.needs_review() && after(f.updated_at)).count();
    }
    // A fork to review is counted once, as a fork.
    away.needs = w.needs_in(scope).filter(|n| n.kind != NeedKind::Review && after(n.since)).count();
    away
}

/// The "While you were away" panel: each count opens its page, and Dismiss puts it away until the
/// window comes back after another long absence. Nothing that happened, no panel.
fn away_panel(w: &World, scope: &Scope, since: std::time::SystemTime, cx: &mut Context<Shell>) -> Option<Div> {
    let away = away_summary(w, scope, since);
    if !away.anything() {
        return None;
    }
    let lines = [
        (away.done, "check-circle", "Tasks done", theme::success(), Page::Tasks),
        (away.forks, "branch", "Forks ready to review", theme::attention(), Page::Review),
        (away.failed, "x-circle", "Tasks that failed or stopped", theme::danger(), Page::Tasks),
        (away.needs, "inbox", "New items that need you", theme::attention(), Page::Needs),
    ];
    let head = div()
        .flex()
        .items_center()
        .gap(px(theme::SPACE_12))
        .child(num(format!("Since {}", weekday_time(since))).text_size(px(theme::TEXT_BASE)).text_color(theme::muted()))
        .when_some(away.cost, |d, c| {
            d.child(num(format!("${c:.2} spent")).id("away-cost").text_size(px(theme::TEXT_BASE)).text_color(theme::text()).tooltip(tip("What the finished tasks cost, as Coop reports it.")))
        })
        // The self-test presses the panel's controls where they were drawn, by these names.
        .child(crate::controls::probe(
            ButtonSize::SMALL.button("away-dismiss", "Dismiss", false).on_click(cx.listener(|this, _, _, cx| {
                this.away = None;
                cx.notify();
            })),
            || "away dismiss",
        ));
    Some(
        panel()
            .flex_none()
            .flex()
            .flex_col()
            .child(panel_head("While you were away", head))
            .children(lines.into_iter().filter(|l| l.0 > 0).enumerate().map(|(i, (n, glyph, label, color, page))| {
                crate::controls::probe(figure_line(("away-line", i), glyph, label, n.to_string(), color, page, cx), || format!("away line {i}"))
            })),
    )
}

pub fn render(shell: &Shell, w: &World, window: &Window, cx: &mut Context<Shell>) -> impl IntoElement {
    let scope = &shell.scope;
    let runs: Vec<&Run> = w.runs_in(scope).collect();
    let needs: Vec<&Need> = w.needs_in(scope).collect();
    // Counted in the rows Needs you lists: two questions on one task are one row.
    let need_rows = super::needs::row_count(w, &needs);

    let mut parts = Vec::new();
    for (kind, one) in [(RunKind::Loop, "loop"), (RunKind::Fork, "fork"), (RunKind::Editor, "editor session"), (RunKind::Run, "box"), (RunKind::Task, "task")] {
        let n = runs.iter().filter(|r| r.kind == kind).count();
        if n > 0 {
            parts.push(count(n, one));
        }
    }
    let running_caption = if parts.is_empty() { "Nothing is running".to_string() } else { parts.join(" · ") };
    let oldest = needs.iter().filter_map(|n| n.since).min();
    let needs_caption = match (needs.len(), oldest) {
        (0, _) => "Nothing waits for you".to_string(),
        (_, Some(at)) if needs.iter().any(|n| n.since.is_none()) => format!("oldest known {}", fmt_ago(at)),
        (_, Some(at)) => format!("oldest {}", fmt_ago(at)),
        _ => "waiting for a person".to_string(),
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
            "bot",
            "Agents running",
            runs.len().to_string(),
            running_caption,
            charts::sparkline(cpu, theme::working()).size_full(),
        ),
        cx,
    );
    let needs_tile = tile("tile-needs", Page::Needs, stat_tile("inbox", "Needs you", need_rows.to_string(), needs_caption, need_marks), cx);
    let shipped_tile = tile(
        "tile-shipped",
        Page::Review,
        stat_tile(
            "commit",
            "Shipped today",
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
            "network",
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

    let needs_panel = panel()
        .flex_1()
        .min_w_0()
        .flex()
        .flex_col()
        .child(panel_head("Needs you", page_link("all-needs", all_of(need_rows, "Needs you"), Page::Needs, cx)))
        .children(if needs.is_empty() {
            vec![empty_state("check-circle", "Nothing waits for you", "").into_any_element()]
        } else {
            // The first five of the list Needs you shows, in its order and grouping.
            super::needs::rows(shell, w, &super::needs::in_order(w, scope), 5, cx)
        });

    // What stalled, failed or sat idle comes first, so it is never past the fifth row.
    let mut runs: Vec<(&Run, Option<String>)> = runs.iter().map(|r| (*r, run_trouble(w, r))).collect();
    runs.sort_by_key(|(_, trouble)| trouble.is_none());
    let calm = !runs.is_empty() && runs[0].1.is_none();
    let projects: Vec<&Project> = w.projects.iter().filter(|p| scope.has_project(&p.name)).collect();
    // The estimate comes from how long finished tasks took: while that is read the first time it is not known.
    let reading = shell.histories.is_empty() && shell.history_loading;
    let empties = super::timeline::queue_empties(shell, w, &projects).map(|at| num(at).text_size(px(theme::TEXT_BASE)).text_color(theme::text()));
    // With nothing running, nothing empties the queue: no time, and nothing to read for one.
    let empties = if reading && !runs.is_empty() { Some(scramble(5, 7).text_size(px(theme::TEXT_BASE))) } else { empties };
    let running = panel()
        .flex_1()
        .min_w_0()
        .flex()
        .flex_col()
        .child(panel_head(
            "Running",
            div()
                .flex()
                .items_center()
                .gap(px(theme::SPACE_12))
                .when_some(empties, |d, at| {
                    d.child(
                        div()
                            .id("queue-empties")
                            .flex()
                            .items_baseline()
                            .gap(px(theme::SPACE_6))
                            .tooltip(tip("When the last queued task is expected to end, from how long finished tasks took. Tasks that wait for you are not counted."))
                            .child(div().text_size(px(theme::TEXT_BASE)).text_color(theme::muted()).child("Queue empties"))
                            .child(at),
                    )
                })
                .child(page_link("all-running", all_of(runs.len(), "Boxes"), Page::Boxes, cx)),
        ))
        .when(calm, |d| d.child(div().flex_none().px(px(theme::SPACE_16)).pb(px(theme::SPACE_8)).child(status("All running normally", theme::success()))))
        .children(if runs.is_empty() {
            vec![
                empty_state("play", "Nothing is running", "Start a task and an agent works on it in a box.")
                    .child(
                        div().mt(px(theme::SPACE_12)).child(
                            button("running-new-task", "New task", true)
                                .on_click(cx.listener(|this, _, window, cx| this.start_task(window, cx))),
                        ),
                    )
                    .into_any_element(),
            ]
        } else {
            runs.into_iter().take(5).enumerate().map(|(i, (r, trouble))| run_row(i, r, trouble, run_doing(w, r)).into_any_element()).collect()
        });

    // What may need the person first: approvals that hold work back, then the sites that were
    // refused. The traffic chart is the panel's small picture under them.
    let asks = super::network::pending_access(w, scope).count();
    let blocked_sites = if counts.has_blocks { format!("{} {} · {} {}", counts.hosts, noun(counts.host_count, "site"), counts.attempts, noun(counts.attempt_count, "try")) } else { "None".into() };
    let network = panel()
        .flex_1()
        .min_w_0()
        .flex()
        .flex_col()
        .child(panel_head(
            "Network",
            page_link("to-network", if counts.has_blocks { format!("All {} blocked", counts.attempts) } else { "Network".into() }, Page::Network, cx),
        ))
        .child(figure_line(
            ("net-line", 0),
            "lock",
            "Waiting for approval",
            asks.to_string(),
            if asks > 0 { theme::warning() } else { theme::muted() },
            Page::Network,
            cx,
        ))
        .child(figure_line(
            ("net-line", 1),
            "ban",
            "Blocked",
            blocked_sites,
            if counts.has_blocks { theme::danger() } else { theme::muted() },
            Page::Network,
            cx,
        ))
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
        // What happened while the window was not in use comes first among the panels.
        .children(shell.away.and_then(|since| away_panel(w, scope, since, cx)))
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
    glyph: &'static str,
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
        .child(div().flex_1().min_w_0().text_size(px(theme::TEXT_BASE)).text_color(theme::text()).clipped(label.into()))
        .child(num(value).flex_none().text_size(px(theme::TEXT_BASE)).font_weight(FontWeight::MEDIUM).text_color(color))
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
        .tooltip(tip(hint))
        .child(agent_icon(provider, RunKind::Run, theme::ICON_SM, theme::text()))
        .child(div().flex_none().max_w(px(230.)).font_family(MONO).text_size(px(theme::TEXT_BASE)).text_color(theme::text()).clipped(name))
        .child(div().flex_1().min_w_0().text_size(px(theme::TEXT_SM)).text_color(theme::muted()).clipped(about))
        .when_some(target, |d, target| {
            let place = format!("overview sign-in {target}");
            d.child(status(SIGNED_OUT, theme::attention())).child(crate::controls::probe(
                ButtonSize::SMALL
                    .button(("limit-sign-in", ix), "Sign in", false)
                    .tooltip(tip(format!("Opens the sign-in for {target} in the panel below.")))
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
                    .text_size(px(theme::TEXT_BASE))
                    .font_weight(FontWeight::MEDIUM)
                    .text_color(if word.is_empty() { theme::text() } else { color })
                    .map(|d| if used >= 99.5 { d.child(word) } else { d.child(num(format!("{used:.0}%"))) }),
            )
        })
}

/// The warning that this Mac's disk is nearly full, in the words of its Needs-you item, with the
/// way to see what fills it. The app frees nothing itself.
fn disk_notice(w: &World, cx: &mut Context<Shell>) -> Option<Div> {
    let need = low_disk_need(w.free_disk)?;
    Some(notice(Tone::Warn, need.title, format!("{}.", need.detail)).items_center().child(
        button("disk-storage", need.action, false)
            .tooltip(tip("Opens this Mac's storage settings, which show what fills the disk. Coop deletes nothing."))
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
            return notice(Tone::Warn, "Apple Container is unavailable", "This window refreshes when the runtime answers.")
                .items_center()
                .child(
                    button("runtime-start", "Start Apple Container", false)
                        .on_click(cx.listener(|this, _, _, cx| this.setup_start_apple(cx))),
                );
        }
        let app = crate::setup::runtime_app();
        notice(Tone::Warn, "Waiting for Docker", "Coop will refresh when it responds.").items_center().when_some(app, |d, (name, _)| {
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
        notice(Tone::Warn, format!("{} things could not be read just now", notes.len()), summary).when(notes.len() > 3, |d| {
            d.child(button("read-details", "Copy details", false).on_click({
                let all = notes.join("\n");
                cx.listener(move |this, _, _, cx| this.copy(&all, cx))
            }))
        })
    });
    Some(div().flex_none().flex().flex_col().gap(px(theme::SPACE_8)).children(runtime).children(rest))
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
        // Offline, every run waits for the network instead of reading as stalled.
        w.offline = true;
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
        assert_eq!(run_doing(&w, &r), ("Make the change · 2 of 3".to_string(), "Edit internal/deliver.go".to_string()));
        // With no subtasks the line is what the agent did last, with no tooltip.
        r.task = "bare".into();
        assert_eq!(run_doing(&w, &r), ("Edit internal/deliver.go".to_string(), String::new()));
    }

    #[test]
    fn while_you_were_away_counts_only_what_happened_since_the_window_was_last_used() {
        use std::time::{Duration, SystemTime};
        let ago = |h: u64| Some(SystemTime::now() - Duration::from_secs(h * 3600));
        let (mut tasks, _) = crate::live::tasks_from(&serde_json::json!({"tasks":[
            {"id":"new-done","state":"done"},{"id":"old-done","state":"done"},{"id":"held","state":"blocked"},
            {"id":"stopped","state":"in_progress","standing":{"section":"stopped","reason":"claim_ended"}},{"id":"busy","state":"in_progress"}
        ]}));
        for t in tasks.iter_mut() {
            t.more.changed = if t.id == "old-done" { ago(30) } else { ago(1) };
            t.more.cost = Some(2.5);
        }
        let mut w = World::default();
        w.projects.push(Project {
            name: "app".into(),
            tasks: tasks.into(),
            forks: vec![
                Fork { name: "new".into(), candidate: true, updated_at: ago(2), ..Default::default() },
                Fork { name: "old".into(), candidate: true, updated_at: ago(30), ..Default::default() },
            ],
            ..Default::default()
        });
        let need = |kind, since| Need {
            kind,
            title: String::new(),
            project: "app".into(),
            detail: String::new(),
            since,
            action: "Answer",
            argv: Vec::new(),
            task: None,
            fork: None,
        };
        w.needs = vec![need(NeedKind::Decision, ago(1)), need(NeedKind::Decision, ago(30)), need(NeedKind::Review, ago(1)), need(NeedKind::Disk, None)];
        let scope = Scope::default();
        let away = away_summary(&w, &scope, ago(5).unwrap());
        // The review need is the fork already counted; a need with no time is not called new.
        assert_eq!(away, Away { done: 1, forks: 1, failed: 2, needs: 1, cost: Some(2.5) });
        // Nothing happened since a minute ago: no panel.
        assert!(!away_summary(&w, &scope, SystemTime::now() - Duration::from_secs(60)).anything());
        // Another project's work is not this scope's.
        assert!(!away_summary(&w, &Scope { project: Some("other".into()), ..Default::default() }, ago(5).unwrap()).anything());
        assert_eq!(AWAY_AFTER, Duration::from_secs(4 * 3600));
    }

    #[test]
    fn away_is_four_hours_without_input_in_front_behind_or_asleep() {
        use std::time::{Duration, UNIX_EPOCH};
        let start = UNIX_EPOCH + Duration::from_secs(1_800_000_000);
        let at = |mins: u64| start + Duration::from_secs(mins * 60);
        let mut p = Presence::default();
        // The first input of a run with no earlier one is not a return.
        assert_eq!(p.input(at(0)), None);
        // Active: input every few minutes for a whole working day never reads as away.
        for m in (5..=600).step_by(5) {
            assert_eq!(p.input(at(m)), None, "minute {m}");
        }
        // Idle with the window in front, or behind: only input counts, so either way four hours
        // with none is away, and the summary starts at the last input before the gap.
        assert_eq!(p.input(at(600 + 240)), Some(at(600)));
        // Just under four hours is not.
        assert_eq!(p.input(at(840 + 239)), None);
        // Asleep overnight: the wall clock goes on while the Mac sleeps, so waking counts as away.
        assert_eq!(p.input(at(1079 + 10 * 60)), Some(at(1079)));
        // A clock set back is no absence.
        assert_eq!(p.input(at(10)), None);
        // The file gets the last input at most once a minute while input goes on, and at once
        // when the window goes behind; nothing new, nothing written.
        let mut p = Presence::default();
        p.input(at(0));
        assert_eq!(p.unkept(at(0), false), Some(at(0)));
        p.input(at(0) + Duration::from_secs(30));
        assert_eq!(p.unkept(at(0) + Duration::from_secs(30), false), None);
        assert_eq!(p.unkept(at(0) + Duration::from_secs(30), true), Some(at(0) + Duration::from_secs(30)));
        assert_eq!(p.unkept(at(5), true), None);
        p.input(at(2));
        assert_eq!(p.unkept(at(2), false), Some(at(2)));
    }

    #[test]
    fn a_note_with_no_reason_shows_no_notice_and_no_dangling_dot() {
        assert_eq!(crate::live::plain_problem("soak", ""), "");
        assert_eq!(crate::live::plain_problem("soak", "  "), "");
        assert_eq!(crate::live::plain_problem("", "Coop did not answer"), "Coop did not answer");
        assert_eq!(crate::live::plain_problem("app", "Coop did not answer"), "app · Coop did not answer");
        let notes = ["soak ·".to_string(), " · ".into(), String::new(), "· the queue could not be read".into(), "app · it failed".into()];
        assert_eq!(readable(&notes), ["the queue could not be read", "app · it failed"]);
    }
}
