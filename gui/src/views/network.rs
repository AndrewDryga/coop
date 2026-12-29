use std::collections::{HashSet, VecDeque};
use std::hash::{DefaultHasher, Hash, Hasher};
use std::sync::{Arc, Weak};

use gpui::{Context, Div, FontWeight, IntoElement, SharedString, Window, div, prelude::*, px, relative};

use crate::charts::{self, FlowGeometry, FlowLink};
use crate::model::*;
use crate::pieces::review_notice;
use crate::theme::{self, MONO, alpha};
use crate::ui::*;
use std::sync::atomic::Ordering;
use crate::{demo, live, views};

/// Destination groups in the order the diagram lists them, each with its
/// icon. A group is the reason the policy allows a host, or that it does not.
const GROUPS: [(&str, Glyph); 5] =
    [("Model provider", Glyph::Agent), ("Project rules", Glyph::Rules), ("Other", Glyph::Network), ("Not attributed", Glyph::Unattributed), ("Blocked", Glyph::Blocked)];
const MAX_DESTS: usize = 18;

/// The column of a status (a dot and a word such as Allowed, Blocked or Ended), so the words line up.
const STATUS_W: f32 = 72.;

/// One destination as the scope sees it: the sum of what the boxes in scope
/// did with it, or a host the policy allows that nothing has used yet.
struct Reached {
    dest: Dest,
    conns: u32,
    bytes: u64,
    rate: f32,
    seen: f64,
    /// Position of the session in the diagram and index of its link to this host.
    from: Vec<(usize, usize)>,
    /// Allowed by the policy and not used by any box in scope.
    unused: bool,
    /// A rule of a waiting request: allowed once you approve it.
    pending: bool,
}

/// The policy's hosts for the scope: the rules of each project shown, and the
/// provider access of each agent shown. A box that names no agent lists every agent's provider
/// access; with no box at all only the project's own rules are listed, not providers for agents
/// the person may never run.
fn allowed<'a>(w: &'a World, scope: &Scope, sources: &[usize]) -> Vec<(&'a Rule, u16, &'static str)> {
    let shown: Vec<&NetSource> = sources.iter().filter_map(|i| w.net.sources.get(*i)).collect();
    let mut rules = Vec::new();
    // Drawn at every frame, with hundreds of rules across the projects of the whole Mac.
    let mut listed: HashSet<(&str, u16)> = HashSet::new();
    let agents: Vec<&str> = shown.iter().map(|s| s.agent.as_str()).filter(|a| !a.is_empty()).collect();
    let mut add = |r: &'a Rule, group| {
        for &port in r.endpoint_ports() {
            if listed.insert((r.host.as_str(), port)) {
                rules.push((r, port, group));
            }
        }
    };
    for r in &w.provider_rules {
        if !shown.is_empty() && (agents.is_empty() || agents.contains(&r.agent.as_str())) {
            add(r, "Model provider");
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
                add(r, "Project rules");
            }
        }
    }
    rules
}

// A quiet watch stops emitting. Age out its last rate along with the
// moving dots instead of advertising the last burst indefinitely.
fn recent_rate(link: &Link, live: bool, at: f64) -> f32 {
    link.hist.pts.back().filter(|(t, _)| live && at - t < 5.).map_or(0., |&(_, rate)| rate)
}

fn source_rates(w: &World, at: f64) -> Vec<f32> {
    let mut rates = vec![0.0; w.net.sources.len()];
    for link in &w.net.links {
        if let Some(source) = w.net.sources.get(link.src) {
            rates[link.src] += recent_rate(link, source.live, at);
        }
    }
    rates
}

fn reached(w: &World, scope: &Scope, sources: &[usize]) -> Vec<Reached> {
    let mut out: Vec<Reached> = Vec::new();
    let at = now();
    let positions = w.source_positions(sources);
    let mut slot: Vec<Option<usize>> = vec![None; w.net.dests.len()];
    for (link, l) in w.net.links.iter().enumerate() {
        let (Some(pos), Some(dest)) = (positions.get(l.src).copied().flatten(), w.net.dests.get(l.dst)) else { continue };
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
        r.rate += recent_rate(l, w.net.sources[l.src].live, at);
        r.seen = r.seen.max(l.seen);
        r.from.push((pos, link));
    }
    // What the policy allows and nothing here has used yet.
    let used: HashSet<_> = w
        .net
        .dests
        .iter()
        .zip(slot)
        .filter_map(|(d, shown)| (shown.is_some() && d.verdict != Verdict::Blocked).then_some((d.host.as_str(), d.port)))
        .collect();
    for (rule, port, group) in allowed(w, scope, sources) {
        if used.contains(&(rule.host.as_str(), port)) {
            continue;
        }
        out.push(Reached {
            dest: Dest {
                host: rule.host.clone(),
                port,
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
    // The map counts blocked connections. A request refused after reaching a
    // server belongs in By site, without a second map row for that server.
    if out.iter().any(|r| r.dest.verdict == Verdict::Blocked) {
        // The same last 24 hours as the Blocked attempts figure and the page it opens.
        let since = std::time::SystemTime::now() - crate::model::NETWORK_WINDOW;
        let per_host = Refusals::by_host(
            Refusals::agent_attempts(sources.iter().filter_map(|&i| w.net.sources.get(i))).filter(|e| e.at.is_none_or(|at| at >= since)),
        );
        out.retain_mut(|r| {
            if r.dest.verdict != Verdict::Blocked {
                return true;
            }
            r.conns = per_host.get(r.dest.host.as_str()).copied().unwrap_or_default();
            r.conns > 0
        });
    }
    // Grouped, used hosts before unused ones, and otherwise in the order they
    // were first seen, so a row never moves while you read it.
    out.sort_by_key(|r| (GROUPS.iter().position(|g| g.0 == r.dest.group).unwrap_or(2), r.unused));
    out
}

/// Every recorded try of one project, its forks included, to reach `host`, newest first, with the
/// run each belongs to. The kept record of a run (`kept`, from Blocked activity's history) holds
/// all of its tries, so it stands for the page's own copy of that run, which can be cut short.
/// coop's own network checks are left out. The list does not depend on what the page is showing.
pub(crate) fn blocked_tries<'a>(w: &'a World, kept: &'a [NetSource], project: &str, host: &str) -> Vec<(std::time::SystemTime, &'a NetSource, &'a Refused)> {
    let folders: Vec<&str> = w
        .project(project)
        .map(|p| std::iter::once(p.path.as_str()).chain(p.forks.iter().map(|f| f.path.as_str())).filter(|path| !path.is_empty()).collect())
        .unwrap_or_default();
    let ours = |s: &NetSource| if s.detail.starts_with('/') { folders.contains(&s.detail.as_str()) } else { s.project == project };
    let setup: HashSet<_> = kept.iter().filter(|s| s.refusals.setup).map(|s| &s.record).collect();
    let checks = |s: &NetSource| s.refusals.setup || setup.contains(&s.record);
    let mut runs: Vec<&NetSource> = kept.iter().filter(|s| ours(s) && !checks(s)).collect();
    let mut seen: HashSet<_> = runs.iter().map(|s| &s.record).collect();
    for s in w.net.sources.iter().filter(|s| !s.aside && ours(s) && !checks(s)) {
        if seen.insert(&s.record) {
            runs.push(s);
        }
    }
    let mut tries: Vec<_> = runs.into_iter().flat_map(|s| s.refusals.events.iter().filter(|e| e.host == host).filter_map(move |e| Some((e.at?, s, e)))).collect();
    tries.sort_by(|a, b| b.0.cmp(&a.0));
    tries
}

/// The map's Blocked group: each host and the attempts its row shows.
#[cfg(test)]
pub(crate) fn blocked_rows(w: &World, scope: &Scope) -> Vec<(String, u32)> {
    let rows = reached(w, scope, &w.sources_in(scope));
    rows.into_iter().filter(|r| r.dest.verdict == Verdict::Blocked).map(|r| (r.dest.host, r.conns)).collect()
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

/// What pressing a host's row on the map opens.
enum HostOpens {
    /// The blocked panel, for the project and fork whose box was refused.
    Blocked(String, Option<String>),
    /// The approval of the selected project's waiting request.
    Approval(String),
}

/// The project and fork of the box a run belongs to: a fork's box asks from the fork's checkout.
fn checkout_of_run(w: &World, run: &str) -> Option<(String, Option<String>)> {
    let source = w.net.sources.iter().find(|s| s.run == run)?;
    let fork = w
        .runs
        .iter()
        .find(|r| r.id == run && r.kind == RunKind::Fork)
        .map(|r| r.name.strip_prefix("fork ").unwrap_or(&r.name).to_string())
        .filter(|name| w.project(&source.project).is_some_and(|p| p.forks.iter().any(|f| f.name == *name)));
    Some((source.project.clone(), fork))
}

fn host_opens(shell: &Shell, w: &World, r: &Reached) -> Option<HostOpens> {
    if r.pending {
        return shell.scope.project.clone().map(HostOpens::Approval);
    }
    if r.dest.verdict != Verdict::Blocked {
        return None;
    }
    let &(_, link) = r.from.first()?;
    let run = &w.net.sources.get(w.net.links.get(link)?.src)?.run;
    checkout_of_run(w, run).map(|(project, fork)| HostOpens::Blocked(project, fork))
}

/// An allowed host's tooltip: the rule that lets boxes reach it.
fn allowed_by(w: &World, d: &Dest) -> String {
    let line = crate::approve::destination_line(&d.host, &[d.port], &d.proto);
    match w.provider_rules.iter().find(|p| p.matches(&d.host, d.port)) {
        Some(_) => format!("Allowed for the agent’s model provider: {line}"),
        None if d.group == "Project rules" => format!("Allowed by a project rule: {line}"),
        None => format!("Allowed: {line}"),
    }
}

/// Rows that stand in for a list while it is read: the page's one loading look.
fn scramble_rows(rows: usize, seed: usize, height: f32) -> Div {
    div().flex().flex_col().children((0..rows).map(move |i| {
        div()
            .h(px(height))
            .px(px(theme::SPACE_12))
            .flex()
            .items_center()
            .when(i > 0, |d| d.border_t_1().border_color(theme::rule()))
            .child(scramble(18 + (i * 7) % 13, seed + i).type_sm())
    }))
}

/// A figure with its chart in a fixed slot to its left, so the line never crosses the digits and
/// the figures' right edges form one column.
fn figure(chart: Option<Div>, value: Div) -> Div {
    div()
        .flex_none()
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        .children(chart.map(|c| c.w(px(44.)).h(px(16.)).flex_none()))
        .child(value.flex().justify_end())
}

fn endpoint(host: &str, port: u16) -> String {
    match port {
        443 | 0 => host.to_string(),
        _ if host.contains(':') && !host.starts_with('[') => format!("[{host}]:{port}"),
        _ => format!("{host}:{port}"),
    }
}

/// A destination in a list, as one address: tls://example.com:443. The map's own cards keep
/// `endpoint`, where a card is as wide as a short host name and the address is its hover.
fn address(host: &str, port: u16, proto: &str) -> String {
    // A label in place of a name coop could not read ("Unknown site") has spaces and is no address.
    if host.contains(' ') {
        return host.to_string();
    }
    let host = if host.contains(':') && !host.starts_with('[') { format!("[{host}]") } else { host.to_string() };
    let ports: &[u16] = if port == 0 { &[] } else { &[port] };
    // Only a transport is a scheme. A refused lookup or request ("DNS", "Admission") names none.
    let scheme = if matches!(proto.to_uppercase().as_str(), "TLS" | "TCP" | "UDP" | "SSH") { proto } else { "" };
    crate::approve::destination_line(&host, ports, scheme)
}

/// `name` (a host from `endpoint`) in at most `room` characters. A name that must be cut keeps its
/// first label and its registered domain and loses the labels between, so two regional mirrors
/// still read apart; with no room for that it keeps the domain whole after as much of its start as
/// fits. The registered domain is the last two labels, or the last three under a two-letter
/// country label after a label of two or three letters (`evil.co.uk`), so the owner always shows.
/// An address, or a name with no such parts, loses its middle characters. Counts characters, so
/// any text from a record is safe to pass.
fn cut_host(name: &str, room: usize) -> String {
    let middle = |s: &str| -> String {
        let n = s.chars().count();
        if n <= room {
            return s.to_string();
        }
        if room == 0 {
            return String::new();
        }
        let head = room / 2;
        let tail = room - 1 - head;
        s.chars().take(head).chain(std::iter::once('…')).chain(s.chars().skip(n - tail)).collect()
    };
    if name.chars().count() <= room {
        return name.to_string();
    }
    // A port stays with the name; an IPv6 address in brackets is an address.
    let (host, port) = match name.rsplit_once(':') {
        Some((host, port)) if !host.contains(':') && !port.is_empty() && port.bytes().all(|b| b.is_ascii_digit()) => (host, &name[host.len()..]),
        _ => (name, ""),
    };
    let labels: Vec<&str> = host.split('.').collect();
    if host.contains(':') || host.parse::<std::net::Ipv4Addr>().is_ok() || labels.iter().any(|l| l.is_empty()) {
        return middle(name);
    }
    let letters = |l: &str, sizes: std::ops::RangeInclusive<usize>| sizes.contains(&l.len()) && l.bytes().all(|b| b.is_ascii_alphabetic());
    let owner = match labels.as_slice() {
        [.., second, last] if letters(last, 2..=2) && letters(second, 2..=3) => 3,
        _ => 2,
    };
    if labels.len() <= owner {
        return middle(name);
    }
    let len = |s: &str| s.chars().count();
    let fits = |kept: usize| len(labels[0]) + len(".…") + labels[kept..].iter().map(|l| len(l) + 1).sum::<usize>() - 1 + len(port) <= room;
    let mut kept = labels.len() - owner;
    if kept >= 2 && fits(kept) {
        // Labels next to the domain go back in while they fit.
        while kept > 2 && fits(kept - 1) {
            kept -= 1;
        }
        return format!("{}.…{}{port}", labels[0], labels[kept..].join("."));
    }
    let domain = format!("{}{port}", labels[labels.len() - owner..].join("."));
    match room.checked_sub(len(&domain) + 1) {
        Some(head) => name.chars().take(head).chain(std::iter::once('…')).chain(domain.chars()).collect(),
        None => middle(name),
    }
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
    let opens = "Opens the blocked activity";
    crate::controls::probe(linked_tile(id, tile, opens), || id).on_click(cx.listener(move |this, _, _, cx| {
        this.open_activity(matches!(link, ActivityLink::Hosts), matches!(link, ActivityLink::Record), cx)
    }))
}

// Watches emit independently and only on changes. Align each session's
// samples by second before adding them, leaving quiet seconds empty.
fn host_activity<'a>(series: impl Iterator<Item = &'a Series>, at: f64) -> Vec<f32> {
    const SECONDS: usize = 30;
    let mut activity = vec![0.; SECONDS];
    for series in series {
        let mut peak = [0.0f32; SECONDS];
        for &(t, value) in series.pts.iter().rev() {
            let age = (at.floor() - t.floor()) as usize;
            if age >= SECONDS {
                break;
            }
            let slot = &mut peak[SECONDS - 1 - age];
            *slot = slot.max(value);
        }
        for (sum, rate) in activity.iter_mut().zip(peak) {
            *sum += rate;
        }
    }
    activity
}

/// The boundary diagram: the boxes in scope inside the cyan frame, the hosts
/// they reach on the right, and the filter between them. Returns its height.
fn diagram(shell: &Shell, w: &World, sources: &[usize], hosts: &[Reached], cx: &mut Context<Shell>) -> (Div, f32) {
    const FRAME_X: f32 = 16.0;
    const FRAME_W: f32 = 232.0;
    const CARD_W: f32 = 208.0;
    const SRC_H: f32 = 46.0;
    const SRC_PITCH: f32 = 54.0;
    const DEST_W: f32 = 316.0;
    const DEST_H: f32 = 30.0;
    const DEST_PITCH: f32 = 36.0;
    const TOP: f32 = 16.0;

    let src_y = |i: usize| TOP + 30.0 + i as f32 * SRC_PITCH + SRC_H / 2.0;
    let frame_h = if sources.is_empty() { 144.0 } else { 30.0 + sources.len() as f32 * SRC_PITCH + 6.0 };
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
            let glyph = GROUPS.iter().find(|g| g.0 == group).map(|g| g.1).unwrap_or(Glyph::Network);
            dest_nodes.push(
                div()
                    .absolute()
                    .right(px(FRAME_X))
                    .top(px(y))
                    .w(px(DEST_W))
                    .h(px(theme::HEIGHT_INLINE))
                    .flex()
                    .items_center()
                    .gap(px(theme::SPACE_6))
                    .type_sm()
                    .font_weight(FontWeight::SEMIBOLD)
                    .text_color(theme::muted())
                    .child(icon(glyph, theme::ICON_SM, theme::muted()))
                    .child(group),
            );
            y += 24.0;
        }
        let center = y + DEST_H / 2.0;
        let blocked = d.verdict == Verdict::Blocked;
        let hot = if blocked { hot((now_t - r.seen) as f32, charts::still()) } else { 0.0 };
        let color = match d.verdict {
            Verdict::Allowed => theme::success(),
            Verdict::Blocked => theme::danger(),
            Verdict::Unknown => theme::muted(),
        };
        let said = match d.verdict {
            _ if r.pending => "Needs approval".to_string(),
            _ if r.unused => String::new(),
            Verdict::Blocked => format!("{}×", r.conns),
            _ if r.rate > 50.0 => fmt_rate(r.rate as f64),
            _ if r.bytes > 0 => fmt_bytes(r.bytes as f64),
            Verdict::Unknown => "Not attributed".to_string(),
            _ => format!("{} {}", r.conns, if r.conns == 1 { "connection" } else { "connections" }),
        };
        let said_color = match d.verdict {
            _ if r.pending => theme::attention(),
            Verdict::Blocked => theme::danger(),
            _ if r.rate > 50.0 => theme::body(),
            _ => theme::muted(),
        };
        // The color carries the state; the weight stays the line's.
        let right = num(said.clone()).type_sm().text_color(said_color);
        // The traffic of the last 30 seconds, in its own slot beside the figure. A host with none
        // has no chart, and its name takes the slot.
        let activity = (!blocked && !r.unused).then(|| {
            let samples: Vec<&Series> =
                r.from.iter().map(|&(_, i)| &w.net.links[i]).filter(|link| w.net.sources[link.src].live).map(|link| &link.hist).collect();
            // Held still, the seconds move with the samples, not with the clock.
            let newest = samples.iter().filter_map(|s| s.pts.back()).map(|p| p.0).reduce(f64::max);
            host_activity(samples.into_iter(), charts::time_edge(newest, 0.0))
        });
        let chart = activity.filter(|a| a.iter().any(|&v| v > 0.)).map(|a| div().child(charts::backdrop(a, theme::cyan()).size_full()));
        let chart_shown = chart.is_some();
        let provider = w.provider_rules.iter().find(|p| p.matches(&d.host, d.port)).filter(|_| d.verdict == Verdict::Allowed);
        // What is left for the name: the card less its padding, border, dot, icon, chart and figure.
        let text = cx.text_system();
        let width = |family: &'static str, words: &str| -> f32 {
            let font = text.resolve_font(&gpui::Font { features: theme::features_ui(), ..gpui::font(family) });
            words.chars().filter_map(|c| text.advance(font, px(theme::TEXT_SM), c).ok()).map(|a| f32::from(a.width)).sum()
        };
        // Figures beside a chart share a 64-point column; with no chart the figure takes only its width.
        let figure_w = width(theme::SANS, &said);
        let figure_w = if chart_shown { figure_w.max(64.) } else { figure_w };
        let room = DEST_W - 2. * 10. - 2. - 6. - theme::SPACE_8 * 2.
            - if provider.is_some() { 12. + theme::SPACE_8 } else { 0. }
            - if chart.is_some() { 44. + theme::SPACE_8 } else { 0. }
            - figure_w;
        // One character to spare: the estimate must never leave GPUI to cut the domain off the end.
        let chars = (room / width(MONO, "0").max(1.)).floor() as usize;
        let full = endpoint(&d.host, d.port);
        let shown = cut_host(&full, chars.saturating_sub(1));
        let card = div()
                .id(("net-dest", i))
                .size_full()
                .px(px(theme::SPACE_12))
                .flex()
                .items_center()
                .gap(px(theme::SPACE_8))
                .rounded(px(theme::RADIUS_8))
                .border_1()
                // A host nothing has used is outlined, not filled: it is part
                // of the policy, not of the traffic.
                .when(r.unused, |n| n.border_dashed().border_color(theme::border_outline()))
                .when(!r.unused, |n| {
                    n.bg(theme::raised()).border_color(if blocked { alpha(theme::danger(), 0.18 + 0.6 * hot) } else { theme::ring() })
                })
                .child(if r.unused {
                    div().size(px(6.)).flex_none().rounded_full().border_1().border_color(if r.pending {
                        theme::warning()
                    } else {
                        alpha(theme::success(), 0.7)
                    })
                } else {
                    div().size(px(6.)).flex_none().rounded_full().bg(color)
                })
                .when_some(provider, |n, rule| n.child(agent_icon(&rule.agent, RunKind::Run, theme::ICON_SM, theme::muted())))
                .child(
                    div()
                        .flex_1()
                        .min_w_0()
                        .font_family(MONO)
                        .type_sm()
                        .text_color(if r.unused { theme::body() } else { theme::text() })
                        .id(("network-host", i))
                        // A long name loses its middle: its first label and its domain stay.
                        .clipped_as(shown, full),
                )
                .child(figure(chart, right.when(chart_shown, |d| d.min_w(px(64.)))));
        // A blocked host opens why it was blocked and its rule; a waiting one, its approval; an
        // allowed one says which rule allows it.
        let card = match host_opens(shell, w, r) {
            Some(HostOpens::Blocked(project, fork)) => {
                let host = d.host.clone();
                interactive(card)
                    .hover(|st| st.bg(theme::wash_control_hover()))
                    .tipped("Shows why it was blocked and how to allow it")
                    .on_click(cx.listener(move |this, _, _, cx| this.open_blocked(&project, &host, fork.as_deref(), cx)))
            }
            Some(HostOpens::Approval(project)) => interactive(card)
                .hover(|st| st.bg(theme::wash_control_hover()))
                .tipped("Opens the request that adds this rule")
                .on_click(cx.listener(move |this, _, _, cx| this.open_approval(&project, cx))),
            None if d.verdict == Verdict::Allowed => card.tipped(allowed_by(w, d)),
            None => card,
        };
        dest_nodes.push(div().absolute().right(px(FRAME_X)).top(px(y)).w(px(DEST_W)).h(px(DEST_H)).child(card));
        for &(pos, index) in &r.from {
            let link = &w.net.links[index];
            let source = &w.net.sources[link.src];
            // Only the animation has a minimum speed between samples.
            let rate = recent_rate(link, source.live, now_t);
            let rate = if source.live && now_t - link.seen < 5. { rate.max(900.) } else { rate };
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
                _ if r.pending => theme::attention(),
                Verdict::Allowed => theme::success(),
                Verdict::Blocked => theme::danger(),
                Verdict::Unknown => theme::muted(),
            };
            let dot = div().size(px(6.)).flex_none().rounded_full();
            let name = div().flex_1().min_w_0().font_family(MONO).type_sm().text_color(theme::text());
            let said = div().flex_none().type_sm().text_color(if r.pending { theme::attention() } else { theme::muted() });
            div()
                .id(("hidden-host", i))
                .h(px(theme::HEIGHT_REGULAR))
                .px(px(theme::SPACE_8))
                .flex()
                .flex_none()
                .items_center()
                .gap(px(theme::SPACE_8))
                .child(if r.unused { dot.border_1().border_color(color) } else { dot.bg(color) })
                .child(name.clipped(address(&r.dest.host, r.dest.port, &r.dest.proto)))
                .child(said.child(note(r)))
        });
        dest_nodes.push(
            div().absolute().right(px(FRAME_X)).top(px(y)).w(px(DEST_W)).child(
                action("net-hosts-more")
                    .h(px(22.))
                    .flex()
                    .items_center()
                    .gap(px(theme::SPACE_6))
                    .type_sm()
                    .text_color(theme::body())
                    .hover(|s| s.text_color(theme::text()))
                    .font_features(theme::tnum())
                    .child(format!("and {} more", hidden.len()))
                    .child(icon(Glyph::OpensBelow, theme::ICON_SM, theme::muted()))
                    .on_click(cx.listener(|this, _, _, cx| this.toggle_run_menu("net-hosts", "", cx)))
                    .when(open, |d| {
                        d.child(gpui::deferred(
                            crate::pieces::menu_card("menu-net-hosts", DEST_W, cx).top(relative(1.)).left_0().below_gap(4.).children(rows),
                        ))
                    }),
            ),
        );
        y += 22.0;
    }
    let height = (TOP + frame_h + 16.0).max(y + 10.0).max(260.0);

    let rates = source_rates(w, now_t);
    let source_nodes = sources.iter().enumerate().filter_map(|(pos, &si)| {
        let s = w.net.sources.get(si)?;
        let rate = rates[si];
        let on = shell.scope.run.as_deref() == Some(s.run.as_str());
        let (project, run) = (s.project.clone(), s.run.clone());
        Some(
            action(SharedString::from(format!("box-{}", s.record)))
                .absolute()
                .left(px(FRAME_X + (FRAME_W - CARD_W) / 2.0))
                .top(px(src_y(pos) - SRC_H / 2.0))
                .w(px(CARD_W))
                .h(px(SRC_H))
                .px(px(theme::SPACE_12))
                .flex()
                .items_center()
                .gap(px(theme::SPACE_8))
                .rounded(px(theme::RADIUS_8))
                .map(|d| selected_row(d, on))
                .when(!on, |d| d.bg(theme::raised()).border_color(theme::ring()))
                .hover(|st| st.bg(theme::wash_control_hover()))
                // A click narrows every page to this one box.
                .on_click(cx.listener(move |this, _, _, cx| this.set_scope(Some(project.clone()), Some(run.clone()), cx)))
                .child(agent_icon(&s.agent, RunKind::Run, theme::ICON_MD, theme::text()))
                .child(
                    div()
                        .flex_1()
                        .min_w_0()
                        .flex()
                        .flex_col()
                        .child(div().type_md().line_height(px(theme::LINE_SM)).font_weight(FontWeight::MEDIUM).text_color(theme::text()).clipped(s.name.clone())) // tighter: name and detail stack in one row of fixed height
                        .child(div().type_sm().line_height(px(theme::LINE_XS)).text_color(theme::muted()).clipped(s.detail.clone())), // tighter: under the name, in one row of fixed height
                )
                .when(rate > 50.0, |d| d.child(num(fmt_rate(rate as f64)).flex_none().type_sm().text_color(theme::body()))),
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
                .rounded(px(theme::RADIUS_12))
                .border_1()
                .border_color(alpha(theme::cyan(), 0.75)),
        )
        .child(
            div()
                .absolute()
                .left(px(FRAME_X + 14.))
                .top(px(TOP - 10.))
                .h(px(theme::HEIGHT_INLINE))
                .px(px(theme::SPACE_6))
                .flex()
                .items_center()
                .bg(theme::surface())
                .type_sm()
                .font_weight(FontWeight::MEDIUM)
                .text_color(theme::cyan())
                .child(if sources.len() == 1 { "Agent" } else { "Agents" }),
        )
        .children(source_nodes)
        .children(dest_nodes)
        .when(sources.is_empty(), |d| {
            let status = div().flex().items_center().gap(px(theme::SPACE_6)).text_color(theme::body()).font_weight(FontWeight::MEDIUM);
            let status = match w.unread_in(&shell.scope) {
                Some(r) if r.failed => status.child(icon(Glyph::Warning, theme::ICON_SM, theme::warning())).child("Details unavailable"),
                // Two cards where the sessions will be, while their details are read.
                Some(_) => {
                    return d.children((0..2).map(|i| {
                        div()
                            .absolute()
                            .left(px(FRAME_X + (FRAME_W - CARD_W) / 2.0))
                            .top(px(src_y(i) - SRC_H / 2.0))
                            .w(px(CARD_W))
                            .h(px(SRC_H))
                            .px(px(theme::SPACE_12))
                            .flex()
                            .flex_col()
                            .justify_center()
                            .gap(px(theme::SPACE_2))
                            .rounded(px(theme::RADIUS_8))
                            .bg(theme::raised())
                            .border_1()
                            .border_color(theme::ring())
                            .child(scramble(9, 90 + i).type_base())
                            .child(scramble(6, 95 + i).type_sm())
                    }));
                }
                None => {
                    return d.child(
                        div()
                            .absolute()
                            .left(px(FRAME_X))
                            .top(px(TOP))
                            .w(px(FRAME_W))
                            .h(px(frame_h))
                            .flex()
                            .items_center()
                            .child(empty_state(Glyph::Network, "No agent is running", "").py(px(theme::SPACE_16))),
                    );
                }
            };
            d.child(status.absolute().left(px(FRAME_X)).top(px(TOP + 34.)).w(px(FRAME_W)).px(px(theme::SPACE_16)))
        });
    (map, height)
}

// Both lists page their existing scroll area. Keep a partial bottom row in
// the count and snap the final step to the actual bottom, even on resize.
struct PageRange {
    start: usize,
    end: usize,
    newer: f32,
    older: f32,
    top: f32,
    limit: f32,
}

impl PageRange {
    fn new(total: usize, row: f32, height: f32, top: f32) -> Self {
        let limit = (total as f32 * row - height).max(0.);
        let top = top.clamp(0., limit);
        let step = (height / row).floor().max(1.) * row;
        Self {
            start: (top / row).floor() as usize,
            end: (((top + height) / row).ceil() as usize).min(total),
            newer: (((top / step).ceil() - 1.) * step).max(0.),
            older: (((top / step).floor() + 1.) * step).min(limit),
            top,
            limit,
        }
    }

    fn controls(&self, scroll: &Scroll, total: usize, runs: bool, cx: &mut Context<Shell>) -> Div {
        let count = if self.limit > 0. {
            format!("{}–{} of {}", fmt_count((self.start + 1) as u64), fmt_count(self.end as u64), fmt_count(total as u64))
        } else {
            fmt_count(total as u64)
        };
        let arrow = |id, glyph, label, target: f32, enabled, why: &'static str| {
            IconSize::SMALL.button_if(id, glyph, label, enabled, why).when(enabled, |b| {
                let handle = scroll.handle.clone();
                b.on_click(cx.listener(move |_, _, _, cx| {
                    handle.set_offset(gpui::point(px(0.), px(-target)));
                    cx.notify();
                }))
            })
        };
        let (back, forward, newer, older, newest, oldest) = if runs {
            ("newer-runs", "older-runs", "Newer runs", "Older runs", "Already showing the newest runs", "Already showing the oldest runs")
        } else {
            (
                "newer-connections",
                "older-connections",
                "Newer connections",
                "Older connections",
                "Already showing the newest connections",
                "Already showing the oldest connections",
            )
        };
        div().flex().items_center().gap(px(theme::SPACE_4)).when(total > 0, |d| d.child(num(count).type_sm().text_color(theme::muted()))).when(
            self.limit > 0.,
            |d| {
                d.child(arrow(back, Glyph::Left, newer, self.newer, self.top > 0., newest)).child(arrow(
                    forward,
                    Glyph::Right,
                    older,
                    self.older,
                    self.top < self.limit,
                    oldest,
                ))
            },
        )
    }
}

