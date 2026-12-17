use std::collections::HashSet;
use std::hash::{DefaultHasher, Hash, Hasher};

use gpui::{Context, Div, FontWeight, IntoElement, SharedString, Window, div, prelude::*, px, relative};

use crate::charts::{self, FlowGeometry, FlowLink};
use crate::model::*;
use crate::theme::{self, DISPLAY, MONO, alpha};
use crate::ui::*;

/// Destination groups in the order the diagram lists them, each with its
/// icon. A group is the reason the policy allows a host, or that it does not.
const GROUPS: [(&str, &str); 5] =
    [("Model provider", "chip"), ("Project rules", "lock"), ("Other", "network"), ("Not attributed", "question"), ("Blocked", "ban")];
const MAX_DESTS: usize = 18;

/// One destination as the scope sees it: the sum of what the boxes in scope
/// did with it, or a host the policy allows that nothing has used yet.
struct Reached {
    dest: Dest,
    conns: u32,
    bytes: u64,
    rate: f32,
    seen: f64,
    /// (position of the box in the diagram, that box's rate to this host)
    from: Vec<(usize, f32)>,
    /// Allowed by the policy and not used by any box in scope.
    unused: bool,
    /// A rule of a waiting request: allowed once you approve it.
    pending: bool,
}

/// The policy's hosts for the scope: the rules of each project shown, and the
/// provider access of each agent shown. With no box to name an agent, every
/// agent's provider access is listed, because any of them may run next.
fn allowed(w: &World, scope: &Scope, sources: &[usize]) -> Vec<(Rule, &'static str)> {
    let shown: Vec<&NetSource> = sources.iter().filter_map(|i| w.net.sources.get(*i)).collect();
    let mut rules: Vec<(Rule, &'static str)> = Vec::new();
    // Drawn at every frame, with hundreds of rules across the projects of the whole Mac.
    let mut listed: HashSet<(&str, u16)> = HashSet::new();
    let agents: Vec<&str> = shown.iter().map(|s| s.agent.as_str()).filter(|a| !a.is_empty()).collect();
    for r in &w.provider_rules {
        if agents.is_empty() || agents.contains(&r.agent.as_str()) {
            listed.insert((r.host.as_str(), r.port));
            rules.push((r.clone(), "Model provider"));
        }
    }
    // The selected project first, so its own rules decide a host's state. Approval is per checkout,
    // so a worktree in scope can wait for the rules its repository approved: another project's
    // waiting request is not a row, or it would mark the selected project's approved rule.
    let selected = |p: &&Project| scope.project.as_deref() == Some(p.name.as_str());
    for p in w.projects.iter().filter(selected).chain(w.projects.iter().filter(|p| !selected(p))) {
        let wanted = match &scope.project {
            Some(_) => scope.has_project(&p.name),
            None => shown.iter().any(|s| s.project == p.name),
        };
        if let Some(policy) = p.policy.as_ref().filter(|_| wanted) {
            for r in policy.rules.iter().filter(|r| !r.pending || selected(&p)) {
                if listed.insert((r.host.as_str(), r.port)) {
                    rules.push((r.clone(), "Project rules"));
                }
            }
        }
    }
    rules
}

fn reached(w: &World, scope: &Scope, sources: &[usize]) -> Vec<Reached> {
    let mut out: Vec<Reached> = Vec::new();
    let mut slot: Vec<Option<usize>> = vec![None; w.net.dests.len()];
    for l in &w.net.links {
        let (Some(pos), Some(dest)) = (sources.iter().position(|s| *s == l.src), w.net.dests.get(l.dst)) else { continue };
        let i = *slot[l.dst].get_or_insert_with(|| {
            out.push(Reached {
                dest: dest.clone(),
                conns: 0,
                bytes: 0,
                rate: 0.0,
                seen: f64::MIN,
                from: Vec::new(),
                unused: false,
                pending: false,
            });
            out.len() - 1
        });
        let r = &mut out[i];
        r.conns += l.conns;
        r.bytes += l.sent + l.recv;
        r.rate += l.rate;
        r.seen = r.seen.max(l.seen);
        // Keep a recent link moving between samples without inventing throughput.
        let active = w.net.sources[l.src].live && now() - l.seen < 5.0;
        r.from.push((pos, if active { l.rate.max(900.) } else { l.rate }));
    }
    // What the policy allows and nothing here has used yet.
    let mut used: HashSet<String> = out.iter().filter(|r| r.dest.verdict != Verdict::Blocked).map(|r| r.dest.host.clone()).collect();
    for (rule, group) in allowed(w, scope, sources) {
        if !used.insert(rule.host.clone()) {
            continue;
        }
        out.push(Reached {
            dest: Dest {
                host: rule.host.clone(),
                port: rule.port,
                proto: rule.proto.clone(),
                verdict: Verdict::Allowed,
                group,
                reason: String::new(),
            },
            conns: 0,
            bytes: 0,
            rate: 0.0,
            seen: f64::MIN,
            from: Vec::new(),
            unused: true,
            pending: rule.pending,
        });
    }
    // Grouped, used hosts before unused ones, and otherwise in the order they
    // were first seen, so a row never moves while you read it.
    out.sort_by_key(|r| (GROUPS.iter().position(|g| g.0 == r.dest.group).unwrap_or(2), r.unused));
    out
}

/// The hosts the diagram draws, in the page's order, and the ones past `MAX_DESTS` that the
/// "and N more" menu lists. A host waiting for approval or blocked is drawn before any other, so
/// the cut never hides one while there are fewer of them than the diagram holds.
fn drawn(hosts: &[Reached]) -> (Vec<&Reached>, Vec<&Reached>) {
    let mut first: Vec<usize> = (0..hosts.len()).collect();
    first.sort_by_key(|&i| !(hosts[i].pending || hosts[i].dest.verdict == Verdict::Blocked));
    let mut kept = vec![false; hosts.len()];
    for &i in first.iter().take(MAX_DESTS) {
        kept[i] = true;
    }
    let (drawn, hidden): (Vec<_>, Vec<_>) = hosts.iter().zip(kept).partition(|(_, k)| *k);
    (drawn.into_iter().map(|(r, _)| r).collect(), hidden.into_iter().map(|(r, _)| r).collect())
}

fn host(d: &Dest) -> String {
    if d.port == 443 || d.port == 0 { d.host.clone() } else { format!("{}:{}", d.host, d.port) }
}

/// What the diagram says beside a host, in words, for the menu of the hosts it has no room for.
fn note(r: &Reached) -> String {
    match r.dest.verdict {
        _ if r.pending => "Needs approval".into(),
        _ if r.unused => "Not used".into(),
        Verdict::Blocked => format!("Blocked {}×", r.conns),
        _ if r.rate > 50.0 => fmt_rate(r.rate as f64),
        _ if r.bytes > 0 => fmt_bytes(r.bytes as f64),
        Verdict::Unknown => "Not attributed".into(),
        _ => format!("{} conn", r.conns),
    }
}

fn stat(label: &str, value: String, color: gpui::Hsla) -> Div {
    div()
        .flex_1()
        .min_w_0()
        .px(px(18.))
        .flex()
        .flex_col()
        .justify_center()
        .child(div().text_size(px(12.5)).font_weight(FontWeight::MEDIUM).text_color(theme::muted()).clipped(label.to_string()))
        .child(
            div()
                .font_family(DISPLAY)
                .font_features(theme::tnum())
                .text_size(px(21.))
                .line_height(px(28.))
                .font_weight(FontWeight::SEMIBOLD)
                .text_color(color)
                .whitespace_nowrap()
                .child(value),
        )
}

#[derive(Clone, Copy)]
enum ActivityLink {
    Attempts,
    Hosts,
    Record,
}

fn inspect(link: ActivityLink, tile: Div, cx: &mut Context<Shell>) -> gpui::Stateful<Div> {
    let id = match link {
        ActivityLink::Attempts => "blocked-count",
        ActivityLink::Hosts => "blocked-host-count",
        ActivityLink::Record => "record-denials",
    };
    interactive(tile.id(id)).rounded(px(8.)).hover(|s| s.bg(theme::white(0.05))).tooltip(tip("Open blocked activity")).on_click(
        cx.listener(move |this, _, _, cx| {
            this.open_activity(matches!(link, ActivityLink::Hosts), matches!(link, ActivityLink::Record), cx)
        }),
    )
}

fn rule_v() -> Div {
    div().w(px(1.)).my(px(14.)).bg(theme::rule())
}

/// The boundary diagram: the boxes in scope inside the cyan frame, the hosts
/// they reach on the right, and the filter between them. Returns its height.
fn diagram(shell: &Shell, w: &World, sources: &[usize], hosts: &[Reached], cx: &mut Context<Shell>) -> (Div, f32) {
    const FRAME_X: f32 = 16.0;
    const FRAME_W: f32 = 232.0;
    const CARD_W: f32 = 208.0;
    const SRC_H: f32 = 46.0;
    const SRC_PITCH: f32 = 54.0;
    const DEST_W: f32 = 300.0;
    const DEST_H: f32 = 30.0;
    const DEST_PITCH: f32 = 36.0;
    const TOP: f32 = 16.0;

    let src_y = |i: usize| TOP + 30.0 + i as f32 * SRC_PITCH + SRC_H / 2.0;
    let frame_h = if sources.is_empty() { 132.0 } else { 30.0 + sources.len() as f32 * SRC_PITCH + 6.0 };
    let (drawn, hidden) = drawn(hosts);

    let mut y = 6.0;
    let mut group = "";
    let mut dest_nodes = Vec::new();
    let mut links = Vec::new();
    let now_t = now();
    for (i, r) in drawn.into_iter().enumerate() {
        let d = &r.dest;
        if d.group != group {
            group = d.group;
            let glyph = GROUPS.iter().find(|g| g.0 == group).map(|g| g.1).unwrap_or("network");
            dest_nodes.push(
                div()
                    .absolute()
                    .right(px(FRAME_X))
                    .top(px(y))
                    .w(px(DEST_W))
                    .h(px(20.))
                    .flex()
                    .items_center()
                    .gap(px(6.))
                    .text_size(px(12.))
                    .font_weight(FontWeight::SEMIBOLD)
                    .text_color(theme::muted())
                    .child(icon(glyph, 13., theme::muted()))
                    .child(group),
            );
            y += 24.0;
        }
        let center = y + DEST_H / 2.0;
        let blocked = d.verdict == Verdict::Blocked;
        let hot = if blocked { (1.0 - (now_t - r.seen) as f32 / 1.6).clamp(0.0, 1.0) } else { 0.0 };
        let color = match d.verdict {
            Verdict::Allowed => theme::success(),
            Verdict::Blocked => theme::danger(),
            Verdict::Unknown => theme::muted(),
        };
        let right = match d.verdict {
            _ if r.pending => {
                div().text_size(px(12.)).font_weight(FontWeight::SEMIBOLD).text_color(theme::warning()).child("Needs approval")
            }
            _ if r.unused => div(),
            Verdict::Blocked => {
                num(format!("{}×", r.conns)).text_size(px(12.)).font_weight(FontWeight::SEMIBOLD).text_color(theme::danger())
            }
            _ if r.rate > 50.0 => num(fmt_rate(r.rate as f64)).text_size(px(12.)).text_color(theme::body()),
            _ if r.bytes > 0 => num(fmt_bytes(r.bytes as f64)).text_size(px(12.)).text_color(theme::muted()),
            Verdict::Unknown => div().text_size(px(12.)).text_color(theme::muted()).child("Not attributed"),
            _ => num(format!("{} conn", r.conns)).text_size(px(12.)).text_color(theme::muted()),
        };
        dest_nodes.push(
            div()
                .absolute()
                .right(px(FRAME_X))
                .top(px(y))
                .w(px(DEST_W))
                .h(px(DEST_H))
                .px(px(10.))
                .flex()
                .items_center()
                .gap(px(8.))
                .rounded(px(8.))
                .border_1()
                // A host nothing has used is outlined, not filled: it is part
                // of the policy, not of the traffic.
                .when(r.unused, |n| n.border_dashed().border_color(theme::white(0.16)))
                .when(!r.unused, |n| {
                    n.bg(theme::raised()).border_color(if blocked { alpha(theme::danger(), 0.18 + 0.6 * hot) } else { theme::ring() })
                })
                .child(if r.unused {
                    div().size(px(6.)).flex_none().rounded(px(3.)).border_1().border_color(if r.pending {
                        theme::warning()
                    } else {
                        alpha(theme::success(), 0.7)
                    })
                } else {
                    div().size(px(6.)).flex_none().rounded(px(3.)).bg(color)
                })
                .when_some(w.provider_rules.iter().find(|p| p.host == d.host).filter(|_| d.verdict == Verdict::Allowed), |n, rule| {
                    n.child(agent_icon(&rule.agent, RunKind::Run, 12., theme::muted()))
                })
                .child(
                    div()
                        .flex_1()
                        .min_w_0()
                        .font_family(MONO)
                        .text_size(px(12.))
                        .text_color(if r.unused { theme::body() } else { theme::text() })
                        .id(("network-host", i))
                        .clipped(host(d)),
                )
                .child(right),
        );
        for &(pos, rate) in &r.from {
            let Some(source) = sources.get(pos).and_then(|i| w.net.sources.get(*i)) else { continue };
            let target = if rate <= 0.0 { 0.0 } else { ((rate.max(1.0).log10() - 2.2) / 3.8).clamp(0.04, 1.0) };
            // Rates arrive in steps and jump about. The path's weight follows slowly, so its dots
            // come and go over seconds and do not blink with every sample.
            let weight = shell.ease_at((&source.run, &d.host, d.port), target, 0.9);
            // Where a path's dots start depends only on its two ends, so they
            // keep their places when rows are added or removed around it.
            let mut hasher = DefaultHasher::new();
            (&source.run, &d.host).hash(&mut hasher);
            let phase = (hasher.finish() % 1000) as f32 / 1000.0;
            links.push(FlowLink { y0: src_y(pos), y1: center, weight, verdict: d.verdict, seen: r.seen, phase });
        }
        y += DEST_PITCH;
    }
    if !hidden.is_empty() {
        // The hosts that did not fit, in a menu: each with what the diagram would say beside it.
        let open = shell.run_menu == Some("net-hosts");
        let rows = hidden.iter().enumerate().map(|(i, r)| {
            let color = match r.dest.verdict {
                _ if r.pending => theme::warning(),
                Verdict::Allowed => theme::success(),
                Verdict::Blocked => theme::danger(),
                Verdict::Unknown => theme::muted(),
            };
            let dot = div().size(px(6.)).flex_none().rounded(px(3.));
            let name = div().flex_1().min_w_0().font_family(MONO).text_size(px(12.)).text_color(theme::text());
            let said = div().flex_none().text_size(px(12.)).text_color(if r.pending { theme::warning() } else { theme::muted() });
            div()
                .id(("hidden-host", i))
                .h(px(28.))
                .px(px(8.))
                .flex()
                .flex_none()
                .items_center()
                .gap(px(8.))
                .child(if r.unused { dot.border_1().border_color(color) } else { dot.bg(color) })
                .child(name.clipped(host(&r.dest)))
                .child(said.child(note(r)))
        });
        dest_nodes.push(
            div().absolute().right(px(FRAME_X)).top(px(y)).w(px(DEST_W)).child(
                action("net-hosts-more")
                    .h(px(22.))
                    .flex()
                    .items_center()
                    .gap(px(6.))
                    .text_size(px(12.))
                    .text_color(theme::body())
                    .hover(|s| s.text_color(theme::text()))
                    .child(format!("and {} more", hidden.len()))
                    .child(icon("chevron-down", 12., theme::muted()))
                    .on_click(cx.listener(|this, _, _, cx| this.toggle_run_menu("net-hosts", "", cx)))
                    .when(open, |d| {
                        d.child(gpui::deferred(
                            super::tasks::menu_card("menu-net-hosts", DEST_W, cx).top(relative(1.)).left_0().mt(px(4.)).children(rows),
                        ))
                    }),
            ),
        );
        y += 22.0;
    }
    let height = (TOP + frame_h + 16.0).max(y + 10.0).max(260.0);

    let source_nodes = sources.iter().enumerate().filter_map(|(pos, &si)| {
        let s = w.net.sources.get(si)?;
        let rate: f32 = w.net.links.iter().filter(|l| l.src == si).map(|l| l.rate).sum::<f32>();
        let on = shell.scope.run.as_deref() == Some(s.run.as_str());
        let (project, run) = (s.project.clone(), s.run.clone());
        Some(
            action(SharedString::from(format!("box-{}", s.record)))
                .absolute()
                .left(px(FRAME_X + (FRAME_W - CARD_W) / 2.0))
                .top(px(src_y(pos) - SRC_H / 2.0))
                .w(px(CARD_W))
                .h(px(SRC_H))
                .px(px(10.))
                .flex()
                .items_center()
                .gap(px(9.))
                .rounded(px(8.))
                .bg(theme::raised())
                .border_1()
                .border_color(if on { alpha(theme::amber(), 0.55) } else { theme::ring() })
                .hover(|st| st.bg(theme::white(0.09)))
                // A click narrows every page to this one box.
                .on_click(cx.listener(move |this, _, _, cx| this.set_scope(Some(project.clone()), Some(run.clone()), cx)))
                .child(agent_icon(&s.agent, RunKind::Run, 15., theme::text()))
                .child(
                    div()
                        .flex_1()
                        .min_w_0()
                        .flex()
                        .flex_col()
                        .child(div().font_weight(FontWeight::MEDIUM).text_color(theme::text()).line_height(px(17.)).clipped(s.name.clone()))
                        .child(div().text_size(px(12.)).line_height(px(16.)).text_color(theme::muted()).clipped(s.detail.clone())),
                )
                .when(rate > 50.0, |d| d.child(num(fmt_rate(rate as f64)).flex_none().text_size(px(12.)).text_color(theme::body()))),
        )
    });

    let geometry =
        FlowGeometry { x_src: FRAME_X + (FRAME_W - CARD_W) / 2.0 + CARD_W, x_edge: FRAME_X + FRAME_W, right_inset: FRAME_X + DEST_W };
    let map = div()
        .relative()
        .h(px(height))
        .child(charts::flow(links, geometry).absolute().inset_0())
        // The workspace boundary. It is one unbroken line: everything a box
        // sends crosses it, and the filter decides there.
        .child(
            div()
                .absolute()
                .left(px(FRAME_X))
                .top(px(TOP))
                .w(px(FRAME_W))
                .h(px(frame_h))
                .rounded(px(12.))
                .border_1()
                .border_color(alpha(theme::cyan(), 0.75)),
        )
        .child(
            div()
                .absolute()
                .left(px(FRAME_X + 14.))
                .top(px(TOP - 10.))
                .h(px(20.))
                .px(px(6.))
                .flex()
                .items_center()
                .bg(theme::surface())
                .text_size(px(12.))
                .font_weight(FontWeight::MEDIUM)
                .text_color(theme::cyan())
                .child(if sources.len() == 1 { "Session" } else { "Sessions" }),
        )
        .children(source_nodes)
        .children(dest_nodes)
        .when(sources.is_empty(), |d| {
            let status = div().flex().items_center().gap(px(7.)).text_color(theme::body()).font_weight(FontWeight::MEDIUM);
            let status = match w.unread_in(&shell.scope) {
                Some(r) if r.failed => status.child(icon("alert", 14., theme::amber())).child("Details unavailable"),
                Some(_) => status.child(charts::pulse(theme::cyan(), 0.).size(px(12.))).child("Loading network details…"),
                None => status.child("No session is running"),
            };
            d.child(status.absolute().left(px(FRAME_X)).top(px(TOP + 34.)).w(px(FRAME_W)).px(px(16.)))
        });
    (map, height)
}

fn log(shell: &Shell, w: &World, height: f32, any_live: bool, cx: &mut Context<Shell>) -> Div {
    let now_t = now();
    let mut events: Vec<&NetEvent> = w.net.log.iter().filter(|e| !e.aside && shell.scope.has_run(&e.project, &e.run)).collect();
    let listed = events.len();
    let total: usize = w.net.sources.iter().filter(|s| !s.aside && shell.scope.has_run(&s.project, &s.run)).map(|s| s.events).sum();
    events.truncate(shell.rows_shown("net-log", 48, listed));
    // The page keeps the newest connections. Past them, the last row opens the record of the run
    // the oldest one belongs to, which lists all of its own.
    // Not offered while that record is open beside the page: the row would close it.
    let older = events
        .last()
        .filter(|e| events.len() == listed && total > listed && shell.record.as_ref().is_none_or(|r| r.1 != e.record))
        .map(|e| (e.project.clone(), e.record.clone()));
    // Keep the full scroll range, but only build sparklines and labels near the viewport.
    const ROW: f32 = 46.;
    let scroll = shell.scroll("net-log");
    let top = (-f32::from(scroll.handle.offset().y)).max(0.);
    let start = ((top / ROW) as usize).saturating_sub(2).min(events.len());
    let end = (((top + height) / ROW).ceil() as usize + 2).min(events.len());
    let gap = |count: usize| div().flex_none().h(px(ROW * count as f32));
    // The rate between this box and this host in the half minute before the
    // connection, thinned to a few dozen points.
    let before = |e: &NetEvent| -> Vec<f32> {
        let Some(src) = w.net.sources.iter().position(|s| s.run == e.run) else { return Vec::new() };
        let Some(link) =
            w.net.links.iter().find(|l| l.src == src && w.net.dests.get(l.dst).is_some_and(|d| d.host == e.host && d.verdict == e.verdict))
        else {
            return Vec::new();
        };
        let window: Vec<f32> = link.hist.pts.iter().filter(|p| p.0 > e.t - 30.0 && p.0 <= e.t + 0.5).map(|p| p.1).collect();
        let every = (window.len() / 36).max(1);
        window.iter().step_by(every).copied().collect()
    };
    let rows = events.iter().enumerate().take(end).skip(start).map(|(i, e)| {
        let age = (now_t - e.t) as f32;
        let fresh = (1.0 - age / 1.4).clamp(0.0, 1.0);
        let (word, color) = match e.verdict {
            Verdict::Allowed => ("Allowed", theme::success()),
            Verdict::Blocked => ("Blocked", theme::danger()),
            Verdict::Unknown => ("Seen", theme::muted()),
        };
        div()
            .id(("network-event", i))
            .h(px(ROW))
            .flex_none()
            .px(px(16.))
            .flex()
            .flex_col()
            .justify_center()
            .gap(px(1.))
            .opacity((age / 0.25).clamp(0.0, 1.0))
            .bg(alpha(color, 0.07 * fresh))
            .when(i > 0, |d| d.border_t_1().border_color(theme::rule()))
            .child(
                div()
                    .flex()
                    .items_center()
                    .gap(px(10.))
                    .child(div().w(px(54.)).flex_none().text_size(px(12.)).font_weight(FontWeight::SEMIBOLD).text_color(color).child(word))
                    .child(div().flex_1().min_w_0().font_family(MONO).text_size(px(12.)).text_color(theme::text()).clipped(e.host.clone()))
                    .when_some(e.bytes, |d, b| {
                        // The size, in front of a faint graph of the traffic that led up to it.
                        d.child(
                            div()
                                .relative()
                                .w(px(104.))
                                .h(px(22.))
                                .flex_none()
                                .flex()
                                .items_center()
                                .justify_end()
                                .child(charts::backdrop(before(e), theme::cyan()).absolute().inset_0())
                                .child(
                                    num(fmt_bytes(b as f64)).text_size(px(12.)).font_weight(FontWeight::MEDIUM).text_color(theme::text()),
                                ),
                        )
                    }),
            )
            .child(
                div()
                    .flex()
                    .items_center()
                    .gap(px(10.))
                    .text_size(px(12.))
                    .text_color(theme::muted())
                    .child(num(clock(e.at)).w(px(54.)).flex_none())
                    .child(div().flex_none().max_w(px(150.)).clipped(e.source.clone()))
                    .when(!e.proto.is_empty(), |d| d.child(dot_sep()).child(div().flex_none().child(e.proto.to_uppercase())))
                    .when(!e.note.is_empty(), |d| d.child(dot_sep()).child(div().min_w_0().clipped(e.note.clone()))),
            )
    });
    panel()
        .w(px(400.))
        .flex_none()
        .h(px(height))
        .flex()
        .flex_col()
        .overflow_hidden()
        .child(panel_head(
            "Connections",
            div().text_size(px(12.5)).text_color(theme::muted()).child(match (total, any_live) {
                (0, _) => String::new(),
                (n, true) => format!("{} · newest first", fmt_count(n as u64)),
                (n, false) => fmt_count(n as u64),
            }),
        ))
        .child(
            div()
                .id("net-log")
                .flex_1()
                .min_h_0()
                .overflow_y_scroll()
                .flex()
                .flex_col()
                .child(gap(start))
                .children(rows)
                .child(gap(events.len() - end))
                .children(older.map(|(project, record)| {
                    action("net-log-older")
                        .h(px(ROW))
                        .flex_none()
                        .px(px(16.))
                        .flex()
                        .items_center()
                        .gap(px(10.))
                        .border_t_1()
                        .border_color(theme::rule())
                        .hover(|s| s.bg(theme::white(0.04)))
                        .on_click(cx.listener(move |this, _, _, cx| this.open_record(&project, &record, cx)))
                        .child(
                            div()
                                .flex_1()
                                .min_w_0()
                                .text_size(px(12.5))
                                .text_color(theme::body())
                                .clipped(format!("{} older connections: open the run's record", fmt_count((total - listed) as u64))),
                        )
                        .child(icon("right", 12., theme::muted()))
                }))
                .when(events.is_empty(), |d| match w.unread_in(&shell.scope) {
                    Some(r) if r.failed => d.child(empty_state("network", "Connections unavailable", "")),
                    Some(_) => d.children([0.64, 0.48, 0.56].map(|width| {
                        div().px(px(16.)).py(px(12.)).child(div().w(relative(width)).h(px(8.)).rounded(px(4.)).bg(theme::ring()))
                    })),
                    None => d.child(empty_state("network", "No connections recorded", "")),
                })
                .scrolled(&scroll),
        )
}

/// How many runs in the scope the window does not keep, for the row under the last of the `listed`
/// runs it keeps there, once all of them are `shown`: the whole Mac's, or the projects' in scope.
fn runs_older(shown: usize, listed: usize, net: &Net, scope: &Scope) -> Option<usize> {
    let total = if scope.is_all() {
        net.runs_total
    } else {
        net.runs_by_project.iter().filter(|(p, _)| scope.has_project(p)).map(|(_, n)| n).sum()
    };
    (listed > 0 && shown >= listed).then(|| total.saturating_sub(listed)).filter(|n| *n > 0)
}

fn runs(shell: &Shell, w: &World, cx: &mut Context<Shell>) -> Div {
    let list: Vec<&NetRun> = w.net.runs.iter().filter(|r| shell.scope.has_project(&r.project)).collect();
    // Every run the window keeps, a page at a time as the list scrolls. The window keeps the newest
    // runs and a few of each project's; the last row says where the older ones are listed.
    let shown = shell.rows_shown("net-runs", 20, list.len());
    let older = runs_older(shown, list.len(), &w.net, &shell.scope);
    // A row opens its record in a panel beside the page.
    let rows = list.iter().take(shown).enumerate().map(|(i, r)| {
        let on = shell.record.as_ref().is_some_and(|open| open.1 == r.id);
        let (project, id) = (r.project.clone(), r.id.clone());
        action(("net-run", i))
            .h(px(36.))
            .flex_none()
            .px(px(16.))
            .flex()
            .items_center()
            .gap(px(10.))
            .when(on, |d| d.bg(theme::white(0.06)))
            .hover(|s| s.bg(theme::white(0.04)))
            .on_click(cx.listener(move |this, _, _, cx| this.open_record(&project, &id, cx)))
            .when(i > 0, |d| d.border_t_1().border_color(theme::rule()))
            .child(div().size(px(14.)).flex_none().flex().items_center().justify_center().child(if r.live {
                charts::pulse(theme::success(), i as f32 * 0.21).size(px(14.)).into_any_element()
            } else {
                div().size(px(6.)).rounded(px(3.)).bg(theme::white(0.22)).into_any_element()
            }))
            .child(div().flex_1().min_w_0().text_color(theme::text()).clipped(r.project.clone()))
            .child(short_id(&r.id, 8).text_color(theme::muted()))
            .child(
                div()
                    .w(px(42.))
                    .flex_none()
                    .text_size(px(12.))
                    .font_weight(FontWeight::SEMIBOLD)
                    .text_color(if r.live { theme::success() } else { theme::muted() })
                    .child(if r.live { "Live" } else { "Ended" }),
            )
            .child(
                num(fmt_ago(r.started))
                    .w(px(58.))
                    .flex_none()
                    .text_align(gpui::TextAlign::Right)
                    .text_size(px(12.))
                    .text_color(theme::muted()),
            )
    });
    panel()
        .w(px(400.))
        .flex_none()
        .flex()
        .flex_col()
        .child(panel_head(
            "Recorded runs",
            num(format!("{} on this Mac", fmt_count(w.net.runs_total as u64))).text_size(px(12.5)).text_color(theme::muted()),
        ))
        .child(
            div()
                .id("net-runs")
                .max_h(px(36. * 5.5))
                .overflow_y_scroll()
                .flex()
                .flex_col()
                .children(rows)
                .children(older.map(|n| {
                    // `--all-projects` lists 25 of each project; `--all` lists every run of the
                    // project it runs in.
                    let said = if shell.scope.is_all() {
                        format!("{} older: coop net runs --all-projects (25 per project)", fmt_count(n as u64))
                    } else {
                        format!("{} older: coop net runs --all, in the project", fmt_count(n as u64))
                    };
                    div()
                        .h(px(36.))
                        .flex_none()
                        .px(px(16.))
                        .flex()
                        .items_center()
                        .border_t_1()
                        .border_color(theme::rule())
                        .text_size(px(12.5))
                        .text_color(theme::muted())
                        .child(div().min_w_0().clipped(said))
                }))
                .scrolled(&shell.scroll("net-runs")),
        )
        .when(list.is_empty(), |d| d
            .child(empty_state("network", "No runs recorded here", "A run with filtered networking is listed here.")))
}

pub fn render(shell: &Shell, w: &World, window: &mut Window, cx: &mut Context<Shell>) -> impl IntoElement {
    let sources = w.sources_in(&shell.scope);
    let hosts = reached(w, &shell.scope, &sources);
    let counts = w.network_counts(&shell.scope, &sources);
    let live = sources.iter().filter(|i| w.net.sources[**i].live).count();
    let traffic = w.throughput(&shell.scope);

    // With a request open beside the page there is less room: the side panels move under the wide ones.
    let width = f32::from(window.viewport_size().width) - RAIL - 56.;
    let narrow = width < 1060. || approval_open(shell, w);
    let strip = panel()
        .h(px(74.))
        .flex()
        .child(stat("Live sessions shown", recorded(live as u64, true, counts.missing), theme::text()))
        .child(rule_v())
        .child(stat("Connections allowed", counts.allowed, theme::text()))
        .child(rule_v())
        .child(inspect(
            ActivityLink::Attempts,
            stat("Attempts blocked", counts.attempts, if counts.has_blocks { theme::danger() } else { theme::text() }),
            cx,
        ))
        .child(rule_v())
        .child(inspect(ActivityLink::Hosts, stat("Hosts blocked", counts.hosts, theme::text()), cx));

    let (map, map_h) = diagram(shell, w, &sources, &hosts, cx);
    let policy = shell.scope.project.as_ref().and_then(|name| w.project(name)).and_then(|p| p.policy.as_ref());
    // The policy describes future runs. Pending access has its own review panel.
    let summary = policy.filter(|p| p.pending.is_none() && !p.summary.is_empty());
    let note = match policy {
        Some(p) if p.pending.is_some() => None,
        Some(p) if !p.services_need_rules && !p.attention.is_empty() => Some((&p.attention, theme::warning())),
        _ if live == 0 && !sources.is_empty() && !w.net.note.is_empty() => Some((&w.net.note, theme::muted())),
        _ => None,
    };
    let key = |mark: Div, text: &'static str| div().flex().items_center().gap(px(6.)).child(mark).child(text);
    let legend = div()
        .px(px(16.))
        .pb(px(12.))
        .flex()
        .items_center()
        .gap(px(18.))
        .text_size(px(12.))
        .text_color(theme::muted())
        .child(key(div().size(px(6.)).rounded(px(3.)).bg(theme::success()), "Reached"))
        .child(key(
            div().size(px(6.)).rounded(px(3.)).border_1().border_color(alpha(theme::success(), 0.7)),
            "Allowed by the policy, not used",
        ))
        .child(key(div().size(px(6.)).rounded(px(3.)).bg(theme::danger()), "Blocked"));
    let map_panel = panel()
        .when(narrow, |d| d.w_full().flex_none())
        .when(!narrow, |d| d.flex_1())
        .min_w_0()
        .flex()
        .flex_col()
        .child(panel_head(
            "What each session reaches",
            div()
                .min_w_0()
                .flex()
                .items_center()
                .gap(px(12.))
                .when_some(note, |d, (text, color)| {
                    d.child(div().min_w_0().text_size(px(12.5)).text_color(color).clipped(text.clone()))
                })
                .when_some(shell.scope.project.clone().filter(|_| !approval_open(shell, w)), |d, project| {
                    d.child(
                        button("network-settings", "Network settings", false)
                            .when_some(summary, |d, p| d.tooltip(tip(p.summary.clone())))
                            .on_click(cx.listener(move |this, _, _, cx| this.open_approval(&project, cx))),
                    )
                }),
        ))
        .child(div().px(px(4.)).pb(px(8.)).child(map))
        .child(legend);
    // The log is as tall as the diagram panel beside it.
    let side_h = map_h + 46.0 + 8.0 + 30.0 + 2.0;

    div()
        .id("network")
        .flex_1()
        .min_h_0()
        .overflow_y_scroll()
        .px(px(28.))
        .pb(px(28.))
        // A side panel takes its own room when the window has it, so nothing under it is hidden or reached by Tab.
        .when(has_side_panel(shell, w) && panel_fits(window), |d| d.pr(px(PANEL_WIDTH + 28.)))
        .flex()
        .flex_col()
        .gap(px(16.))
        .child(strip)
        .children(waiting_panel(shell, w, cx))
        .child(
            div()
                .flex()
                .flex_none()
                .items_start()
                .gap(px(16.))
                .when(narrow, |d| d.flex_col())
                .child(map_panel)
                .child(log(shell, w, if narrow { 320. } else { side_h }, live > 0, cx).when(narrow, |d| d.w_full())),
        )
        .child(
            // Side by side, the two panels are one height.
            div()
                .flex()
                .flex_none()
                .gap(px(16.))
                .when(narrow, |d| d.flex_col().items_start())
                .child(
                    panel()
                        .when(narrow, |d| d.w_full().flex_none())
                        .when(!narrow, |d| d.flex_1())
                        .min_w_0()
                        .flex()
                        .flex_col()
                        .child(panel_head("Throughput", super::overview::legend(&traffic)))
                        .child(div().px(px(16.)).child(super::overview::throughput(shell, w, window, &traffic, 168., 120.0)))
                        .child(
                            div()
                                .px(px(16.))
                                .py(px(if traffic.basis.is_empty() { 6. } else { 12. }))
                                .text_size(px(12.5))
                                .text_color(theme::muted())
                                .child(traffic.basis),
                        ),
                )
                .child(runs(shell, w, cx).when(narrow, |d| d.w_full())),
        )
        .children(super::overview::notes(w, cx))
        .scrolled(&shell.scroll("network"))
}

/// The projects in scope whose settings changed since the last approval, or were never approved.
/// Their new runs do not start until someone approves, and the rail's Approve leads here, so the
/// page names each one.
fn waiting_panel(shell: &Shell, w: &World, cx: &mut Context<Shell>) -> Option<Div> {
    // Each with whether it is network access, which holds new runs.
    let asks: Vec<(&str, Pending, bool)> = w
        .projects
        .iter()
        .filter(|p| shell.scope.has_project(&p.name))
        // The request open beside the page is already shown there.
        .filter(|p| !(approval_open(shell, w) && shell.approval_fork.is_none() && shell.approval.as_deref() == Some(p.name.as_str())))
        .filter_map(|p| p.network_ask().map(|(pending, network)| (p.name.as_str(), pending, network)))
        .collect();
    // coop's headline when every request shares it; a request coop refuses says why in red.
    let first = asks.first()?.1.headline.clone();
    let headline = if asks.iter().all(|(_, p, _)| p.headline == first) {
        first
    } else if asks.iter().all(|(_, _, network)| *network) {
        "New runs need your approval".into()
    } else {
        "Waiting for your approval".into()
    };
    let rows = asks.into_iter().enumerate().map(|(i, (name, pending, _))| {
        let project = name.to_string();
        div()
            .id(("pending-project", i))
            .h(px(46.))
            .px(px(16.))
            .flex()
            .items_center()
            .gap(px(12.))
            .when(i > 0, |d| d.border_t_1().border_color(theme::white(0.06)))
            .child(
                div()
                    .w(px(170.))
                    .flex_none()
                    .text_size(px(13.5))
                    .font_weight(FontWeight::SEMIBOLD)
                    .text_color(theme::text())
                    .clipped(project.clone()),
            )
            .child(
                div()
                    .flex_1()
                    .min_w_0()
                    .text_size(px(12.5))
                    .text_color(if pending.refused { theme::danger() } else { theme::muted() })
                    .clipped(pending.reason.trim_end_matches('.').to_string()),
            )
            .child(
                button(SharedString::from(format!("review-approval-{project}")), "Review", true)
                    .on_click(cx.listener(move |this, _, _, cx| this.open_approval(&project, cx))),
            )
    });
    Some(
        panel()
            .border_color(alpha(theme::warning(), 0.4))
            .flex()
            .flex_col()
            .child(
                div()
                    .h(px(42.))
                    .px(px(16.))
                    .flex()
                    .items_center()
                    .gap(px(8.))
                    .border_b_1()
                    .border_color(theme::white(0.06))
                    .text_size(px(13.5))
                    .font_weight(FontWeight::SEMIBOLD)
                    .text_color(theme::warning())
                    .child(icon("lock", 14., theme::warning()))
                    .child(headline),
            )
            .children(rows),
    )
}

/// Settings are available even when the project has no pending request.
fn approval_open(shell: &Shell, w: &World) -> bool {
    shell.approval.as_ref().is_some_and(|name| {
        shell.scope.project.as_ref() == Some(name)
            && w.project(name).is_some_and(|p| {
                shell.approval_fork.is_some() || p.waits_on_network() || !shell.approve.as_ref().is_some_and(|s| s.done() == Some(true))
            })
    })
}

fn network_settings(settings: &crate::approve::Settings, cx: &mut Context<Shell>) -> Div {
    let services = settings.services;
    let offline = settings.mode == "offline";
    let mut modes = segmented();
    for (id, label) in [("filtered", "Filtered"), ("open", "Open"), ("offline", "Offline")] {
        let selected = settings.mode == id;
        modes = modes.child(segment(id, label, selected, id == "filtered").when(!selected, |d| {
            d.on_click(cx.listener(move |this, _, _, cx| {
                if let Some(session) = &this.approve {
                    session.preview_settings(id.to_string(), services);
                }
                cx.notify();
            }))
        }));
    }
    let mode = settings.mode.clone();
    let (symbol, hint) = match mode.as_str() {
        "open" => ("alert", "Allows all destinations, including private networks."),
        "offline" => ("ban", "Blocks all connections, including the agent’s provider."),
        _ => ("shield", "Only the agent’s provider and approved destinations."),
    };
    div()
        .mt(px(16.))
        .flex()
        .flex_col()
        .text_size(px(13.))
        .text_color(theme::text())
        .child(div().flex().items_center().justify_between().child("Outbound access").child(modes))
        .child(
            div()
                .mt(px(8.))
                .flex()
                .items_center()
                .gap(px(6.))
                .text_size(px(12.))
                .text_color(if mode == "open" { theme::body() } else { theme::muted() })
                .child(icon(symbol, 14., if mode == "open" { theme::amber() } else { theme::muted() }))
                .child(hint),
        )
        .child(
            checkbox("project-services", "Use project services", services && !offline, !offline)
                .mt(px(12.))
                .h(px(28.))
                .flex_row_reverse()
                .justify_between()
                .when(!offline, |d| {
                    d.on_click(cx.listener(move |this, _, _, cx| {
                        if let Some(session) = &this.approve {
                            session.preview_settings(mode.clone(), !services);
                        }
                        cx.notify();
                    }))
                }),
        )
}

fn settings_preview(settings: &crate::approve::Settings) -> Div {
    let removed = settings.removed_rules();
    div()
        .mt(px(14.))
        .pt(px(16.))
        .border_t_1()
        .border_color(theme::rule())
        .flex()
        .flex_col()
        .gap(px(8.))
        .font_family(MONO)
        .text_size(px(12.5))
        .text_color(theme::body())
        .child(
            div()
                .flex()
                .items_center()
                .gap(px(7.))
                .mb(px(4.))
                .text_color(theme::muted())
                .child(icon("file", 14., theme::muted()))
                .child(crate::approve::PROJECT_FILE),
        )
        .children(settings.changes().map(|(field, before, after)| {
            div()
                .flex()
                .items_center()
                .gap(px(8.))
                .child(field)
                .child(div().flex_1())
                .child(div().text_color(theme::muted()).child(before.to_owned()))
                .child(icon("arrow", 14., theme::muted()))
                .child(div().min_w(px(62.)).text_color(theme::text()).child(after.to_owned()))
        }))
        .when(removed.len() > 0, |d| {
            d.child(div().mt(px(8.)).font_family(theme::SANS).text_color(theme::muted()).child("Rules to remove")).children(removed.map(
                |rule| {
                    div()
                        .flex()
                        .items_start()
                        .gap(px(7.))
                        .child(icon("minus", 14., theme::danger()).mt(px(2.)))
                        .child(div().flex_1().min_w_0().line_height(px(18.)).child(rule))
                },
            ))
        })
}

/// One printed row of coop's review, drawn as a line of a diff.
fn review_row(row: &crate::approve::Row) -> Div {
    let (sign, color, tint) = match row.mark {
        '+' => ("+", theme::warning(), Some(alpha(theme::warning(), 0.09))),
        '-' => ("−", theme::danger(), Some(alpha(theme::danger(), 0.08))),
        // A warning about the line itself, such as a host key that differs from known_hosts.
        '!' => ("!", theme::danger(), Some(alpha(theme::danger(), 0.08))),
        _ => ("", theme::muted(), None),
    };
    // A line that ends in a colon names the rows under it; a deeper unmarked line is a detail.
    let names = row.mark == ' ' && row.text.ends_with(':');
    let detail = row.mark == ' ' && row.depth > 0;
    // A sentence of explanation reads as prose; hosts, requests and keys stay in the fixed font.
    let names = names || (row.mark == ' ' && row.text.ends_with('.') && row.text.split(' ').count() > 3);
    div()
        .min_h(px(28.))
        .py(px(4.))
        .pl(px(8. + 14. * row.depth as f32))
        .pr(px(8.))
        .flex()
        .items_start()
        .gap(px(8.))
        .rounded(px(6.))
        .when_some(tint, |d, tint| d.bg(tint))
        .child(
            div()
                .w(px(10.))
                .flex_none()
                .font_family(MONO)
                .text_size(px(13.))
                .line_height(px(20.))
                .font_weight(FontWeight::SEMIBOLD)
                .text_color(color)
                .child(sign),
        )
        .child(
            div()
                .flex_1()
                .min_w_0()
                .line_height(px(20.))
                .when(names, |d| d.text_size(px(12.5)).font_weight(FontWeight::MEDIUM).text_color(theme::body()))
                .when(!names, |d| {
                    d.font_family(MONO).text_size(px(if detail { 11.5 } else { 12.5 })).text_color(if detail || row.mark == '-' {
                        theme::muted()
                    } else {
                        theme::text()
                    })
                })
                .when(row.mark == '-', |d| d.line_through())
                .child(row.text.clone()),
        )
}

/// A count of added or removed rows, as a small colored figure.
fn change_count(sign: &str, n: usize, color: gpui::Hsla) -> Option<Div> {
    (n > 0)
        .then(|| div().font_family(MONO).text_size(px(12.)).font_weight(FontWeight::SEMIBOLD).text_color(color).child(format!("{sign}{n}")))
}

/// The side panel for a project whose file asks for access you have not approved. It reads the
/// review with `coop approve --json` and shows each section, with added and removed rows as a diff.
/// Approve saves that review by its digest, so what is approved is exactly what is shown. Until
/// coop has answered, the panel shows the change `coop net` reports.
/// Whether the window has room for the page and a side panel next to each other.
pub fn panel_fits(window: &Window) -> bool {
    f32::from(window.viewport_size().width) - RAIL - 56. >= PANEL_WIDTH + 630.
}

/// Whether the Network page has one of its side panels open, without building it.
pub fn has_side_panel(shell: &Shell, w: &World) -> bool {
    if shell.activity.open {
        return false;
    }
    (approval_open(shell, w) && shell.approval.as_ref().is_some_and(|name| w.project(name).is_some()))
        || shell.blocked.as_ref().is_some_and(|(project, _)| shell.scope.project.as_ref() == Some(project))
        || shell.record.is_some()
}

pub fn approval_panel(shell: &Shell, w: &World, cx: &mut Context<Shell>) -> Option<Div> {
    if !approval_open(shell, w) {
        return None;
    }
    let name = shell.approval.clone()?;
    let project = w.project(&name)?;
    // No policy when coop net could not be read: MCP servers or dependencies can still wait.
    // A fork's review is its own: nothing the project's status says about the project's request.
    let fork = shell.approval_fork.as_ref().map(|(fork, _)| fork.clone());
    let policy = project.policy.as_ref().filter(|_| fork.is_none());
    let pending = policy.and_then(|p| p.pending.as_ref());
    let mut review = shell.approve.as_ref().filter(|s| s.project == name).map(|s| s.review()).unwrap_or_default();
    if let Some((policy, pending)) = policy.zip(pending).filter(|_| !review.loaded) {
        // coop approve has not printed yet. Draw what coop net already reported in the layout
        // coop approve uses, so the panel does not change shape when the full review arrives.
        use crate::approve::{Part, Row};
        let row = |mark: char, r: &Rule| Row {
            mark,
            depth: 0,
            text: if r.port == 0 { format!("{} · {}", r.host, r.proto) } else { format!("{}:{} · {}", r.host, r.port, r.proto) },
        };
        let mode = if pending.requested_mode.is_empty() { pending.mode.as_str() } else { pending.requested_mode.as_str() };
        if mode == "filtered" {
            review.parts.push(Part {
                title: "Network access".into(),
                legend: String::new(),
                rows: vec![Row { mark: ' ', depth: 0, text: "Filtered: only approved network traffic is allowed.".into() }],
            });
        }
        let gone = |r: &Rule| pending.remove.iter().any(|x| x.host == r.host && x.port == r.port);
        let mut rows: Vec<Row> = policy.rules.iter().filter(|r| !r.pending && !gone(r)).map(|r| row(' ', r)).collect();
        rows.extend(pending.add.iter().map(|r| row('+', r)));
        rows.extend(pending.remove.iter().map(|r| row('-', r)));
        if !rows.is_empty() {
            review.parts.push(Part { title: "Network rules".into(), legend: String::new(), rows });
        }
    }
    let preview = review.settings_preview();
    let headline = if let Some(fork) = &fork {
        format!("Network access · {fork}")
    } else if review.service_rules {
        "Services need network rules".into()
    } else if preview.is_some() || review.settled || review.working.is_some() || review.done.is_some() {
        "Network settings".into()
    } else if review.loaded {
        "Review project access".into()
    } else {
        pending
            .map(|p| p.headline.clone())
            .or_else(|| project.unapproved_words().map(|(headline, _)| headline))
            .unwrap_or_else(|| "Network settings".into())
    };
    let (label, color) = match review.done {
        Some(true) => ("Approved", theme::success()),
        _ if preview.is_some() => ("Preview", theme::cyan()),
        _ if review.settled || review.working.is_some() => ("Project", theme::muted()),
        _ if !review.loaded && pending.is_some_and(|p| p.refused) => ("Cannot start", theme::danger()),
        _ if !review.loaded => ("Reading settings", theme::muted()),
        _ => ("Needs approval", theme::warning()),
    };

    let body = div()
        .id("approval-body")
        .flex_1()
        .min_h_0()
        .overflow_y_scroll()
        .px(px(20.))
        .pb(px(20.))
        .children(review.settings.as_ref().map(|settings| network_settings(settings, cx)))
        .children(preview.filter(|s| s.changed()).map(settings_preview))
        .children(review.parts.iter().filter(|p| !p.rows.is_empty()).map(|part| {
            let (plus, minus) = (part.rows.iter().filter(|r| r.mark == '+').count(), part.rows.iter().filter(|r| r.mark == '-').count());
            div()
                .mt(px(18.))
                .child(
                    div()
                        .flex()
                        .items_center()
                        .gap(px(8.))
                        .child(
                            div()
                                .text_size(px(12.))
                                .font_weight(FontWeight::SEMIBOLD)
                                .text_color(theme::muted())
                                .child(if part.title.is_empty() { "The request".to_string() } else { part.title.clone() }),
                        )
                        .child(div().flex_1())
                        .children(change_count("+", plus, theme::warning()))
                        .children(change_count("−", minus, theme::danger())),
                )
                .child(
                    panel().mt(px(8.)).p(px(6.)).bg(theme::bg()).flex().flex_col().gap(px(2.)).children(part.rows.iter().map(review_row)),
                )
        }))
        .scrolled(&shell.scroll("approval-body"));

    let foot =
        div().flex_none().min_h(px(60.)).px(px(20.)).py(px(14.)).flex().flex_col().gap(px(12.)).border_t_1().border_color(theme::rule());
    let said = |text: String, color: gpui::Hsla| div().text_size(px(13.)).line_height(px(19.)).text_color(color).child(text);
    // What this panel already saved, when that left another review to answer: a ⚠ is what the save
    // left out, such as an SSH host with no key.
    let foot = foot.children(review.earlier.iter().map(|line| {
        let (mark, color) = if line.starts_with('⚠') { ("alert", theme::warning()) } else { ("check", theme::success()) };
        div()
            .flex()
            .items_center()
            .gap(px(8.))
            .child(icon(mark, 15., color))
            .child(said(line.trim_start_matches(['✓', '⚠']).trim().to_string(), color))
    }));
    let foot = match (preview, &review.question, review.done) {
        (Some(_), _, _) if let Some(working) = review.working => {
            foot.child(div().flex().justify_end().child(busy_button("save-settings", working)))
        }
        (Some(edit), _, _) => {
            let approval = edit.approval_digest();
            let cancel = button("cancel-settings", "Cancel", false).on_click(cx.listener(|this, _, _, cx| this.review_approval(cx)));
            let save = |id: &'static str, label: &'static str, primary: bool, approve: Option<&str>| {
                let digest = edit.digest.clone();
                let approve = approve.map(str::to_owned);
                button(id, label, primary).on_click(cx.listener(move |this, e: &gpui::ClickEvent, _, cx| {
                    if e.click_count() == 1
                        && let Some(session) = &this.approve
                    {
                        session.save_settings(&digest, approve.as_deref());
                        cx.notify();
                    }
                }))
            };
            foot.child(
                div()
                    .flex()
                    .items_center()
                    .gap(px(8.))
                    .when(approval.is_some(), |d| d.child(save("save-only", "Save only", false, None)))
                    .child(div().flex_1())
                    .child(cancel)
                    .child(if approval.is_some() {
                        save("save-settings", "Save and approve", true, approval)
                            .tooltip(tip("Save the file and approve this mode for new runs and running editor sessions."))
                    } else {
                        save("save-settings", "Save settings", true, None)
                    }),
            )
        }
        (_, None, None) if review.settled => foot.child(
            div()
                .flex()
                .items_center()
                .gap(px(8.))
                .child(icon("check", 15., theme::success()))
                .child(said("No permissions need approval.".into(), theme::body())),
        ),
        // No rule coop can add: the person edits the project's file, or turns the services off.
        (_, None, None) if !review.by_hand.is_empty() => {
            let project = name.clone();
            foot.children(review.by_hand.iter().map(|l| said(l.clone(), theme::body()))).child(
                div()
                    .flex()
                    .items_center()
                    .gap(px(8.))
                    .child(div().flex_1())
                    .child(
                        button("approval-again", "Review again", false)
                            .h(px(32.))
                            .px(px(16.))
                            .on_click(cx.listener(|this, _, _, cx| this.review_approval(cx))),
                    )
                    .child(
                        button("approval-edit", "Open project.yaml", true)
                            .h(px(32.))
                            .px(px(16.))
                            .tooltip(tip(format!("Opens {} in {}.", crate::approve::PROJECT_FILE, crate::live::editor_name())))
                            .on_click(cx.listener(move |this, _, _, cx| this.edit_project_file(&project, cx))),
                    ),
            )
        }
        // Only a terminal can answer this review: coop's reason, and coop approve in the console.
        (_, None, None) if review.needs_terminal.is_some() => {
            let project = name.clone();
            foot.children(review.needs_terminal.iter().flat_map(|why| why.lines()).map(|l| said(l.to_string(), theme::body()))).child(
                div().flex().items_center().gap(px(8.)).child(div().flex_1()).child(
                    button("approval-console", "Answer in the console", true)
                        .h(px(32.))
                        .px(px(16.))
                        .tooltip(tip("Runs coop approve in the console below, where it asks its questions."))
                        .on_click(cx.listener(move |this, _, _, cx| this.approve_in_console(&project, cx))),
                ),
            )
        }
        // The review's own question is not repeated: the two buttons are the answer to it. A question
        // after the yes, such as whether to trust a server's host keys, is shown above them.
        (_, Some(question), _) => {
            let first = review.answered.is_empty() && !review.asks;
            foot.children((!first).then(|| said(question.clone(), theme::text()))).child(
                div()
                    .flex()
                    .items_center()
                    .gap(px(8.))
                    .child(div().flex_1())
                    .child(
                        button("approval-no", if first { "Decline" } else { "No" }, false)
                            .h(px(32.))
                            .px(px(16.))
                            .on_click(cx.listener(move |this, e: &gpui::ClickEvent, _, cx| this.answer_review_click(e, false, cx))),
                    )
                    .child(
                        button("approval-yes", if first { review.yes } else { "Yes" }, true)
                            .h(px(32.))
                            .px(px(16.))
                            .on_click(cx.listener(move |this, e: &gpui::ClickEvent, _, cx| this.answer_review_click(e, true, cx))),
                    ),
            )
        }
        (_, None, Some(true)) => {
            foot.child(div().flex().items_center().gap(px(8.)).child(icon("check", 15., theme::success())).child(said(
                review.after.last().map(|l| l.trim_start_matches('✓').trim().to_string()).unwrap_or_else(|| "Approved".into()),
                theme::success(),
            )))
        }
        // All of coop's output, in a box that scrolls past six lines. Its id names the request, so
        // another refused request opens at its top.
        (_, None, Some(false)) => foot
            .child(
                div()
                    .id(SharedString::from(format!("approval-refused-{name}-{headline}")))
                    .max_h(px(6. * 19. + 5. * 12.))
                    .overflow_y_scroll()
                    .flex()
                    .flex_col()
                    .gap(px(12.))
                    .children(
                        review
                            .after
                            .iter()
                            .chain(
                                review
                                    .parts
                                    .iter()
                                    .filter(|_| review.answered.is_empty() && review.after.is_empty())
                                    .flat_map(|p| p.rows.iter().map(|r| &r.text)),
                            )
                            .map(|l| said(l.trim_start_matches('✗').trim().to_string(), theme::body())),
                    ),
            )
            .child(
                div()
                    .flex()
                    .items_center()
                    .gap(px(8.))
                    .child(
                        action("copy-approve")
                            .h(px(32.))
                            .px(px(12.))
                            .flex()
                            .items_center()
                            .gap(px(8.))
                            .rounded(px(8.))
                            .text_color(theme::muted())
                            .hover(|s| s.text_color(theme::body()))
                            .on_click(cx.listener(move |this, _, _, cx| this.copy("coop approve", cx)))
                            .child(div().font_family(MONO).text_size(px(12.5)).child("coop approve"))
                            .child(icon("copy", 13., theme::muted())),
                    )
                    .child(div().flex_1())
                    .child(
                        button("approval-again", "Review again", false)
                            .h(px(32.))
                            .px(px(16.))
                            .on_click(cx.listener(|this, _, _, cx| this.review_approval(cx))),
                    ),
            ),
        (_, None, None) => foot
            .child(said(
                match review.working {
                    Some(working) => working.into(),
                    None if review.answered.is_empty() => "Reading the request…".into(),
                    None => "coop is working…".into(),
                },
                theme::muted(),
            ))
            .children(review.after.iter().map(|l| said(l.clone(), theme::body()))),
    };

    Some(
        div()
            .w(px(PANEL_WIDTH))
            .h_full()
            .flex()
            .flex_col()
            .bg(theme::rail())
            .border_l_1()
            .border_color(theme::rule())
            .occlude()
            .child(
                div()
                    .flex_none()
                    .px(px(20.))
                    .pt(px(18.))
                    .pb(px(16.))
                    .border_b_1()
                    .border_color(theme::rule())
                    .child(
                        div()
                            .flex()
                            .items_center()
                            .gap(px(8.))
                            .child(status(label, color))
                            .child(dot_sep())
                            .child(div().text_size(px(12.5)).text_color(theme::muted()).child(name.clone()))
                            // A worktree's request is its own, apart from its repository's.
                            .when_some(main_of(w, &name), |d, m| {
                                let of = div().min_w_0().text_size(px(12.5)).text_color(theme::muted());
                                d.child(dot_sep()).child(of.clipped(format!("worktree of {}", m.name)))
                            })
                            .child(div().flex_1())
                            .child(
                                icon_button("close-approval", "x", "Close approval")
                                    .on_click(cx.listener(|this, _, _, cx| this.close_approval(cx))),
                            ),
                    )
                    .child(
                        div()
                            .mt(px(10.))
                            .font_family(DISPLAY)
                            .text_size(px(19.))
                            .line_height(px(25.))
                            .font_weight(FontWeight::SEMIBOLD)
                            .text_color(theme::text())
                            .child(headline),
                    ),
            )
            .child(body)
            .child(foot),
    )
}

/// Why a box was refused a host, beside the page, and the rule to add to allow it. Adding the
/// rule is the person's edit; the waiting request then shows under Needs you for approval.
pub fn blocked_panel(shell: &Shell, w: &World, cx: &mut Context<Shell>) -> Option<Div> {
    let (project, host) = shell.blocked.clone()?;
    if shell.scope.project.as_ref() != Some(&project) {
        return None;
    }
    let info = shell.blocked_info.as_ref().filter(|(p, h, _)| *p == project && *h == host).map(|(_, _, i)| i.clone());
    let fork = shell.blocked_fork.clone();
    // Read from the world this page already holds: asking the shell would lock it again.
    let dir = w
        .project(&project)
        .and_then(|p| match &fork {
            Some(fork) => p.forks.iter().find(|f| f.name == *fork).map(|f| f.path.clone()),
            None => Some(p.path.clone()),
        })
        .filter(|dir| !dir.is_empty() && !w.demo);
    let said = |text: String, color: gpui::Hsla| div().text_size(px(13.)).line_height(px(19.)).text_color(color).child(text);
    let mut body = div().id("blocked-body").flex_1().min_h_0().overflow_y_scroll().px(px(20.)).pb(px(20.)).flex().flex_col();
    let mut foot =
        div().flex_none().min_h(px(60.)).px(px(20.)).py(px(14.)).flex().items_center().gap(px(8.)).border_t_1().border_color(theme::rule());
    match info.as_deref() {
        None => body = body.child(div().mt(px(18.)).child(said("Reading the record…".into(), theme::muted()))),
        Some(b) if !b.host.is_empty() && !b.host.eq_ignore_ascii_case(&host) => {
            body = body.child(said("The record belongs to another host. Reopen this request.".into(), theme::warning()));
        }
        Some(b) if !b.failed.is_empty() => body = body.child(div().mt(px(18.)).child(said(b.failed.clone(), theme::body()))),
        Some(b) => {
            // What was asked, and from which checkout: the rule and its approval belong to that one.
            let fact = |key: &'static str, value: String, mono: bool| {
                div()
                    .flex()
                    .items_baseline()
                    .gap(px(10.))
                    .child(
                        div()
                            .w(px(76.))
                            .flex_none()
                            .text_size(px(12.5))
                            .font_weight(FontWeight::SEMIBOLD)
                            .text_color(theme::muted())
                            .child(key),
                    )
                    .child(
                        div()
                            .flex_1()
                            .min_w_0()
                            .text_size(px(if mono { 12.5 } else { 13. }))
                            .line_height(px(19.))
                            .text_color(theme::body())
                            .when(mono, |d| d.font_family(MONO))
                            .child(value),
                    )
            };
            let asked = match (b.how.as_str(), b.port) {
                ("", Some(port)) => format!("port {port}"),
                ("", None) => "not recorded".to_string(),
                (how, Some(port)) => format!("{how} on port {port}"),
                (how, None) => format!("{how}, no connection recorded"),
            };
            let checkout = match &fork {
                Some(fork) => format!("fork {fork} of {project}"),
                None => project.clone(),
            };
            body = body.child(
                div()
                    .mt(px(18.))
                    .flex()
                    .flex_col()
                    .gap(px(5.))
                    .child(fact("Checkout", checkout, false))
                    .when_some(dir.clone(), |d, dir| d.child(fact("Folder", crate::onboard::tilde(std::path::Path::new(&dir)), true)))
                    .child(fact("Host", host.clone(), true))
                    .child(fact("Request", asked, false)),
            );
            body = body.child(div().mt(px(16.)).flex().flex_col().gap(px(8.)).children(b.causes.iter().map(|&(count, ref why)| {
                let count = if w.demo { crate::demo::attempts(&w.net, &project, &host) } else { count };
                div().flex().items_start().gap(px(8.)).child(div().flex_1().child(said(why.clone(), theme::body()))).child(
                    num(if count == 1 { "1 attempt".to_string() } else { format!("{count} attempts") })
                        .flex_none()
                        .text_size(px(12.))
                        .text_color(theme::muted()),
                )
            })));
            let head = |text: String| {
                div().mt(px(22.)).text_size(px(12.)).font_weight(FontWeight::SEMIBOLD).text_color(theme::muted()).child(text)
            };
            let step = |n: usize, text: &str| {
                div()
                    .flex()
                    .items_start()
                    .gap(px(9.))
                    .child(num(format!("{n}.")).w(px(14.)).flex_none().text_size(px(12.5)).line_height(px(19.)).text_color(theme::muted()))
                    .child(div().flex_1().min_w_0().child(said(text.to_string(), theme::body())))
            };
            if let Some(fix) = &b.fix {
                let yaml = fix.yaml.clone();
                body = body
                    .child(head(if fix.likely {
                        format!("Likely rule · {} in {}", fix.key, fix.file)
                    } else {
                        format!("Rule · {} in {}", fix.key, fix.file)
                    }))
                    .when(fix.likely, |d| {
                        d.child(
                            div()
                                .mt(px(4.))
                                .text_size(px(12.5))
                                .line_height(px(18.))
                                .text_color(theme::muted())
                                .child(if b.how == "TLS" {
                                    "The box asked for this name on port 443. The rule assumes the program used TLS, as https:// does."
                                } else {
                                    "The record shows only a name lookup, so this rule assumes HTTPS on port 443."
                                }),
                        )
                    })
                    .child(
                        panel()
                            .mt(px(8.))
                            .p(px(12.))
                            .bg(theme::bg())
                            .font_family(MONO)
                            .text_size(px(12.5))
                            .line_height(px(19.))
                            .text_color(theme::text())
                            .children(fix.yaml.lines().map(|l| div().child(l.to_string()))),
                    )
                    .child(head("To allow it".into()))
                    .child(
                        div()
                            .mt(px(8.))
                            .flex()
                            .flex_col()
                            .gap(px(6.))
                            .child(step(1, &format!("Add the rule to {} in this checkout.", fix.file)))
                            .child(step(2, "Approve the change: it shows under Needs you, or run coop approve in this folder."))
                            .child(step(3, "Start the run again. A box that is running keeps the rules it started with.")),
                    );
                let file = fix.file.clone();
                foot = foot
                    .child(div().flex_1())
                    .child(
                        button("blocked-copy", "Copy rule", false)
                            .h(px(32.))
                            .px(px(16.))
                            .on_click(cx.listener(move |this, _, _, cx| this.copy(&yaml, cx))),
                    )
                    .child(
                        button("blocked-open", "Open project file", true)
                            .h(px(32.))
                            .px(px(16.))
                            .on_click(cx.listener(move |this, _, _, cx| this.open_blocked_file(&file, cx))),
                    );
            } else {
                body = body.child(head("No rule to propose".into())).child(div().mt(px(6.)).child(said(
                    "The record does not show a connection type and port that a rule could name. Nothing was allowed.".into(),
                    theme::body(),
                )));
            }
            body = body
                .child(head("To keep it blocked".into()))
                .child(div().mt(px(6.)).child(said("Change nothing.".into(), theme::body())));
            let apart = match &fork {
                Some(_) => "This fork has its own project file and its own approval. An approval in the project does not reach it.",
                None => {
                    "A new fork copies this project's approvals. \
                     A fork that exists already needs the rule and coop approve in its own folder."
                }
            };
            body = body
                .child(head("Forks and builds".into()))
                .child(div().mt(px(6.)).child(said(apart.into(), theme::body())))
                .child(div().mt(px(6.)).child(said(
                    "What .agent/Dockerfile installs is fetched during coop build, which this rule does not cover.".into(),
                    theme::body(),
                )));
        }
    }
    Some(
        div()
            .w(px(PANEL_WIDTH))
            .h_full()
            .flex()
            .flex_col()
            .bg(theme::rail())
            .border_l_1()
            .border_color(theme::rule())
            .occlude()
            .child(
                div()
                    .flex_none()
                    .px(px(20.))
                    .pt(px(18.))
                    .pb(px(16.))
                    .border_b_1()
                    .border_color(theme::rule())
                    .child(
                        div()
                            .flex()
                            .items_center()
                            .gap(px(8.))
                            .child(status("Blocked", theme::warning()))
                            .child(dot_sep())
                            .child(div().text_size(px(12.5)).text_color(theme::muted()).child(project.clone()))
                            .child(div().flex_1())
                            .child(
                                icon_button("close-blocked", "x", "Close blocked host")
                                    .on_click(cx.listener(|this, _, _, cx| this.close_blocked(cx))),
                            ),
                    )
                    .child(
                        div()
                            .mt(px(10.))
                            .font_family(MONO)
                            .text_size(px(17.))
                            .line_height(px(24.))
                            .font_weight(FontWeight::SEMIBOLD)
                            .text_color(theme::text())
                            .child(host),
                    ),
            )
            .child(body.scrolled(&shell.scroll("blocked-body")))
            .when(info.as_ref().is_some_and(|b| b.fix.is_some()), |d| d.child(foot)),
    )
}

