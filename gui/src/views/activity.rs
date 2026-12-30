//! Blocked activity owns its own place in history. The map and record drawer
//! describe a particular set of runs. History reads all retained attempts.
use std::cell::RefCell;
use std::collections::{BTreeMap, HashMap, HashSet};
use std::hash::{DefaultHasher, Hash, Hasher};
use std::rc::Rc;
use std::time::{Duration, SystemTime};

use gpui::{Context, Div, Entity, FontWeight, IntoElement, UniformListScrollHandle, div, prelude::*, px, relative, uniform_list};

use crate::input::TextInput;
use crate::live::{self, BlockedHistory};
use crate::model::*;
use crate::theme::{self, MONO, alpha};
use crate::ui::*;

#[derive(Clone, Copy, Default, PartialEq, Hash)]
pub struct View {
    pub hosts: bool,
    pub history: bool,
}

#[derive(Clone, Hash, PartialEq)]
enum Filter {
    Host(String),
    Time(i64, i64),
}

pub struct Activity {
    pub open: bool,
    pub view: View,
    pub loading: bool,
    failed: bool,
    archive: Option<BlockedHistory>,
    pub loaded_at: Option<std::time::Instant>,
    pub(crate) search: Entity<TextInput>,
    filters: Vec<Filter>,
    oldest: bool,
    /// co:op's own checks of the network setup are listed too. They are not an agent's attempts.
    pub setup: bool,
    scroll: UniformListScrollHandle,
    cached: RefCell<Option<(u64, Rc<Results>)>>,
}

impl Activity {
    pub fn new(cx: &mut Context<Shell>) -> Self {
        let search = cx.new(|cx| TextInput::new("Search activity", cx).bare());
        cx.subscribe(&search, |this: &mut Shell, _, nudge: &crate::input::Nudge, cx| {
            if *nudge == crate::input::Nudge::Escape && this.showing_activity() {
                this.dismiss(cx);
            }
        })
        .detach();
        cx.observe(&search, |this, _, cx| {
            this.activity.top();
            cx.notify();
        })
        .detach();
        Self {
            open: false,
            view: View::default(),
            loading: false,
            failed: false,
            archive: None,
            loaded_at: None,
            search,
            filters: Vec::new(),
            oldest: false,
            setup: false,
            scroll: UniformListScrollHandle::new(),
            cached: RefCell::new(None),
        }
    }

    pub fn received(&mut self, history: Option<BlockedHistory>) {
        self.failed = history.is_none();
        if history.is_some() {
            self.archive = history;
            self.loaded_at = Some(std::time::Instant::now());
            self.cached.take();
        }
        self.loading = false;
    }

    /// The runs kept from before the page's own, for the blocked site's panel.
    pub fn kept(&self) -> Option<&[NetSource]> {
        self.archive.as_ref().map(|a| a.sources.as_slice())
    }

    fn top(&self) {
        self.scroll.0.borrow().base_handle.set_offset(Default::default());
    }

    pub fn reset_filters(&mut self, cx: &mut Context<Shell>) {
        self.filters.clear();
        self.oldest = false;
        self.search.update(cx, |i, cx| i.set_text("", cx));
        self.top();
    }

    pub fn query(&self, cx: &Context<Shell>) -> String {
        self.search.read(cx).text()
    }

    pub fn escape(&mut self, cx: &mut Context<Shell>) -> bool {
        if !self.query(cx).is_empty() {
            self.search.update(cx, |i, cx| i.set_text("", cx));
        } else if let Some(at) = self.filters.iter().rposition(|f| !matches!(f, Filter::Time(_, i64::MAX))) {
            // The page opens on the last 24 hours: Escape leaves that window and closes the page.
            self.filters.remove(at);
        } else {
            return false;
        }
        self.top();
        true
    }

    /// Lists what the Network page's figures count: the last 24 hours.
    pub fn last_day(&mut self) {
        let since = SystemTime::now() - crate::model::NETWORK_WINDOW;
        self.filters.push(Filter::Time(unix(since), i64::MAX));
    }

    fn toggle(&mut self, filter: Filter) {
        let remove = self.filters.contains(&filter);
        self.filters.retain(|f| std::mem::discriminant(f) != std::mem::discriminant(&filter));
        if !remove {
            self.filters.push(filter);
        }
        self.top();
    }

    fn results(&self, shell: &Shell, w: &World, cx: &Context<Shell>) -> Rc<Results> {
        let search = self.query(cx).trim().to_lowercase();
        let scope = &shell.scope;
        let archive = self.archive.as_ref().filter(|_| !w.demo);
        let snapshot = archive.filter(|_| self.view.history);
        let pinned = shell.record.as_ref().filter(|_| !self.view.history).map(|r| r.1.as_str());

        // A project filter follows its known forks and worktrees. Basenames
        // alone cannot distinguish two retained checkouts with the same name.
        let mut paths = Vec::new();
        if !scope.is_all() {
            for project in scope.project.iter().chain(&scope.also).filter_map(|name| w.project(name)) {
                paths.push(project.path.as_str());
                paths.extend(project.forks.iter().map(|f| f.path.as_str()).filter(|p| !p.is_empty()));
            }
        }
        let in_scope = |s: &NetSource| scope.is_all() || paths.contains(&s.detail.as_str());

        // World revisions include every traffic sample. Only hash the
        // fields used by this view. A new archive invalidates the cache in received().
        let mut h = DefaultHasher::new();
        (self.oldest, self.setup, self.view.history, &self.filters, &search, pinned, &scope.project, &scope.run, &paths).hash(&mut h);
        // Use the same retained day as the tiles while the full archive loads.
        let past = if snapshot.is_none() && self.view.history { w.net.past.as_slice() } else { &[] };
        let page = || w.net.sources.iter().chain(past);
        for s in page() {
            (&s.record, &s.run, &s.project, &s.detail, &s.agent, s.aside, &s.refusals.session).hash(&mut h);
            if snapshot.is_none() {
                // A record's attempts change at its ends, as coop adds or cuts them, so their count
                // and the times at both ends stand for them all without reading each at every frame.
                let r = &s.refusals;
                let ends = (r.events.first().map(|e| e.at), r.events.last().map(|e| (e.at, &e.name, &e.host)));
                (r.setup, r.started, r.through, r.events.len(), ends).hash(&mut h);
                (r.dns, r.tls, r.packets, r.guard_lower, r.packets_lower).hash(&mut h);
            }
        }
        let key = h.finish();
        if let Some((k, r)) = &*self.cached.borrow()
            && key == *k
        {
            return r.clone();
        }

        let mut sources = Vec::new();
        let selected = |s: &NetSource| {
            if let Some(id) = pinned { s.record == id } else { !s.aside && scope.has_run(&s.project, &s.run) }
        };
        if let Some(history) = snapshot {
            // The historical read already includes SSH refusals. Enrich a
            // matching record with its live agent without counting it twice.
            let map: HashMap<_, _> = w.net.sources.iter().filter(|s| selected(s)).map(|s| (s.record.as_str(), s)).collect();
            for s in &history.sources {
                if !in_scope(s) {
                    continue;
                }
                let live = map.get(s.record.as_str()).copied();
                if scope.run.is_some() && live.is_none() && scope.run.as_deref() != Some(&s.record) {
                    continue;
                }
                sources.push((s, live));
            }
        } else {
            for s in page().filter(|s| selected(s)) {
                let stored = archive.and_then(|a| a.sources.iter().find(|p| p.record == s.record));
                if stored.is_some_and(|p| !in_scope(p)) {
                    continue;
                }
                sources.push((s, stored));
            }
            if sources.is_empty()
                && let Some(id) = pinned
                && let Some(s) = archive.and_then(|a| a.sources.iter().find(|s| s.record == id && in_scope(s)))
            {
                sources.push((s, None));
            }
        }
        let results = Rc::new(Results::from_sources(&sources, &search, &self.filters, self.oldest, self.setup));
        self.cached.replace(Some((key, results.clone())));
        results
    }
}