pub struct SelectedConnection {
    pub event: NetEvent,
    pub count: usize,
    pub review: bool,
}

fn rule_target(w: &World, event: &NetEvent) -> Option<super::activity::RuleTarget> {
    if event.verdict != Verdict::Blocked || event.unnamed || event.proto == "Admission" {
        return None;
    }
    let path = w.net.runs.find(&event.record).map(|r| &r.path)
        .or_else(|| w.net.past.iter().find(|s| s.record == event.record).map(|s| &s.detail))?;
    let (project, fork) = super::activity::checkout_at(w, path, &event.project)?;
    Some(super::activity::RuleTarget { project, fork, path: path.clone(), record: event.record.clone(), port: event.port })
}

fn connection_row(row: gpui::Stateful<Div>, w: &World, event: &NetEvent, count: usize, bytes: Option<u64>, cx: &mut Context<Shell>) -> gpui::Stateful<Div> {
    let target = rule_target(w, event);
    let mut event = event.clone();
    event.bytes = bytes;
    interactive(row)
        .hover(|s| s.bg(theme::wash_hover()))
        .tipped("Show connection details")
        .on_click(cx.listener(move |this, _, _, cx| this.open_connection(&event, count, target.as_ref(), cx)))
}

impl NetEvent {
    fn status(&self) -> (&'static str, gpui::Hsla) {
        match self.verdict {
            Verdict::Allowed if !self.note.is_empty() => ("Failed", theme::danger()),
            Verdict::Allowed => ("Allowed", theme::success()),
            Verdict::Blocked => ("Blocked", theme::danger()),
            Verdict::Unknown => ("Seen", theme::muted()),
        }
    }

    fn facts(&self) -> Vec<(&'static str, String)> {
        let mut rows = Vec::new();
        if self.at != std::time::UNIX_EPOCH {
            rows.push(("When", weekday_time(self.at)));
        }
        if !self.note.is_empty() {
            rows.push(("Reason", self.note.clone()));
        }
        if !self.request.is_empty() {
            let (method, target) = self.request.split_once(' ').unwrap_or((&self.request, ""));
            rows.push(("Method", method.into()));
            if !target.is_empty() {
                let (path, query) = target.split_once('?').unwrap_or((target, ""));
                rows.push(("Path", path.into()));
                if !query.is_empty() {
                    rows.push(("Query keys", query.replace('&', ", ")));
                }
            }
        } else if self.proto != "Admission" && !self.proto.is_empty() {
            rows.push(("Protocol", self.proto.to_uppercase()));
        }
        if self.port != 0 {
            rows.push(("Port", self.port.to_string()));
        }
        if let Some(bytes) = self.bytes {
            rows.push(("Bytes", fmt_count(bytes)));
        }
        rows.push(("Run", self.record.clone()));
        rows
    }
}

fn log(shell: &Shell, w: &World, height: f32, cx: &mut Context<Shell>) -> Div {
    const ROW: f32 = 50.;
    let now_t = now();
    let events = &shell.recorded_runs.connections;
    let total = events.len();
    let scroll = shell.scroll("net-log");
    let page = PageRange::new(total, ROW, height - 48., -f32::from(scroll.handle.offset().y));
    let start = page.start.saturating_sub(2);
    let end = (page.end + 2).min(total);
    let gap = |count: usize| div().flex_none().h(px(ROW * count as f32));
    // The rate between this box and this host in the half minute before the
    // connection, thinned to a few dozen points.
    let before = |e: &NetEvent| -> Vec<f32> {
        let Some(src) = w.net.sources.iter().position(|s| s.run == e.run) else { return Vec::new() };
        let Some(link) = w.net.links.iter().find(|l| {
            l.src == src && w.net.dests.get(l.dst).is_some_and(|d| d.host == e.host && d.port == e.port && d.verdict == e.verdict)
        }) else {
            return Vec::new();
        };
        let window: Vec<f32> = link.hist.pts.iter().filter(|p| p.0 > e.t - 30.0 && p.0 <= e.t + 0.5).map(|p| p.1).collect();
        let every = (window.len() / 36).max(1);
        window.iter().step_by(every).copied().collect()
    };
    let rows = (start..end).map(|i| {
        let Repeated { at, count, bytes } = events[i];
        let e = &w.net.log[at];
        let age = (now_t - e.t) as f32;
        let fresh = (1.0 - age / 1.4).clamp(0.0, 1.0);
        let (word, color) = e.status();
        connection_row(div().id(("network-event", i)), w, e, count, bytes, cx)
            .h(px(ROW))
            .flex_none()
            .px(px(theme::SPACE_16))
            .flex()
            .flex_col()
            .justify_center()
            .gap(px(theme::SPACE_2))
            .opacity((age / 0.25).clamp(0.0, 1.0)) // opacity: a new row fades in
            .bg(alpha(color, 0.07 * fresh))
            .when(i > 0, |d| d.border_t_1().border_color(theme::rule()))
            // The address leads, behind a dot in the answer's color. The line under it starts at the
            // address: a refusal says so in words, an allowed connection needs none.
            .child(
                div()
                    .flex()
                    .items_center()
                    .gap(px(theme::SPACE_8))
                    .child(div().size(px(6.)).flex_none().rounded_full().bg(color))
                    .child(
                        div()
                            .flex_1()
                            .min_w_0()
                            .font_family(MONO)
                            .type_sm()
                            .text_color(theme::text())
                            .clipped(address(&e.host, e.port, &e.proto)),
                    )
                    .when_some(bytes, |d, b| {
                        // The size, in front of a faint graph of the traffic that led up to it.
                        d.child(figure(
                            Some(div().child(charts::backdrop(before(e), theme::cyan()).size_full())),
                            num(fmt_bytes(b as f64)).min_w(px(64.)).type_sm().font_weight(FontWeight::MEDIUM).text_color(theme::text()),
                        ))
                    }),
            )
            .child(
                div()
                    .pl(px(6. + theme::SPACE_8))
                    .flex()
                    .items_center()
                    .gap(px(theme::SPACE_6))
                    .type_sm()
                    .text_color(theme::muted())
                    .when(e.verdict != Verdict::Allowed || !e.note.is_empty(), |d| d.child(div().flex_none().font_weight(FontWeight::MEDIUM).text_color(color).child(word)).child(dot_sep()))
                    .child(num(clock(e.at)).flex_none())
                    .child(dot_sep())
                    .child(div().flex_none().max_w(px(150.)).clipped(e.source.clone()))
                    .when(!e.note.is_empty(), |d| d.child(dot_sep()).child(div().min_w_0().clipped(e.note.clone())))
                    // How many times, at the row's right edge under the size they carried together.
                    .when(count > 1, |d| {
                        d.child(div().flex_1()).child(
                            num(format!("{} connections", fmt_count(count as u64)))
                                .id(("network-repeats", i))
                                .flex_none()
                                .tipped(format!("The same connection, made {count} times within a minute. The size is their total.")),
                        )
                    }),
            )
    });
    let rows: Vec<_> = rows.collect();
    panel()
        .w(px(400.))
        .flex_none()
        .h(px(height))
        .flex()
        .flex_col()
        .overflow_hidden()
        .child(panel_head("Connections", page.controls(&scroll, total, false, cx)))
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
                .child(gap(total - end))
                .when(total == 0, |d| match w.unread_in(&shell.scope) {
                    Some(r) if r.failed => d.child(empty_state(Glyph::Network, "Connections unavailable", "")),
                    Some(_) => d.child(scramble_rows(3, 50, ROW)),
                    None => d.child(empty_state(Glyph::Network, "No connections recorded", "")),
                })
                .scrolled(&scroll),
        )
}

/// The same index is published on every live sample. Only rebuild the
/// scoped row numbers when the index or project selection changes.
#[derive(Clone, Copy, Debug, PartialEq)]
struct Repeated {
    at: usize,
    count: usize,
    bytes: Option<u64>,
}

#[derive(Default)]
pub struct RecordedRuns {
    index: Weak<NetRuns>,
    log: Weak<VecDeque<NetEvent>>,
    /// The Connections list: each row is a run of the same connection made again within a minute,
    /// as the log index of its newest, how many there were, and the bytes they carried together.
    connections: Vec<Repeated>,
    record: Option<String>,
    inspected: Vec<usize>,
    scope: Scope,
    rows: Vec<usize>,
}

impl RecordedRuns {
    // Resolve a quiet project's page once per published log, even when
    // thousands of newer events from another project precede its first row.
    fn sync_connections(&mut self, log: &Arc<VecDeque<NetEvent>>, record: Option<&str>, scope_changed: bool) {
        if !scope_changed && self.log.as_ptr() == Arc::as_ptr(log) && self.record.as_deref() == record {
            return;
        }
        self.log = Arc::downgrade(log);
        self.record = record.map(String::from);
        self.connections.clear();
        self.inspected.clear();
        for (i, event) in log.iter().enumerate() {
            if !event.aside && self.scope.has_run(&event.project, &event.run) {
                // The same box reaching the same place again, with the same answer, is one row.
                let again = self.connections.last_mut().filter(|r| {
                    let first = &log[r.at];
                    first.run == event.run
                        && first.host == event.host
                        && first.port == event.port
                        && first.proto == event.proto
                        && first.verdict == event.verdict
                        && first.unnamed == event.unnamed
                        && first.note == event.note
                        && first.request == event.request
                        && first.record == event.record
                        && (first.t - event.t).abs() < 60.
                });
                match again {
                    Some(r) => {
                        r.count += 1;
                        r.bytes = match (r.bytes, event.bytes) {
                            (None, None) => None,
                            (a, b) => Some(a.unwrap_or(0) + b.unwrap_or(0)),
                        };
                    }
                    None => self.connections.push(Repeated { at: i, count: 1, bytes: event.bytes }),
                }
            }
            if record == Some(event.record.as_str()) {
                self.inspected.push(i);
            }
        }
    }

    fn sync(&mut self, index: &Arc<NetRuns>, scope: &Scope) -> bool {
        let changed = self.scope != *scope;
        if changed || self.index.as_ptr() != Arc::as_ptr(index) {
            self.scope = scope.clone();
            self.index = Arc::downgrade(index);
            self.rows.clear();
            self.rows.extend(index.rows.iter().enumerate().filter_map(|(i, r)| scope.has_project(&r.project).then_some(i)));
        }
        changed
    }
}

fn runs(shell: &mut Shell, w: &World, cx: &mut Context<Shell>) -> Div {
    const PAGE: usize = 5;
    const ROW: f32 = 36.;
    let scroll = shell.scroll("net-runs");
    let list = &shell.recorded_runs.rows;
    let total = list.len();
    let page = PageRange::new(total, ROW, ROW * PAGE as f32, -f32::from(scroll.handle.offset().y));
    let pager = page.controls(&scroll, total, true, cx);
    let (start, end) = (page.start, page.end);
    // Keep the scrollbar proportional to the full list. As in the record
    // drawer, the offscreen rows are two spacers, even for years of runs.
    let from = start.saturating_sub(PAGE);
    let to = (end + PAGE).min(total);
    let rows = (from..to).map(|i| {
        let r = &w.net.runs.rows[list[i]];
        let on = shell.record.as_ref().is_some_and(|open| open.1 == r.id);
        let (project, id) = (r.project.clone(), r.id.clone());
        crate::controls::probe(action(("net-run", i)), || format!("net run {i}"))
            .h(px(ROW))
            .flex_none()
            .px(px(theme::SPACE_16))
            .flex()
            .items_center()
            .gap(px(theme::SPACE_8))
            .when(on, |d| d.bg(theme::wash_selected()))
            .when(!on, |d| d.hover(|s| s.bg(theme::wash_hover())))
            .on_click(cx.listener(move |this, _, _, cx| this.open_record(&project, &id, cx)))
            .when(i > 0, |d| d.border_t_1().border_color(theme::rule()))
            .child(div().flex_1().min_w_0().text_color(theme::text()).clipped(r.project.clone()))
            .child(short_id(&r.id, 8).text_color(theme::muted()))
            // One cell says whether it runs: a dot and the word.
            .child(div().w(px(STATUS_W)).flex_none().child(if r.live {
                status("Live", theme::working())
            } else if r.ssh_only.is_some() {
                status("SSH", theme::muted())
            } else {
                status("Ended", theme::muted())
            }))
            .child(
                ago(("net-run-started", i), r.started)
                    .w(px(58.))
                    .flex_none()
                    .text_align(gpui::TextAlign::Right)
                    .type_sm()
                    .text_color(theme::muted()),
            )
    });
    panel()
        .w(px(400.))
        .flex_none()
        .flex()
        .flex_col()
        .child(panel_head("Past runs", pager))
        .child(
            div()
                .id("net-runs")
                .h(px(ROW * total.min(PAGE) as f32))
                .overflow_y_scroll()
                .flex()
                .flex_col()
                .child(div().flex_none().h(px(ROW * from as f32)))
                .children(rows)
                .child(div().flex_none().h(px(ROW * (total - to) as f32)))
                .scrolled(&scroll),
        )
        .when(list.is_empty(), |d| d
            .child(empty_state(Glyph::Network, "No runs recorded here", "")))
}

/// A run panel beside a maximized console still indexes the latest log.
pub fn sync_lists(shell: &mut Shell, w: &World) {
    let changed = shell.recorded_runs.sync(&w.net.runs, &shell.scope);
    shell.recorded_runs.sync_connections(&w.net.log, shell.record.as_ref().map(|r| r.1.as_str()), changed);
    if changed {
        for id in ["net-runs", "net-log"] {
            shell.scroll(id).handle.set_offset(Default::default());
        }
    }
}

pub fn render(shell: &mut Shell, w: &World, window: &mut Window, cx: &mut Context<Shell>) -> impl IntoElement {
    let sources = w.sources_in(&shell.scope);
    let hosts = reached(w, &shell.scope, &sources);
    let counts = w.network_counts(&shell.scope, &sources);
    let live = sources.iter().filter(|i| w.net.sources[**i].live).count();
    let traffic = w.throughput(&shell.scope);

    // With a request open beside the page there is less room: the side panels move under the wide ones.
    let beside = has_side_panel(shell, w) && panel_fits(window);
    let width = f32::from(window.viewport_size().width) - RAIL - 56. - if beside { PANEL_WIDTH } else { 0. };
    let narrow = width < 1060.;
    // The shared stat tiles, as on Overview and Boxes. Blocked is said in the label and caption, not
    // by coloring the figure; the two blocked tiles open Blocked activity.
    let shown = if sources.len() == 1 { "1 on the map".to_string() } else { format!("{} on the map", sources.len()) };
    let strip = div()
        .flex()
        .flex_none()
        .gap(px(theme::SPACE_16))
        .child(stat_tile(None, "Running agents", recorded(live as u64, true, counts.missing), shown, div()))
        .child(stat_tile(None, "Allowed", counts.allowed, "last 24 hours".into(), div()))
        .child(inspect(
            ActivityLink::Attempts,
            stat_tile(
                None,
                "Blocked tries",
                counts.attempts,
                "last 24 hours".into(),
                div(),
            ),
            cx,
        ))
        .child(inspect(
            ActivityLink::Hosts,
            stat_tile(
                None,
                "Blocked sites",
                counts.hosts,
                // The sidebar's red figure counts these: the sites refused in the last quarter of an hour.
                match recent_blocked(w, &shell.scope) {
                    0 => "last 24 hours".into(),
                    n => format!("{n} in the last 15 minutes"),
                },
                div(),
            ),
            cx,
        ));

    let (map, map_h) = diagram(shell, w, &sources, &hosts, cx);
    let policy = shell.scope.project.as_ref().and_then(|name| w.project(name)).and_then(|p| p.policy.as_ref());
    let warn = policy.filter(|p| p.pending.is_none() && !p.services_need_rules && !p.attention.is_empty()).map(|p| &p.attention);
    // Formatted here, not when the record was read, so it ages with the window's minute redraw.
    let last = w.net.last_activity.filter(|_| policy.is_none_or(|p| p.pending.is_none()) && warn.is_none() && live == 0 && !sources.is_empty());
    let key = |mark: Div, text: &'static str| div().flex().items_center().gap(px(theme::SPACE_6)).child(mark).child(text);
    let legend = div()
        .px(px(theme::SPACE_16))
        .pb(px(theme::SPACE_12))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_16))
        .type_sm()
        .text_color(theme::muted())
        .child(key(div().size(px(6.)).rounded_full().bg(theme::success()), "Reached"))
        .child(key(
            div().size(px(6.)).rounded_full().border_1().border_color(alpha(theme::success(), 0.7)),
            "Allowed, not used yet",
        ))
        .child(key(div().size(px(6.)).rounded_full().bg(theme::danger()), "Blocked"));
    let map_panel = panel()
        .when(narrow, |d| d.w_full().flex_none())
        .when(!narrow, |d| d.flex_1())
        .min_w_0()
        .flex()
        .flex_col()
        .child(panel_head(
            "What each agent reaches",
            div()
                .min_w_0()
                .flex()
                .items_center()
                .gap(px(theme::SPACE_12))
                // The project's approved mode, so the settings need not be opened to know it.
                .children(policy.and_then(|p| {
                    let (word, color, says) = match p.mode.as_str() {
                        "filtered" => ("Filtered", theme::success(), "Agents reach their provider and the sites this project approved."),
                        "open" => ("Open", theme::attention(), "Agents reach every site, including private networks."),
                        "offline" => ("Offline", theme::muted(), "Agents reach nothing, not even their provider."),
                        _ => return None,
                    };
                    Some(div().id("net-mode").flex_none().child(chip(word, color)).tipped(says))
                }))
                .when_some(last, |d, at| {
                    d.child(ago_after("net-last-activity", "Last activity", at).min_w_0().type_base().text_color(theme::muted()))
                }),
        ))
        .when_some(warn, |d, text| {
            // coop's headline for a request that only adds to the approval: runs go on without it.
            let (title, detail) = match text.strip_prefix("New runs use your last approval.") {
                Some(rest) => ("Agents run on your last approval", rest),
                None => ("New runs wait for your approval", text.trim_start_matches("New runs need your approval.")),
            };
            d.child(div().px(px(theme::SPACE_16)).pb(px(theme::SPACE_8)).flex().flex_col().child(notice(Tone::Warn, title, detail.trim().to_string())))
        })
        // Full width in the narrow layout would stretch the paths across empty space: the map
        // keeps the width it has beside Connections, centered.
        .child(div().px(px(theme::SPACE_4)).pb(px(theme::SPACE_8)).flex().justify_center().child(div().w_full().when(narrow, |d| d.max_w(px(720.))).child(map)))
        .child(legend);
    // The log is as tall as the diagram panel beside it.
    let side_h = map_h + 46.0 + 8.0 + 30.0 + 2.0;

    div()
        .id("network")
        .flex_1()
        .min_h_0()
        .overflow_y_scroll()
        .px(px(theme::SPACE_28))
        .pb(px(theme::SPACE_28))
        // A side panel takes its own room when the window has it, so nothing under it is hidden or reached by Tab.
        .when(beside, |d| d.pr(px(PANEL_WIDTH + 28.)))
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_16))
        .child(strip)
        .child(
            div()
                .flex()
                .flex_none()
                .items_start()
                .gap(px(theme::SPACE_16))
                .when(narrow, |d| d.flex_col())
                .child(map_panel)
                .child(log(shell, w, if narrow { 320. } else { side_h }, cx).when(narrow, |d| d.w_full())),
        )
        .child(
            // Side by side, the two panels are one height.
            div()
                .flex()
                .flex_none()
                .gap(px(theme::SPACE_16))
                .when(narrow, |d| d.flex_col().items_start())
                .child(
                    panel()
                        .when(narrow, |d| d.w_full().flex_none())
                        .when(!narrow, |d| d.flex_1())
                        .min_w_0()
                        .flex()
                        .flex_col()
                        .child(panel_head("Throughput", super::overview::legend(&traffic)))
                        .child(div().px(px(theme::SPACE_16)).child(super::overview::throughput(shell, w, window, &traffic, 168., 120.0)))
                        .child(
                            div()
                                .px(px(theme::SPACE_16))
                                .py(px(if traffic.basis.is_empty() { 6. } else { 12. }))
                                .type_base()
                                .text_color(theme::muted())
                                .child(traffic.basis),
                        ),
                )
                .child(runs(shell, w, cx).when(narrow, |d| d.w_full())),
        )
        .children(super::overview::notes(w, cx))
        .scrolled(&shell.scroll("network"))
}

type AccessTarget<'a> = (&'a Project, Option<&'a Fork>);

/// One entry per checkout, shared by the sidebar and the Network menu.
pub(crate) fn pending_access<'a>(w: &'a World, scope: &'a Scope) -> impl Iterator<Item = AccessTarget<'a>> {
    let parent = scope.project.as_deref().and_then(|name| w.project(name));
    w.projects
        .iter()
        .filter(move |p| scope.has_project(&p.name) || parent.is_some_and(|main| !p.worktree_of.is_empty() && p.worktree_of == main.path))
        .flat_map(|p| {
            let project = p.waits_on_network().then_some((p, None));
            let forks = p.forks.iter().filter(|f| f.approval.is_some() && !f.path.is_empty()).map(move |f| (p, Some(f)));
            project.into_iter().chain(forks)
        })
}