/// One recorded run, read beside the page: what it reached, what was blocked, and each
/// connection in order.
pub fn record_panel(shell: &Shell, w: &World, cx: &mut Context<Shell>) -> Option<Div> {
    let (project, id) = shell.record.clone()?;
    let run = w.net.runs.iter().find(|r| r.id == id);
    let sources: Vec<usize> = w.net.sources.iter().enumerate().filter(|(_, s)| s.record == id).map(|(i, _)| i).collect();
    let loaded = !sources.is_empty() || shell.mode == Mode::Demo;
    let failed = !loaded && crate::live::record_failed(&id);
    let totals = sources.first().map(|&i| w.net.sources[i].totals).unwrap_or_default();
    let hosts: Vec<Reached> = reached(w, &Scope { project: Some(project.clone()), run: None, also: Vec::new() }, &sources)
        .into_iter()
        .filter(|r| !r.unused)
        .collect();
    // Every connection and blocked attempt of the run, read a page at a time as the list scrolls.
    let total: usize = sources.iter().map(|&i| w.net.sources[i].events).sum();
    let arrived = w.net.log.iter().filter(|e| e.record == id).count();
    let wanted = shell.rows_shown("record-body", crate::live::RECORD_PAGE, next_page(arrived, total));
    if shell.mode == Mode::Live {
        crate::live::want_record_rows(wanted);
    }
    let events: Vec<&NetEvent> = w.net.log.iter().filter(|e| e.record == id).take(wanted).collect();
    // A run can reach thousands of hosts: only the rows near the visible part are built. Each list
    // starts below a heading, and below a notice when there is one, so the guess errs early.
    const ROW: f32 = 34.;
    let scroll = shell.scroll("record-body");
    let top = (-f32::from(scroll.handle.offset().y)).max(0.);
    let view = Some(f32::from(scroll.handle.bounds().size.height)).filter(|h| *h > 0.).unwrap_or(2000.);
    let window = |at: f32, count: usize| {
        let start = (((top - at - 200.) / ROW).max(0.) as usize).min(count);
        let end = ((((top + view - at) / ROW).max(0.).ceil() as usize) + 2).clamp(start, count);
        (start, end)
    };
    let (hosts_from, hosts_to) = window(41., hosts.len());
    let (events_from, events_to) = window(82. + ROW * hosts.len() as f32, events.len());
    let gap = |rows: usize| div().flex_none().h(px(ROW * rows as f32));
    let allowed: u64 = hosts.iter().filter(|r| r.dest.verdict == Verdict::Allowed).map(|r| r.conns as u64).sum();
    let (blocked, _) = Refusals::counts(sources.iter().map(|&i| &w.net.sources[i]));
    let bytes: u64 = hosts.iter().map(|r| r.bytes).sum();
    let live = run.is_some_and(|r| r.live);
    let figure = |label: &str, value: String, color: gpui::Hsla, seed: usize| {
        let d = div()
            .flex_1()
            .min_w_0()
            .px(px(18.))
            .flex()
            .flex_col()
            .justify_center()
            .child(div().text_size(px(12.5)).font_weight(FontWeight::MEDIUM).text_color(theme::muted()).clipped(label.to_string()));
        if failed {
            d.child("—")
        } else if loaded {
            d.child(
                div()
                    .font_family(DISPLAY)
                    .font_features(theme::tnum())
                    .text_size(px(21.))
                    .line_height(px(28.))
                    .font_weight(FontWeight::SEMIBOLD)
                    .text_color(color)
                    .whitespace_nowrap()
                    .child(value),
            )
        } else {
            d.child(scramble(4, seed).text_size(px(17.)).line_height(px(28.)))
        }
    };
    let section = |title: &str, count: usize| {
        div()
            .flex_none()
            .mt(px(18.))
            .mb(px(8.))
            .flex()
            .items_center()
            .gap(px(8.))
            .text_size(px(12.))
            .font_weight(FontWeight::SEMIBOLD)
            .text_color(theme::muted())
            .child(title.to_string())
            .when(loaded, |d| d.child(num(count.to_string()).font_weight(FontWeight::MEDIUM)))
    };
    let waiting = |rows: usize, seed: usize| {
        panel().bg(theme::bg()).flex().flex_col().children((0..rows).map(move |i| {
            div()
                .h(px(34.))
                .px(px(12.))
                .flex()
                .items_center()
                .when(i > 0, |d| d.border_t_1().border_color(theme::rule()))
                .child(scramble(18 + (i * 7) % 13, seed + i).text_size(px(12.)))
        }))
    };
    let host_rows = hosts.iter().enumerate().take(hosts_to).skip(hosts_from).map(|(i, r)| {
        let blocked = r.dest.verdict == Verdict::Blocked;
        div()
            .id(("record-host", i))
            .h(px(34.))
            .px(px(12.))
            .flex()
            .items_center()
            .gap(px(10.))
            .when(i > 0, |d| d.border_t_1().border_color(theme::rule()))
            .child(div().size(px(6.)).flex_none().rounded(px(3.)).bg(if blocked { theme::danger() } else { theme::success() }))
            .child(div().flex_1().min_w_0().font_family(MONO).text_size(px(12.)).text_color(theme::text()).clipped(r.dest.host.clone()))
            .child(if blocked {
                num(format!("{}× blocked", r.conns)).text_size(px(12.)).font_weight(FontWeight::MEDIUM).text_color(theme::danger())
            } else {
                num(fmt_bytes(r.bytes as f64)).text_size(px(12.)).text_color(theme::body())
            })
    });
    let event_rows = events.iter().enumerate().take(events_to).skip(events_from).map(|(i, e)| {
        let (word, color) = match e.verdict {
            Verdict::Allowed => ("Allowed", theme::success()),
            Verdict::Blocked => ("Blocked", theme::danger()),
            Verdict::Unknown => ("Seen", theme::muted()),
        };
        div()
            .id(("record-event", i))
            .h(px(34.))
            .px(px(12.))
            .flex()
            .items_center()
            .gap(px(10.))
            .when(i > 0, |d| d.border_t_1().border_color(theme::rule()))
            .child(num(clock(e.at)).w(px(58.)).flex_none().text_size(px(12.)).text_color(theme::muted()))
            .child(div().w(px(52.)).flex_none().text_size(px(12.)).font_weight(FontWeight::SEMIBOLD).text_color(color).child(word))
            .child(div().flex_1().min_w_0().font_family(MONO).text_size(px(12.)).text_color(theme::text()).clipped(e.host.clone()))
            .when_some(e.bytes, |d, b| d.child(num(fmt_bytes(b as f64)).text_size(px(12.)).text_color(theme::body())))
    });
    let head = div()
        .h(px(72.))
        .flex_none()
        .px(px(20.))
        .flex()
        .items_center()
        .gap(px(12.))
        .child(div().size(px(36.)).flex_none().flex().items_center().justify_center().rounded(px(9.)).bg(theme::white(0.06)).child(icon(
            "network",
            18.,
            theme::text(),
        )))
        .child(
            div()
                .flex_1()
                .min_w_0()
                .flex()
                .flex_col()
                .gap(px(1.))
                .child(
                    div()
                        .flex()
                        .items_center()
                        .gap(px(8.))
                        .child(
                            div()
                                .font_family(DISPLAY)
                                .text_size(px(16.))
                                .font_weight(FontWeight::SEMIBOLD)
                                .text_color(theme::text())
                                .clipped(project.clone()),
                        )
                        .child(short_id(&id, 8).text_color(theme::muted())),
                )
                .child(
                    div()
                        .flex()
                        .items_center()
                        .gap(px(8.))
                        .text_size(px(12.5))
                        .child(status(if live { "Live" } else { "Ended" }, if live { theme::success() } else { theme::muted() }))
                        .when_some(run, |d, r| d.child(num(format!("started {}", fmt_ago(r.started))).text_color(theme::muted()))),
                ),
        )
        .child(icon_button("record-close", "x", "Close network record").on_click(cx.listener(|this, _, _, cx| this.close_record(cx))));
    Some(
        div()
            .size_full()
            .flex()
            .flex_col()
            .bg(theme::rail())
            .border_l_1()
            .border_color(theme::rule())
            .occlude()
            .child(head)
            .child(
                div().flex_none().mx(px(20.)).child(
                    panel()
                        .h(px(74.))
                        .flex()
                        .child(figure(
                            "Connections",
                            if w.demo { fmt_count(allowed) } else { totals.connections_label() },
                            theme::text(),
                            1,
                        ))
                        .child(rule_v())
                        .child(inspect(
                            ActivityLink::Record,
                            figure(
                                "Blocked",
                                recorded(blocked as u64, !sources.is_empty(), totals.incomplete),
                                if blocked > 0 { theme::danger() } else { theme::text() },
                                2,
                            ),
                            cx,
                        ))
                        .child(rule_v())
                        .child(figure("Data", if w.demo { fmt_bytes(bytes as f64) } else { totals.bytes_label() }, theme::text(), 3)),
                ),
            )
            .child(
                div()
                    .id("record-body")
                    .flex_1()
                    .min_h_0()
                    .overflow_y_scroll()
                    .px(px(20.))
                    .pb(px(20.))
                    .when(failed, |d| d.child(empty_state("alert", "Could not read this network record", "Coop is trying again.")))
                    .when(totals.incomplete, |d| {
                        d.child(notice(Tone::Warn, "This record is not complete", "coop kept only part of this run's details. The hosts and blocked attempts it did record are listed.").mb(px(12.)))
                    })
                    .when(!failed, |d| {
                        d.child(section("Hosts", hosts.len()))
                            .child(if !loaded {
                                waiting(4, 10)
                            } else if hosts.is_empty() {
                                panel().bg(theme::bg()).child(empty_state("network", "No recorded hosts", ""))
                            } else {
                                panel()
                                    .bg(theme::bg())
                                    .flex()
                                    .flex_col()
                                    .child(gap(hosts_from))
                                    .children(host_rows)
                                    .child(gap(hosts.len() - hosts_to))
                            })
                            .child(section("Connections", total.max(events.len())))
                            .child(if !loaded {
                                waiting(6, 30)
                            } else if events.is_empty() {
                                panel().bg(theme::bg()).child(empty_state("network", "No connections recorded", ""))
                            } else {
                                // The next page arrives with the world's next build.
                                let more = (shell.mode == Mode::Live && events.len() < total).then(|| {
                                    div()
                                        .h(px(ROW))
                                        .px(px(12.))
                                        .flex()
                                        .items_center()
                                        .border_t_1()
                                        .border_color(theme::rule())
                                        .text_size(px(12.))
                                        .text_color(theme::muted())
                                        .child(format!("Loading {} older connections…", fmt_count((total - events.len()) as u64)))
                                });
                                panel()
                                    .bg(theme::bg())
                                    .flex()
                                    .flex_col()
                                    .child(gap(events_from))
                                    .children(event_rows)
                                    .child(gap(events.len() - events_to))
                                    .children(more)
                            })
                    })
                    .scrolled(&shell.scroll("record-body")),
            ),
    )
}