struct Origin {
    project: String,
    /// The project the run belongs to, for a setup check too.
    home: String,
    path: String,
    agent: String,
    pub setup: bool,
    record: String,
    /// The run's facts, its tooltip under "Show only this run".
    details: Facts,
}

struct Row {
    origin: Rc<Origin>,
    event: Refused,
    reason: String,
}

#[derive(Default)]
struct Host {
    latest: usize,
    count: usize,
    agents: HashSet<String>,
    /// The projects whose agents tried it, newest first.
    projects: Vec<String>,
    unknown: usize,
    setup: usize,
    reasons: HashSet<String>,
    /// Most recent evidence per checkout and port, independent of sort direction.
    targets: BTreeMap<(String, String, u16), usize>,
}

struct Results {
    attempts: Vec<Row>,
    hosts: Vec<Host>,
    /// co:op's own setup checks left out of the list, while they are hidden.
    hidden_setup: usize,
    distribution: Option<Distribution>,
}

pub(crate) fn reason(code: &str) -> String {
    reason_label(code)
}

impl Results {
    fn from_sources(
        sources: &[(&NetSource, Option<&NetSource>)],
        search: &str,
        filters: &[Filter],
        oldest: bool,
        with_setup: bool,
    ) -> Self {
        let mut attempts = Vec::new();
        let mut charted = Vec::new();
        let mut hidden_setup = 0;
        let terms: Vec<_> = search.split_whitespace().collect();
        for &(s, stored) in sources {
            let r = &s.refusals;
            let session =
                if !r.session.is_empty() { r.session.as_str() } else { stored.map(|p| p.refusals.session.as_str()).unwrap_or_default() };
            let agent = if !s.agent.is_empty() { &s.agent } else { stored.map(|p| &p.agent).unwrap_or(&s.agent) };
            let path =
                [Some(s), stored].into_iter().flatten().find(|s| s.detail.starts_with('/')).map(|s| s.detail.clone()).unwrap_or_default();
            // What ran and where first, then when, then the ids, and last what a click does.
            let title = if agent.is_empty() { s.project.clone() } else { format!("{} · {}", s.project, live::title(agent)) };
            let mut details = Facts::titled(title);
            if !path.is_empty() {
                details = details.line(vec![FactText::Mono(crate::onboard::tilde(std::path::Path::new(&path)))]);
            }
            details.rows.push(Fact::Rule);
            if let Some(at) = r.started {
                details = details.pair("Started", vec![FactText::Ago(at)]);
            }
            match (r.started, r.through) {
                (Some(from), Some(to)) => {
                    let ran = to.duration_since(from).unwrap_or_default().as_secs();
                    details = details.pair("Ran for", vec![FactText::Text(crate::model::fmt_dur(ran))]);
                }
                (None, Some(to)) => details = details.pair("Through", vec![FactText::Ago(to)]),
                _ => {}
            }
            // An id is long and only told apart by its start.
            let short = |id: &str| id.chars().take(16).collect::<String>();
            if !session.is_empty() && session != s.record {
                details = details.pair("Session", vec![FactText::Mono(short(session))]);
            }
            details = details.pair("Run", vec![FactText::Mono(short(&s.record))]);
            let counter = |n: Option<u64>, lower| recorded(n.unwrap_or_default(), n.is_some(), lower);
            if r.dns.is_some() || r.tls.is_some() || r.packets.is_some() {
                details = details.pair(
                    "Run totals",
                    vec![
                        FactText::Text(format!("{} DNS requests", counter(r.dns, r.guard_lower))),
                        FactText::Dot,
                        FactText::Text(format!("{} TLS connections", counter(r.tls, r.guard_lower))),
                        FactText::Dot,
                        FactText::Text(format!("{} packets", counter(r.packets, r.packets_lower))),
                    ],
                );
            }
            let setup = r.setup || stored.is_some_and(|p| p.refusals.setup);
            if setup && !with_setup {
                hidden_setup += r.events.len();
                continue;
            }
            let project = if setup { "Network setup".into() } else { s.project.clone() };
            let origin = Rc::new(Origin {
                project,
                home: s.project.clone(),
                path,
                setup,
                agent: agent.clone(),
                record: s.record.clone(),
                details,
            });
            let mut remaining = terms.clone();
            if !remaining.is_empty() {
                let run = format!("{} {} {} {} {}", s.project, origin.project, agent, session, s.record).to_lowercase();
                remaining.retain(|t| !run.contains(t));
            }
            for e in &r.events {
                // The chart draws every bar a time filter could pick, so it ignores that filter.
                if !filters.iter().all(|filter| match filter {
                    Filter::Host(host) => !e.unnamed && host == &e.host,
                    Filter::Time(..) => true,
                }) {
                    continue;
                }
                let in_time = filters.iter().all(|filter| match filter {
                    Filter::Time(start, end) => e.at.is_some_and(|at| (*start..*end).contains(&unix(at))),
                    _ => true,
                });
                let why = reason(&e.reason);
                if !remaining.is_empty() {
                    let text = format!("{} {} {} {} {} {}", e.kind, e.host, e.port, why, e.reason, e.request).to_lowercase();
                    if !remaining.iter().all(|t| text.contains(t)) {
                        continue;
                    }
                }
                charted.extend(e.at.map(unix));
                if in_time {
                    attempts.push(Row { origin: origin.clone(), event: e.clone(), reason: why });
                }
            }
        }
        attempts.sort_by(|a, b| {
            let chronological = if oldest { a.event.at.cmp(&b.event.at) } else { b.event.at.cmp(&a.event.at) };
            a.event.at.is_none().cmp(&b.event.at.is_none()).then(chronological).then_with(|| a.origin.record.cmp(&b.origin.record))
        });
        let mut by_host = HashMap::new();
        for (i, row) in attempts.iter().enumerate().filter(|(_, r)| !r.event.unnamed) {
            let host = by_host.entry(&row.event.host).or_insert_with(|| Host { latest: i, ..Default::default() });
            if row.event.at > attempts[host.latest].event.at {
                host.latest = i
            }
            let origin = &row.origin;
            let e = &row.event;
            if !origin.setup
                && !origin.record.is_empty()
                && (matches!(e.reason.as_str(), "unapproved_name" | "wrong_port") || (e.reason == "fixed_egress_policy" && e.port != 80))
                && e.host.parse::<std::net::IpAddr>().is_err()
            {
                // A DNS-only denial suggests HTTPS, as in net blocked.
                // A bare host query would also match other ports in the run.
                let port = if e.port == 0 { 443 } else { e.port };
                let key = (origin.path.clone(), origin.home.clone(), port);
                let last = host.targets.entry(key).or_insert(i);
                let prev = &attempts[*last].event;
                if (e.port != 0, e.at) > (prev.port != 0, prev.at) {
                    *last = i;
                }
            }
            host.count += 1;
            host.reasons.insert(row.reason.clone());
            if !row.origin.setup && !host.projects.contains(&row.origin.home) {
                host.projects.push(row.origin.home.clone());
            }
            if row.origin.setup {
                host.setup += 1;
            } else if row.origin.agent.is_empty() {
                host.unknown += 1;
            } else {
                host.agents.insert(row.origin.agent.clone());
            }
        }
        let mut hosts: Vec<_> = by_host.into_values().collect();
        hosts.sort_by_key(|h| (std::cmp::Reverse(h.count), h.latest));
        let distribution = Distribution::new(&charted);
        Self { attempts, hosts, hidden_setup, distribution }
    }
}