fn access_menu<'a>(w: &'a World, scope: &'a Scope) -> (Vec<AccessTarget<'a>>, usize) {
    let mut rows: Vec<_> = pending_access(w, scope).collect();
    let pending = rows.len();
    // Keep ordinary settings last when only a child checkout needs review.
    if let Some(parent) = scope.project.as_deref().and_then(|name| w.project(name)).filter(|p| !p.waits_on_network()) {
        rows.push((parent, None));
    }
    (rows, pending)
}

pub fn header_action(shell: &Shell, w: &World, cx: &mut Context<Shell>) -> Option<Div> {
    let (mut requests, pending) = access_menu(w, &shell.scope);
    let open = |p: &Project, fork: Option<&Fork>| {
        let project = p.name.clone();
        let target = fork.map(|f| (f.name.clone(), f.path.clone()));
        move |this: &mut Shell, _: &gpui::ClickEvent, _: &mut Window, cx: &mut Context<Shell>| {
            this.run_menu = None;
            if let Some((name, dir)) = &target {
                this.open_fork_approval(&project, name, dir, cx);
            } else {
                this.open_network_settings(&project, cx);
            }
        }
    };
    let title: SharedString = match pending {
        0 => "Network settings".into(),
        1 => "1 pending approval".into(),
        n => format!("{n} pending approvals").into(),
    };
    let trigger = if pending > 0 { attention_button("network-settings", title.clone()) } else { button("network-settings", title.clone(), false) }
        .role(gpui::Role::Button)
        .aria_label(title)
        .gap(px(theme::SPACE_6));
    let trigger = crate::controls::probe(trigger, || "network access");
    let wrap = div().relative().flex_none();
    if requests.len() <= 1 {
        let (p, fork) = requests.pop()?;
        let hint = match fork {
            Some(f) => f.approval.as_ref().map(|a| format!("{} / {} · {}", p.name, f.name, a.reason)),
            None => {
                p.network_ask().filter(|_| p.waits_on_network()).map(|(a, _)| format!("{} · {}", p.name, a.reason)).or_else(|| p.policy.as_ref().map(|p| p.summary.clone()))
            }
        };
        return Some(wrap.child(
            trigger.when_some(hint.filter(|s| !s.is_empty()), |b, text| b.tipped(text)).on_click(cx.listener(open(p, fork))),
        ));
    }
    const MENU: &str = "network-access";
    Some(
        wrap.child(
            trigger
                .child(icon(Glyph::OpensBelow, theme::ICON_SM, theme::attention()))
                .on_click(cx.listener(|this, _, _, cx| this.toggle_run_menu(MENU, "", cx))),
        )
        .when(shell.run_menu == Some(MENU), |d| {
            let menu = crate::pieces::menu_card("menu-network-access", 390., cx);
            let rows = requests.into_iter().enumerate().map(|(i, (p, fork))| {
                let (name, kind, ask) = match fork {
                    Some(f) => (format!("{} / {}", p.name, f.name), "Fork", f.approval.as_deref().cloned()),
                    None => {
                        (p.name.clone(), if p.worktree_of.is_empty() { "Project" } else { "Worktree" }, p.network_ask().filter(|_| p.waits_on_network()).map(|(a, _)| a))
                    }
                };
                // A project with nothing waiting has no label.
                let label = ask.as_ref().map(|a| if a.refused { status("Needs changes", theme::danger()) } else { status("Needs approval", theme::attention()) });
                let detail =
                    ask.filter(|a| !a.reason.is_empty()).map_or_else(|| format!("{kind} settings"), |a| format!("{kind} · {}", a.reason));
                crate::controls::probe(action(("pending-project", i)), || format!("pending project {name}"))
                    .role(gpui::Role::Button)
                    .aria_label(format!("{name}. {detail}"))
                    .h(px(52.))
                    .flex_none()
                    .flex()
                    .flex_col()
                    .justify_center()
                    .gap(px(theme::SPACE_2))
                    .px(px(theme::SPACE_12))
                    .rounded(px(theme::RADIUS_6))
                    .hover(|s| s.bg(theme::wash_hover()))
                    .map(|d| crate::controls::Carded::carded(d, format!("{name}\n{detail}")))
                    .tooltip({
                        let facts = Facts::titled(name.to_string()).line(vec![FactText::Quiet(detail.clone())]);
                        fact_tip(move || facts.clone())
                    })
                    .child(
                        div()
                            .flex()
                            .items_center()
                            .gap(px(theme::SPACE_8))
                            .child(
                                div()
                                    .flex_1()
                                    .min_w_0()
                                    .type_md()
                                    .font_weight(FontWeight::SEMIBOLD)
                                    .text_color(theme::text())
                                    .clipped(name),
                            )
                            .children(label),
                    )
                    .child(div().type_sm().text_color(theme::muted()).clipped(detail))
                    .on_click(cx.listener(open(p, fork)))
            });
            d.child(gpui::deferred(menu.top(relative(1.)).right_0().below_gap(6.).children(rows)))
        }),
    )
}

/// How long a refused site counts as recent, for the sidebar's figure and the tile that explains it.
pub const RECENT_BLOCKS: u64 = 15 * 60;

/// The sites refused in the last quarter of an hour, in scope.
pub fn recent_blocked(w: &World, scope: &Scope) -> usize {
    let since = std::time::SystemTime::now() - std::time::Duration::from_secs(RECENT_BLOCKS);
    let mut hosts: Vec<&str> = w.net.blocks.iter().filter(|e| !e.aside && e.at >= since && scope.has_run(&e.project, &e.run)).map(|e| e.host.as_str()).collect();
    hosts.sort_unstable();
    hosts.dedup();
    hosts.len()
}

/// Settings are available even when the project has no pending request, and an approval's
/// result stays in the panel until the person closes it.
pub fn approval_open(shell: &Shell, w: &World) -> bool {
    let here = shell.approval_here && shell.page == Page::Loadout;
    shell.approval.as_ref().is_some_and(|name| (here || shell.scope.project.as_ref() == Some(name)) && w.project(name).is_some())
}

/// The project's mode and services. Before coop has printed them the row is drawn in its place
/// from what `coop net` reported, and while coop saves the yes it stays; `locked` says why
/// nothing can be pressed then, so the panel keeps its shape.
fn network_settings(mode: &str, services: bool, locked: Option<&'static str>, cx: &mut Context<Shell>) -> Div {
    let enabled = locked.is_none();
    let offline = mode == "offline";
    let modes = segmented([("filtered", "Filtered"), ("open", "Open"), ("offline", "Offline")].map(|(id, label)| {
        let selected = mode == id;
        // What each choice allows, on hover.
        let does = match id {
            "open" => "Allows every site, including private networks.",
            "offline" => "Blocks all connections, including the agent’s provider.",
            _ => "Only the agent’s provider and approved sites.",
        };
        let segment = segment_if(id, label, selected, enabled, locked.unwrap_or_default()).when(enabled, |d| d.tipped(does));
        if selected || !enabled {
            let state = if selected { "selected" } else { "unavailable" };
            return segment.role(gpui::Role::Label).aria_value(format!("{label}, {state}. {}", locked.unwrap_or(does)));
        }
        segment.role(gpui::Role::Button).aria_label(label).aria_description(does).on_click(cx.listener(move |this, _, _, cx| {
            if let Some(session) = &this.approve {
                session.preview_settings(id.to_string(), services);
            }
            cx.notify();
        }))
    }));
    let mode = mode.to_string();
    div()
        .mt(px(theme::SPACE_16))
        .flex()
        .flex_col()
        .type_md()
        .text_color(theme::text())
        .child(div().flex().items_center().justify_between().child(gpui::text!(crate::approve::MODE_TITLE)).child(modes))
        .child(
            checkbox_if(
                "project-services",
                crate::model::PROJECT_SERVICES,
                services && !offline,
                enabled && !offline,
                locked.unwrap_or("Offline blocks every connection, so the box cannot reach project services."),
            )
                .mt(px(theme::SPACE_12))
                .h(px(theme::HEIGHT_REGULAR))
                .flex_row_reverse()
                .justify_between()
                .map(|d| {
                    let state = if services && !offline { "on" } else { "off" };
                    let label = format!("{}, {state}", crate::model::PROJECT_SERVICES);
                    if enabled && !offline {
                        d.role(gpui::Role::Button).aria_label(label)
                    } else {
                        d.role(gpui::Role::Label).aria_value(format!("{label}. {}", locked.unwrap_or("Unavailable offline.")))
                    }
                })
                .when(enabled && !offline, |d| {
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
        .mt(px(theme::SPACE_16))
        .pt(px(theme::SPACE_16))
        .border_t_1()
        .border_color(theme::rule())
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_8))
        .font_family(MONO)
        .type_base()
        .text_color(theme::body())
        .child(
            div()
                .flex()
                .items_center()
                .gap(px(theme::SPACE_6))
                .mb(px(theme::SPACE_4))
                .text_color(theme::muted())
                .child(icon(Glyph::File, theme::ICON_SM, theme::muted()))
                .child(gpui::text!(crate::approve::PROJECT_FILE)),
        )
        .children(settings.changes().enumerate().map(|(i, (field, before, after))| {
            div()
                .id(("settings-field", i))
                .role(gpui::Role::Label)
                .aria_value(format!("{field} from {before} to {after}"))
                .flex()
                .items_center()
                .gap(px(theme::SPACE_8))
                .child(field)
                .child(div().flex_1())
                .child(div().text_color(theme::muted()).child(before.to_owned()))
                .child(icon(Glyph::GoTo, theme::ICON_SM, theme::muted()))
                .child(div().min_w(px(62.)).text_color(theme::text()).child(after.to_owned()))
        }))
        .when(removed.len() > 0, |d| {
            // Drawn as the review draws a removed rule, so one removal looks the same in both.
            let rows: Vec<crate::approve::Row> = removed.map(|text| crate::approve::Row { mark: '-', depth: 0, text }).collect();
            d.child(div().mt(px(theme::SPACE_8)).font_family(theme::SANS).text_color(theme::muted()).child(gpui::text!("Rules to remove")))
                .child(panel().p(px(theme::SPACE_6)).bg(theme::bg()).flex().flex_col().gap(px(theme::SPACE_2)).children(rows.iter().enumerate().map(|(i, row)| review_row(row).id(("settings-change", i)).role(gpui::Role::Label).aria_value(review_text(row)))))
        })
}

/// One printed row of coop's review, drawn as a line of a diff.
fn review_row(row: &crate::approve::Row) -> Div {
    let (sign, color, tint) = match row.mark {
        // Green: what a yes adds to the access boxes have.
        '+' => ("+", theme::success(), Some(alpha(theme::success(), 0.09))),
        '-' => ("−", theme::danger(), Some(alpha(theme::danger(), 0.08))),
        // A warning about the line itself, such as a host key that differs from known_hosts.
        '!' => ("!", theme::danger(), Some(alpha(theme::danger(), 0.08))),
        // '$': a command, shown exactly in the fixed font, whatever it ends with.
        _ => ("", theme::muted(), None),
    };
    // A line that ends in a colon names the rows under it; a deeper unmarked line is a detail.
    let names = row.mark == ' ' && row.text.ends_with(':');
    let detail = row.mark == ' ' && row.depth > 0;
    // A sentence of explanation reads as prose; hosts, requests and keys stay in the fixed font.
    let names = names || (row.mark == ' ' && row.text.ends_with('.') && row.text.split(' ').count() > 3);
    div()
        .min_h(px(28.))
        .py(px(theme::SPACE_4))
        .pl(px(8. + 14. * row.depth as f32))
        .pr(px(theme::SPACE_8))
        .flex()
        .items_start()
        .gap(px(theme::SPACE_8))
        .rounded(px(theme::RADIUS_6))
        .when_some(tint, |d, tint| d.bg(tint))
        .child(
            div()
                .w(px(10.))
                .flex_none()
                .font_family(MONO)
                .type_md()
                .line_height(px(theme::LINE_LG)) // shares the line box of the names beside it
                .text_color(color)
                .child(sign),
        )
        .child(
            div()
                .flex_1()
                .min_w_0()
                .when(names, |d| d.type_base().font_weight(FontWeight::MEDIUM).text_color(theme::body()))
                .when(!names, |d| {
                    d.font_family(MONO).when(detail, |d| d.type_xs()).when(!detail, |d| d.type_sm()).text_color(if detail || row.mark == '-' {
                        theme::muted()
                    } else {
                        theme::text()
                    })
                })
                .line_height(px(theme::LINE_LG)) // shares one line box for the names and the details, so the rows keep one height
                .when(row.mark == '-', |d| d.line_through())
                .child(row.text.clone()),
        )
}

/// A site as a person reads it: `tls://github.com:443` is `github.com`. Any other port or protocol
/// is part of what a yes allows, so it stays as it is.
fn plain_site(text: &str) -> String {
    match text.strip_prefix("tls://").and_then(|t| t.strip_suffix(":443")) {
        Some(site) if !site.contains(':') => site.to_string(),
        _ => text.replacen("tcp://service ", "", 1),
    }
}

/// The sign of an added or a removed thing, and the space it takes where a section has any.
fn change_sign(mark: char) -> Div {
    let (glyph, color) = match mark {
        '+' => (Some("+"), theme::success()),
        '-' => (Some("−"), theme::danger()),
        '!' => (Some("!"), theme::danger()),
        _ => (None, theme::muted()),
    };
    div().w(px(theme::SPACE_16)).flex_none().type_md().font_weight(FontWeight::SEMIBOLD).text_color(color).children(glyph)
}

fn review_text(row: &crate::approve::Row) -> String {
    let mark = match row.mark {
        '+' => "Add ",
        '-' => "Remove ",
        '!' => "Warning. ",
        _ => "",
    };
    format!("{mark}{}", row.text)
}

// Keep the full destination, port and command together, even where the visual
// layout abbreviates a default port or splits the command over two lines.
fn review_item_text(item: &crate::approve::Item) -> String {
    std::iter::once(&item.head).chain(&item.details).map(review_text).collect::<Vec<_>>().join("\n")
}

/// One section of a review: its title and its things, a line between each two. A thing has its
/// name in the first line and what belongs to it below, such as a secret's requests.
fn review_part_as(part: &crate::approve::Part, titled: bool) -> Div {
    let (items, notes) = part.items();
    let signs = part.rows.iter().any(|r| r.mark != ' ');
    let gone = |mark: char| mark == '-';
    let detail = |row: &crate::approve::Row| {
        let prose = !row.text.contains("://") && row.text.ends_with('.') && row.text.split(' ').count() > 3;
        let color = match row.mark {
            '!' => theme::danger(),
            '+' => theme::body(),
            _ => theme::muted(),
        };
        div()
            .flex()
            .items_start()
            .when(signs, |d| d.child(change_sign(row.mark)))
            .child(
                div()
                    .flex_1()
                    .min_w_0()
                    .type_sm()
                    .when(!prose, |d| d.font_family(MONO))
                    .text_color(color)
                    .when(gone(row.mark), |d| d.line_through())
                    .child(row.text.clone()),
            )
    };
    div()
        .mt(px(if titled { theme::SPACE_24 } else { theme::SPACE_16 }))
        .children(titled.then(|| div().type_md().font_weight(FontWeight::SEMIBOLD).text_color(theme::text()).child(gpui::text!(if part.title.is_empty() { "The request".to_string() } else { part.title.clone() }))))
        .children(notes.into_iter().enumerate().map(|(i, note)| div().mt(px(theme::SPACE_4)).type_base().text_color(theme::muted()).child(gpui::text!(id = ("note", i), note))))
        .when(!items.is_empty(), |d| {
            d.child(panel().mt(px(theme::SPACE_8)).bg(theme::bg()).flex().flex_col().children(items.iter().enumerate().map(|(i, item)| {
                // "db · npx db-mcp": the name, then what it runs. "Share  build": what, then where.
                let text = plain_site(&item.head.text);
                let (name, runs) = text.split_once(" · ").map_or((text.clone(), None), |(name, runs)| (name.to_string(), Some(runs.to_string())));
                let pair = name.split_once("  ").map(|(what, of)| (what.trim().to_string(), of.trim().to_string()));
                let line = div().flex_1().min_w_0().font_family(MONO).type_base().text_color(if gone(item.head.mark) { theme::muted() } else { theme::text() });
                div()
                    .id(("review-item", i))
                    .role(gpui::Role::Label)
                    .aria_value(review_item_text(item))
                    .px(px(theme::SPACE_12))
                    .py(px(theme::SPACE_8))
                    .when(i > 0, |d| d.border_t_1().border_color(theme::rule()))
                    .flex()
                    .flex_col()
                    .gap(px(theme::SPACE_4))
                    .child(div().flex().items_start().when(signs, |d| d.child(change_sign(item.head.mark))).map(|d| match pair {
                        Some((what, of)) => d.child(div().w(px(120.)).flex_none().type_base().text_color(theme::muted()).child(what)).child(line.child(of)),
                        None => d.child(line.when(gone(item.head.mark), |d| d.line_through()).child(name)),
                    }))
                    .children(runs.map(|runs| detail(&crate::approve::Row { mark: ' ', depth: 1, text: runs })))
                    .children(item.details.iter().map(detail))
            })))
        })
}

/// The lines of one file's change, as Review draws them: a number while the place in the file is
/// known, the sign, and the whole line however long it is, since a yes writes all of it.
fn change_lines(rows: &[crate::approve::Row]) -> Div {
    let numbered = !rows.iter().any(|r| r.text == "⋯");
    let (mut old, mut new) = (0u32, 0u32);
    div().py(px(theme::SPACE_4)).flex().flex_col().children(rows.iter().enumerate().map(|(i, row)| {
        let (sign, color, tint) = match row.mark {
            '+' => ("+", theme::success(), Some(alpha(theme::success(), 0.09))),
            '-' => ("−", theme::danger(), Some(alpha(theme::danger(), 0.08))),
            _ => ("", theme::muted(), None),
        };
        let at = match row.mark {
            '+' => {
                new += 1;
                new
            }
            '-' => {
                old += 1;
                old
            }
            _ => {
                old += 1;
                new += 1;
                new
            }
        };
        div()
            .id(("approval-line", i))
            .role(gpui::Role::Label)
            .aria_value(review_text(row))
            .flex()
            .items_start()
            .font_family(MONO)
            .type_sm()
            .line_height(px(theme::LINE_LG)) // shares a diff row's height with a wrapped line
            .when_some(tint, |d, tint| d.bg(tint))
            .when(numbered, |d| d.child(div().w(px(36.)).flex_none().pr(px(theme::SPACE_8)).text_align(gpui::TextAlign::Right).text_color(theme::faint()).child(at.to_string())))
            .child(div().w(px(theme::SPACE_16)).pl(px(theme::SPACE_4)).flex_none().text_color(color).child(sign))
            .child(div().flex_1().min_w_0().pr(px(theme::SPACE_8)).text_color(if row.mark == '$' { theme::muted() } else { theme::text() }).child(row.text.clone()))
    }))
}

/// Past this many lines in all the files, each file starts folded, so the list of files comes first.
const OPEN_LINES: usize = 400;

/// One file of the request: its name and what happens to it, what a person must know about it,
/// then its changed lines. A press on the name folds the lines.
fn file_change(shell: &Shell, at: usize, change: &crate::approve::FileChange, long: bool, cx: &mut Context<Shell>) -> Div {
    let (lines, says): (Vec<_>, Vec<_>) = change.rows.iter().cloned().partition(|r| matches!(r.mark, '+' | '-' | '$'));
    let count = |mark: char| lines.iter().filter(|r| r.mark == mark).count();
    let what = match change.operation.as_str() {
        "enable" => "enable",
        "create" => "new",
        "delete" => "removed",
        "mode" => "permissions",
        _ => "changed",
    };
    let private = change.kind == "settings";
    let (key, location) = (format!("{} {}", change.origin, change.path), change.location.clone());
    let open = !lines.is_empty() && shell.approval_folds.contains(&key) == long;
    // Every file of an agent's own is in its home folder.
    let name = if change.kind.is_empty() { change.path.as_str() } else { change.path.strip_prefix("home/").unwrap_or(&change.path) }.to_string();
    let outcome = if change.left_out { "not applied" } else { what };
    let label = format!("{name}, {outcome}");
    let head = div().id(("approval-file", at));
    let head = if lines.is_empty() {
        head.role(gpui::Role::Label).aria_value(label)
    } else {
        crate::controls::row(head).role(gpui::Role::Button).aria_label(label).aria_expanded(open).tipped(if open { "Hides the lines" } else { "Shows the lines" })
    };
    let head = head
        .px(px(theme::SPACE_12))
        .py(px(theme::SPACE_8))
        .min_h(px(36.))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        .when(!lines.is_empty(), |d| {
            d.child(icon(if open { Glyph::OpensBelow } else { Glyph::Right }, theme::ICON_SM, theme::muted())).hover(|s| s.bg(theme::wash_hover())).on_click(cx.listener(move |this, _, _, cx| {
                if !this.approval_folds.remove(&key) {
                    this.approval_folds.insert(key.clone());
                }
                cx.notify();
            }))
        })
        .child(crate::pieces::mono(name).min_w_0().type_base().font_weight(FontWeight::MEDIUM).text_color(theme::text()).whole())
        .child(div().flex_none().type_sm().text_color(theme::muted()).child(what))
        .when(change.left_out, |d| d.child(div().flex_none().type_sm().font_weight(FontWeight::MEDIUM).text_color(theme::danger()).child("not applied")))
        .child(div().flex_1())
        .children(change_count("+", count('+'), theme::success()))
        .children(change_count("−", count('-'), theme::danger()))
        .when(private && !location.is_empty(), |d| {
            d.child(icon_button(("personal-read", at), Glyph::File, "Opens the whole file, with its keys. It is your own settings file, outside the project.").on_click(cx.listener(move |this, _, _, cx| {
                cx.stop_propagation();
                this.read_private(&location, cx)
            })))
        });
    panel()
        .mt(px(theme::SPACE_8))
        .bg(theme::bg())
        .overflow_hidden()
        .child(head)
        .when(!says.is_empty(), |d| {
            d.child(div().px(px(theme::SPACE_12)).pb(px(theme::SPACE_8)).flex().flex_col().gap(px(theme::SPACE_4)).children(
                says.iter().enumerate().map(|(i, r)| div().type_sm().text_color(if r.mark == '!' { theme::danger() } else { theme::muted() }).child(gpui::text!(id = ("file-note", i), r.text.clone()))),
            ))
        })
        .when(open, |d| d.child(div().border_t_1().border_color(theme::rule()).child(change_lines(&lines))))
}

/// The agent and the account in "codex account work". An editor's sessions share one copy, which
/// coop calls "codex editor sessions (all accounts)": that names no account.
fn personal_origin(origin: &str) -> (String, String) {
    let account = origin.split_once(" account ").map(|(_, account)| account.to_string()).unwrap_or_default();
    let mut letters = origin.split(' ').next().unwrap_or_default().chars();
    let agent = letters.next().map(|c| c.to_uppercase().collect::<String>() + letters.as_str()).unwrap_or_else(|| "agent".into());
    (agent, account)
}

// Only live controls receive an accessibility action. VoiceOver uses the same
// click handler and review as the pointer.
fn review_button(id: &'static str, label: &'static str, primary: bool) -> gpui::Stateful<Div> {
    ButtonSize::LARGE.button(id, label, primary).role(gpui::Role::Button).aria_label(label)
}

fn review_hint(button: gpui::Stateful<Div>, effect: &'static str) -> gpui::Stateful<Div> {
    button.aria_description(effect).tipped(effect)
}

fn review_idle(id: &'static str, label: &'static str, why: &'static str) -> gpui::Stateful<Div> {
    ButtonSize::LARGE.idle(id, label, why).role(gpui::Role::Label).aria_value(format!("{label}, unavailable. {why}"))
}

fn review_busy(id: &'static str, label: &'static str) -> gpui::Stateful<Div> {
    ButtonSize::LARGE.busy(id, label).role(gpui::Role::Label).aria_value(label)
}

/// The two answers to the proposed files alone.
fn host_files_buttons(files: &crate::approve::HostFiles, cx: &mut Context<Shell>) -> Div {
    fn press(yes: bool, cx: &mut Context<Shell>) -> impl Fn(&gpui::ClickEvent, &mut Window, &mut gpui::App) + 'static {
        cx.listener(move |this: &mut Shell, e: &gpui::ClickEvent, _, cx| {
            // The second click of a double-click would answer the review read after this one.
            if e.click_count() == 1 {
                this.answer_host_files(yes, cx);
            }
        })
    }
    let (no, apply) = ("Decline", "Approve");
    let decline = match files.busy {
        Some(true) => review_idle("host-files-no", no, "co:op is applying the files"),
        Some(false) => review_busy("host-files-no", "Declining…"),
        None => review_hint(
            review_button("host-files-no", no, false),
            "Applies none of these changes and does not ask about them again. The proposal itself is kept.",
        )
            .on_click(press(false, cx)),
    };
    let yes = match files.busy {
        // The changes were swapped in under the button: the person says they read them first.
        None if files.moved => review_hint(
            review_button("host-files-read", "I read the new changes", false),
            "Shows the Approve button for the changes listed now.",
        )
            .on_click(cx.listener(|this: &mut Shell, _, _, cx| {
                if let Some(session) = &this.approve {
                    session.read_host_files_again();
                }
                cx.notify();
            })),
        Some(true) => review_busy("host-files-yes", "Approving…"),
        Some(false) => review_idle("host-files-yes", apply, "co:op is declining the files"),
        None if files.applicable == 0 => review_idle("host-files-yes", apply, "co:op cannot apply any of these changes. Each one says why"),
        None => review_hint(
            crate::controls::grants(review_button("host-files-yes", apply, true), "host-files-yes"),
            if files.changes.iter().all(|c| c.setup) {
                "Enables the hooks shown here. Network access stays as it is."
            } else if files.changes.iter().any(|c| c.session_update) {
                "Applies the session update here now. Review the working files, staging and commits together."
            } else if files.changes.iter().any(|c| !c.worker_task.is_empty() && c.rebase_fork.is_empty()) {
                "Approves the changes shown. The loop applies the task update here when it resumes."
            } else if files.changes.iter().any(|c| !c.rebase_fork.is_empty()) {
                "Approves the changes shown. A fork applies its Git update when its loop resumes."
            } else if files.changes.iter().all(|c| !c.kind.is_empty()) {
                "Saves the files shown here for future sessions. Network access stays as it is."
            } else {
                "Writes exactly the changes shown into the project. Network access is answered apart."
            },
        )
        .on_click(press(true, cx)),
    };
    div()
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        .child(div().flex_1())
        .child(crate::controls::placed(decline, "host-files-no"))
        .child(crate::controls::placed(yes, "host-files-yes"))
}