/// The repository a git worktree belongs to, when that is listed too.
fn main_of<'a>(w: &'a World, name: &str) -> Option<&'a Project> {
    let p = w.project(name)?;
    w.projects.iter().find(|m| !p.worktree_of.is_empty() && m.path == p.worktree_of)
}

/// How many of a record's `total` rows the list may ask for when `arrived` have been read: one
/// page past them. A frame drawn before that page arrives asks for no more.
fn next_page(arrived: usize, total: usize) -> usize {
    (arrived + crate::live::RECORD_PAGE).min(total)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn reached_host(host: &str, verdict: Verdict, pending: bool) -> Reached {
        let group = if verdict == Verdict::Blocked { "Blocked" } else { "Project rules" };
        let dest = Dest { host: host.into(), port: 443, proto: "TLS".into(), verdict, group, reason: String::new() };
        Reached { dest, conns: 1, bytes: 0, rate: 0.0, seen: 0.0, from: Vec::new(), unused: pending, pending }
    }

    #[test]
    fn hosts_that_wait_or_were_blocked_are_never_cut() {
        let names = |list: Vec<&Reached>| list.into_iter().map(|r| r.dest.host.clone()).collect::<Vec<_>>();
        // Thirty hosts allowed and used, then two waiting for approval, then three blocked: the
        // page's order, which puts them last.
        let mut hosts: Vec<Reached> = (0..30).map(|i| reached_host(&format!("a{i}"), Verdict::Allowed, false)).collect();
        hosts.extend(["p0", "p1"].map(|h| reached_host(h, Verdict::Allowed, true)));
        hosts.extend(["b0", "b1", "b2"].map(|h| reached_host(h, Verdict::Blocked, false)));
        let (shown, hidden) = drawn(&hosts);
        assert_eq!((shown.len(), hidden.len()), (MAX_DESTS, hosts.len() - MAX_DESTS));
        let shown = names(shown);
        // They are drawn, and still in the page's order, after the allowed hosts that fit.
        assert_eq!(shown[MAX_DESTS - 5..], ["p0", "p1", "b0", "b1", "b2"]);
        assert_eq!(shown[..MAX_DESTS - 5], names((0..13).map(|i| &hosts[i]).collect()));
        // The menu lists every host the diagram left out.
        assert_eq!(names(hidden), names((13..30).map(|i| &hosts[i]).collect()));

        // A few hosts are all drawn, in the same order.
        let (shown, hidden) = drawn(&hosts[25..]);
        assert_eq!((names(shown), hidden.len()), (names(hosts[25..].iter().collect()), 0));
    }

    #[test]
    fn the_older_runs_row_follows_the_last_kept_run() {
        let run = |n: usize| NetRun { id: format!("r{n}"), project: "p".into(), started: std::time::SystemTime::now(), live: false };
        let by_project = [("p", 40), ("p-rollout", 7), ("q", 365)].map(|(p, n)| (p.to_string(), n)).into();
        let net = Net { runs: (0..75).map(run).collect(), runs_total: 412, runs_by_project: by_project, ..Default::default() };
        let all = Scope::default();
        // While pages of the 75 kept runs remain, the list ends on a run; then the rest are counted.
        assert_eq!(runs_older(20, 75, &net, &all), None);
        assert_eq!(runs_older(75, 75, &net, &all), Some(412 - 75));
        // A project's row counts only its own runs and its worktrees'.
        assert_eq!(runs_older(5, 5, &net, &narrowed("p", &[])), Some(35));
        assert_eq!(runs_older(5, 5, &net, &narrowed("p", &["p-rollout"])), Some(42));
        // No row under an empty list, nor once the window keeps every run.
        assert_eq!(runs_older(0, 0, &net, &narrowed("r", &[])), None);
        assert_eq!(runs_older(75, 75, &Net { runs_total: 75, ..net.clone() }, &all), None);
        assert_eq!(runs_older(40, 40, &net, &narrowed("p", &[])), None);
    }

    #[test]
    fn a_record_asks_for_one_page_past_what_arrived() {
        let page = crate::live::RECORD_PAGE;
        // Until the second page arrives, every frame asks for two pages and no more.
        assert_eq!(next_page(page, 10 * page), 2 * page);
        assert_eq!(next_page(2 * page, 10 * page), 3 * page);
        assert_eq!(next_page(9 * page + 5, 10 * page), 10 * page);
        assert_eq!(next_page(0, 30), 30);
    }

    #[test]
    fn rules_from_many_projects_are_listed_once() {
        let rule = |i: usize| Rule { host: format!("host{i}.example"), port: 443, proto: "TLS".into(), ..Default::default() };
        // Ten projects that each approved the same 200 hosts, one of them a provider's too.
        let projects = (0..10)
            .map(|p| Project {
                name: format!("p{p}"),
                policy: Some(Policy { rules: (0..200).map(rule).collect(), ..Default::default() }),
                ..Default::default()
            })
            .collect();
        let sources = (0..10).map(|p| NetSource { project: format!("p{p}"), ..Default::default() }).collect();
        let provider = Rule { agent: "claude".into(), ..rule(7) };
        let w = World { projects, provider_rules: vec![provider], net: Net { sources, ..Default::default() }, ..Default::default() };
        let all: Vec<usize> = (0..10).collect();
        let rules = allowed(&w, &Scope::default(), &all);
        assert_eq!(rules.len(), 200);
        assert_eq!(rules.iter().filter(|(_, group)| *group == "Model provider").count(), 1);
        // Each host is one row on the map.
        assert_eq!(reached(&w, &Scope::default(), &all).len(), 200);
    }

    fn rule(host: &str, pending: bool) -> Rule {
        Rule { host: host.into(), port: 443, proto: "TLS".into(), agent: String::new(), pending }
    }

    /// A project whose approved rules are `approved` and whose waiting request adds `asks`.
    fn project(name: &str, worktree_of: &str, approved: &[&str], asks: &[&str]) -> Project {
        let add: Vec<Rule> = asks.iter().map(|h| rule(h, true)).collect();
        let mut rules: Vec<Rule> = approved.iter().map(|h| rule(h, false)).collect();
        rules.extend(add.clone());
        let pending = (!add.is_empty()).then(|| Pending { headline: "New runs need your approval".into(), add, ..Default::default() });
        Project {
            name: name.into(),
            path: format!("/src/{name}"),
            worktree_of: if worktree_of.is_empty() { String::new() } else { format!("/src/{worktree_of}") },
            policy: Some(Policy { rules, pending, ..Default::default() }),
            ..Default::default()
        }
    }

    /// The hosts `allowed` lists as waiting for approval.
    fn waiting(w: &World, scope: &Scope) -> Vec<String> {
        allowed(w, scope, &[]).iter().filter(|(r, _)| r.pending).map(|(r, _)| r.host.clone()).collect()
    }

    fn narrowed(project: &str, also: &[&str]) -> Scope {
        Scope { project: Some(project.into()), run: None, also: also.iter().map(|a| a.to_string()).collect() }
    }

    // Seen on 2026-12-14: a worktree listed before its repository asked for the rules the
    // repository had approved, and the page drew the repository's rules as waiting.
    #[test]
    fn a_worktrees_waiting_request_does_not_mark_the_projects_approved_rules() {
        let hosts = ["github.com", "registry.terraform.io"];
        // The worktree also asks for a host the repository never had: that is not a row either.
        let asks = ["github.com", "registry.terraform.io", "releases.hashicorp.com"];
        let w = World {
            projects: vec![project("blitz-infra-rollout", "blitz-infra", &[], &asks), project("blitz-infra", "", &hosts, &[])],
            ..Default::default()
        };
        let scope = narrowed("blitz-infra", &["blitz-infra-rollout"]);
        assert_eq!(allowed(&w, &scope, &[]).len(), 2);
        assert!(waiting(&w, &scope).is_empty(), "the project's approved rules stay approved");
        assert_eq!(main_of(&w, "blitz-infra-rollout").map(|m| m.name.as_str()), Some("blitz-infra"));
        assert!(main_of(&w, "blitz-infra").is_none());
    }

    #[test]
    fn the_selected_projects_own_request_wins_over_a_worktrees_approval() {
        let w = World {
            projects: vec![project("atlas-hotfix", "atlas", &["github.com"], &[]), project("atlas", "", &[], &["github.com"])],
            ..Default::default()
        };
        assert_eq!(waiting(&w, &narrowed("atlas", &["atlas-hotfix"])), ["github.com"]);
    }

    #[test]
    fn the_selected_projects_own_request_still_marks_its_rules() {
        let w = World {
            projects: vec![project("ledger", "", &["github.com"], &["api.stripe.com"]), project("atlas", "", &["github.com"], &[])],
            ..Default::default()
        };
        assert_eq!(waiting(&w, &narrowed("ledger", &[])), ["api.stripe.com"]);
    }
}