/// What Blocked activity lists as it opens, on the last 24 hours: every attempt, and each host's
/// count under By host.
#[cfg(test)]
pub(crate) fn listed(sources: &[&NetSource]) -> (usize, Vec<(String, usize)>) {
    let sources: Vec<_> = sources.iter().map(|s| (*s, None)).collect();
    let since = SystemTime::now() - crate::model::NETWORK_WINDOW;
    let r = Results::from_sources(&sources, "", &[Filter::Time(unix(since), i64::MAX)], false, false);
    (r.attempts.len(), r.hosts.iter().map(|h| (r.attempts[h.latest].event.host.clone(), h.count)).collect())
}

fn bound(at: i64) -> String {
    let day = SystemTime::UNIX_EPOCH + Duration::from_secs(at.max(0) as u64);
    format!("{} {}", fmt_day(&iso_day(local_day(day))), clock(day))
}

/// Attempts per day, or per hour when they span less than two days.
struct Distribution {
    /// The first bucket's start, as seconds since the epoch, and each bucket's length.
    low: i64,
    step: i64,
    bins: Vec<usize>,
    /// The newest attempt's time, so a bar of several days ends no later than its day.
    last: i64,
}

impl Distribution {
    fn new(times: &[i64]) -> Option<Self> {
        let (first, last) = (*times.iter().min()?, *times.iter().max()?);
        // The longest whole step that still gives a dozen bars; one bar says nothing.
        let span = last - first;
        let mut step = [86400, 21600, 10800, 3600, 900, 300, 60].into_iter().find(|step| span / step >= 12).filter(|_| span >= 12 * 60)?;
        // Buckets start on a local minute, hour or midnight, so a bar is one whole period.
        let offset = utc_offset();
        let low = loop {
            let low = (first + offset).div_euclid(step) * step - offset;
            if (last - low) / step < 120 {
                break low;
            }
            // More days than 120 bars: each bar takes as many whole days as keep it to 120.
            step += 86400;
        };
        let mut bins = vec![0usize; ((last - low) / step + 1) as usize];
        for &at in times {
            bins[((at - low) / step) as usize] += 1;
        }
        Some(Self { low, step, bins, last })
    }
}

/// The peak's label: the count of the busiest bar and the span each bar covers.
fn per_bar(peak: usize, step: i64) -> String {
    let span = match step {
        3600 => "an hour".to_string(),
        86400 => "a day".to_string(),
        s if s % 86400 == 0 => format!("{} days", s / 86400),
        s if s % 3600 == 0 => format!("{} hours", s / 3600),
        s => format!("{} minutes", (s / 60).max(1)),
    };
    format!("Peak: {} in {span}", fmt_count(peak as u64))
}

/// Where the date labels go under a chart of more than two days: the first bar of each day,
/// at most five of them, as (bar, day).
fn day_marks(days: &[i64]) -> Vec<(usize, i64)> {
    let starts: Vec<(usize, i64)> =
        days.iter().enumerate().filter(|&(i, day)| i == 0 || days[i - 1] != *day).map(|(i, day)| (i, *day)).collect();
    let every = starts.len().div_ceil(5).max(1);
    starts.into_iter().step_by(every).collect()
}