/// What a group of proposed files is, and what a yes to it does.
fn host_files_words(first: &crate::approve::FileChange) -> (String, &'static str) {
    if first.session_update {
        return ("Session update in this checkout".into(), "Apply the working files, staging and commits together. Some files can run on this computer.");
    }
    if first.setup {
        return ("Hooks from coop init".into(), "Check the existing scripts before enabling them. They can run automatically on this computer.");
    }
    if !first.worker_task.is_empty() && first.rebase_fork.is_empty() {
        return (format!("Task {} in this checkout", first.worker_task), "When the loop resumes, it applies the whole Git update here. Some files can run on this computer.");
    }
    if !first.rebase_fork.is_empty() {
        if !first.worker_task.is_empty() {
            return (format!("Task {} in fork {}", first.worker_task, first.rebase_fork), "When the loop resumes, the fork applies the whole update before review. Some files can run on this computer.");
        }
        if first.fork_review {
            return (format!("Review commits for fork {}", first.rebase_fork), "The fork applies the whole update and continues review when its loop resumes. Some files can run on this computer.");
        }
        return (format!("Rebase of fork {}", first.rebase_fork), "When its loop resumes, this fork applies the entire Git update. Some files can run on this computer.");
    }
    let agent = personal_origin(&first.origin).0;
    let (what, can) = match first.kind.as_str() {
        "settings" => ("settings", "Settings can start commands and MCP servers."),
        "plugins" => ("plugins", "Plugins can add commands, tools and hooks."),
        "skills" => ("skills", "Skills tell the agent how to do a task, and can hold scripts."),
        "rules" => ("rules", "Rules tell the agent what to do and which commands run without asking."),
        "hooks" => ("hooks", "Claude runs hooks by itself."),
        "commands" => ("commands", "Commands are prompts you start with a slash."),
        "roles" => ("roles", "Roles are helpers the agent can call."),
        _ => return (crate::approve::HOST_FILES_TITLE.into(), "A box asks to write these files into the project. They run on this computer, outside the sandbox."),
    };
    (format!("{agent} {what}"), can)
}

/// The files under one heading: the project's own, or one kind of one agent's.
fn file_groups(changes: &[crate::approve::FileChange]) -> impl Iterator<Item = &[crate::approve::FileChange]> {
    changes.chunk_by(|a, b| a.session_update == b.session_update && (!a.session_update || a.origin == b.origin) && a.setup == b.setup && a.rebase_fork == b.rebase_fork && a.worker_task == b.worker_task && a.fork_review == b.fork_review && a.kind == b.kind && (a.kind.is_empty() || a.origin == b.origin))
}

/// The files boxes propose to change on this computer, and each agent's own for its future
/// sessions, with their changed lines. `answered_below`: the panel's foot answers them, so they
/// show no buttons.
fn host_files_section(shell: &Shell, files: &crate::approve::HostFiles, answered_below: bool, titled: bool, cx: &mut Context<Shell>) -> gpui::Stateful<Div> {
    let long = files.changes.iter().map(|c| c.rows.len()).sum::<usize>() > OPEN_LINES;
    let buttons = (!files.changes.is_empty() && !answered_below).then(|| host_files_buttons(files, cx).mt(px(theme::SPACE_16)));
    let failed = (files.ok == Some(false)).then(|| review_notice(Tone::Fail, "Not everything was applied", files.after.join("\n")).mt(px(theme::SPACE_12)));
    let (mut at, mut told, mut kinds) = (0, false, Vec::new());
    let groups: Vec<_> = file_groups(&files.changes)
        .enumerate()
        .map(|(n, group)| {
            let (mut heading, can) = host_files_words(&group[0]);
            let personal = !group[0].kind.is_empty();
            let account = personal_origin(&group[0].origin).1;
            if personal && !matches!(account.as_str(), "" | "default") {
                heading = format!("{heading} · {account}");
            }
            // Said once: whose files they are, and what each kind can do.
            let mut detail = if personal && !std::mem::replace(&mut told, true) { "A session changed this for future sessions of this project. ".to_string() } else { String::new() };
            if !kinds.contains(&can) {
                kinds.push(can);
                detail.push_str(can);
            }
            // Which box asks, once for all of its files. An agent's own files name their account above.
            let mut from: Vec<&str> = group.iter().map(|c| c.origin.as_str()).filter(|o| !personal && !o.is_empty()).collect();
            from.dedup();
            let folder = Some(group[0].location.clone()).filter(|l| group[0].kind == "plugins" && !l.is_empty());
            let rows: Vec<_> = group
                .iter()
                .map(|change| {
                    at += 1;
                    file_change(shell, at, change, long, cx).id(("review-file", at))
                })
                .collect();
            div()
                .id(("files-group", n))
                .mt(px(if titled { theme::SPACE_24 } else { theme::SPACE_12 }))
                .child(
                    div()
                        .flex()
                        .items_center()
                        .when(titled, |d| d.child(div().type_md().font_weight(FontWeight::SEMIBOLD).text_color(theme::text()).child(gpui::text!(id = ("files-title", n), heading))))
                        .child(div().flex_1())
                        .when_some(folder, |d, folder| {
                            d.child(icon_button(("personal-folder", n), Glyph::Folder, "Shows the plugins folder in Finder").on_click(cx.listener(move |this, _, _, cx| this.reveal(&folder, cx))))
                        }),
                )
                .when(!detail.is_empty(), |d| d.child(div().mt(px(theme::SPACE_4)).type_base().text_color(theme::muted()).child(gpui::text!(id = ("files-note", n), detail))))
                .children(from.into_iter().enumerate().map(|(i, from)| div().mt(px(theme::SPACE_4)).type_sm().text_color(theme::muted()).child(gpui::text!(id = ("files-from", i), format!("From {from}")))))
                .child(div().mt(px(theme::SPACE_4)).children(rows))
        })
        .collect();
    div()
        .id("host-files")
        .when(files.moved, |d| d.child(review_notice(Tone::Warn, "The proposed files changed", crate::approve::FILES_MOVED).mt(px(theme::SPACE_12))))
        .children(groups)
        .children(failed)
        .children(buttons)
}

/// Hidden files past this many are folded, unless a person showed them to boxes before.
const HIDDEN_ROWS: usize = 6;

/// The project's tracked files that boxes do not see because of their names, and the Git LFS files whose
/// contents they do not get, in a panel of their own.
fn hidden_files_panel(shell: &Shell, w: &World, name: String, review: &crate::approve::Review, cx: &mut Context<Shell>) -> Option<Div> {
    w.project(&name)?;
    let hidden = &review.hidden_files;
    let status = match hidden {
        _ if !review.loaded && !review.unread => ("Reading files", theme::muted()),
        h if h.waiting() > 0 => ("Needs approval", theme::attention()),
        _ => ("Project", theme::muted()),
    };
    let blank = |glyph: Glyph, says: &'static str| empty_state(glyph, says, "").id("hidden-blank").role(gpui::Role::Label).aria_value(says).py(px(theme::SPACE_32));
    let body = div()
        .id("approval-body")
        .flex_1()
        .min_h_0()
        .overflow_y_scroll()
        .px(px(theme::SPACE_20))
        .pb(px(theme::SPACE_20))
        .map(|d| match hidden {
            _ if review.unread => d.child(blank(Glyph::File, "Could not read the files")),
            _ if !review.loaded => d,
            h if h.files.is_empty() && h.unread.is_none() && h.failed.is_none() => {
                d.when(review.lfs.read && review.lfs.is_empty(), |d| d.child(blank(Glyph::File, "No tracked file has a name like a secret’s")))
            }
            h => d.child(hidden_files_section(shell, h, false, cx)),
        })
        // One failure to read the project is said once.
        .when(!review.lfs.files.is_empty() || !review.unread && !review.lfs.is_empty(), |d| d.child(lfs_section(shell, &review.lfs, cx)))
        .scrolled(&shell.scroll("approval-body"));
    let close = icon_button("close-approval", Glyph::Close, "Closes the panel.").on_click(cx.listener(|this, _, _, cx| this.close_approval(cx)));
    Some(review_frame(status, name, None, close, crate::model::HIDDEN_FILES.into(), body, None))
}

/// The tracked files boxes do not see because of their names, each with its own answer: the files are
/// apart from everything else the panel asks. `titled` is for a panel about something else too.
fn hidden_files_section(shell: &Shell, hidden: &crate::approve::HiddenFiles, titled: bool, cx: &mut Context<Shell>) -> gpui::Stateful<Div> {
    const FOLD: &str = "hidden files";
    let open = shell.approval_folds.contains(FOLD);
    let folded = |i: usize, f: &crate::approve::HiddenFile| i >= HIDDEN_ROWS && !f.shown && !f.changed && !f.gone;
    let rest = hidden.files.iter().enumerate().filter(|(i, f)| folded(*i, f)).count();
    let answer = |id: &'static str, at: usize, label: &'static str, show: bool, primary: bool, effect: &'static str, file: &crate::approve::HiddenFile, cx: &mut Context<Shell>| {
        let id = (id, at);
        if hidden.busy.is_some() {
            return ButtonSize::SMALL.idle(id, label, "co:op is saving another answer").role(gpui::Role::Label).aria_value(format!("{label} {}, unavailable", file.display));
        }
        let path = file.path.clone();
        let button = ButtonSize::SMALL.button(id, label, primary).role(gpui::Role::Button).aria_label(format!("{label} {}", file.display)).aria_description(effect).tipped(effect);
        let key = hidden_file_key(&file.path, show);
        // A box may send on a secret it read, so showing one takes a second press.
        let twice = show && file.secret;
        let armed = twice && shell.delete_waits(&key);
        let button = if twice {
            let (at, base) = (key.clone(), if armed { ButtonSize::SMALL.danger(id, label) } else { ButtonSize::SMALL.button(id, label, primary) });
            let base = base.role(gpui::Role::Button).aria_label(format!("{label} {}", file.display)).aria_description(effect);
            crate::ui::tipped_twice(base, armed, move |s| s.delete_waits(&at), effect, "Press again to show this secret to boxes", cx)
        } else {
            button
        };
        // A yes that lets boxes read a file is held like every other approval.
        // "Show" and "Hide" are as wide as each other: the row's other button keeps its place.
        let button = button.min_w(px(52.));
        let button = if show { crate::controls::grants(button, format!("hidden-show {}", file.path)) } else { button };
        crate::controls::probe(button, move || key).on_click(cx.listener(move |this, e: &gpui::ClickEvent, _, cx| {
            if e.click_count() == 1 {
                this.press_hidden_file(&path, show, cx);
            }
        }))
    };
    let rows = hidden.files.iter().enumerate().filter(|(i, f)| open || !folded(*i, f)).map(|(i, file)| {
        // The state and the version have a line each in every row, so an answer moves no other row's
        // button under the pointer.
        let (state, color) = match file {
            f if f.changed => ("Changed since it was shown", theme::attention()),
            f if f.gone => ("Cannot be shown", theme::muted()),
            f if f.shown => ("Shown", theme::success()),
            _ => ("Hidden", theme::muted()),
        };
        let path = file.path.clone();
        const SHOW: &str = "Lets new boxes read this version. Hidden again if the file changes.";
        div()
            .id(("hidden-file", i))
            .px(px(theme::SPACE_12))
            .py(px(theme::SPACE_8))
            .when(i > 0, |d| d.border_t_1().border_color(theme::rule()))
            .flex()
            .items_center()
            .gap(px(theme::SPACE_8))
            .child(
                div()
                    .flex_1()
                    .min_w_0()
                    .flex()
                    .flex_col()
                    .child(crate::pieces::mono(file.display.clone()).type_base().text_color(if file.gone { theme::muted() } else { theme::text() }).whole())
                    .child(
                        div()
                            .flex()
                            .gap(px(theme::SPACE_8))
                            .type_sm()
                            .child(div().text_color(color).child(gpui::text!(id = ("hidden-state", i), state)))
                            .when(file.secret, |d| {
                                let kind = if file.private_key { "Private key" } else { "Secret file" };
                                d.child(div().text_color(theme::danger()).child(gpui::text!(id = ("hidden-key", i), kind)))
                            }),
                    )
                    .child(div().type_sm().text_color(theme::muted()).child(gpui::text!(id = ("hidden-version", i), file.version()))),
            )
            .when(!file.gone, |d| {
                d.child(icon_button(("hidden-open", i), Glyph::File, format!("Opens the file in {}", crate::live::editor_name())).on_click(cx.listener(move |this, _, _, cx| {
                    if let Some(dir) = this.approval.clone().and_then(|p| this.approval_dir(&p)) {
                        this.open_file(&dir, &path, 1, cx);
                    }
                })))
            })
            .map(|d| match file {
                f if hidden.busy.as_ref() == Some(&f.path) => d.child(ButtonSize::SMALL.busy(("hidden-busy", i), "Saving…").role(gpui::Role::Label).aria_value("Saving")),
                f if f.changed => d
                    .child(answer("hidden-hide", i, "Hide", false, false, "Removes your earlier approval.", f, cx))
                    .child(answer("hidden-show", i, "Show", true, true, SHOW, f, cx)),
                f if f.gone => d.child(answer("hidden-hide", i, "Remove", false, false, "Removes your earlier approval.", f, cx)),
                f if f.shown => d.child(answer("hidden-hide", i, "Hide", false, false, "Hides the file from new boxes.", f, cx)),
                f => d.child(answer("hidden-show", i, "Show", true, false, SHOW, f, cx)),
            })
    });
    let rows: Vec<_> = rows.collect();
    let more = (rest > 0).then(|| {
        let label = if open { "Show fewer".to_string() } else { format!("Show {rest} more") };
        ButtonSize::SMALL.button("hidden-more", label.clone(), false).role(gpui::Role::Button).aria_label(label).aria_expanded(open).on_click(cx.listener(|this, _, _, cx| {
            if !this.approval_folds.remove(FOLD) {
                this.approval_folds.insert(FOLD.into());
            }
            cx.notify();
        }))
    });
    div()
        .id("hidden-files")
        .mt(px(if titled { theme::SPACE_24 } else { theme::SPACE_16 }))
        .when(titled, |d| d.child(div().type_md().font_weight(FontWeight::SEMIBOLD).text_color(theme::text()).child(gpui::text!(crate::model::HIDDEN_FILES))))
        .children(hidden.unread.clone().map(|why| {
            const TITLE: &str = "Could not list the hidden files";
            if !hidden.damaged {
                return review_notice(Tone::Fail, TITLE, why);
            }
            let armed = shell.delete_waits(HIDDEN_RESET);
            let reset = if hidden.busy.is_some() {
                ButtonSize::SMALL.busy("hidden-reset-busy", "Resetting…").role(gpui::Role::Label).aria_value("Resetting")
            } else {
                let button = if armed { ButtonSize::SMALL.danger(HIDDEN_RESET, "Reset") } else { ButtonSize::SMALL.button(HIDDEN_RESET, "Reset", false) };
                let effect = "Starts a new record. Every file stays hidden until you show it again.";
                let button = button.role(gpui::Role::Button).aria_label("Reset the record of shown files").aria_description(effect);
                let button = crate::ui::tipped_twice(button, armed, |s| s.delete_waits(HIDDEN_RESET), effect, "Press again to reset", cx);
                crate::controls::probe(button, || HIDDEN_RESET).on_click(cx.listener(|this, _, _, cx| this.press_hidden_reset(cx)))
            };
            // coop's own words name a command. Here the button does it.
            review_notice(Tone::Fail, TITLE, "The record of the files you showed is damaged, so boxes read none of them.").items_center().child(reset)
        }))
        .when(!rows.is_empty(), |d| {
            d.child(div().when(titled, |d| d.mt(px(theme::SPACE_4))).type_base().text_color(theme::muted()).child(gpui::text!("Their names look like secrets. Boxes read only the ones you show.")))
                .child(panel().mt(px(theme::SPACE_8)).bg(theme::bg()).flex().flex_col().children(rows))
        })
        .children(more.map(|more| div().mt(px(theme::SPACE_8)).flex().child(more)))
        .when(hidden.more > 0, |d| d.child(div().mt(px(theme::SPACE_8)).type_sm().text_color(theme::muted()).child(gpui::text!(format!("{} more are not listed", hidden.more)))))
        .children(hidden.failed.clone().map(|why| review_notice(Tone::Fail, "Nothing was saved", why).mt(px(theme::SPACE_12))))
}

/// The Git LFS files whose contents boxes do not get, each released on its own.
fn lfs_section(shell: &Shell, lfs: &crate::approve::lfs::LfsFiles, cx: &mut Context<Shell>) -> gpui::Stateful<Div> {
    const FOLD: &str = "git lfs files";
    const EFFECT: &str = "Gives new boxes the contents. You cannot take them back.";
    let open = shell.approval_folds.contains(FOLD);
    let (files, rest) = lfs.drawn(open, HIDDEN_ROWS);
    let rows: Vec<_> = files
        .iter()
        .enumerate()
        .map(|(i, file)| {
            let (id, name) = (("lfs-release", i), file.paths.first().unwrap_or(&file.hash));
            let button = if lfs.busy.as_ref() == Some(&file.hash) {
                ButtonSize::SMALL.busy(id, "Releasing…").role(gpui::Role::Label).aria_value("Releasing")
            } else if lfs.busy.is_some() {
                ButtonSize::SMALL.idle(id, "Release", "co:op is releasing another file").role(gpui::Role::Label).aria_value(format!("Release {name}, unavailable"))
            } else {
                // A box may send on what it reads, so a release takes a second press.
                let (key, hash) = (lfs_release_key(&file.hash), file.hash.clone());
                let (at, armed) = (key.clone(), shell.delete_waits(&key));
                let button = if armed { ButtonSize::SMALL.danger(id, "Release") } else { ButtonSize::SMALL.button(id, "Release", false) };
                let button = button.role(gpui::Role::Button).aria_label(format!("Release {name}")).aria_description(EFFECT);
                let button = crate::ui::tipped_twice(button, armed, move |s| s.delete_waits(&at), EFFECT, "Press again to give new boxes the contents", cx);
                crate::controls::probe(crate::controls::grants(button, key.clone()), move || key).on_click(cx.listener(move |this, e: &gpui::ClickEvent, _, cx| {
                    if e.click_count() == 1 {
                        this.press_lfs_release(&hash, cx);
                    }
                }))
            };
            let short: String = file.hash.chars().take(12).collect();
            div()
                .id(("lfs-file", i))
                .px(px(theme::SPACE_12))
                .py(px(theme::SPACE_8))
                .when(i > 0, |d| d.border_t_1().border_color(theme::rule()))
                .flex()
                .items_center()
                .gap(px(theme::SPACE_8))
                .child(
                    div()
                        .flex_1()
                        .min_w_0()
                        .flex()
                        .flex_col()
                        .children(file.paths.iter().map(|path| {
                            let key = format!("lfs-path {path}");
                            crate::controls::probe(div().child(crate::pieces::mono(path.clone()).type_base().text_color(theme::text()).whole()), move || key)
                        }))
                        .when(file.paths.is_empty(), |d| d.child(div().type_base().text_color(theme::muted()).child(gpui::text!(id = ("lfs-gone", i), "Not in the current commit"))))
                        .child(
                            div().flex().child(
                                div()
                                    .id(("lfs-hash", i))
                                    .type_sm()
                                    .text_color(theme::muted())
                                    .tipped(file.hash.clone())
                                    .child(gpui::text!(id = ("lfs-hash-text", i), format!("sha256 {short}"))),
                            ),
                        ),
                )
                .child(button)
        })
        .collect();
    let more = (rest > 0).then(|| {
        let label = if open { "Show fewer".to_string() } else { format!("Show {rest} more") };
        ButtonSize::SMALL.button("lfs-more", label.clone(), false).role(gpui::Role::Button).aria_label(label).aria_expanded(open).on_click(cx.listener(|this, _, _, cx| {
            if !this.approval_folds.remove(FOLD) {
                this.approval_folds.insert(FOLD.into());
            }
            cx.notify();
        }))
    });
    div()
        .id("lfs-files")
        .mt(px(theme::SPACE_24))
        .child(div().type_md().font_weight(FontWeight::SEMIBOLD).text_color(theme::text()).child(gpui::text!("Git LFS files")))
        .children(lfs.unread.clone().map(|why| review_notice(Tone::Fail, "Could not list the Git LFS files", why).mt(px(theme::SPACE_8))))
        .children(lfs.waiting.clone().map(|why| review_notice(Tone::Warn, "Git LFS files wait", why).mt(px(theme::SPACE_8))))
        .when(!rows.is_empty(), |d| {
            const WHY: &str = "An agent committed or saved pointers to these contents without having them. Boxes get only the pointers.";
            d.child(div().mt(px(if lfs.waiting.is_some() { theme::SPACE_12 } else { theme::SPACE_4 })).type_base().text_color(theme::muted()).child(gpui::text!(WHY)))
                .child(panel().mt(px(theme::SPACE_8)).bg(theme::bg()).flex().flex_col().children(rows))
        })
        .children(more.map(|more| div().mt(px(theme::SPACE_8)).flex().child(more)))
        .children(lfs.failed.clone().map(|why| review_notice(Tone::Fail, "Nothing was released", why).mt(px(theme::SPACE_12))))
}

/// Names the button that releases a Git LFS file: for a test, and for the first of its two presses.
fn lfs_release_key(hash: &str) -> String {
    format!("lfs-release {hash}")
}

/// Names the button that resets a damaged record, for a test and for the first of its two presses.
const HIDDEN_RESET: &str = "hidden-reset";

/// Names a hidden file's button: for a test, and for the first of its two presses.
fn hidden_file_key(path: &str, show: bool) -> String {
    format!("hidden-{} {path}", if show { "show" } else { "hide" })
}

/// The decision in one line: what a yes to this review allows.
fn asked_words(review: &crate::approve::Review, changed: &[crate::approve::Part]) -> String {
    let files = review.host_files.as_ref().filter(|f| !f.changes.is_empty());
    let parts: Vec<_> = changed.iter().filter(|p| p.rows.iter().any(|r| r.mark != '!') && !p.items().0.is_empty()).collect();
    let several = parts.len() + files.map_or(0, |f| file_groups(&f.changes).count());
    if several > 1 {
        return format!("Approve {several} groups of changes?");
    }
    if let Some(files) = files {
        if files.changes[0].session_update {
            return "Apply this session update here now?".into();
        }
        if files.changes[0].setup {
            return "Enable these hooks on this computer?".into();
        }
        let fork = &files.changes[0].rebase_fork;
        if fork.is_empty() && !files.changes[0].worker_task.is_empty() {
            return format!("Approve the changes for task {} here?", files.changes[0].worker_task);
        }
        if !fork.is_empty() {
            if !files.changes[0].worker_task.is_empty() {
                return format!("Approve the changes for task {} in fork {fork}?", files.changes[0].worker_task);
            }
            if files.changes[0].fork_review {
                return format!("Approve the review commits for fork {fork}?");
            }
            return format!("Approve the rebase of fork {fork}?");
        }
        return match files.changes[0].kind.as_str() {
            "" => "Let a box change these files?".into(),
            _ => format!("Use the new {}?", host_files_words(&files.changes[0]).0),
        };
    }
    let Some(part) = parts.first() else { return "Review project access".into() };
    let items = part.items().0;
    let all = |mark: char| items.iter().all(|i| i.head.mark == mark);
    let n = |one: &str, many: &str| if items.len() == 1 { format!("1 {one}") } else { format!("{} {many}", items.len()) };
    match part.title.as_str() {
        crate::approve::MODE_TITLE => "Change the network access?".into(),
        "Network rules" if all('+') => format!("Add {}?", n("network rule", "network rules")),
        "Network rules" if all('-') => format!("Remove {}?", n("network rule", "network rules")),
        "Network rules" => "Change network rules?".into(),
        "Secrets" if all('-') => format!("Stop using {}?", n("secret", "secrets")),
        "Secrets" if items.len() == 1 && items[0].details.iter().all(|d| d.mark == '+') => format!("Let agents use {}?", items[0].head.text),
        "Secrets" => format!("Change {}?", n("secret", "secrets")),
        "SSH" if all('-') => format!("Stop access to {}?", n("server", "servers")),
        "SSH" if all('+') && items.iter().all(|i| i.details.iter().all(|d| d.mark == ' ')) => format!("Let agents sign in to {}?", n("server", "servers")),
        "SSH" => "Change SSH access?".into(),
        "File access" => format!("Accept the risk for {}?", n("file", "files")),
        "Dependencies" => format!("Start {} with this one?", n("other project", "other projects")),
        "MCP servers" => format!("Use {}?", n("MCP server", "MCP servers")),
        "Project accounts" => "Use these accounts?".into(),
        "Private folders" => "Share these folders?".into(),
        "Service definitions" => format!("Accept {}?", n("changed service", "changed services")),
        title if title.starts_with("Rules to add") => format!("Let agents reach {}?", n("service", "services")),
        _ => "Review project access".into(),
    }
}

/// What a yes leaves as it is, folded to one line that sums it up. The network settings are in
/// here too: they can be changed, and are no part of the request.
fn same_part(shell: &Shell, settings: Option<Div>, mode: &str, same: &[crate::approve::Part], cx: &mut Context<Shell>) -> Div {
    let mut sum: Vec<String> = Vec::new();
    match mode {
        "" => {}
        "open" => sum.push("Open network".into()),
        "offline" => sum.push("Offline".into()),
        _ => sum.push("Filtered network".into()),
    }
    for part in same {
        let n = part.items().0.len();
        match part.title.as_str() {
            _ if n == 0 => {}
            "Network rules" => sum.push(if n == 1 { "1 network rule".into() } else { format!("{n} network rules") }),
            "Secrets" => sum.push(if n == 1 { "1 secret".into() } else { format!("{n} secrets") }),
            "SSH" => sum.push(if n == 1 { "1 server".into() } else { format!("{n} servers") }),
            _ => {}
        }
    }
    let open = shell.approval_same;
    let line = crate::controls::row(div().id("approval-same"))
        .role(gpui::Role::Button)
        .aria_label(format!("Stays the same. {}", sum.join(", ")))
        .aria_expanded(open);
    let line = line
        .tipped("The access this request does not change, and the network settings.")
        .h(px(theme::HEIGHT_REGULAR))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        .type_base()
        .text_color(theme::muted())
        .hover(|s| s.text_color(theme::text()))
        .child(icon(if open { Glyph::OpensBelow } else { Glyph::Right }, theme::ICON_SM, theme::muted()))
        .child("Stays the same")
        .child(div().flex_1())
        .child(div().min_w_0().type_sm().clipped(sum.join(" · ")))
        .on_click(cx.listener(|this, _, _, cx| {
            this.approval_same = !this.approval_same;
            cx.notify();
        }));
    div()
        .mt(px(theme::SPACE_24))
        .pt(px(theme::SPACE_8))
        .border_t_1()
        .border_color(theme::rule())
        .child(line)
        .when(open, |d| d.children(settings).children(same.iter().filter(|p| !p.rows.is_empty()).enumerate().map(|(i, p)| review_part_as(p, true).id(("review-same", i)))))
}