fn distribution(d: &Distribution, filters: &[Filter], shell: &Shell, window: &gpui::Window, cx: &mut Context<Shell>) -> Option<Div> {
    let Distribution { low, step, ref bins, last: newest } = *d;
    let newest = local_day(SystemTime::UNIX_EPOCH + Duration::from_secs(newest.max(0) as u64));
    let peak = *bins.iter().max()?;
    let hourly = step < 86400;
    let at = |ix: usize| SystemTime::UNIX_EPOCH + Duration::from_secs((low + step * ix as i64).max(0) as u64);
    let days = step * bins.len() as i64 > 86400;
    let hour = |ix: usize| clock(at(ix)).chars().take(5).collect::<String>();
    let name = |ix: usize| match (hourly, days) {
        (false, _) => day_label(local_day(at(ix))),
        (true, true) => format!("{} {}", day_label(local_day(at(ix))), hour(ix)),
        (true, false) => hour(ix),
    };
    let last = bins.len() - 1;
    // At most five dates under the bars, at even steps, the last one always.
    let marks: Vec<usize> = if last < 5 { (0..=last).collect() } else { (0..5).map(|i| i * last / 4).collect() };
    // Over two days, whole days under the first bar of each.
    let long = step * bins.len() as i64 > 2 * 86400;
    let day_of: Vec<i64> = (0..bins.len()).map(|ix| local_day(at(ix))).collect();
    // The bar a click selected stays bright and the others dim.
    let selected = filters.iter().find_map(|f| match f {
        Filter::Time(lo, hi) => Some((*lo, *hi)),
        _ => None,
    });
    let filled: Vec<usize> = bins.iter().enumerate().filter(|(_, n)| **n > 0).map(|(i, _)| i).collect();
    let (plot, keyed) = shell.bars_stop(div().id("activity-bars"), "activity-bars", filled, window, cx);
    Some(
        div()
            .flex_none()
            .flex()
            .flex_col()
            .gap(px(theme::SPACE_6))
            .child(div().text_color(theme::muted()).type_xs().child(num(per_bar(peak, step))))
            .child(
                plot
                    .flex()
                    .gap(px(theme::SPACE_2))
                    .h(px(64.))
                    .items_end()
                    .relative()
                    // Return on the bar the keyboard is on shows only its tries, as a click does.
                    .on_action(cx.listener(move |this, _: &crate::OpenStep, _, cx| {
                        let Some(i) = keyed else { return cx.propagate() };
                        this.activity.toggle(Filter::Time(low + step * i as i64, low + step * (i as i64 + 1)));
                        cx.notify()
                    }))
                    .child(div().absolute().left_0().right_0().bottom_0().h(px(1.)).bg(theme::rule()))
                    .children(bins.iter().copied().enumerate().map(|(i, n)| {
                        let (start, end) = (low + step * i as i64, low + step * (i as i64 + 1));
                        let range = Filter::Time(start, end);
                        // Square root: one busy period should not flatten every quieter one to a line.
                        let height = if n == 0 { 0. } else { ((n as f32 / peak as f32).sqrt() * 60.).max(4.) };
                        let when = if step > 86400 {
                            format!("{}\u{a0}– {}", name(i), day_label((local_day(at(i + 1)) - 1).min(newest)))
                        } else if hourly && !days { format!("{} {}", day_label(local_day(at(i))), name(i)) } else { name(i) };
                        div()
                            .id(("bucket", i))
                            .flex_1()
                            .h_full()
                            .flex()
                            .flex_col()
                            .justify_end()
                            .relative()
                            .when(keyed == Some(i), |d| d.child(crate::controls::bar_card(format!("{when}\u{a0}· {} blocked. Return shows only these.", fmt_count(n as u64)))))
                            .when(n > 0, |d| {
                                // The plot is the one Tab stop: Left and Right go from bar to bar.
                                interactive(d)
                                    .tab_stop(false)
                                    .group(format!("bucket-{i}"))
                                    .tipped(format!("{when}\u{a0}· {} blocked. Shows only these.", fmt_count(n as u64)))
                                    .on_click(cx.listener(move |this, _, _, cx| {
                                        this.activity.toggle(range.clone());
                                        cx.notify()
                                    }))
                            })
                            .child(
                                div()
                                    .h(px(height))
                                    .rounded_t(px(theme::RADIUS_2))
                                    .bg(match selected {
                                        _ if keyed == Some(i) => theme::danger(),
                                        // Every bar the time filter covers is bright, so the chart shows
                                        // which part of the history the list under it holds.
                                        Some((lo, hi)) if start < hi && end > lo => theme::danger(),
                                        Some(_) => alpha(theme::danger(), 0.35),
                                        None => alpha(theme::danger(), 0.6),
                                    })
                                    .when(n > 0, |d| d.group_hover(format!("bucket-{i}"), |s| s.bg(theme::danger()))),
                            )
                    })),
            )
            .child(if long {
                let bars = bins.len() as f32;
                div()
                    .relative()
                    .h(px(16.))
                    .text_color(theme::muted())
                    .type_xs()
                    .children(day_marks(&day_of).into_iter().filter(|&(ix, _)| (ix as f32) < bars * 0.92).map(|(ix, day)| {
                        num(day_label(day)).absolute().top_0().left(relative(ix as f32 / bars))
                    }))
            } else {
                div()
                    .flex()
                    .justify_between()
                    .text_color(theme::muted())
                    .type_xs()
                    .children(marks.into_iter().map(|ix| num(name(ix))))
            }),
    )
}

fn when(at: Option<SystemTime>) -> Div {
    let (time, day) = at.map(|at| (clock(at), fmt_day(&iso_day(local_day(at))))).unwrap_or_else(|| ("—".into(), "Unknown".into()));
    div()
        .w(px(96.))
        .flex_none()
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_2))
        .child(num(time).type_sm().text_color(theme::text()))
        .child(div().type_sm().text_color(theme::muted()).child(day))
}

fn column() -> Div {
    div().flex_1().min_w_0().flex().flex_col().gap(px(theme::SPACE_2))
}

fn line() -> Div {
    div().flex().items_center().gap(px(theme::SPACE_16)).px(px(theme::SPACE_16)).w_full()
}

#[track_caller]
fn label(text: String) -> Div {
    div().text_color(theme::text()).font_weight(FontWeight::MEDIUM).clipped(text)
}

#[track_caller]
fn caption(text: String) -> Div {
    div().type_sm().text_color(theme::muted()).clipped(text)
}

/// Who tried: the projects by name, with the agents' icons; or coop's own check.
fn tried_by(projects: &[String], agents: &[&String], setup: bool) -> Div {
    let who = match projects {
        [] if setup => "co:op’s network check".to_string(),
        [] => "Unknown project".to_string(),
        [one] => one.clone(),
        [one, more @ ..] => format!("{one} and {} more", more.len()),
    };
    let agent = match agents {
        [] => "No agent recorded".to_string(),
        [one] => live::title(one),
        many => format!("{} agents", many.len()),
    };
    column()
        .child(label(who))
        .child(
            div()
                .flex()
                .items_center()
                .gap(px(theme::SPACE_6))
                .children(agents.iter().take(3).map(|a| agent_icon(a, RunKind::Run, theme::ICON_SM, theme::muted())))
                .child(caption(agent)),
        )
}

/// The agent column of All tries. The site and the reason share the rest of the row.
const TRY_AGENT: f32 = 190.;

fn table_row(i: usize, results: &Results, hosts: bool, cx: &mut Context<Shell>) -> gpui::Stateful<Div> {
    let host = hosts.then(|| &results.hosts[i]);
    let row = &results.attempts[host.map_or(i, |h| h.latest)];
    let e = &row.event;
    let run = &row.origin;
    // A site on the web's own port reads as its name alone. Another port or transport is part of
    // the address, tcp://host:80. A lookup has no port, so its kind stays a caption.
    let addressed = e.port != 0 && matches!(e.kind.as_str(), "TLS" | "TCP" | "SSH");
    let web = e.kind == "TLS" && e.port == 443;
    let place = if web { e.host.clone() } else if addressed { crate::approve::destination_line(&e.host, &[e.port], &e.kind) } else { e.host.clone() };
    // "Admission" is coop's word for a request it refused on an approved site: the reason says it.
    let kind = if e.kind == "Admission" { "" } else { e.kind.as_str() };
    let port = match (addressed, e.port) {
        (true, _) => String::new(),
        (false, 0) => kind.to_string(),
        (false, port) if kind.is_empty() => format!("port {port}"),
        (false, port) => format!("{kind} · port {port}"),
    };
    // A refused request says which route was asked for: that tells one try from the next, where
    // the port is the same on every row.
    let under = match (e.request.is_empty(), e.port) {
        (true, _) => port,
        (false, 0 | 443) => e.request.clone(),
        (false, other) => format!("{} · port {other}", e.request),
    };
    let filter = Filter::Host(e.host.clone());
    // A click opens the site's panel, where it is reviewed and allowed, for the checkout that
    // tried: the row's own, or for a site the newest that is still in the app.
    let mut tried: Vec<(String, String, u16, String, usize)> = match host {
        Some(h) => h.targets.iter().map(|((path, home, port), at)| (path.clone(), home.clone(), *port, results.attempts[*at].origin.record.clone(), *at)).collect(),
        None => vec![(run.path.clone(), run.home.clone(), e.port, run.record.clone(), 0)],
    };
    tried.sort_by_key(|t| t.4);
    let opens = !e.unnamed && !run.setup && !e.is_request();
    let request = (!hosts && e.is_request()).then(|| NetEvent {
        request: e.request.clone(), record: run.record.clone(), run: run.record.clone(), project: run.home.clone(),
        source: run.agent.clone(), host: e.host.clone(), port: e.port, proto: e.kind.clone(), verdict: Verdict::Blocked,
        note: row.reason.clone(), at: e.at.unwrap_or(SystemTime::UNIX_EPOCH), t: 0., aside: false, unnamed: e.unnamed, bytes: None,
    });
    let site = e.host.clone();
    // A row can change under a stationary pointer when filtering.
    let id = if hosts { format!("blocked-host-{}", e.host) } else { format!("blocked-attempt-{}-{i}-{:?}", run.record, e.at) };
    let item = crate::controls::probe(interactive(line().id(gpui::SharedString::from(id))), || format!("activity row {i}"))
        .h(px(58.))
        .border_t_1()
        .border_color(theme::rule())
        .hover(|s| s.bg(theme::wash_hover()))
        .map(|d| match hosts {
            true if opens => d.tipped(format!("Opens {} to review and allow it", e.host)),
            true => d.tipped(format!("Shows every try to reach {}", e.host)),
            false => {
                let mut details = run.details.clone();
                if !e.request.is_empty() {
                    details = details.pair("Request", vec![FactText::Mono(e.request.clone())]);
                }
                // What happened, in coop's own sentence, under the facts of the run.
                if let Some(said) = live::reason_sentence(&e.reason) {
                    details.rows.push(Fact::Rule);
                    details = details.line(vec![FactText::Text(said)]);
                }
                if opens {
                    details.rows.push(Fact::Rule);
                    details = details.line(vec![FactText::Quiet("Opens this site to review and allow it".into())]);
                }
                let lines = details.lines().join("\n");
                crate::controls::Carded::detailed(d.tooltip(fact_tip(move || details.clone())), lines)
            }
        })
        .on_click(cx.listener(move |this, _, _, cx| {
            if let Some(event) = &request {
                return this.open_connection(event, 1, None, cx);
            }
            let target = opens
                .then(|| {
                    let w = this.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                    tried.iter().find_map(|(path, home, port, record, _)| {
                        let (project, fork) = checkout_at(&w, path, home)?;
                        Some(RuleTarget { project, fork, path: path.clone(), record: record.clone(), port: *port })
                    })
                })
                .flatten();
            if let Some(target) = target {
                return this.open_blocked_target(&site, &target, cx);
            }
            // Nothing to allow it for: co:op's own check, a try with no site name, or a checkout
            // that is no longer in the app. A site's row still lists its tries.
            if hosts {
                let a = &mut this.activity;
                if !a.filters.contains(&filter) {
                    a.toggle(filter.clone());
                }
                a.view.hosts = false;
                cx.notify();
            } else if opens {
                this.say("This checkout is no longer in the app", cx);
            }
        }));
    if let Some(h) = host {
        let mut agents: Vec<&String> = h.agents.iter().collect();
        agents.sort();
        let reason = if h.reasons.len() > 1 { format!("{} different reasons", h.reasons.len()) } else { row.reason.clone() };
        let share = h.count as f32 / results.hosts[0].count as f32;
        item.child(
            div()
                .flex_1()
                .min_w(px(180.))
                .flex()
                .flex_col()
                .gap(px(theme::SPACE_2))
                .child(label(e.host.clone()).font_family(MONO).type_base())
                .child(caption(reason)),
        )
        .child(div().w(px(220.)).flex_shrink(1.).min_w(px(120.)).child(tried_by(&h.projects, &agents, h.setup > 0)))
        .child(
            div()
                .w(px(150.))
                .flex_none()
                .flex()
                .items_center()
                .gap(px(theme::SPACE_8))
                .child(div().flex_1().child(meter(share, alpha(theme::danger(), 0.75))))
                .child(num(fmt_count(h.count as u64)).w(px(52.)).flex().justify_end().text_color(theme::text())),
        )
        .child(
            div()
                .w(px(92.))
                .flex_none()
                .type_base()
                .text_color(theme::body())
                .child(match e.at {
                    Some(at) => ago(("host-seen", i), at).into_any_element(),
                    None => "—".into_any_element(),
                }),
        )
        .child(div().w(px(14.)).flex_none().child(icon(Glyph::Right, theme::ICON_SM, theme::muted())))
    } else {
        let projects = if run.setup { Vec::new() } else { vec![run.home.clone()] };
        let agents: Vec<&String> = if run.agent.is_empty() { Vec::new() } else { vec![&run.agent] };
        item.child(when(e.at))
            .child(div().flex_1().min_w(px(180.)).flex().flex_col().gap(px(theme::SPACE_2)).child(label(place).font_family(MONO).type_base()).when(!under.is_empty(), |d| d.child(caption(under).font_family(MONO))))
            .child(div().w(px(TRY_AGENT)).flex_shrink(1.).min_w(px(120.)).child(tried_by(&projects, &agents, run.setup)))
            .child(div().flex_1().min_w(px(180.)).child(div().text_color(theme::body()).clipped(row.reason.clone())))
    }
}