/// A review beside the page: its status and project, a close button, its headline, then its body
/// and the foot that answers it.
pub(super) fn review_frame(
    (label, color): (&'static str, gpui::Hsla),
    name: String,
    also: Option<gpui::Stateful<Div>>,
    close: gpui::Stateful<Div>,
    headline: String,
    body: impl IntoElement,
    foot: Option<Div>,
) -> Div {
    div()
        .w(px(PANEL_WIDTH))
        .h_full()
        .flex()
        .flex_col()
        .bg(theme::rail())
        .border_l_1()
        .border_color(theme::rule())
        .occlude()
        .child(side_panel_head(
            Some((label, color)),
            Some(
                div()
                    .flex()
                    .items_center()
                    .gap(px(theme::SPACE_8))
                    .child(gpui::text!(name))
                    // A worktree's request is its own, apart from its repository's.
                    .when_some(also, |d, also| d.child(dot_sep()).child(also)),
            ),
            div().id("review-title").role(gpui::Role::Label).aria_value(format!("{label}. {headline}")).child(headline),
            close.role(gpui::Role::Button).aria_label("Close review"),
        ))
        .child(body)
        .children(foot)
}

fn change_count(sign: &str, n: usize, color: gpui::Hsla) -> Option<Div> {
    (n > 0)
        .then(|| num(format!("{sign}{n}")).type_sm().font_weight(FontWeight::SEMIBOLD).text_color(color))
}

/// The side panel for a project whose file asks for access you have not approved. It reads the
/// review with `coop approve --json` and shows each section, with added and removed rows as a diff.
/// Approve saves that review by its digest, so what is approved is exactly what is shown. Until
/// coop has answered, the panel shows the change `coop net` reports.
/// The project services coop offers a rule for with no known port: a port field for each and Add
/// this rule, which asks coop to add the service's rule on that port to the project file. The
/// review is read again after it, and lists the rule waiting for approval.
fn service_ports(shell: &Shell, labels: &[String], cx: &mut Context<Shell>) -> Div {
    let busy = shell.service_adding.clone();
    div()
        .mt(px(theme::SPACE_16))
        .child(div().type_sm().font_weight(FontWeight::SEMIBOLD).text_color(theme::muted()).child("Services with no known port"))
        .child(panel().mt(px(theme::SPACE_8)).p(px(theme::SPACE_12)).bg(theme::bg()).flex().flex_col().gap(px(theme::SPACE_12)).children(
            labels.iter().map(|label| {
                let field = shell.service_port(label, cx);
                let typed = field.read(cx).text();
                let id = SharedString::from(format!("service-add-{label}"));
                let button = match (&busy, crate::net_rule::Draft::service(label).and_then(|d| d.text(&typed))) {
                    (Some(adding), _) if adding == label => ButtonSize::REGULAR.busy(id, "Adding…"),
                    (Some(_), _) => ButtonSize::REGULAR.idle(id, "Add this rule", "co:op is adding another rule"),
                    (None, None) if typed.is_empty() => ButtonSize::REGULAR.idle(id, "Add this rule", "Type the port this service listens on"),
                    (None, None) => ButtonSize::REGULAR.idle(id, "Add this rule", "Type a port from 1 to 65535"),
                    (None, Some(_)) => {
                        let label = label.clone();
                        ButtonSize::REGULAR.button(id, "Add this rule", false)
                            .track_scroll(&shell.scroll(&format!("service-add-{label}")).handle)
                            .tipped("Adds this rule to the project file. Nothing is allowed until you approve it.")
                            .on_click(cx.listener(move |this, _, _, cx| this.add_service_rule(&label, cx)))
                    }
                };
                let refused = shell.service_refused.as_ref().filter(|(l, _)| l == label).map(|(_, why)| why.clone());
                div()
                    .flex()
                    .flex_col()
                    .gap(px(theme::SPACE_8))
                    .child(
                        div()
                            .flex()
                            .items_center()
                            .gap(px(theme::SPACE_8))
                            .child(
                                div()
                                    .flex_1()
                                    .min_w_0()
                                    .flex()
                                    .type_base()
                                    .text_color(theme::text())
                                    .child(div().flex_none().child("service\u{a0}"))
                                    .child(div().min_w_0().font_family(MONO).type_sm().line_height(px(theme::LINE_BASE)).clipped(label.clone())), // shares the line box of the word before it
                            )
                            .child(crate::controls::text_field(&field).w(px(96.)).type_md().font_family(MONO))
                            .child(button),
                    )
                    .children(refused.map(|why| review_notice(Tone::Warn, "The rule was not added", why)))
            }),
        ))
}

/// Whether the window has room for the page and a side panel next to each other.
pub fn panel_fits(window: &Window) -> bool {
    f32::from(window.viewport_size().width) - RAIL - 56. >= PANEL_WIDTH + 630.
}

/// Whether the Network page has one of its side panels open, without building it.
pub fn has_side_panel(shell: &Shell, w: &World) -> bool {
    // Beside Blocked activity, only the blocked panel its Create rule… opens.
    if shell.activity.open {
        return shell.blocked.is_some();
    }
    approval_open(shell, w) || shell.blocked.is_some() || shell.record.is_some() || shell.secret_form.is_some() || shell.secret_add.is_some() || shell.login.is_some() || shell.loadout.panel()
}

/// Why the panel's settings cannot be changed now, shown on hover, or None while they can.
fn settings_lock(review: &crate::approve::Review) -> Option<&'static str> {
    if review.needs_terminal.is_some() {
        return Some("Only the console can answer this review, so this panel cannot save a change.");
    }
    // Refused: what is shown is the last review read, which nothing here may save or approve.
    if review.done == Some(false) {
        return Some("co:op saved nothing. Review again to change the settings");
    }
    match (review.answered.is_empty(), review.question.is_some()) {
        (true, _) => None,
        (false, true) => Some("Answer the question below first"),
        (false, false) => Some("co:op is saving the approval"),
    }
}

pub fn approval_panel(shell: &Shell, w: &World, cx: &mut Context<Shell>) -> Option<Div> {
    if !approval_open(shell, w) {
        return None;
    }
    let mut name = shell.approval.clone()?;
    let mut review = shell.approve.as_ref().filter(|s| s.project == name).map(|s| s.review()).unwrap_or_default();
    // Beside the Loadout page the panel closes itself once the approved project was read again:
    // until then it stays as it was while coop saved the yes.
    if shell.approval_here {
        let mut kept = shell.approval_kept.borrow_mut();
        if review.done == Some(true) {
            match kept.as_ref().filter(|(of, _)| *of == name) {
                Some((_, was)) => review = was.clone(),
                None => {
                    review.done = None;
                    review.after.clear();
                    review.settings = shell.approve.as_ref().and_then(|s| s.shown_settings());
                }
            }
        } else if review.loaded && review.done.is_none() {
            *kept = Some((name.clone(), review.clone()));
        } else if let Some((of, was)) = kept.as_ref().filter(|_| !review.loaded) {
            // The next project's review is still being read: the one just approved stays.
            name = of.clone();
            review = was.clone();
        }
    }
    if shell.approval_hidden {
        return hidden_files_panel(shell, w, name, &review, cx);
    }
    // The access is saved and files came in meanwhile: they are a request of their own, asked below
    // what was just saved.
    if review.done == Some(true) && !shell.approval_here && review.host_files.as_ref().is_some_and(|f| !f.changes.is_empty()) {
        review.done = None;
        review.settled = true;
        review.question = None;
        review.answered.clear();
        review.parts.clear();
        review.earlier.extend(review.after.pop());
    }
    let project = w.project(&name)?;
    // No policy when coop net could not be read: MCP servers or dependencies can still wait.
    // A fork's review is its own: nothing the project's status says about the project's request.
    let fork = shell.approval_fork.as_ref().map(|(fork, _)| fork.clone());
    let policy = project.policy.as_ref().filter(|_| fork.is_none());
    let pending = policy.and_then(|p| p.pending.as_ref());
    // The mode the settings row shows until coop approve has printed the project's settings.
    let mut reading = None;
    if let Some((policy, pending)) = policy.zip(pending).filter(|_| !review.loaded) {
        // coop approve has not printed yet. Draw what coop net already reported in the layout
        // coop approve uses, so the panel does not change shape when the full review arrives.
        use crate::approve::{Part, Row};
        let row = |mark: char, r: &Rule| Row { mark, depth: 0, text: crate::approve::destination_line(&r.host, &r.ports, &r.proto) };
        let mode = if pending.requested_mode.is_empty() { pending.mode.as_str() } else { pending.requested_mode.as_str() };
        reading = Some(if mode.is_empty() { "filtered" } else { mode });
        let gone = |r: &Rule| pending.remove.iter().any(|x| x.same_destination(r));
        let mut rows: Vec<Row> = policy.rules.iter().filter(|r| !r.pending && !gone(r)).map(|r| row(' ', r)).collect();
        rows.extend(pending.add.iter().map(|r| row('+', r)));
        rows.extend(pending.remove.iter().map(|r| row('-', r)));
        if !rows.is_empty() {
            review.parts.push(Part { title: "Network rules".into(), legend: String::new(), rows });
        }
    }
    // A settled review has nothing to ask, so the panel shows what is approved now, as coop net
    // and coop's secret review report it: the sites, each agent's provider, and the secrets.
    let mut current: Vec<crate::approve::Part> = Vec::new();
    if let Some(policy) = policy.filter(|_| review.settled && review.parts.iter().all(|p| p.rows.is_empty())) {
        use crate::approve::{Part, Row};
        let line = |r: &Rule| crate::approve::destination_line(&r.host, &r.ports, &r.proto);
        let filtered = review.settings.as_ref().is_some_and(|s| s.mode == "filtered");
        let approved = || policy.rules.iter().filter(|r| !r.pending);
        if filtered {
            let rows: Vec<Row> = approved().filter(|r| r.agent.is_empty()).map(|r| Row { mark: ' ', depth: 0, text: line(r) }).collect();
            if !rows.is_empty() {
                current.push(Part { title: "Sites agents can reach".into(), legend: String::new(), rows });
            }
            let mut agents: Vec<&str> = approved().filter(|r| !r.agent.is_empty()).map(|r| r.agent.as_str()).collect();
            agents.sort();
            agents.dedup();
            let mut rows = Vec::new();
            for agent in agents {
                rows.push(Row { mark: ' ', depth: 0, text: agent.to_string() });
                rows.extend(approved().filter(|r| r.agent == agent).map(|r| Row { mark: ' ', depth: 1, text: line(r) }));
            }
            if !rows.is_empty() {
                current.push(Part { title: "Each agent’s own provider".into(), legend: String::new(), rows });
            }
        }
        let mut rows = Vec::new();
        for entry in project.secrets.iter().flat_map(|s| s.entries.iter()).filter(|e| e.approved) {
            rows.push(Row { mark: ' ', depth: 0, text: entry.name.clone() });
            rows.extend(entry.lines.iter().map(|l| Row { mark: ' ', depth: 1, text: l.clone() }));
        }
        if !rows.is_empty() {
            current.push(Part { title: "Secrets".into(), legend: String::new(), rows });
        }
    }
    let preview = review.settings_preview();
    // Proposed files take no buttons of their own: the foot's two answer them, with the access when
    // that waits too. Only a review the console must answer leaves the files theirs.
    let personal = review.host_files.as_ref().filter(|f| !f.changes.is_empty() && preview.is_none());
    let first_question = review.question.is_some() && review.answered.is_empty() && !review.asks && review.needs_terminal.is_none();
    let files_below = personal.is_some() && review.done.is_none() && (first_question || review.settled);
    // Files a box proposes to change on this computer wait, and nothing else does.
    let files_wait = review.host_files.as_ref().is_some_and(|f| !f.changes.is_empty()) && review.settled && preview.is_none() && review.done.is_none();
    // Files shown to boxes that changed since wait beside a request, and in a fork's review, which is
    // the only place that answers for its files. The project's settings leave them to their own panel.
    let hidden_waits = review.hidden_files.waiting() > 0 && preview.is_none() && !shell.approval_files;
    let only_hidden_waits = hidden_waits && review.settled && !files_wait && review.done.is_none();
    let hidden = (hidden_waits && (fork.is_some() || !only_hidden_waits)).then_some(&review.hidden_files);
    let only_hidden_waits = only_hidden_waits && fork.is_some();
    // While a request waits, what it changes comes first and the rest is folded below it.
    let asking = preview.is_none() && !(review.settled && !files_wait) && (review.loaded || !review.parts.is_empty()) && !review.unread;
    let why = review.parts.iter().find(|p| asking && p.title == crate::approve::WHY_TITLE).map(|p| p.rows.iter().map(|r| r.text.clone()).collect::<Vec<_>>().join(" "));
    let (mut changed, mut same): (Vec<_>, Vec<_>) =
        if asking { review.parts.iter().filter(|p| p.title != crate::approve::WHY_TITLE).map(|p| p.split()).unzip() } else { (review.parts.clone(), Vec::new()) };
    if files_wait {
        same.append(&mut current);
    }
    if let Some(mode) = review.first_mode.as_ref().filter(|_| asking) {
        let rows = vec![crate::approve::Row { mark: '+', depth: 0, text: mode.trim_end_matches('.').to_string() }];
        changed.retain(|p| p.title != crate::approve::MODE_TITLE);
        same.retain(|p| p.title != crate::approve::MODE_TITLE);
        changed.insert(0, crate::approve::Part { title: crate::approve::MODE_TITLE.into(), legend: String::new(), rows });
    }
    // One section needs no title: the headline is already about it.
    let alone = asking && fork.is_none() && review.done.is_none() && !review.service_rules && changed.iter().filter(|p| !p.rows.is_empty()).count() + review.host_files.as_ref().map_or(0, |f| file_groups(&f.changes).count()) == 1;
    let headline = if let Some(fork) = fork.as_ref().filter(|_| only_hidden_waits) {
        format!("{} · {fork}", crate::model::HIDDEN_FILES)
    } else if let Some(fork) = &fork {
        format!("Network access · {fork}")
    } else if review.settings.as_ref().is_none_or(|s| !s.changed()) && asking && review.done.is_none() && (files_wait || !review.service_rules) && (personal.is_some() || changed.iter().any(|p| !p.rows.is_empty())) {
        asked_words(&review, &changed)
    } else if shell.approval_files && review.settled {
        "File access".into()
    } else if review.service_rules {
        "Services need network rules".into()
    } else if preview.is_some() || review.settled || review.working.is_some() || review.done.is_some() {
        "Network settings".into()
    } else if review.loaded || pending.is_some_and(|p| !p.refused) {
        "Review project access".into()
    } else {
        pending
            .map(|p| p.headline.clone())
            .or_else(|| project.unapproved_words().filter(|_| project.waits_on_network()).map(|(headline, _)| headline))
            .unwrap_or_else(|| "Network settings".into())
    };
    // The person's no to the review itself, not a later question about host keys.
    let declined = review.answered.first().is_some_and(|(_, yes)| !yes);
    let (label, color) = match review.done {
        Some(true) => ("Approved", theme::success()),
        Some(false) if declined => ("Declined", theme::muted()),
        Some(false) => ("Not approved", theme::danger()),
        _ if preview.is_some() => ("Preview", theme::cyan()),
        _ if files_wait || only_hidden_waits => ("Needs approval", theme::attention()),
        _ if review.settled || review.working.is_some() => ("Project", theme::muted()),
        _ if !review.loaded && pending.is_some_and(|p| p.refused) => ("Cannot start", theme::danger()),
        _ if !review.loaded => ("Reading settings", theme::muted()),
        _ => ("Needs approval", theme::attention()),
    };

    let mode = review.settings.as_ref().map(|s| s.mode.clone()).or(reading.map(str::to_string)).unwrap_or_default();
    let mut settings = match (&review.settings, reading) {
        (Some(settings), _) => Some(network_settings(&settings.mode, settings.services, settings_lock(&review), cx)),
        (None, Some(mode)) => Some(network_settings(mode, false, Some("Reading the project’s settings"), cx)),
        (None, None) => None,
    };
    let body = div()
        .id("approval-body")
        .flex_1()
        .min_h_0()
        .overflow_y_scroll()
        .px(px(theme::SPACE_20))
        .pb(px(theme::SPACE_20))
        .children(why.map(|why| div().mt(px(theme::SPACE_16)).type_base().text_color(theme::muted()).child(gpui::text!(why))))
        .children((!asking).then(|| settings.take()).flatten())
        .children(preview.filter(|s| s.changed()).map(settings_preview))
        .children(changed.iter().filter(|p| !p.rows.is_empty()).enumerate().map(|(i, p)| review_part_as(p, !alone).id(("review-change", i))))
        .children(hidden.map(|hidden| hidden_files_section(shell, hidden, !only_hidden_waits, cx)))
        .children(current.iter().enumerate().map(|(i, p)| review_part_as(p, true).id(("review-current", i))))
        .children(review.host_files.as_ref().filter(|_| preview.is_none()).map(|files| host_files_section(shell, files, files_below, !alone, cx)))
        .when(review.unread, |d| d.child(empty_state(Glyph::Network, "Could not read the review", "").id("review-unread").role(gpui::Role::Label).aria_value("Could not read the review").py(px(theme::SPACE_32))))
        .when(!review.port_services.is_empty() && review.done.is_none(), |d| d.child(service_ports(shell, &review.port_services, cx)))
        .when(asking && (settings.is_some() || same.iter().any(|p| !p.rows.is_empty())), |d| d.child(same_part(shell, settings.take(), if review.first_mode.is_some() { "" } else { &mode }, &same, cx)))
        .scrolled(&shell.scroll("approval-body"));

    let foot =
        div().flex_none().min_h(px(60.)).px(px(theme::SPACE_20)).py(px(theme::SPACE_16)).flex().flex_col().gap(px(theme::SPACE_12)).border_t_1().border_color(theme::rule());
    let said = |text: String, color: gpui::Hsla| div().type_md().text_color(color).child(gpui::text!(text));
    // What this panel already saved, when that left another review to answer: a ⚠ is what the save
    // left out, such as an SSH host with no key.
    let foot = foot.children(review.earlier.iter().enumerate().map(|(i, line)| {
        let (mark, color) = if line.starts_with('⚠') { (Glyph::Warning, theme::warning()) } else { (Glyph::Ticked, theme::success()) };
        div()
            .id(("review-earlier", i))
            .flex()
            .items_start()
            .gap(px(theme::SPACE_8))
            .child(first_line_mark(theme::LINE_MD, icon(mark, theme::ICON_MD, color)))
            .child(said(line.trim_start_matches(['✓', '⚠']).trim().to_string(), color))
    }));
    // The files' own result, once nothing else is being saved.
    let files_said = review.host_files.as_ref().filter(|f| f.ok == Some(true) && f.busy.is_none() && (review.settled || review.done == Some(true))).and_then(|f| f.after.first().cloned());
    let foot = foot.children(files_said.clone().map(|line| {
        let saved = line.contains("applied") && !line.contains("not applied");
        let color = if saved { theme::success() } else { theme::muted() };
        div().id("review-files-result").flex().items_start().gap(px(theme::SPACE_8)).when(saved, |d| d.child(first_line_mark(theme::LINE_MD, icon(Glyph::Ticked, theme::ICON_MD, color)))).child(said(line, color))
    }));
    // A settled review with nothing saved earlier has nothing to say below the settings: no foot.
    let quiet = !files_below && files_said.is_none() && preview.is_none() && review.question.is_none() && review.done.is_none() && review.settled && review.earlier.is_empty();
    let foot = match (preview, &review.question, review.done) {
        (Some(_), _, _) if let Some(working) = review.working => {
            foot.child(div().flex().justify_end().child(review_busy("save-settings", working)))
        }
        (Some(edit), _, _) => {
            let approval = edit.approval_digest();
            let cancel = review_button("cancel-settings", "Cancel", false).on_click(cx.listener(|this, _, _, cx| this.review_approval(cx)));
            let save = |id: &'static str, label: &'static str, primary: bool, approve: Option<&str>| {
                let digest = edit.digest.clone();
                let approve = approve.map(str::to_owned);
                review_button(id, label, primary).on_click(cx.listener(move |this, e: &gpui::ClickEvent, _, cx| {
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
                    .gap(px(theme::SPACE_8))
                    .when(approval.is_some(), |d| d.child(save("save-only", "Save only", false, None)))
                    .child(div().flex_1())
                    .child(cancel)
                    .child(if approval.is_some() {
                        review_hint(
                            crate::controls::grants(save("save-settings", "Save and approve", true, approval), "save-settings"),
                            "Saves the file and approves this mode for new runs and running editor sessions.",
                        )
                    } else {
                        save("save-settings", "Save settings", true, None)
                    }),
            )
        }
        // Only the files wait, or the answer to them and to the access is on its way.
        _ if let Some(files) = personal.filter(|f| files_below && (review.settled || f.busy.is_some() || f.moved)) => foot.child(host_files_buttons(files, cx)),
        (_, None, None) if review.settled => foot,
        // No rule coop can add: the person edits the project's file, or turns the services off.
        (_, None, None) if !review.by_hand.is_empty() => {
            let project = name.clone();
            foot.child(review_notice(Tone::Warn, "co:op cannot add a rule for this", review.by_hand.join(" "))).child(
                div()
                    .flex()
                    .items_center()
                    .gap(px(theme::SPACE_8))
                    .child(div().flex_1())
                    .child(
                        review_button("approval-again", "Review again", false)
                            .on_click(cx.listener(|this, _, _, cx| this.review_approval(cx))),
                    )
                    .child(
                        review_button("approval-edit", "Open project.yaml", true)
                            .tipped(format!("Opens {} in {}.", crate::approve::PROJECT_FILE, crate::live::editor_name()))
                            .on_click(cx.listener(move |this, _, _, cx| this.edit_project_file(&project, cx))),
                    ),
            )
        }
        // Only a terminal can answer this review (coop names it in needs_terminal, such as a path
        // JSON cannot carry): coop's reason, and coop approve in the console.
        (_, None, None) if let Some(why) = &review.needs_terminal => {
            let project = name.clone();
            foot.child(review_notice(Tone::Warn, "Only the console can answer this review", why.clone())).child(
                div().flex().items_center().gap(px(theme::SPACE_8)).child(div().flex_1()).child(
                    crate::controls::probe(crate::controls::grants(review_button("approval-console", "Answer in the console", true), "approval-console"), || "approval console")
                        .tipped("Runs coop approve in the console below, where it asks its questions.")
                        .on_click(cx.listener(move |this, _, _, cx| this.approve_in_console(&project, cx))),
                ),
            )
        }
        // The review's own question is not repeated: the two buttons are the answer to it. A question
        // after the yes, such as whether to trust a server's host keys, is shown above them.
        (_, Some(question), _) => {
            let first = review.answered.is_empty() && !review.asks;
            // Each follow-up has its own accessibility controls. A stale press
            // of the previous answer must not answer a different question.
            foot.children((!first).then(|| said(question.clone(), theme::text()))).child(
                div()
                    .id(("review-question", review.answered.len()))
                    .flex()
                    .items_center()
                    .gap(px(theme::SPACE_8))
                    .child(div().flex_1())
                    .child(
                        review_button("approval-no", if first { "Decline" } else { "No" }, false)
                            .when(first, |d| {
                                review_hint(d, "Approves nothing and takes the new network rules and the new secrets out of the project file, so agents run with what was approved before.")
                            })
                            .on_click(cx.listener(move |this, e: &gpui::ClickEvent, _, cx| this.answer_review_click(e, false, cx))),
                    )
                    .child(
                        crate::controls::grants(review_button("approval-yes", if first { review.yes } else { "Yes" }, true), "approval-yes")
                            .on_click(cx.listener(move |this, e: &gpui::ClickEvent, _, cx| this.answer_review_click(e, true, cx))),
                    ),
            )
        }
        (_, None, Some(true)) => {
            foot.child(div().flex().items_start().gap(px(theme::SPACE_8)).child(first_line_mark(theme::LINE_MD, icon(Glyph::Ticked, theme::ICON_MD, theme::success()))).child(said(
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
                    .child({
                        let lines: Vec<&str> = review
                            .after
                            .iter()
                            .chain(
                                review
                                    .parts
                                    .iter()
                                    .filter(|_| review.answered.is_empty() && review.after.is_empty())
                                    .flat_map(|p| p.rows.iter().map(|r| &r.text)),
                            )
                            .map(|l| l.trim_start_matches('✗').trim())
                            .collect();
                        if declined {
                            use crate::ui::blocked::Undo;
                            match shell.declined.as_ref().map(|r| &r.undo) {
                                Some(Undo::Removing) => review_notice(Tone::Info, "Nothing was approved", "Removing the new rules from the project file…"),
                                Some(Undo::Failed(why)) => review_notice(Tone::Warn, "Nothing was approved", format!("The request still waits. {why}")),
                                _ => review_notice(Tone::Info, "Nothing was approved", "What you reviewed is still in the project’s files and still waits for approval."),
                            }
                        } else {
                            review_notice(Tone::Fail, "co:op saved nothing", lines.join("\n"))
                        }
                    })
                    .scrolled(&shell.scroll(&format!("approval-refused-{name}-{headline}"))),
            )
            .child(
                div()
                    .flex()
                    .items_center()
                    .gap(px(theme::SPACE_8))
                    .child(div().flex_1())
                    .child(
                        review_button("approval-again", "Review again", false)
                            .on_click(cx.listener(|this, _, _, cx| this.review_approval(cx))),
                    ),
            ),
        // The review's buttons in their place while coop reads it, and while it saves the yes.
        (_, None, None) => {
            let reading = review.answered.is_empty();
            let why = if reading { "Reading the request" } else { "co:op is saving the approval" };
            foot.children(review.working.map(|working| said(working.into(), theme::muted())))
                .children(review.after.iter().enumerate().map(|(i, l)| said(l.clone(), theme::body()).id(("review-after", i))))
                .child(
                    div()
                        .flex()
                        .items_center()
                        .gap(px(theme::SPACE_8))
                        .child(div().flex_1())
                        .child(review_idle("approval-no", "Decline", why))
                        .child(if reading {
                            review_idle("approval-yes", if review.yes.is_empty() { "Approve" } else { review.yes }, why)
                        } else {
                            review_busy("approval-yes", "Approving…")
                        }),
                )
        }
    };

    let worktree = main_of(w, &name).map(|m| {
        let label = format!("worktree of {}", m.name);
        div().min_w_0().type_base().text_color(theme::muted()).clipped(label.clone()).id("review-worktree").role(gpui::Role::Label).aria_value(label)
    });
    let close = icon_button("close-approval", Glyph::Close, "Closes the panel. The request keeps waiting.").on_click(cx.listener(|this, _, _, cx| this.close_approval(cx)));
    Some(review_frame((label, color), name, worktree, close, headline, body, (!quiet).then_some(foot)))
}

/// The same file rows as a host review, with an independent build decision.
pub fn box_review_panel(shell: &Shell, cx: &mut Context<Shell>) -> Option<Div> {
    let review = shell.build_review.as_ref()?;
    let close = icon_button("close-build", Glyph::Close, "Close review").on_click(cx.listener(|this, _, _, cx| {
        this.build_review = None;
        cx.notify();
    }));
    let mut body = div().id("build-files").flex_1().min_h_0().overflow_y_scroll().px(px(theme::SPACE_20)).pb(px(theme::SPACE_20));
    let mut foot = div()
        .flex_none()
        .px(px(theme::SPACE_20))
        .py(px(theme::SPACE_16))
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_12))
        .border_t_1()
        .border_color(theme::rule());
    let buttons = div().flex().items_center().gap(px(theme::SPACE_8));
    let label = if let Some(error) = &review.error {
        body = body.child(review_notice(Tone::Fail, "Could not review this build", error.clone()));
        foot = foot.child(
            buttons
                .when_some(review.output.clone(), |d, output| {
                    d.child(review_button("build-output", "Show output", false).on_click(cx.listener(move |this, _, _, cx| {
                        this.build_review = None;
                        this.consoles.push(output.clone());
                        this.show_console(output.clone(), cx);
                    })))
                })
                .child(div().flex_1())
                .child(
                    review_button("build-retry", "Review again", true)
                        .on_click(cx.listener(|this, _, _, cx| this.refresh_box_review(false, cx))),
                ),
        );
        ("Build paused", theme::warning())
    } else if let Some(files) = &review.files {
        if review.changed {
            body = body.child(review_notice(Tone::Info, "Build inputs changed", "Review the updated files before building."));
        }
        let long = files.changes.len() > 6 || files.changes.iter().map(|f| f.rows.len()).sum::<usize>() > 200;
        body = body.children(files.changes.iter().enumerate().map(|(i, f)| file_change(shell, i, f, long && i > 0, cx)));
        if files.external {
            let detail = if files.more > 0 {
                format!("{} more entries. Open the saved folder to review all inputs.", files.more)
            } else {
                "Open the saved folder to review files without a preview.".into()
            };
            body = body.child(div().mt(px(theme::SPACE_12)).child(review_notice(
                Tone::Warn,
                detail,
                "Press ⇧⌘. in Finder to show hidden files.",
            )));
        }
        let id = review.id.clone();
        let approve = if review.submitting {
            review_busy("build-yes", "Checking files…")
        } else if files.external && !review.opened {
            review_idle("build-yes", "Approve & build", "Review the saved files first.")
        } else {
            crate::controls::grants(review_button("build-yes", "Approve & build", true), "build-yes")
                .on_click(cx.listener(move |this, click: &gpui::ClickEvent, _, cx| this.answer_build_click(click, &id, cx)))
        };
        let show = review_button("build-show", "Show files", false)
            .tipped("Opens the saved folder. Press ⇧⌘. in Finder to show hidden files.")
            .on_click(cx.listener(|this, _, _, cx| this.show_build_files(cx)));
        foot = foot
            .child(
                div()
                    .flex()
                    .items_start()
                    .gap(px(theme::SPACE_8))
                    .child(first_line_mark(theme::LINE_MD, icon(Glyph::Network, theme::ICON_SM, theme::attention())))
                    .child(div().type_md().text_color(theme::body()).child("Builds run with open network access.")),
            )
            .child(buttons.child(show).child(div().flex_1()).child(approve));
        ("Needs approval", theme::attention())
    } else {
        body = body.child(shell.loading_state("Reading build files…"));
        ("Reading", theme::cyan())
    };
    Some(review_frame(
        label,
        review.project.clone(),
        None,
        close,
        "Review box build".into(),
        body.scrolled(&shell.scroll("build-files")),
        (review.files.is_some() || review.error.is_some()).then_some(foot),
    ))
}

/// Whether Start services has a review to show beside the Boxes page: once coop has said what the
/// start needs, or that reading it downloads a service image, which can take minutes. While it
/// reads, the group's row says so; a start that asks nothing and downloads nothing never opens it.
pub fn services_panel_open(shell: &Shell) -> bool {
    shell.start_review.as_ref().is_some_and(|s| !s.reading_quietly())
}

/// The approved `uses:` dependencies a start starts first: each one's name, its folder (in full on
/// hover) and its ports. Every value is coop's output, drawn as plain text; nothing here is asked.
fn also_starts(uses: &[crate::start::StartUse]) -> Option<Div> {
    if uses.is_empty() {
        return None;
    }
    let row = |(i, u): (usize, &crate::start::StartUse)| {
        let folder = crate::onboard::tilde(std::path::Path::new(&u.path));
        let ports = match u.ports.as_slice() {
            [] => String::new(),
            [one] => format!("port {one}"),
            many => format!("ports {}", many.iter().map(u64::to_string).collect::<Vec<_>>().join(", ")),
        };
        div()
            .id(("also-starts", i))
            .role(gpui::Role::Label)
            .aria_value(format!("Also starts {} in {} {ports}", u.name, u.path))
            .min_h(px(theme::HEIGHT_REGULAR))
            .py(px(theme::SPACE_4))
            // In line with the text of `review_row`, past its 10-point mark column.
            .pl(px(8. + 10. + theme::SPACE_8))
            .pr(px(theme::SPACE_8))
            .flex()
            .items_start()
            .gap(px(theme::SPACE_8))
            .type_md()
            .child(div().flex_none().max_w(px(140.)).text_color(theme::text()).clipped(u.name.clone()))
            .child(
                div()
                    .flex_1()
                    .min_w_0()
                    .font_family(MONO)
                    .type_sm()
                    .line_height(px(theme::line_beside(MONO, theme::TEXT_SM, (theme::SANS, theme::TEXT_MD, theme::LINE_MD)))) // shares the name's baseline
                    .text_color(theme::muted())
                    .clipped_path_as(folder, u.path.clone()),
            )
            .when(!ports.is_empty(), |d| d.child(div().flex_none().text_color(theme::muted()).child(ports)))
    };
    let title = section_label("Also starts", None);
    let rows = panel().mt(px(theme::SPACE_8)).p(px(theme::SPACE_6)).bg(theme::bg()).flex().flex_col().gap(px(theme::SPACE_2)).children(uses.iter().enumerate().map(row));
    Some(div().mt(px(theme::SPACE_16)).child(title).child(rows))
}

/// `coop up`'s review beside the Boxes page, opened by Start services. Its yes starts the services
/// by the review's digest in the console, which asks nothing; see `start.rs`.
pub fn services_panel(shell: &Shell, cx: &mut Context<Shell>) -> Option<Div> {
    if !services_panel_open(shell) {
        return None;
    }
    let session = shell.start_review.as_ref()?;
    let name = session.project.clone();
    let review = session.review();
    let access = session.waits_for_access();
    let downloading = session.downloading();
    let (label, color) = match review.done {
        _ if access => ("Needs approval", theme::attention()),
        Some(true) => ("Started", theme::success()),
        Some(false) => ("Not started", theme::danger()),
        None if review.question.is_some() || review.needs_terminal.is_some() => ("Needs approval", theme::attention()),
        None if downloading.is_some() => ("Reading", theme::cyan()),
        None => ("Starting", theme::cyan()),
    };
    let body = div()
        .id("services-body")
        .flex_1()
        .min_h_0()
        .overflow_y_scroll()
        .px(px(theme::SPACE_20))
        .pb(px(theme::SPACE_20))
        .children(review.parts.iter().filter(|p| !p.rows.is_empty()).enumerate().map(|(i, p)| review_part_as(p, true).id(("review-services", i))))
        .children(also_starts(&session.start_uses()))
        .scrolled(&shell.scroll("services-body"));
    let said = |text: String, color: gpui::Hsla| div().type_md().text_color(color).child(gpui::text!(text));
    let buttons = || div().flex().items_center().gap(px(theme::SPACE_8)).child(div().flex_1());
    let foot =
        div().flex_none().min_h(px(60.)).px(px(theme::SPACE_20)).py(px(theme::SPACE_16)).flex().flex_col().gap(px(theme::SPACE_12)).border_t_1().border_color(theme::rule());
    let foot = match (&review.question, review.done) {
        // The access notice and its button lead the body, so there is no foot.
        _ if access => div(),
        // Only a terminal can answer this review: coop's reason, and coop up in the console.
        (None, None) if let Some(why) = &review.needs_terminal => {
            let project = name.clone();
            foot.child(review_notice(Tone::Warn, "Only the console can answer this review", why.clone())).child(
                buttons().child(
                    review_button("services-console", "Answer in the console", true)
                        .tipped("Runs coop up in the console below, where it asks its questions.")
                        .on_click(cx.listener(move |this, _, _, cx| this.services_in_console(&project, cx))),
                ),
            )
        }
        // coop's question, in its words, and the two answers to it.
        (Some(question), _) => foot.child(said(question.clone(), theme::text())).child(
            buttons()
                .child(
                    review_button("services-no", "Decline", false)
                        .on_click(cx.listener(|this, e: &gpui::ClickEvent, _, cx| this.answer_services_click(e, false, cx))),
                )
                .child(
                    crate::controls::grants(review_button("services-yes", "Approve", true), "services-yes")
                        .on_click(cx.listener(|this, e: &gpui::ClickEvent, _, cx| this.answer_services_click(e, true, cx))),
                ),
        ),
        // A no, a review coop could not print, or coop's refusal of the start, which the session
        // keeps in the app's words only (never console text): the reason and a fresh review. A
        // command coop names as the next step is the button's to run, so it is not shown.
        (None, Some(false)) => {
            let title = review.after.first().cloned().unwrap_or_else(|| crate::start::NOT_STARTED.into());
            let detail: Vec<&str> =
                review.after.iter().skip(1).map(String::as_str).filter(|l| !l.contains("coop ")).collect();
            foot.child(review_notice(Tone::Warn, title, detail.join(" "))).child(
                buttons().child(
                    review_button("services-again", "Review again", false)
                        .on_click(cx.listener(|this, _, _, cx| this.review_services(cx))),
                ),
            )
        }
        // coop downloads a service image to read the review: which one, in place of a bare spinner.
        _ if let Some(downloading) = downloading => foot.child(said(downloading, theme::muted())).child(
            buttons()
                .child(review_idle("services-no", "Decline", "co:op is still reading what the services need"))
                .child(review_busy("services-yes", "Reading…")),
        ),
        // The yes is on its way to the console.
        _ => foot.child(
            buttons()
                .child(review_idle("services-no", "Decline", "The services are starting"))
                .child(ButtonSize::LARGE.busy_as("services-yes", Glyph::Boxes, "Starting…").role(gpui::Role::Label).aria_value("Starting…")),
        ),
    };
    let close = icon_button("close-services", Glyph::Close, "Closes the panel. The services stay stopped.").on_click(cx.listener(|this, _, _, cx| this.close_services(cx)));
    // A fork's preview runs from the fork's folder, so the headline names the fork.
    let headline = match (&session.fork, session.serve().is_some()) {
        (Some(fork), _) => format!("Start fork {fork}’s dev server"),
        (None, true) => format!("Start {name}’s dev server"),
        (None, false) => format!("Start {name}’s services"),
    };
    Some(review_frame((label, color), name.clone(), None, close, headline, body, Some(foot)))
}

/// Why a box was refused a host, beside the page, and the rule to add to allow it. Adding the
/// rule is the person's edit; the waiting request then shows under Needs you for approval.
/// A blocked host's rule in words: "Allow orbit-web to reach tls://registry.yarnpkg.com:443", read from the rule coop proposes.
fn rule_words(who: &str, host: &str, yaml: &str) -> String {
    let value = |key: &str| {
        yaml.lines().find_map(|l| l.trim().trim_start_matches("- ").strip_prefix(key)).map(|v| v.trim().trim_matches(['[', ']']).trim().to_string())
    };
    let ports: Vec<String> = value("ports:").map(|p| p.split(',').map(|p| p.trim().to_string()).filter(|p| !p.is_empty()).collect()).unwrap_or_default();
    format!("Allow {who} to reach {}", crate::approve::destination_line(host, &ports, &value("protocol:").unwrap_or_default()))
}

/// The task or session whose box asked for `host`, when the page's records say.
fn requested_by(w: &World, project: &str, host: &str) -> Option<String> {
    let source = w
        .net
        .sources
        .iter()
        .find(|s| !s.aside && s.project == project && s.refusals.events.iter().any(|e| e.host == host))?;
    let run = w.runs.iter().find(|r| r.id == source.run)?;
    match w.project(project).and_then(|p| p.find_task(&run.task)).filter(|_| !run.task.is_empty()) {
        Some(task) => Some(format!("Task “{}”", task.title)),
        None => Some(run.title.clone()).filter(|t| !t.is_empty()),
    }
}

pub fn blocked_panel(shell: &Shell, w: &World, cx: &mut Context<Shell>) -> Option<Div> {
    let (project, host) = shell.blocked.clone()?;
    let info = shell.blocked_info.as_ref().filter(|(p, h, _)| *p == project && *h == host).map(|(_, _, i)| i.clone());
    let fork = shell.blocked_fork.clone();
    let said = |text: String, color: gpui::Hsla| div().type_md().text_color(color).child(text);
    // The choice, pinned at the panel's foot: the rule Allow adds.
    let mut foot: Option<Div> = None;
    let mut body = div().id("blocked-body").flex_1().min_h_0().overflow_y_scroll().px(px(theme::SPACE_20)).pb(px(theme::SPACE_20)).flex().flex_col();
    if let Some(selected) = &shell.connection {
        let event = &selected.event;
        let mut facts = event.facts();
        if selected.count > 1 {
            facts[0].0 = "Latest";
            facts.insert(1, ("Attempts", fmt_count(selected.count as u64)));
        }
        let mut copy = format!("Host  {host}");
        for (label, value) in &facts {
            copy.push_str(&format!("\n{label}  {value}"));
        }
        let missing = if event.request.is_empty() {
            "Only connection details were recorded."
        } else {
            "Query values and request bodies were not recorded."
        };
        body = body.child(
            div().mt(px(theme::SPACE_16)).flex().flex_col().gap(px(theme::SPACE_12))
                .children(facts.into_iter().map(|(label, value)| {
                    div().flex().items_start().gap(px(theme::SPACE_8))
                        .child(div().w(px(82.)).flex_none().type_base().text_color(theme::muted()).child(label))
                        .child(div().flex_1().min_w_0().type_base().text_color(theme::body())
                            .when(!matches!(label, "When" | "Reason"), |d| d.font_family(MONO)).child(value))
                }))
                .child(div().type_sm().text_color(theme::muted()).child(missing))
                .child(div().flex().child(ghost_button("copy-connection", "Copy details", false)
                    .on_click(cx.listener(move |this, _, _, cx| {
                        cx.write_to_clipboard(gpui::ClipboardItem::new_string(copy.clone()));
                        this.say("Copied connection details", cx);
                    })))),
        );
    }
    match info.as_deref() {
        _ if shell.connection.as_ref().is_some_and(|selection| !selection.review) => {}
        None => body = body.child(div().mt(px(theme::SPACE_16)).child(scramble_rows(3, 70, 28.))),
        Some(b) if !b.host.is_empty() && !b.host.eq_ignore_ascii_case(&host) => {
            body = body.child(div().mt(px(theme::SPACE_16)).flex().flex_col().child(notice(Tone::Warn, "This record belongs to another site", "Reopen this request.")));
        }
        Some(b) if b.unrecorded => {
            body = body.child(empty_state(Glyph::Network, crate::ui::blocked::NOTHING_RECORDED, ""))
        }
        Some(b) if !b.failed.is_empty() => {
            body = body.child(div().mt(px(theme::SPACE_16)).flex().flex_col().child(notice(Tone::Fail, "co:op could not read the record", b.failed.clone())))
        }
        Some(b) => {
            let fact = |key: &'static str, value: gpui::AnyElement| {
                div()
                    .flex()
                    .items_start()
                    .gap(px(theme::SPACE_12))
                    .child(div().w(px(76.)).flex_none().type_base().line_height(px(theme::line_beside(theme::SANS, theme::TEXT_BASE, (theme::SANS, theme::TEXT_MD, theme::LINE_MD)))).text_color(theme::muted()).child(key)) // shares the value's baseline
                    .child(div().flex_1().min_w_0().type_md().text_color(theme::body()).child(value))
            };
            let text = |value: String| div().child(value).into_any_element();
            let code = |value: String| div().font_family(MONO).type_base().line_height(px(theme::line_beside(MONO, theme::TEXT_BASE, (theme::SANS, theme::TEXT_MD, theme::LINE_MD)))).child(value).into_any_element(); // shares the words' baseline
            let checkout = match &fork {
                Some(fork) => format!("fork {fork} of {project}"),
                None => project.clone(),
            };
            // One line: who asked, from which checkout, for what. The rule and its approval belong
            // to that checkout.
            let who = requested_by(w, &project, &host).unwrap_or_else(|| "A box".into());
            body = body.child(div().mt(px(theme::SPACE_16)).child(said(format!("{who} in {checkout} tried to reach {host}"), theme::text())));
            // What the site is; an unknown one gets the caution only where Allow is offered.
            let site = crate::model::site_words(&host);
            if site != crate::model::UNKNOWN_SITE {
                body = body.child(div().mt(px(theme::SPACE_4)).child(said(site, theme::muted())));
            }
            // Every try to reach it, newest first: which agent, where, and when. The runs on the page
            // and the ones Blocked activity keeps from before, each run once.
            let kept = shell.activity.kept().filter(|_| !w.demo).unwrap_or_default();
            let tries = blocked_tries(w, kept, &project, &host);
            let total = tries.len();
            // A try names its protocol and port only when they are not the same for all of them.
            let uniform = tries.windows(2).all(|w| (w[0].2.kind.as_str(), w[0].2.port) == (w[1].2.kind.as_str(), w[1].2.port));
            // The newest few; the rest on a press.
            let shown = if shell.blocked_all { 200 } else { 8 };
            let opened = shell.blocked_try;
            body = body.child(div().mt(px(theme::SPACE_20)).child(section_label("Tries", Some(fmt_count(total as u64))))).child(
                div().mt(px(theme::SPACE_6)).flex().flex_col().children(tries.into_iter().take(shown).enumerate().map(|(i, (at, s, e))| {
                    // A kept record can lack the agent the page's own copy of the run names.
                    let named = if s.agent.is_empty() { w.net.sources.iter().find(|l| l.record == s.record).map_or("", |l| l.agent.as_str()) } else { s.agent.as_str() };
                    let agent = if named.is_empty() { "No agent recorded".to_string() } else { live::title(named) };
                    let how = match (e.kind.as_str(), e.port) {
                        ("Admission", 0) => "request".to_string(),
                        ("Admission", port) => format!("port {port}"),
                        (kind, 0) => kind.to_string(),
                        (kind, port) => format!("{kind} · port {port}"),
                    };
                    let place = if uniform { s.project.clone() } else { format!("{} · {how}", s.project) };
                    let on = opened == Some(i);
                    let row = action(("blocked-try-row", i))
                        .h(px(theme::HEIGHT_REGULAR))
                        .px(px(theme::SPACE_8))
                        .flex()
                        .items_center()
                        .gap(px(theme::SPACE_8))
                        .rounded(px(theme::RADIUS_6))
                        .type_base()
                        .hover(|s| s.bg(theme::wash_hover()))
                        .tipped(if on { "Hides this try’s details" } else { "Shows this try’s details" })
                        .on_click(cx.listener(move |this, _, _, cx| {
                            this.blocked_try = if this.blocked_try == Some(i) { None } else { Some(i) };
                            cx.notify();
                        }))
                        .when(!named.is_empty(), |d| d.child(agent_icon(named, RunKind::Run, theme::ICON_SM, theme::muted())))
                        .child(div().flex_none().text_color(theme::text()).child(agent))
                        .child(div().flex_1().min_w_0().text_color(theme::muted()).clipped(place))
                        .child(div().flex_none().text_color(theme::body()).child(ago(("blocked-try", i), at)))
                        .child(icon(if on { Glyph::OpensBelow } else { Glyph::Right }, theme::ICON_SM, theme::muted()));
                    div()
                        .flex()
                        .flex_col()
                        .rounded(px(theme::RADIUS_8))
                        .when(on, |d| d.bg(theme::wash_hover()))
                        .child(row)
                        .when(on, |d| {
                            d.child(
                                div()
                                    .px(px(theme::SPACE_8))
                                    .pb(px(theme::SPACE_8))
                                    .pl(px(theme::SPACE_8 + theme::ICON_SM + theme::SPACE_8))
                                    .flex()
                                    .flex_col()
                                    .gap(px(theme::SPACE_4))
                                    .child(fact("When", text(crate::model::weekday_time(at))))
                                    .child(fact("Request", text(if e.request.is_empty() { how } else { e.request.clone() })))
                                    .child(fact("Reason", text(super::activity::reason(&e.reason))))
                                    .child(fact("Run", code(s.record.clone()))),
                            )
                        })
                })),
            );
            if total > 8 {
                let all = shell.blocked_all;
                let words = match all {
                    false => format!("Show {} more", fmt_count((total.min(200) - 8) as u64)),
                    true => format!("Show {} fewer", fmt_count((total.min(200) - 8) as u64)),
                };
                body = body.child(
                    div().mt(px(theme::SPACE_4)).flex().child(
                        ghost_button("blocked-tries-more", div().flex().items_center().gap(px(theme::SPACE_6)).child(icon(Glyph::OpensBelow.at(if all { State::Open } else { State::Rest }), theme::ICON_SM, theme::muted())).child(words), false)
                            .on_click(cx.listener(|this, _, _, cx| {
                                this.blocked_all = !this.blocked_all;
                                cx.notify();
                            })),
                    ),
                );
                if all && total > 200 {
                    body = body.child(div().mt(px(theme::SPACE_6)).type_sm().text_color(theme::muted()).child(format!("and {} older", fmt_count((total - 200) as u64))));
                }
            }
            // The one choice, with its button beside it: the rule Allow adds, its port typed here.
            if let Some(fix) = &b.fix {
                let draft = crate::ui::blocked::blocked_draft(b, &host);
                let typed = shell.blocked_port.read(cx).text();
                let port_ok = draft.as_ref().is_none_or(|d| d.text(&typed).is_some());
                let checking = shell.blocked_checking;
                let covered = b.edit.as_ref().map(|e| e.covered_by.as_slice()).unwrap_or_default();
                let exactly = draft.as_ref().and_then(|d| d.request(&typed)).is_some_and(|r| crate::net_rule::covered_exactly(&r, covered));
                let by_address = draft.as_ref().is_some_and(crate::net_rule::Draft::by_address)
                    || covered.iter().any(crate::net_rule::Rule::by_address);
                // coop's words for what the file gains; the app's own reading of the draft only
                // while coop has not previewed it.
                let words = match b.edit.as_ref() {
                    Some(edit) => edit.added.as_ref().map(|added| format!("Allow {checkout}: {}", added.words())),
                    None if checking || !port_ok => None,
                    None => Some(rule_words(&checkout, &host, &draft.as_ref().and_then(|d| d.text(&typed)).unwrap_or_else(|| fix.yaml.clone()))),
                };
                let file = fix.file.clone();
                let allow = if shell.blocked_saving {
                    ButtonSize::REGULAR.busy("blocked-save", "Allowing…")
                } else if !port_ok {
                    let why = if typed.is_empty() { "Type the port to allow" } else { "Type a port from 1 to 65535" };
                    ButtonSize::REGULAR.idle("blocked-save", "Allow", why)
                } else if checking {
                    ButtonSize::REGULAR.idle("blocked-save", "Allow", "co:op is checking the rule for this port")
                } else if let Some(edit) = &b.edit {
                    let (label, why) = if edit.digest.is_empty() {
                        ("Review access", "Opens the access review with every rule that waits for approval.")
                    } else {
                        ("Allow", "Adds the rule to the project file and opens its approval. Nothing is allowed until you approve it. Changes apply to new runs.")
                    };
                    let why = words.as_ref().map_or_else(|| why.to_string(), |words| format!("{words}\n{why}"));
                    ButtonSize::REGULAR.button("blocked-save", label, true)
                        // Keeps where it was drawn, so the window self-test presses it by name.
                        .track_scroll(&shell.scroll("blocked-save").handle)
                        .tipped(why)
                        .on_click(cx.listener(|this, _, _, cx| this.add_blocked_rule(cx)))
                } else {
                    ButtonSize::REGULAR.button("blocked-open", "Open project file", true)
                        .on_click(cx.listener(move |this, _, _, cx| this.open_blocked_file(&file, cx)))
                };
                // The port is asked only when the record does not settle it: a guess, several ports
                // tried, or none recorded. A try on one known port is allowed as it was made.
                let ask_port = draft.as_ref().is_some_and(|d| fix.likely || b.port.is_none() || d.tried_words().is_some() || !port_ok);
                // One line: the rule as protocol, site and port, with Allow at its right. coop's own
                // words for the rule are the button's tooltip.
                let yaml = b.edit.as_ref().map_or(fix.yaml.as_str(), |e| e.yaml.as_str());
                let protocol = yaml.lines().find_map(|l| l.trim().strip_prefix("protocol:")).map_or_else(|| "TLS".to_string(), |p| p.trim().to_uppercase());
                let choice = div()
                    .flex()
                    .flex_col()
                    .gap(px(theme::SPACE_8))
                    .child(div().type_sm().font_weight(FontWeight::MEDIUM).text_color(theme::muted()).child("Allow access to this destination"))
                    .child(
                        div()
                            .flex()
                            .items_end() // the port field sits after the address's last wrapped line
                            .gap(px(theme::SPACE_8))
                            // One address, as everywhere: tls://host:port. A port still to be typed is
                            // the field after the colon.
                            .gap(px(theme::SPACE_2))
                            .map(|d| {
                                let address = |port: &str| crate::approve::destination_line(&host, &[port], &protocol);
                                // The whole address, wrapped: Allow is pressed on what this line shows.
                                let line = |t: String| div().font_family(MONO).type_base().text_color(theme::text()).whole().child(t);
                                match (ask_port, draft.as_ref().and_then(|d| d.text(&typed)).is_some()) {
                                    // A guessed port says so on hover, where the person changes it.
                                    (true, _) => d.child(line(address(""))).child(
                                        div()
                                            .id("blocked-port")
                                            .flex_none()
                                            .child(crate::controls::text_field(&shell.blocked_port).w(px(72.)).type_base().font_family(MONO))
                                            .tipped(match (fix.likely, draft.as_ref().and_then(|d| d.tried_words())) {
                                                (_, Some(tried)) => tried,
                                                (true, None) => "co:op proposes this port. Check that the program uses TLS on it.".to_string(),
                                                (false, None) => "The port to allow".to_string(),
                                            }),
                                    ),
                                    (false, true) => d.child(line(address(&typed))),
                                    (false, false) => d.child(line(crate::approve::destination_line(&host, &[] as &[String], &protocol))),
                                }
                            })
                            .child(div().flex_1())
                            .child(allow),
                    )
                    .when(by_address && !checking && port_ok, |d| {
                        d.child(div().type_sm().text_color(theme::muted()).child(crate::net_rule::ADDRESS_SENTENCE))
                    });
                // The file already holds exactly this rule: only its approval is left.
                let choice = if exactly && !checking {
                    div().flex().items_center().gap(px(theme::SPACE_12)).child(div().flex_1().min_w_0().type_sm().font_weight(FontWeight::MEDIUM).text_color(theme::muted()).child("Access to this destination is pending approval")).child(
                        ButtonSize::REGULAR
                            .button("blocked-review", "Review access", true)
                            .tipped("Opens the access review with every rule that waits for approval.")
                            .on_click(cx.listener(|this, _, _, cx| this.add_blocked_rule(cx))),
                    )
                } else {
                    choice
                };
                foot = Some(div()
                    .flex()
                    .flex_col()
                    .child(choice)
                    .when(!b.edit_error.is_empty(), |d| d.child(div().mt(px(theme::SPACE_8)).flex().flex_col().child(notice(Tone::Warn, "The rule was not added", b.edit_error.clone()))))
                    // A request the file already covers: every covering rule, each on its row, so a
                    // wide rule planted in the file never passes as the one asked for.
                    .when(!covered.is_empty(), |d| {
                        let rows = panel().mt(px(theme::SPACE_8)).p(px(theme::SPACE_12)).bg(theme::bg()).flex().flex_col().gap(px(theme::SPACE_8)).children(
                            covered.iter().map(|rule| said(rule.words(), theme::text())),
                        );
                        if exactly {
                            d
                        } else {
                            d.child(div().mt(px(theme::SPACE_8)).flex().flex_col().child(notice(Tone::Warn, "The project file already asks for more than this", "Nothing was added.")))
                                .child(rows)
                        }
                    }));
            } else {
                // coop's own reason when it has one, such as a private address it offers no rule for.
                // Then the reason coop gave for the tries it read, before the app's own general words.
                let why = if !b.no_fix.is_empty() {
                    b.no_fix.clone()
                } else if let Some((_, cause)) = b.causes.first() {
                    format!("{cause} No rule can allow it.")
                } else {
                    "The record does not show a connection type and port that a rule could name. Nothing was allowed.".to_string()
                };
                body = body.child(div().mt(px(theme::SPACE_12)).child(said(why, theme::body())));
            }
        }
    }
    // The title is the request as an address: its protocol and port when the record has them.
    let address = match info.as_deref().filter(|b| shell.connection.is_none() && b.failed.is_empty() && !b.unrecorded && (b.host.is_empty() || b.host.eq_ignore_ascii_case(&host))) {
        Some(b) => {
            let proto = if b.how.len() <= 4 && !b.how.contains(' ') { b.how.as_str() } else { "" };
            crate::approve::destination_line(&host, &b.port.into_iter().collect::<Vec<_>>(), proto)
        }
        None => host.clone(),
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
            .child(side_panel_head(
                Some(shell.connection.as_ref().map(|s| s.event.status()).unwrap_or(("Blocked", theme::danger()))),
                Some(div().child(project.clone())),
                div().font_family(MONO).child(address),
                icon_button("close-blocked", Glyph::Close, "Closes the panel").on_click(cx.listener(|this, _, _, cx| this.close_blocked(cx))),
            ))
            .child(body.scrolled(&shell.scroll("blocked-body")))
            .children(foot.map(|foot| div().flex_none().px(px(theme::SPACE_20)).py(px(theme::SPACE_16)).border_t_1().border_color(theme::rule()).child(foot))),
    )
}

/// One recorded run, read beside the page: what it reached, what was blocked, and each
/// connection in order.
pub fn record_panel(shell: &Shell, w: &World, cx: &mut Context<Shell>) -> Option<Div> {
    let (project, id) = shell.record.clone()?;
    let run = w.net.runs.find(&id);
    let sources: Vec<usize> = w.net.sources.iter().enumerate().filter(|(_, s)| s.record == id).map(|(i, _)| i).collect();
    let loaded = !sources.is_empty() || shell.mode == Mode::Demo || run.is_some_and(|r| r.ssh_only.is_some());
    let failed = !loaded && crate::live::record_failed(&id);
    let totals = sources.first().map(|&i| w.net.sources[i].totals).unwrap_or_default();
    let dropped = sources.first().and_then(|&i| w.net.sources[i].refusals.packets);
    let hosts: Vec<Reached> = reached(w, &Scope { project: Some(project.clone()), run: None, also: Vec::new() }, &sources)
        .into_iter()
        .filter(|r| !r.unused)
        .collect();
    // Every connection and blocked attempt of the run, read a page at a time as the list scrolls.
    let total: usize = sources.iter().map(|&i| w.net.sources[i].events).sum();
    let arrived = shell.recorded_runs.inspected.len();
    let wanted = shell.rows_shown("record-body", crate::live::RECORD_PAGE, next_page(arrived, total));
    if shell.mode == Mode::Live {
        crate::live::want_record_rows(wanted);
    }
    let events = &shell.recorded_runs.inspected[..arrived.min(wanted)];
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
    let blocked: usize = sources.iter().map(|&i| w.net.sources[i].refusals.events.len()).sum();
    let bytes: u64 = hosts.iter().map(|r| r.bytes).sum();
    let live = run.is_some_and(|r| r.live);
    // The page's stat tile, with the figure still read drawn as a placeholder of its size.
    let tile = |glyph: Option<Glyph>, label: &str, value: String, color: gpui::Hsla, seed: usize| {
        let value = if failed {
            crate::ui::figure("—")
        } else if loaded {
            crate::ui::figure(value).text_color(color)
        } else {
            scramble(4, seed).type_lg().line_height(px(theme::LINE_FIGURE)) // shares the line box of the figure it stands for
        };
        stat_tile_of(glyph.map(Drawn::from), label, value, String::new(), div())
    };
    let section = |title: &str, count: usize| section_label(title.to_string(), loaded.then(|| count.to_string())).flex_none().mt(px(theme::SPACE_16)).mb(px(theme::SPACE_8));
    let waiting = |rows: usize, seed: usize| panel().bg(theme::bg()).child(scramble_rows(rows, seed, 34.));
    let host_rows = hosts.iter().enumerate().take(hosts_to).skip(hosts_from).map(|(i, r)| {
        let blocked = r.dest.verdict == Verdict::Blocked;
        div()
            .id(("record-host", i))
            .h(px(34.))
            .px(px(theme::SPACE_12))
            .flex()
            .items_center()
            .gap(px(theme::SPACE_8))
            .when(i > 0, |d| d.border_t_1().border_color(theme::rule()))
            .child(div().size(px(6.)).flex_none().rounded_full().bg(if blocked { theme::danger() } else { theme::success() }))
            .child(
                div()
                    .flex_1()
                    .min_w_0()
                    .font_family(MONO)
                    .type_sm()
                    .text_color(theme::text())
                    .clipped(address(&r.dest.host, r.dest.port, &r.dest.proto)),
            )
            .child(if blocked {
                num(format!("{}× blocked", r.conns)).type_sm().font_weight(FontWeight::MEDIUM).text_color(theme::danger())
            } else {
                num(fmt_bytes(r.bytes as f64)).type_sm().text_color(theme::body())
            })
    });
    let event_rows = (events_from..events_to).map(|i| {
        let e = &w.net.log[events[i]];
        let (word, color) = e.status();
        connection_row(div().id(("record-event", i)), w, e, 1, e.bytes, cx)
            .h(px(34.))
            .px(px(theme::SPACE_12))
            .flex()
            .items_center()
            .gap(px(theme::SPACE_8))
            .when(i > 0, |d| d.border_t_1().border_color(theme::rule()))
            .child(num(clock(e.at)).w(px(58.)).flex_none().type_sm().text_color(theme::muted()))
            .child(div().w(px(STATUS_W)).flex_none().child(status(word, color)))
            .child(
                div().flex_1().min_w_0().font_family(MONO).type_sm().text_color(theme::text()).clipped(address(&e.host, e.port, &e.proto)),
            )
            .when_some(e.bytes, |d, b| d.child(num(fmt_bytes(b as f64)).type_sm().text_color(theme::body())))
    }).collect::<Vec<_>>();
    let head = side_panel_head(
        Some(if live { ("Live", theme::working()) } else { ("Ended", theme::muted()) }),
        run.map(|r| div().child(ago_after("record-started", "started", r.started))),
        div().flex().items_center().gap(px(theme::SPACE_8)).child(div().min_w_0().clipped(project.clone())).child(short_id(&id, 8).text_color(theme::muted())),
        icon_button("record-close", Glyph::Close, "Closes the network record").on_click(cx.listener(|this, _, _, cx| this.close_record(cx))),
    );
    let drawer = div().size_full().flex().flex_col().bg(theme::rail()).border_l_1().border_color(theme::rule()).occlude().child(head.mb(px(theme::SPACE_16)));
    if let Some((signed, refused)) = run.and_then(|r| r.ssh_only) {
        return Some(
            drawer.child(
                div()
                    .mx(px(theme::SPACE_20))
                    .child(
                        div()
                            .flex()
                            .gap(px(theme::SPACE_12))
                            .child(tile(Some(Glyph::SignIn), "SSH sign-ins", fmt_count(signed), theme::text(), 1))
                            .child(tile(Some(Glyph::Blocked), "SSH refused", fmt_count(refused), theme::text(), 2)),
                    )
                    .child(div().mt(px(theme::SPACE_12)).text_color(theme::muted()).child("Only the SSH log is available for this run.")),
            ),
        );
    }
    Some(
        drawer
            .child(
                div()
                    .flex_none()
                    .mx(px(theme::SPACE_20))
                    .flex()
                    .gap(px(theme::SPACE_12))
                    .child(tile(None, "Connections", if w.demo { fmt_count(allowed) } else { totals.connections_label() }, theme::text(), 1))
                    .child(inspect(
                        ActivityLink::Record,
                        tile(
                            None,
                            "Blocked",
                            recorded(blocked as u64, !sources.is_empty(), totals.incomplete),
                            if blocked > 0 { theme::danger() } else { theme::text() },
                            2,
                        ),
                        cx,
                    ))
                    .child(tile(None, "Data", if w.demo { fmt_bytes(bytes as f64) } else { totals.bytes_label() }, theme::text(), 3)),
            )
            // Packets the filter dropped with no detail row: said in words, so the run does not
            // read as one where nothing was blocked.
            .when_some(dropped.filter(|p| blocked == 0 && *p > 0), |d, p| {
                d.child(
                    div()
                        .flex_none()
                        .mx(px(theme::SPACE_20))
                        .mt(px(theme::SPACE_12))
                        .type_sm()
                        .text_color(theme::muted())
                        .child(format!("{}, with no detail recorded.", crate::model::blocked_label(0, Some(p)))),
                )
            })
            .child(
                div()
                    .id("record-body")
                    .flex_1()
                    .min_h_0()
                    .overflow_y_scroll()
                    .px(px(theme::SPACE_20))
                    .pb(px(theme::SPACE_20))
                    .when(failed, |d| d.child(empty_state(Glyph::Failed, "Could not read this network record", "co:op is trying again.")))
                    .when(!failed, |d| {
                        d.child(section("Sites", hosts.len()))
                            .child(if !loaded {
                                waiting(4, 10)
                            } else if hosts.is_empty() {
                                panel().bg(theme::bg()).child(empty_state(Glyph::Network, "No sites recorded", ""))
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
                                panel().bg(theme::bg()).child(empty_state(Glyph::Network, "No connections recorded", ""))
                            } else {
                                // The next page arrives with the world's next build.
                                let more = (shell.mode == Mode::Live && events.len() < total).then(|| {
                                    div()
                                        .h(px(ROW))
                                        .px(px(theme::SPACE_12))
                                        .flex()
                                        .items_center()
                                        .border_t_1()
                                        .border_color(theme::rule())
                                        .type_sm()
                                        .child(scramble(32, total))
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

impl Shell {
    /// Moves the value stored under `key` part of the way to `target` and returns it, so a figure
    /// that arrives in steps changes smoothly. `speed` is the share of the way covered per second.
    pub fn ease_at(&self, key: impl Hash, target: f32, speed: f32) -> f32 {
        let mut hasher = DefaultHasher::new();
        key.hash(&mut hasher);
        let mut eased = self.eased.borrow_mut();
        let (value, drawn) = eased.entry(hasher.finish()).or_insert((target, self.last_frame));
        // Held still, it is at once where it is going.
        *value = if charts::still() { target } else { *value + (target - *value) * (1.0 - (-self.frame_dt * speed).exp()) };
        *drawn = self.last_frame;
        *value
    }

    /// The access a start waited for was approved: back on the page Start was pressed on, the
    /// start's own review is read; it starts at once or asks what it still needs.
    fn start_after_approval(&mut self, after: crate::start::AfterAccess, page: Page, scope: (Option<String>, Option<String>), cx: &mut Context<Self>) {
        self.close_approval(cx);
        if (self.scope.project.clone(), self.scope.run.clone()) != scope {
            self.set_scope(scope.0, scope.1, cx);
        }
        self.go(page, cx);
        self.review_start_after(&after.project, after.fork.as_deref(), &after.dir, after.serve, true, cx);
    }

    /// Reads the start's review again, after a start that was refused or declined: a fresh review
    /// with a fresh digest, which the person answers again.
    pub fn review_services(&mut self, cx: &mut Context<Self>) {
        let Some(session) = self.start_review.take() else { return };
        self.review_start(&session.project, session.fork.as_deref(), session.dir(), session.serve(), cx);
    }

    /// Runs `coop up [--serve [--watch]]` in the console, for the one review only a terminal can
    /// answer (`needs_terminal`: a path JSON cannot carry).
    pub fn services_in_console(&mut self, _project: &str, cx: &mut Context<Self>) {
        let Some(session) = self.start_review.take() else { return };
        session.cancel();
        let argv: Vec<String> = std::iter::once("coop".to_string()).chain(session.base()).collect();
        self.console(&session.label(), session.dir(), &argv, false, cx);
    }

    /// A press of Approve or Decline. The next question appears where the buttons were, so the
    /// second click of a double-click answers nothing.
    pub fn answer_services_click(&mut self, click: &gpui::ClickEvent, yes: bool, cx: &mut Context<Self>) {
        if click.click_count() == 1 {
            self.answer_services(yes, cx);
        }
    }

    pub fn answer_services(&mut self, yes: bool, cx: &mut Context<Self>) {
        if let Some(session) = &self.start_review {
            session.answer(yes);
        }
        self.watch_services(cx);
        cx.notify();
    }

    pub fn open_activity(&mut self, hosts: bool, record: bool, cx: &mut Context<Self>) {
        if !record {
            self.clear_network_panel();
        }
        self.page = Page::Network;
        self.activity.open = true;
        // All of the project's history, by host, unless it was opened from one run.
        self.activity.view = views::activity::View { hosts, history: !record };
        self.activity.reset_filters(cx);
        if !record {
            self.activity.last_day();
        }
        self.read_activity(false, cx);
        cx.notify();
    }

    pub fn open_record(&mut self, project: &str, id: &str, cx: &mut Context<Self>) {
        if self.record.as_ref().is_some_and(|r| r.1 == id) {
            return self.close_record(cx);
        }
        self.clear_network_panel();
        self.shown.borrow_mut().remove("record-body");
        self.record = Some((project.to_string(), id.to_string()));
        if self.mode == Mode::Live {
            live::pin_record(Some(id.to_string()));
        }
        cx.notify();
    }

    pub fn close_record(&mut self, cx: &mut Context<Self>) {
        self.activity.open = false;
        self.record = None;
        self.shown.borrow_mut().remove("record-body");
        live::pin_record(None);
        cx.notify();
    }

    /// Runs `coop approve` in the console, for the one review only a terminal can answer: coop sets
    /// `needs_terminal` only for a value that is not valid UTF-8, which JSON cannot carry exactly
    /// (net_approve_json.go, notUTF8). The panel's "Answer in the console" is its one caller. Every
    /// other approval, SSH host keys after the yes included, is answered in the panel.
    pub fn approve_in_console(&mut self, project: &str, cx: &mut Context<Self>) {
        let Some(dir) = self.approval_dir(project) else { return };
        let (title, command) = if self.approval_files { ("File access", "coop approve --case-exposure") } else { ("Network rules", "coop approve") };
        self.console(&format!("{title} · {project}"), &dir, &words(command), false, cx);
    }

    /// Opens the project's `.agent/project.yaml` in the editor, for a rule only the person can write.
    pub fn edit_project_file(&mut self, project: &str, cx: &mut Context<Self>) {
        let Some(dir) = self.approval_dir(project) else { return };
        if self.mode == Mode::Live && !std::path::Path::new(&dir).join(crate::approve::PROJECT_FILE).is_file() {
            // A project can have services before it has this file: show where it goes.
            return self.reveal(&format!("{dir}/.agent"), cx);
        }
        self.open_file(&dir, crate::approve::PROJECT_FILE, 1, cx)
    }

    /// A press of an answer button. The next question appears where the buttons were, so the second
    /// click of a double-click is no answer: it would say yes to a question nobody read, such as
    /// pinning a host key that differs from known_hosts.
    pub fn answer_review_click(&mut self, click: &gpui::ClickEvent, yes: bool, cx: &mut Context<Self>) {
        if click.click_count() == 1 {
            self.answer_approval(yes, cx);
        }
    }

    pub fn answer_approval(&mut self, yes: bool, cx: &mut Context<Self>) {
        if let Some(session) = &self.approve {
            session.answer_all(yes);
        }
        self.watch_approval(cx); // a simulated answer is settled at once
        cx.notify();
    }

    /// The answer to the files a box proposes to change on this computer: apart from the access
    /// review beside them, which keeps waiting for its own answer.
    pub fn answer_host_files(&mut self, yes: bool, cx: &mut Context<Self>) {
        if let Some(session) = &self.approve {
            session.answer_host_files(yes);
        }
        self.watch_approval(cx); // a simulated answer is settled at once
        cx.notify();
    }

    /// A press of a hidden file's button: showing a private key or another secret waits for a second one.
    pub fn press_hidden_file(&mut self, path: &str, show: bool, cx: &mut Context<Self>) {
        let secret = self.approve.as_ref().is_some_and(|s| s.review().hidden_files.files.iter().any(|f| f.path == path && f.secret));
        let key = hidden_file_key(path, show);
        if show && secret && !self.delete_waits(&key) {
            return self.arm(key, cx);
        }
        self.delete_armed = None;
        self.answer_hidden_file(path, show, cx);
    }

    /// A press of Reset over a damaged record of the files shown to boxes: the second one resets it.
    pub fn press_hidden_reset(&mut self, cx: &mut Context<Self>) {
        if !self.delete_waits(HIDDEN_RESET) {
            return self.arm(HIDDEN_RESET.into(), cx);
        }
        self.delete_armed = None;
        if let Some(session) = &self.approve {
            session.reset_hidden_files();
        }
        self.watch_approval(cx); // a simulated answer is settled at once
        cx.notify();
    }

    /// One hidden file shown to boxes or hidden again, apart from every review beside it.
    pub fn answer_hidden_file(&mut self, path: &str, show: bool, cx: &mut Context<Self>) {
        if let Some(session) = &self.approve {
            session.answer_hidden_file(path, show);
        }
        self.watch_approval(cx); // a simulated answer is settled at once
        cx.notify();
    }

    /// A press of a Git LFS file's Release: the second one gives new boxes its contents.
    pub fn press_lfs_release(&mut self, hash: &str, cx: &mut Context<Self>) {
        let key = lfs_release_key(hash);
        if !self.delete_waits(&key) {
            return self.arm(key, cx);
        }
        self.delete_armed = None;
        if let Some(session) = &self.approve {
            session.release_lfs(hash);
        }
        cx.notify();
    }

    pub fn close_approval(&mut self, cx: &mut Context<Self>) {
        // A start that waited for this approval starts nothing.
        self.start_after_access = None;
        self.declined = None;
        self.approval = None;
        self.approval_here = false;
        self.approval_covered = false;
        self.approval_hold = None;
        self.approval_kept.borrow_mut().take();
        self.approval_fork = None;
        self.approval_files = false;
        self.approval_hidden = false;
        self.approve = None;
        cx.notify();
    }

    /// Once a frame: ends a review the person walked away from, and reports one that finished. A
    /// start that waited for this approval goes on after a yes, and is dropped on a decline.
    pub(crate) fn watch_approval(&mut self, cx: &mut Context<Self>) {
        let Some(project) = self.approval.clone() else {
            self.start_after_access = None;
            return;
        };
        let here = self.approval_here && self.page == Page::Loadout;
        // A form stays over the panel until the review it opened is read.
        if here && self.approval_covered {
            let read = self.approve.as_ref().is_none_or(|s| s.review().loaded);
            if read || (self.secret_form.is_none() && self.secret_add.is_none()) {
                self.approval_covered = false;
                self.approval_hold = None;
                self.secret_form = None;
                self.secret_add = None;
            }
        }
        if !here && (self.page != Page::Network || self.scope.project.as_ref() != Some(&project)) {
            return self.close_approval(cx);
        }
        let Some(session) = self.approve.clone() else { return };
        if session.take_settings_saved() && self.mode == Mode::Live {
            self.live.poke.store(true, Ordering::Relaxed);
        }
        // The proposed host files were answered: their row in Needs you goes with coop's next read.
        if session.take_host_files_answered() {
            match self.mode {
                Mode::Demo => self.demo.update(|w| demo::host_files_answered(w, &project)),
                Mode::Live => self.live.poke.store(true, Ordering::Relaxed),
            }
        }
        if session.take_hidden_file_answered() {
            match self.mode {
                Mode::Demo if session.review().hidden_files.waiting() == 0 => self.demo.update(|w| demo::hidden_files_answered(w, &project)),
                Mode::Demo => {}
                Mode::Live => self.live.poke.store(true, Ordering::Relaxed),
            }
        }
        let fork = self.approval_fork.as_ref().map(|(name, _)| name.clone());
        let answer = self.start_after_access.as_ref().map(|(after, _, _)| after.on_answer(&project, fork.as_deref(), session.done(), session.declined()));
        if answer == Some(crate::start::AccessAnswer::Drop) {
            self.start_after_access = None;
        }
        if session.declined() {
            self.undo_declined_rules(&session, cx);
        }
        if session.done().is_none() || session.told.swap(true, Ordering::Relaxed) {
            return;
        }
        // The result stays in the panel until the person closes it: no toast repeats it.
        if session.done() == Some(true) {
            // Beside the Loadout page the rows change with the panel: no status is applied before.
            let held = (here && self.mode == Mode::Live).then(live::hold);
            match self.mode {
                // A fork's approval is its own: the project's request stays as it is.
                Mode::Demo => self.demo.update(|w| {
                    if let Some((_, path)) = &self.approval_fork {
                        if let Some(f) = w.projects.iter_mut().flat_map(|p| &mut p.forks).find(|f| f.path == *path) {
                            f.approval = None;
                        }
                    } else {
                        demo::approve(w, &project);
                    }
                }),
                Mode::Live if session.files() => {
                    // coop says what still waits; the row goes with its answer.
                    if let Some(dir) = self.approval_dir(&project) {
                        crate::approve::probe_files(&dir);
                    }
                    // The same yes saves network access too when both waited.
                    self.live.poke.store(true, Ordering::Relaxed)
                }
                Mode::Live => {
                    // The sidebar's waiting count clears with the result, not at coop's next read.
                    if self.approval_fork.is_none() {
                        self.shared().update(|w| w.needs.retain(|n| !(n.kind == NeedKind::Approval && n.project == project) || n.title == crate::model::HOST_FILES_WAIT));
                    }
                    self.live.poke.store(true, Ordering::Relaxed)
                }
            }
            if answer == Some(crate::start::AccessAnswer::Continue)
                && let Some((after, page, scope)) = self.start_after_access.take()
            {
                self.start_after_approval(after, page, scope, cx);
            }
            // Beside the Loadout page the approval ends a secret's save. The panel closes once the
            // project was read again, so its rows change in the same step.
            if here {
                let dir = self.approval_dir(&project).filter(|_| self.mode == Mode::Live);
                cx.spawn(async move |this, cx| {
                    // The new status is applied in the step that changes the panel, so no frame
                    // shows the new rows beside the old panel.
                    if let Some(dir) = dir {
                        cx.background_executor().spawn(async move { live::refresh_now(&dir) }).await;
                    }
                    let _ = this.update(cx, |this, cx| {
                        drop(held);
                        if !(this.approval_here && this.approval.as_deref() == Some(project.as_str())) {
                            return;
                        }
                        // A save that changed several projects: the next one's request takes the panel.
                        this.approval_next.retain(|next| *next != project);
                        let next = this.approval_next.iter().find(|next| this.approval_waits(next)).cloned();
                        match next {
                            Some(next) => {
                                this.say(format!("Approved {project}. {next} asks next"), cx);
                                this.open_approval_here(&next, cx);
                            }
                            None => {
                                this.approval_kept.borrow_mut().take();
                                this.close_approval(cx);
                                this.say(format!("Approved the access request of {project}"), cx);
                            }
                        }
                    });
                })
                .detach();
            }
        }
    }
}

/// How strongly a host just blocked is marked, by the seconds since: it fades out over 1.6 s.
/// Under Reduce Motion it stays at full strength for that time, then is gone, with no fade.
fn hot(age: f32, still: bool) -> f32 {
    let left = (1.0 - age / 1.6).clamp(0.0, 1.0);
    if still && left > 0.0 { 1.0 } else { left }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn the_heading_counts_groups_when_a_group_has_many_changes() {
        use crate::approve::{Part, Review, Row};
        let row = |text: &str| Row { mark: '+', depth: 0, text: text.into() };
        let mode = Part { title: "Network".into(), rows: vec![row("Filtered")], ..Default::default() };
        let rules = Part { title: "Rules".into(), rows: vec![row("one.example"), row("two.example")], ..Default::default() };
        assert_eq!(asked_words(&Review::default(), &[mode, rules]), "Approve 2 groups of changes?");
    }

    #[test]
    fn a_network_rule_can_cover_a_range_of_addresses() {
        use crate::approve::{Part, Review, Row};
        let row = |mark, depth, text: &str| Row { mark, depth, text: text.into() };
        let heading = |rows| asked_words(&Review::default(), &[Part { title: "Network rules".into(), rows, ..Default::default() }]);
        assert_eq!(heading(vec![row('+', 0, "10.42.9.0/24"), row('+', 1, "256 addresses")]), "Add 1 network rule?");
        assert_eq!(heading(vec![row('-', 0, "one.example"), row('-', 0, "two.example")]), "Remove 2 network rules?");
        assert_eq!(heading(vec![row('-', 0, "one.example"), row('+', 0, "two.example")]), "Change network rules?");
    }

    #[test]
    fn spoken_review_keeps_the_target_and_direction_of_each_change() {
        use crate::approve::{Item, Row};
        let row = |mark, text: &str| Row { mark, depth: 0, text: text.into() };
        let item = Item {
            head: row('+', "tls://project.example:8443"),
            details: vec![row('-', "POST /write"), row('!', "Confirm the key"), row(' ', "tool · node/server")],
        };
        assert_eq!(super::review_item_text(&item), "Add tls://project.example:8443\nRemove POST /write\nWarning. Confirm the key\ntool · node/server");
    }

    #[test]
    fn a_blocked_host_s_mark_fades_only_with_motion_on() {
        assert_eq!((hot(0.0, false), hot(0.8, false), hot(1.6, false), hot(5.0, false)), (1.0, 0.5, 0.0, 0.0));
        // Under Reduce Motion: one strength for its time, then gone.
        assert_eq!((hot(0.0, true), hot(0.8, true), hot(1.5, true), hot(1.6, true), hot(5.0, true)), (1.0, 1.0, 1.0, 0.0, 0.0));
    }

    fn reached_host(host: &str, verdict: Verdict, pending: bool) -> Reached {
        let group = if verdict == Verdict::Blocked { "Blocked" } else { "Project rules" };
        let dest = Dest { host: host.into(), port: 443, proto: "TLS".into(), verdict, group, reason: String::new() };
        Reached { dest, conns: 1, bytes: 0, rate: 0.0, seen: 0.0, from: Vec::new(), unused: pending, pending }
    }

    #[test]
    fn a_blocked_site_and_its_rule_are_said_in_words() {
        use crate::model::{UNKNOWN_SITE, site_words};
        assert_eq!(site_words("registry.npmjs.org"), "The npm package registry, used to install JavaScript packages.");
        assert_eq!(site_words("PyPI.org."), "The Python Package Index, used to install Python packages.");
        // A name under a known site is not that site.
        assert_eq!(site_words("evil.registry.npmjs.org"), UNKNOWN_SITE);
        assert_eq!(site_words("registry.npmjs.org.evil.net"), UNKNOWN_SITE);

        let yaml = "  - to: {domain: \"registry.yarnpkg.com\"}\n    protocol: tls\n    ports: [443]\n";
        assert_eq!(rule_words("orbit-web", "registry.yarnpkg.com", yaml), "Allow orbit-web to reach tls://registry.yarnpkg.com:443");
        assert_eq!(rule_words("orbit-web", "db", "  - to: {service: db}\n    protocol: tcp\n    ports: [5432, 5433]\n"), "Allow orbit-web to reach tcp://db:5432,5433");
        assert_eq!(rule_words("orbit-web", "x.example", ""), "Allow orbit-web to reach x.example");
    }

    #[test]
    fn a_review_only_a_terminal_answers_locks_the_settings() {
        use crate::approve::Review;
        assert_eq!(settings_lock(&Review::default()), None);
        let terminal = Review { needs_terminal: Some("The path \"/a\\xff\" is not valid UTF-8.".into()), ..Default::default() };
        assert!(settings_lock(&terminal).is_some_and(|why| why.contains("console")));
        let asking = Review { answered: vec![("Approve?".into(), true)], question: Some("Trust these host keys?".into()), ..Default::default() };
        assert_eq!(settings_lock(&asking), Some("Answer the question below first"));
    }

    #[test]
    fn a_cut_host_keeps_its_first_label_and_domain() {
        // Whole when it fits.
        assert_eq!(cut_host("mirror-6.packages.example.com", 29), "mirror-6.packages.example.com");
        assert_eq!(cut_host("localhost", 4).chars().count(), 4);
        // Many labels: the middle goes, the labels beside the domain come back while they fit.
        assert_eq!(cut_host("us-east-1.s3-mirror.packages.example.com", 31), "us-east-1.…packages.example.com");
        assert_eq!(cut_host("us-east-1.s3-mirror.packages.example.com", 24), "us-east-1.…example.com");
        assert_ne!(cut_host("us-west-2.s3-mirror.packages.example.com", 24), cut_host("us-east-1.s3-mirror.packages.example.com", 24));
        assert_eq!(cut_host("mirror-6.packages.example.com:8443", 26), "mirror-6.…example.com:8443");
        // One label, or no label between the first and the domain: the middle characters go.
        assert_eq!(cut_host("averyveryverylonghostname", 9), "aver…name");
        assert_eq!(cut_host("cli-chat-proxy.grok.com", 17), "cli-chat…grok.com");
        // Under a two-part country suffix the owner is the third label from the end.
        assert_eq!(cut_host("login.accounts.evil.co.uk", 17), "login.…evil.co.uk");
        assert_eq!(cut_host("login.accounts.evil.co.uk", 12), "l…evil.co.uk");
        for room in 0..25 {
            let shown = cut_host("login.accounts.evil.co.uk", room);
            assert!(!shown.ends_with(".…co.uk") && !shown.ends_with("….co.uk"), "{shown} in {room}");
        }
        assert_eq!(cut_host("us-east-1.s3-mirror.packages.example.com", 20), "us-east-…example.com");
        // Addresses lose their middle characters.
        assert_eq!(cut_host("203.0.113.254:8080", 11), "203.0…:8080");
        assert_eq!(cut_host("[2001:db8:0:0:0:0:0:1]:8443", 11), "[2001…:8443");
        // A long name, and odd input: never longer than the room, never a panic.
        let long = format!("{}.packages.example.com", "a".repeat(100));
        assert_eq!(cut_host(&long, 30).chars().count(), 30);
        for odd in ["", ".", "....", "..x..", "ü.ñ.é.ö", "ä", ":", "[", "a.b.c.d:", "日本語.例え.テスト.jp", "a.b.c.co.uk", "x.y.co.uk"] {
            for room in 0..12 {
                assert!(cut_host(odd, room).chars().count() <= room, "{odd:?} in {room}");
            }
        }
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
    fn connection_pages_follow_the_selected_scope_and_keep_the_drawer_independent() {
        let event = |project: &str, aside| NetEvent {
            aside,
            request: String::new(),
            record: project.into(),
            t: 0.,
            at: std::time::UNIX_EPOCH,
            project: project.into(),
            run: project.into(),
            source: String::new(),
            host: "repo.hex.pm".into(),
            port: 443,
            proto: "tls".into(),
            verdict: Verdict::Allowed,
            bytes: None,
            note: String::new(),
            unnamed: false,
        };
        let mut post = event("quiet", false);
        post.verdict = Verdict::Blocked;
        post.proto = "Admission".into();
        post.request = "POST /items/*?page&size".into();
        let facts = post.facts();
        for row in [("Method", "POST"), ("Path", "/items/*"), ("Query keys", "page, size"), ("Port", "443")] {
            assert!(facts.contains(&(row.0, row.1.into())));
        }
        let mut other = post.clone();
        other.request = "POST /settings".into();
        let mut view = RecordedRuns::default();
        view.sync_connections(&Arc::new(VecDeque::from([post.clone(), post, other])), None, true);
        assert_eq!(view.connections.iter().map(|r| r.count).collect::<Vec<_>>(), [2, 1]);
        let mut w = World::default();
        w.projects.push(Project { name: "quiet".into(), path: "/src/quiet".into(), ..Default::default() });
        w.net.past.push(NetSource { record: "quiet".into(), detail: "/src/quiet".into(), ..Default::default() });
        let mut e = event("quiet", false);
        e.verdict = Verdict::Blocked;
        e.port = 8443;
        let target = rule_target(&w, &e).unwrap();
        assert_eq!((target.path.as_str(), target.record.as_str(), target.port), ("/src/quiet", "quiet", 8443));
        w.net.past.clear();
        Arc::make_mut(&mut w.net.runs).push(NetRun {
            id: e.record.clone(),
            path: "/forks/old".into(),
            project: "quiet".into(),
            started: std::time::UNIX_EPOCH,
            live: false,
            ssh_only: None,
        });
        assert!(rule_target(&w, &e).is_none());
        w.projects[0].forks.push(Fork { name: "old".into(), path: "/forks/old".into(), ..Default::default() });
        assert_eq!(rule_target(&w, &e).unwrap().fork.as_deref(), Some("old"));
        e.proto = "Admission".into();
        assert!(rule_target(&w, &e).is_none());
        let mut log = VecDeque::from(vec![event("busy", false); 5000]);
        log.extend([event("quiet", false), event("drawer", true)]);
        let log = Arc::new(log);
        let mut view = RecordedRuns::default();
        let runs = Arc::new(NetRuns::default());
        let changed = view.sync(&runs, &narrowed("quiet", &[]));
        view.sync_connections(&log, Some("drawer"), changed);
        assert_eq!(view.connections.iter().map(|r| (r.at, r.count)).collect::<Vec<_>>(), [(5000, 1)]);
        assert_eq!(view.inspected, [5001]);
        let changed = view.sync(&runs, &Scope::default());
        view.sync_connections(&log, None, changed);
        // The 5000 repeats of one connection are one row.
        assert_eq!(view.connections.iter().map(|r| r.count).collect::<Vec<_>>(), [5000, 1]);
        assert!(view.inspected.is_empty());
        view.sync_connections(&Arc::new(VecDeque::new()), None, false);
        assert!(view.connections.is_empty());
    }

    #[test]
    fn page_controls_reach_the_last_partial_connection_and_go_back() {
        let page = |top| PageRange::new(32, 46., 272., top);
        let first = page(0.);
        assert_eq!((first.start, first.end, first.newer, first.older), (0, 6, 0., 230.));
        let last = page(99999.);
        assert_eq!((last.start, last.end, last.older, last.newer), (26, 32, 1200., 1150.));
        assert_eq!(page(last.newer).older, last.top);
        assert_eq!(PageRange::new(5, 36., 180., 80.).limit, 0.);
        assert_eq!(PageRange::new(0, 46., 272., 80.).end, 0);
    }

    #[test]
    fn recorded_runs_follow_scope_and_include_older_worktree_rows() {
        let mut runs = Arc::new(NetRuns::default());
        let mut view = RecordedRuns::default();
        let append = |index: &mut Arc<NetRuns>, n: usize| {
            Arc::make_mut(index).push(NetRun {
                path: String::new(),
                id: format!("r{n}"),
                ssh_only: None,
                project: ["p", "p-rollout", "q"][n % 3].into(),
                started: std::time::SystemTime::now(),
                live: false,
            });
        };
        for n in 0..6000 {
            append(&mut runs, n);
        }
        view.sync(&runs, &Scope::default());
        assert_eq!(view.rows.len(), 6000);
        assert!(view.sync(&runs, &narrowed("p", &[])));
        assert_eq!(view.rows.len(), 2000);
        let scope = narrowed("p", &["p-rollout"]);
        assert!(view.sync(&runs, &scope));
        assert_eq!(view.rows.len(), 4000);
        assert_eq!(&view.rows[3998..], &[5997, 5998]);
        append(&mut runs, 6000);
        assert!(!view.sync(&runs, &scope));
        assert_eq!(view.rows.last(), Some(&6000));
        view.sync(&runs, &narrowed("absent", &[]));
        assert!(view.rows.is_empty());
    }

    #[test]
    fn host_charts_align_sessions_by_second_and_let_old_traffic_age_out() {
        let mut first = Series::default();
        first.push(2., 100.);
        first.push(30.1, 8.);
        first.push(30.4, 3.);
        let mut second = Series::default();
        second.push(30.8, 6.);
        second.push(32., 1.);
        let values = host_activity([&first, &second].into_iter(), 32.9);
        assert_eq!(&values[27..], &[14., 0., 1.]);
        assert_eq!(values.iter().sum::<f32>(), 15.);
        assert_eq!(host_activity([&first].into_iter(), 60.), vec![0.; 30]);
        let link = Link { hist: first, ..Default::default() };
        assert_eq!(recent_rate(&link, true, 31.), 3.);
        assert_eq!(recent_rate(&link, false, 31.), 0.);
        assert_eq!(recent_rate(&link, true, 40.), 0.);
        let mut w = World::default();
        w.net.sources = vec![NetSource { live: true, ..Default::default() }, NetSource::default()];
        w.net.links = vec![link.clone(), Link { src: 1, ..link.clone() }, link];
        assert_eq!(source_rates(&w, 31.), [6., 0.]);
        assert_eq!(source_rates(&w, 40.), [0., 0.]);
        assert_eq!(w.source_positions(&[1]), [None, Some(0)]);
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
        let rule = |i: usize| Rule { host: format!("host{i}.example"), ports: vec![443], proto: "TLS".into(), ..Default::default() };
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
        assert_eq!(rules.iter().filter(|(_, _, group)| *group == "Model provider").count(), 1);
        // Each host is one row on the map.
        assert_eq!(reached(&w, &Scope::default(), &all).len(), 200);
    }

    #[test]
    fn with_no_session_the_map_lists_only_the_projects_rules() {
        let rule = |host: &str, agent: &str| Rule { host: host.into(), agent: agent.into(), ports: vec![443], proto: "TLS".into(), ..Default::default() };
        let project = Project {
            name: "api".into(),
            policy: Some(Policy { rules: vec![rule("github.com", "")], ..Default::default() }),
            ..Default::default()
        };
        let providers = vec![rule("api.anthropic.com", "claude"), rule("chatgpt.com", "codex")];
        let mut w = World { projects: vec![project], provider_rules: providers, ..Default::default() };
        let scope = narrowed("api", &[]);
        let groups = |w: &World, sources: &[usize]| allowed(w, &scope, sources).iter().map(|(r, _, g)| (r.host.clone(), *g)).collect::<Vec<_>>();
        assert_eq!(groups(&w, &[]), [("github.com".to_string(), "Project rules")]);
        // A box that names no agent may use any provider; one that names an agent, only its own.
        w.net.sources = vec![NetSource { project: "api".into(), ..Default::default() }];
        assert_eq!(groups(&w, &[0]).len(), 3);
        w.net.sources[0].agent = "codex".into();
        assert_eq!(groups(&w, &[0]), [("chatgpt.com".to_string(), "Model provider"), ("github.com".to_string(), "Project rules")]);
    }

    #[test]
    fn one_active_port_does_not_hide_another_waiting_for_approval() {
        let mut p = project("api", "", &["example.org"], &["example.org"]);
        p.policy.as_mut().unwrap().rules[1].ports = vec![443, 8443];
        let net = Net {
            sources: vec![NetSource { project: "api".into(), ..Default::default() }],
            dests: vec![reached_host("example.org", Verdict::Allowed, false).dest],
            links: vec![Link { src: 0, dst: 0, conns: 1, ..Default::default() }],
            ..Default::default()
        };
        let w = World { projects: vec![p], net, ..Default::default() };
        let rows = reached(&w, &narrowed("api", &[]), &[0]);
        let ports: Vec<_> = rows.iter().map(|r| (r.dest.port, r.unused, r.pending)).collect();
        assert_eq!(ports, [(443, false, false), (8443, true, true)]);
        assert_eq!(endpoint("::1", 8443), "[::1]:8443");
    }

    /// A project with two runs that were both refused one host: the map's row and the strip show
    /// the same total, not one run's.
    #[test]
    fn the_strip_counts_every_run_the_map_counts() {
        use crate::model::Refused;
        let refused = |n: usize| Refusals { events: (0..n).map(|_| Refused { at: Some(std::time::SystemTime::now()), host: "pypi.org".into(), ..Default::default() }).collect(), ..Default::default() };
        let run = |id: &str, n: usize| NetSource { project: "api".into(), run: id.into(), record: id.into(), refusals: refused(n), ..Default::default() };
        let net = Net {
            sources: vec![run("r1", 3), run("r2", 4), NetSource { project: "web".into(), run: "r3".into(), refusals: refused(5), ..Default::default() }],
            dests: vec![reached_host("pypi.org", Verdict::Blocked, false).dest],
            links: (0..3).map(|src| Link { src, dst: 0, conns: 1, ..Default::default() }).collect(),
            ..Default::default()
        };
        let w = World { projects: vec![project("api", "", &[], &[]), project("web", "", &[], &[])], net, ..Default::default() };
        let scope = Scope { project: Some("api".into()), ..Default::default() };
        let map = blocked_rows(&w, &scope);
        let strip = w.network_counts(&scope, &w.sources_in(&scope)).attempts;
        assert_eq!(map, [("pypi.org".to_string(), 7)]);
        assert_eq!(strip, crate::model::fmt_count(7));
    }

    /// The blocked panel lists one project's every recorded try at a host, whatever the page shows:
    /// a run's kept record stands for the page's copy of it, and coop's own checks are left out.
    #[test]
    fn the_blocked_panel_lists_the_projects_tries_from_the_page_and_the_kept_records() {
        use crate::model::Refused;
        let at = |secs: u64| Some(std::time::UNIX_EPOCH + std::time::Duration::from_secs(secs));
        let tries = |host: &str, times: &[u64]| Refusals {
            events: times.iter().map(|&t| Refused { host: host.into(), at: at(t), ..Default::default() }).collect(),
            ..Default::default()
        };
        let run = |id: &str, project: &str, folder: &str, refusals: Refusals| NetSource {
            project: project.into(),
            record: id.into(),
            detail: folder.into(),
            refusals,
            ..Default::default()
        };
        let mut api = project("api", "", &[], &[]);
        api.path = "/work/api".into();
        let mut web = project("web", "", &[], &[]);
        web.path = "/work/web".into();
        // The page holds the newest try of r1 only; its kept record holds all three.
        let live = vec![run("r1", "api", "session", tries("pypi.org", &[30])), run("r9", "web", "session", tries("pypi.org", &[50]))];
        let check = Refusals { setup: true, ..tries("pypi.org", &[45]) };
        let kept = vec![
            run("r1", "api", "/work/api", tries("pypi.org", &[10, 20, 30])),
            run("r0", "api", "/work/api", tries("pypi.org", &[5])),
            run("c1", "api", "/work/api", tries("pypi.org", &[44])),
            run("c1", "api", "/work/api", check),
            run("x1", "web", "/work/web", tries("pypi.org", &[40])),
        ];
        let w = World { projects: vec![api, web], net: Net { sources: live, ..Default::default() }, ..Default::default() };
        let listed = |kept: &[NetSource], project: &str, host: &str| {
            blocked_tries(&w, kept, project, host).into_iter().map(|(_, s, e)| (s.record.clone(), e.at)).collect::<Vec<_>>()
        };
        // Newest first, each run once, the other project's tries and coop's check left out.
        assert_eq!(listed(&kept, "api", "pypi.org"), [("r1".to_string(), at(30)), ("r1".into(), at(20)), ("r1".into(), at(10)), ("r0".into(), at(5))]);
        // Before the kept records are read, the page's own runs.
        assert_eq!(listed(&[], "api", "pypi.org"), [("r1".to_string(), at(30))]);
        assert_eq!(listed(&kept, "web", "pypi.org").len(), 2);
        assert!(listed(&kept, "api", "example.org").is_empty());
    }

    #[test]
    fn the_site_tile_matches_activity_even_when_only_requests_were_refused() {
        let now = std::time::SystemTime::now();
        let at = Some(now - std::time::Duration::from_secs(3600));
        let run = |host: &str, n| NetSource {
            project: "api".into(),
            totals: NetTotals { incomplete: true, ..Default::default() },
            refusals: Refusals {
                events: vec![Refused { host: host.into(), kind: "Admission".into(), at, ..Default::default() }; n],
                ..Default::default()
            },
            ..Default::default()
        };
        let mut w = World::default();
        let scope = Scope { project: Some("api".into()), ..Default::default() };
        let mut live = run("chatgpt.com", 139);
        for time in [None, Some(now - NETWORK_WINDOW - std::time::Duration::from_secs(30))] {
            live.refusals.events.push(Refused { host: "old.example".into(), at: time, ..Default::default() });
        }
        w.net.sources = vec![live, NetSource { project: "other".into(), ..run("other.example", 1) }];
        w.net.past.push(run("emisar.dev", 14));
        let counts = w.network_counts(&scope, &w.sources_in(&scope));
        let (tries, sites) = crate::views::activity::listed(&[&w.net.sources[0], &w.net.past[0]]);
        assert_eq!((tries, sites.len()), (153, 2));
        assert_eq!(counts.attempts, tries.to_string());
        assert_eq!(counts.hosts, sites.len().to_string());
        assert_eq!(recent_blocked(&w, &scope), 0);
        assert!(blocked_rows(&w, &scope).is_empty());
        w.net.past.clear();
        w.net.sources[0].refusals.events.clear();
        assert_eq!(w.network_counts(&scope, &w.sources_in(&scope)).hosts, "—");
        w.net.sources[0].totals.incomplete = false;
        assert_eq!(w.network_counts(&scope, &w.sources_in(&scope)).hosts, "0");
    }

    /// A refusal whose destination coop could not read is an attempt, but no host: the map's
    /// Blocked group and the Hosts blocked figure both leave it out, and Attempts blocked counts it.
    #[test]
    fn an_unreadable_destination_is_an_attempt_but_no_host_row() {
        use crate::model::Refused;
        let named = Refused { at: Some(std::time::SystemTime::now()), host: "pypi.org".into(), ..Default::default() };
        let unread = Refused { at: Some(std::time::SystemTime::now()), host: "Unknown site".into(), unnamed: true, ..Default::default() };
        let source = NetSource { project: "api".into(), refusals: Refusals { events: vec![named, unread.clone(), unread], ..Default::default() }, ..Default::default() };
        let net = Net {
            sources: vec![source],
            dests: vec![reached_host("pypi.org", Verdict::Blocked, false).dest, reached_host("Unknown site", Verdict::Blocked, false).dest],
            links: (0..2).map(|dst| Link { src: 0, dst, conns: 1, ..Default::default() }).collect(),
            ..Default::default()
        };
        let w = World { projects: vec![project("api", "", &[], &[])], net, ..Default::default() };
        let scope = Scope { project: Some("api".into()), ..Default::default() };
        let counts = w.network_counts(&scope, &w.sources_in(&scope));
        let map = blocked_rows(&w, &scope);
        assert_eq!(map, [("pypi.org".to_string(), 1)]);
        assert_eq!(counts.hosts, crate::model::fmt_count(map.len() as u64));
        assert_eq!(counts.attempts, crate::model::fmt_count(3));
    }

    fn rule(host: &str, pending: bool) -> Rule {
        Rule { host: host.into(), ports: vec![443], proto: "TLS".into(), agent: String::new(), pending }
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
        allowed(w, scope, &[]).iter().filter(|(r, _, _)| r.pending).map(|(r, _, _)| r.host.clone()).collect()
    }

    fn narrowed(project: &str, also: &[&str]) -> Scope {
        Scope { project: Some(project.into()), run: None, also: also.iter().map(|a| a.to_string()).collect() }
    }

    #[test]
    fn network_approvals_distinguish_pending_checkouts_from_parent_settings() {
        let mut main = project("main", "", &[], &[]);
        main.forks = vec![
            Fork { name: "topic".into(), path: "/forks/topic".into(), approval: Some(Box::default()), ..Default::default() },
            Fork { name: "clean".into(), path: "/forks/clean".into(), ..Default::default() },
        ];
        let child = project("child", "main", &[], &["work.example"]);
        let other = project("other", "", &[], &["elsewhere.example"]);
        let w = World { projects: vec![main, child, other], ..Default::default() };
        let scope = narrowed("main", &[]);
        let (rows, pending) = access_menu(&w, &scope);
        assert_eq!(pending, 2);
        assert_eq!(rows.len(), 3);
        assert_eq!(rows[0].1.unwrap().path, "/forks/topic");
        assert_eq!(rows[1].0.name, "child");
        assert_eq!(rows[2].0.name, "main");
        assert!(rows[2].1.is_none());
        assert_eq!(pending_access(&w, &narrowed("main", &["child"])).count(), 2);
        assert_eq!(pending_access(&w, &Scope::default()).count(), 3);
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

#[cfg(test)]
mod personal_tests {
    #[test]
    fn a_personal_files_heading_names_the_agent_alone() {
        let named = |origin| super::personal_origin(origin);
        assert_eq!(named("codex account work"), ("Codex".into(), "work".into()));
        assert_eq!(named("antigravity editor sessions (all accounts)"), ("Antigravity".into(), String::new()));
    }
}