#[derive(Clone)]
pub struct RuleTarget {
    pub project: String,
    pub fork: Option<String>,
    pub path: String,
    pub record: String,
    pub port: u16,
}

/// The project, and its fork, whose checkout is at `path`. Only simulated records are found by
/// display name: an old checkout can share its folder's name with an unrelated project.
pub(super) fn checkout_at(w: &World, path: &str, home: &str) -> Option<(String, Option<String>)> {
    w.projects.iter().find_map(|p| {
        if w.demo {
            return (p.name == home).then(|| (p.name.clone(), None));
        }
        if path.is_empty() {
            return None;
        }
        if p.path == path {
            return Some((p.name.clone(), None));
        }
        p.forks.iter().find(|f| f.path == path).map(|f| (p.name.clone(), Some(f.name.clone())))
    })
}

impl Host {
    #[cfg(test)]
    fn targets(&self, results: &Results, w: &World) -> Vec<RuleTarget> {
        self.targets
            .iter()
            .filter_map(|((path, home, port), i)| {
                let (project, fork) = checkout_at(w, path, home)?;
                Some(RuleTarget { project, fork, path: path.clone(), record: results.attempts[*i].origin.record.clone(), port: *port })
            })
            .collect()
    }
}

pub fn render(shell: &Shell, w: &World, window: &gpui::Window, cx: &mut Context<Shell>) -> Div {
    let a = &shell.activity;
    let view = a.view;
    let rows = a.results(shell, w, cx);
    let count = rows.attempts.len();
    let hosts = rows.hosts.len();
    let chip = |id: gpui::ElementId, text: String, hint: String, run: Option<&str>| {
        let full = run.map_or_else(|| text.clone(), |id| format!("Run {id}"));
        action(id)
            .tipped(hint)
            .h(px(theme::HEIGHT_REGULAR))
            .px(px(theme::SPACE_12))
            .flex()
            .flex_none()
            .items_center()
            .gap(px(theme::SPACE_6))
            .min_w_0()
            .rounded(px(theme::RADIUS_8))
            .bg(alpha(theme::cyan(), 0.09))
            .text_color(theme::cyan())
            .hover(|s| s.bg(alpha(theme::cyan(), 0.16)))
            .max_w(px(260.))
            .child(div().min_w_0().clipped_as(text, full))
            .child(icon(Glyph::Close, theme::ICON_XS, theme::cyan()))
    };
    // Opened from one run: that run is a filter like the others, and removing it shows all history.
    let pinned = shell.record.as_ref().filter(|_| !view.history).map(|(_, id)| {
        chip("activity-run".into(), format!("Run {}", id.chars().take(7).collect::<String>()), "Show all history".into(), Some(id))
            .on_click(cx.listener(|this, _, _, cx| {
                this.activity.view.history = true;
                this.activity.top();
                this.read_activity(false, cx);
                cx.notify();
            }),
        )
    });
    let pinned_shown = pinned.is_some();
    let toolbar = div()
        .min_h(px(32.))
        .flex_wrap()
        .flex_none()
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        .children(pinned)
        .children(a.filters.iter().enumerate().map(|(i, f)| {
            let text = match f {
                Filter::Host(name) => name.clone(),
                // The window the Network page's figures count.
                Filter::Time(_, hi) if *hi == i64::MAX => "Last 24 hours".to_string(),
                Filter::Time(lo, hi) => {
                    let (from, to) = (bound(*lo), bound(hi - 1));
                    if hi - lo <= 3600 { from } else { format!("{from} – {to}") }
                }
            };
            chip(("clear-filter", i).into(), text, "Remove this filter".into(), None).on_click(cx.listener(move |this, _, _, cx| {
                if i < this.activity.filters.len() {
                    this.activity.filters.remove(i);
                }
                this.activity.top();
                cx.notify();
            }))
        }))
        .when(a.setup || rows.hidden_setup > 0, |d| {
            // Placed, so the window self-test presses it where the layout put it. At the right, apart
            // from the filters: it adds rows, a filter removes them.
            d.child(div().flex_1()).child(crate::controls::probe(
                toggle_chip("activity-setup", if a.setup { "Hide co:op’s network checks" } else { "Show co:op’s network checks" }, (!a.setup).then_some(rows.hidden_setup), a.setup, theme::cyan())
                    .tipped("co:op tries these addresses during network setup and before a filtered box runs, to check that filtering blocks them. No agent made them.")
                    .on_click(cx.listener(|this, _, _, cx| {
                        this.activity.setup = !this.activity.setup;
                        this.activity.top();
                        cx.notify();
                    })),
                || "activity-setup",
            ))
        });
    let has_filters = pinned_shown || !a.filters.is_empty() || a.setup || rows.hidden_setup > 0;
    let error = view.history && a.failed && !w.demo;
    let loading = !w.demo && view.history && a.loading && a.archive.is_none();
    let tab = |id: &'static str, label: &'static str, n: usize, hosts: bool, cx: &mut Context<Shell>| {
        crate::controls::tab(id, label, (!loading).then(|| fmt_count(n as u64)), Mark::None, view.hosts == hosts)
            .on_click(cx.listener(move |this, _, _, cx| {
                this.activity.view.hosts = hosts;
                this.activity.top();
                cx.notify();
            }))
    };
    let summary = tab_bar()
        .child(tab("activity-hosts", "By site", hosts, true, cx))
        .child(tab("activity-attempts", "All tries", count, false, cx))
        .child(div().flex_1())
        .when(a.loading && view.history && !loading, |d| d.child(caption("Reading history…".into())));
    let summary = summary
        .child(
            crate::controls::probe(search_field("clear-activity", &a.search, cx), || "activity search")
                .w(px(SUB_PAGE_SEARCH))
                .id("activity-search")
                .tipped("Finds tries by site, project, agent or reason"),
        );
    let total = if view.hosts { hosts } else { count };
    let head = |text: &'static str| div().type_sm().font_weight(FontWeight::SEMIBOLD).text_color(theme::muted()).child(text);
    let titles = line()
        .h(px(36.))
        .flex_none()
        .map(|d| {
            if view.hosts {
                d.child(div().flex_1().min_w(px(180.)).child(head("Site")))
                    .child(div().w(px(220.)).flex_shrink(1.).min_w(px(120.)).child(head("Agent")))
                    .child(div().w(px(150.)).flex_none().flex().justify_end().child(head("Tries")))
                    .child(div().w(px(92.)).flex_none().child(head("Last seen")))
                    .child(div().w(px(14.)).flex_none())
            } else {
                d.child(
                    action("activity-order")
                        .w(px(96.))
                        .flex_none()
                        .flex()
                        .items_center()
                        .gap(px(theme::SPACE_6))
                        .hover(|s| s.text_color(theme::text()))
                        .tipped(if a.oldest { "Oldest first. Switches to newest first." } else { "Newest first. Switches to oldest first." })
                        .child(head("Time"))
                        .child(icon(if a.oldest { Glyph::SortAscending } else { Glyph::SortDescending }, theme::ICON_SM, theme::muted()))
                        .on_click(cx.listener(|this, _, _, cx| {
                            this.activity.oldest = !this.activity.oldest;
                            this.activity.top();
                            cx.notify()
                        })),
                )
                .child(div().flex_1().min_w(px(180.)).child(head("Site")))
                .child(div().w(px(TRY_AGENT)).flex_shrink(1.).min_w(px(120.)).child(head("Agent")))
                .child(div().flex_1().min_w(px(180.)).child(head("Reason")))
            }
        });
    let filtered = !a.filters.is_empty() || !a.query(cx).trim().is_empty();
    let content = if loading {
        shell.loading_state("Reading history…").into_any_element()
    } else if total == 0 {
        // The title says what the list holds; a sentence under it would offer nothing to do.
        let headline = if error {
            "History unavailable"
        } else if filtered {
            "No matches"
        } else if view.hosts && count > 0 {
            "No named sites"
        } else if rows.hidden_setup > 0 {
            "Nothing blocked for your agents"
        } else {
            "Nothing blocked"
        };
        empty_state(if error { Glyph::Failed } else if filtered { Glyph::Search } else { Glyph::Blocked }, headline, "").into_any_element()
    } else {
        let items = rows.clone();
        let list = uniform_list(
            "activity-list",
            total,
            cx.processor(move |_: &mut Shell, range: std::ops::Range<usize>, _, cx| {
                range.map(|i| table_row(i, &items, view.hosts, cx)).collect()
            }),
        )
        .track_scroll(&a.scroll)
        .reveals_uniform(&a.scroll);
        panel()
            .flex_1()
            .min_h_0()
            .max_h(px(total as f32 * 58. + 38.))
            .flex()
            .flex_col()
            .overflow_hidden()
            .child(titles)
            .child(div().flex_1().min_h_0().relative().child(list.size_full()).child(shell.scroll("activity").uniform_bar(&a.scroll)))
            .into_any_element()
    };
    div()
        .flex_1()
        .min_h_0()
        .flex()
        .flex_col()
        .px(px(theme::SPACE_28))
        .pb(px(theme::SPACE_20))
        .gap(px(theme::SPACE_16))
        // Create rule…'s blocked panel sits beside the list, which keeps its place and filter.
        .when(shell.blocked.is_some(), |d| d.mr(px(PANEL_WIDTH)))
        // One layout with Diagnostics: the tab bar with the search at its right, then the filters,
        // then what they show.
        .child(summary)
        .when(has_filters, |d| d.child(toolbar))
        .when(error && total > 0, |d| {
            d.child(notice(Tone::Warn, "Could not refresh network history", "Shown from the last successful read."))
        })
        .when(!loading, |d| d.children(rows.distribution.as_ref().and_then(|d| distribution(d, &a.filters, shell, window, cx))))
        .child(content)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn the_chart_says_its_peak_and_labels_long_spans_by_day() {
        assert_eq!(per_bar(20, 3600), "Peak: 20 in an hour");
        assert_eq!(per_bar(3, 6 * 3600), "Peak: 3 in 6 hours");
        assert_eq!(per_bar(1, 86400), "Peak: 1 in a day");
        // Six-hour bars over four days: one label at the first bar of each day.
        let days: Vec<i64> = (0..16).map(|i| 100 + (i + 2) / 4).collect();
        assert_eq!(day_marks(&days), [(0, 100), (2, 101), (6, 102), (10, 103), (14, 104)]);
        // Over five days, at most five labels.
        let days: Vec<i64> = (0..40).map(|i| i / 4).collect();
        assert!(day_marks(&days).len() <= 5 && day_marks(&days)[0] == (0, 0));
    }

    #[test]
    fn rule_targets_are_exact_checkouts_and_preserve_the_run_and_port() {
        let source = |id: &str, dir: &str, port: u16, time, setup| NetSource {
            record: id.into(),
            detail: dir.into(),
            project: "app".into(),
            refusals: Refusals {
                setup,
                events: vec![Refused {
                    host: "repo.hex.pm".into(),
                    port,
                    reason: "unapproved_name".into(),
                    at: Some(SystemTime::UNIX_EPOCH + Duration::from_secs(time)),
                    ..Default::default()
                }],
                ..Default::default()
            },
            ..Default::default()
        };
        let project = Project {
            name: "app".into(),
            path: "/active/app".into(),
            forks: vec![Fork { name: "work".into(), path: "/fork/app".into(), ..Default::default() }],
            ..Default::default()
        };
        let w = World { projects: vec![project], ..Default::default() };
        let old = source("gone", "/moved/app", 443, 90, false);
        let probe = source("check", "/active/app", 443, 80, true);
        let first = source("older", "/active/app", 443, 10, false);
        let live = source("latest", "session", 443, 40, false);
        let stored = source("latest", "/active/app", 443, 40, false);
        let lookup = source("dns", "/active/app", 0, 60, false);
        let other_port = source("alt", "/active/app", 8443, 30, false);
        let fork = source("branch", "/fork/app", 443, 12, false);
        let sources = [(&old, None), (&probe, None), (&first, None), (&live, Some(&stored)), (&other_port, None), (&fork, None), (&lookup, None)];
        for oldest in [false, true] {
            let rows = Results::from_sources(&sources, "", &[], oldest, true);
            assert_eq!(rows.attempts.len(), sources.len());
            let targets = rows.hosts[0].targets(&rows, &w);
            assert_eq!(targets.len(), 3);
            assert_eq!(targets[0].record, "latest");
            assert_eq!((targets[1].record.as_str(), targets[1].port), ("alt", 8443));
            assert_eq!(targets[2].fork.as_deref(), Some("work"));
        }
        let rows = Results::from_sources(&sources[..2], "", &[], false, true);
        assert!(rows.hosts[0].targets(&rows, &w).is_empty());
        assert_eq!(rows.hosts[0].count, 2);
        let dns = Results::from_sources(&[(&lookup, None)], "", &[], false, true);
        assert_eq!(dns.hosts[0].targets(&dns, &w)[0].port, 443);
    }

    #[test]
    fn history_filters_intersect_and_host_recency_survives_sorting() {
        let event = |t| Refused {
            host: "docs.example".into(),
            reason: "unapproved_name".into(),
            at: Some(SystemTime::UNIX_EPOCH + Duration::from_secs(t)),
            ..Default::default()
        };
        let run = NetSource {
            project: "coop".into(),
            record: "first".into(),
            refusals: Refusals { events: vec![event(50), event(10), event(10)], ..Default::default() },
            ..Default::default()
        };
        let known = NetSource { agent: "codex".into(), ..Default::default() };
        let other = NetSource {
            record: "second".into(),
            refusals: Refusals { events: vec![event(30), Refused { unnamed: true, ..Default::default() }], ..Default::default() },
            ..Default::default()
        };
        let sources = [(&run, Some(&known)), (&other, None)];
        let all = Results::from_sources(&sources, "", &[], true, true);
        assert_eq!((all.attempts.len(), all.hosts.len()), (5, 1));
        assert!(all.attempts.last().unwrap().event.at.is_none());
        let h = &all.hosts[0];
        assert_eq!((h.count, h.unknown, h.agents.len()), (4, 1, 1));
        assert_eq!(all.attempts[h.latest].event.at, event(50).at);
        let filters = [Filter::Time(10, 50), Filter::Host("docs.example".into())];
        let found = Results::from_sources(&sources, "codex approved", &filters, false, true);
        assert_eq!(found.attempts.len(), 2);
        assert_eq!(Results::from_sources(&sources, "coop codex", &[], false, true).attempts.len(), 3);
        assert!(Results::from_sources(&sources, "coop", &[Filter::Host("other".into())], false, true).attempts.is_empty());
    }

    /// With 200 days of attempts the chart widens its bars rather than piling the oldest days into
    /// the last one: each bar counts exactly what its click filter shows.
    #[test]
    fn a_long_history_keeps_each_bar_to_its_own_days() {
        let start = 1_780_000_000;
        let at = |n: u64| Some(SystemTime::UNIX_EPOCH + Duration::from_secs(start + n * 28_800));
        let events = (0..200 * 3).map(|n| Refused { host: "a.example".into(), at: at(n), ..Default::default() });
        let run = NetSource { refusals: Refusals { events: events.collect(), ..Default::default() }, ..Default::default() };
        let all = Results::from_sources(&[(&run, None)], "", &[], true, true);
        let d = all.distribution.as_ref().unwrap();
        assert!(d.bins.len() <= 120 && d.step == 2 * 86400, "{} bars of {} s", d.bins.len(), d.step);
        for (i, n) in d.bins.iter().enumerate() {
            let range = Filter::Time(d.low + d.step * i as i64, d.low + d.step * (i as i64 + 1));
            assert_eq!(Results::from_sources(&[(&run, None)], "", &[range], true, true).attempts.len(), *n, "bar {i}");
        }
        assert_eq!(d.bins.iter().sum::<usize>(), 600);
        // A bar's filter keeps the chart whole, so the picked bar can stay bright among the others.
        let picked = Results::from_sources(&[(&run, None)], "", &[Filter::Time(d.low, d.low + d.step)], true, true);
        assert_eq!(picked.distribution.as_ref().map(|p| &p.bins), Some(&d.bins));
    }
}
