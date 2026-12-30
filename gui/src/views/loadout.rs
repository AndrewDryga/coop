//! The Loadout page: what agents are given to work with. Its tiles count the MCP servers, the
//! skills, the secrets and the SSH servers with their use, and a press on one shows its table. The forms run in
//! the side panel; coop writes every file, and a project's own file then asks for approval.

use std::time::{Duration, SystemTime};

use gpui::{Focusable, Context, Div, Entity, FocusHandle, FontWeight, SharedString, Stateful, div, prelude::*, px};
use serde_json::{Value, json};

use super::network::review_frame;
use super::secrets::{self, SecretValue, ValueIn, ValueOf, fault_line, label, value_field};
use crate::input::TextInput;
use crate::live;
use crate::loadout::{self, Body, Loadout, McpServer, ProjectLoadout, Saved, SshHost, Token, Use};
use crate::model::*;
use crate::theme;
use crate::ui::*;

static OPENED: std::sync::atomic::AtomicU64 = std::sync::atomic::AtomicU64::new(0);

/// A number for one opening of a form: an answer for an earlier one is dropped.
pub(super) fn opening() -> u64 {
    OPENED.fetch_add(1, std::sync::atomic::Ordering::Relaxed) + 1
}

pub(super) const PROJECT_MENU: &str = "loadout-project";
const KEY_MENU: &str = "loadout-key";

#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum Kind {
    Presets,
    Skills,
    Mcp,
    Secrets,
    Ssh,
}

impl Kind {
    /// The colour of its uses on a chart.
    pub fn color(self) -> gpui::Hsla {
        match self {
            Kind::Mcp => theme::ansi_blue(),
            Kind::Ssh => theme::ansi_magenta(),
            _ => theme::success(),
        }
    }

    const ALL: [Kind; 5] = [Kind::Presets, Kind::Skills, Kind::Mcp, Kind::Secrets, Kind::Ssh];

    fn title(self) -> &'static str {
        match self {
            Kind::Presets => "Presets",
            Kind::Mcp => "MCP servers",
            Kind::Skills => "Skills",
            Kind::Secrets => "Secrets",
            Kind::Ssh => "SSH keys",
        }
    }

    fn glyph(self) -> Glyph {
        match self {
            Kind::Presets => Glyph::Preset,
            Kind::Mcp => Glyph::McpServer,
            Kind::Skills => Glyph::Skill,
            Kind::Secrets => Glyph::SignIn,
            Kind::Ssh => Glyph::Server,
        }
    }
}

#[derive(Default)]
pub struct State {
    /// The table under the tiles. None shows what waits and what was refused.
    pub tab: Option<Kind>,
    pub mcp: Option<McpForm>,
    pub ssh: Option<SshForm>,
    pub skill: Option<super::skills::SkillForm>,
    pub import: Option<super::skills::ImportForm>,
    /// The server or skill whose switch was pressed and where it goes, while coop saves it.
    pub(super) switching: Option<(Kind, String, bool)>,
    /// The offers of an MCP server the person declined, and the one being saved: the save goes on
    /// when its form is closed.
    declined: std::collections::HashSet<OfferKey>,
    adding: Option<OfferKey>,
    /// The last frame drew the card whose token field is open.
    card_drawn: std::cell::Cell<bool>,
}

impl State {
    pub fn panel(&self) -> bool {
        self.mcp.as_ref().is_some_and(|f| !f.inline) || self.ssh.is_some() || self.skill.is_some() || self.import.is_some()
    }

    /// A conversation in view has the token field of its MCP server card open.
    pub fn asking(&self) -> bool {
        self.card_drawn.get() && self.mcp.as_ref().is_some_and(|f| f.inline && !f.busy)
    }

    /// Closes every form.
    pub fn clear(&mut self) {
        (self.mcp, self.ssh, self.skill, self.import) = (None, None, None, None);
    }

    /// Who gets what the open form is about: whether all projects do, and the chosen ones.
    fn sharing(&mut self) -> Option<(&mut bool, &mut Vec<String>)> {
        if let Some(f) = self.mcp.as_mut().filter(|f| !f.inline) {
            Some((&mut f.all, &mut f.projects))
        } else if let Some(f) = self.skill.as_mut() {
            Some((&mut f.all, &mut f.projects))
        } else {
            self.import.as_mut().map(|f| (&mut f.all, &mut f.projects))
        }
    }
}

/// A server co:op does not ask for its tools.
enum ToolsWait {
    /// There is nothing to ask: a program in the box, or no address yet.
    Never,
    For(&'static str),
}

/// How long the token field rests before its value is tried.
const TOKEN_RESTS: f64 = 0.8;

#[derive(Clone, PartialEq)]
enum Tested {
    No,
    Running,
    /// The tools a server offers, as (name, what it says it does), and the seconds it took.
    Tools(Vec<(String, String)>, f64),
    SignedIn,
    Failed(String),
}

pub struct McpForm {
    /// The server as coop gave it. None for a new one.
    was: Option<McpServer>,
    digest: String,
    pub name: Entity<TextInput>,
    program: bool,
    pub address: Entity<TextInput>,
    command: Entity<TextInput>,
    pub token: SecretValue,
    focus: FocusHandle,
    all: bool,
    projects: Vec<String>,
    pub busy: bool,
    pub error: Option<String>,
    armed: bool,
    tested: Tested,
    /// The address and whether it is a new token the shown test was for: a change hides the result.
    tested_for: String,
    /// Which test runs: a token typed since makes its answer old.
    test: u64,
    /// When the token was last typed in.
    typed_at: f64,
    opened: u64,
    /// The conversation whose agent asked for it, and the project it asked for.
    asked: Option<(OfferKey, String)>,
    /// The form is that conversation's card, not the side panel.
    inline: bool,
}

/// A sentence for a conversation's agent, held while the agent works.
pub struct BoxTell {
    thread: usize,
    text: String,
    shown: String,
    /// It is true only in a new box: the old one ends first.
    new_box: bool,
    closed: bool,
}

impl BoxTell {
    pub fn waits_in(&self, thread: &crate::acp::Thread) -> bool {
        thread.goes_on(self.thread)
    }
}

pub struct SshForm {
    /// The server as the projects listed it. None for a new one.
    was: Option<SshHost>,
    held: Held,
    pub host: Entity<TextInput>,
    port: Entity<TextInput>,
    user: Entity<TextInput>,
    key: String,
    /// The folders of the projects that get it.
    projects: Vec<String>,
    /// The keys of the person's SSH agent, as (fingerprint, type, comment). None while coop reads them.
    keys: Option<Result<Vec<(String, String, String)>, String>>,
    /// The private keys in ~/.ssh the agent does not hold, by file name.
    files: Vec<String>,
    busy: bool,
    error: Option<String>,
    armed: bool,
    tested: Tested,
    /// The server as it was typed when `tested` was asked for.
    tested_for: Option<SshHost>,
    opened: u64,
}

// ---- what the page counts ----

type Hours = [(SystemTime, u64, u64)];

/// One tile's line: a value for each step of the window, the steps with a refusal, and the sums.
#[derive(Default, PartialEq, Debug)]
struct Line {
    values: Vec<(u64, u64)>,
    hour: u64,
    uses: u64,
    refused: u64,
}

fn hour_of(at: SystemTime) -> u64 {
    at.duration_since(SystemTime::UNIX_EPOCH).map_or(0, |d| d.as_secs() / 3600)
}

/// How many steps the line has, and the hours in one.
fn window_of(week: bool) -> (u64, u64) {
    if week { (56, 3) } else { (24, 1) }
}

fn line_of<'a>(all: impl Iterator<Item = &'a Hours>, week: bool, now: u64) -> Line {
    let (steps, hours) = window_of(week);
    let mut line = Line { values: vec![(0, 0); steps as usize], hour: now, ..Default::default() };
    for (at, uses, no) in all.flatten() {
        let ago = now.saturating_sub(hour_of(*at));
        if ago >= steps * hours {
            continue;
        }
        let step = (steps - 1 - ago / hours) as usize;
        line.values[step].0 += uses;
        line.values[step].1 += no;
        line.uses += uses;
        line.refused += no;
    }
    line
}

/// Rows need totals, not a full chart for each server.
fn weekly<'a>(uses: impl Iterator<Item = &'a Use>, now: u64) -> (String, u64, Option<SystemTime>) {
    let mut count = 0;
    let mut refused = 0;
    let mut last = None;
    let (steps, hours) = window_of(true);
    for u in uses {
        last = last.max(u.last);
        for &(at, yes, no) in &u.hours {
            if now.saturating_sub(hour_of(at)) < steps * hours {
                count += yes;
                refused += no;
            }
        }
    }
    let text = match (count, last) {
        (0, None) if refused > 0 => "0".to_string(),
        (0, None) => "Not used yet".to_string(),
        (0, Some(at)) => fmt_ago(at),
        (n, Some(at)) => format!("{} · {}", fmt_count(n), fmt_ago(at)),
        (n, None) => fmt_count(n),
    };
    (text, refused, last)
}

/// Keep the keyboard and pointer on the same facts. Build the card only on demand.
pub(super) fn row_hint(row: Stateful<Div>, facts: impl Fn() -> Facts + 'static) -> Stateful<Div> {
    row.when(keys_in_use(), |d| d.detailed(facts().lines().join("\n"))).tooltip(fact_tip(facts))
}

/// “Also in” leaves out the selected project. Include it in the full list on hover.
pub(super) fn access(others: &[String], here: bool, shell: &Shell) -> String {
    let mut projects = others.join(", ");
    if here && let Some(name) = &shell.scope.project {
        if !projects.is_empty() {
            projects.push_str(", ");
        }
        projects.push_str(name);
    }
    if projects.is_empty() { "No projects".into() } else { projects }
}

// ---- which projects ----

pub(super) fn project_label(w: &World, folder: &str) -> String {
    match w.projects.iter().find(|p| p.path == folder) {
        Some(p) => p.name.clone(),
        None => std::path::Path::new(folder).file_name().map_or_else(|| folder.to_string(), |f| f.to_string_lossy().into_owned()),
    }
}

/// A project as the shared servers' file names it, in the window's words.
pub(super) fn named_label(w: &World, name: &str) -> String {
    let folder = w.loadout.projects.iter().find(|p| p.name == name).map_or(name, |p| p.folder.as_str());
    project_label(w, folder)
}

/// Whether a log's project is the one in `folder`: coop logs a folder's resolved path.
fn is_project(l: &Loadout, folder: &str, logged: &str) -> bool {
    folder == logged || l.project(folder).is_some_and(|p| p.name == logged)
}

pub(super) fn scoped<'a>(shell: &Shell, w: &'a World) -> Option<&'a ProjectLoadout> {
    let project = w.project(shell.scope.project.as_deref()?)?;
    w.loadout.project(&project.path)
}

fn on_for(server: &McpServer, project: &ProjectLoadout) -> bool {
    server.all || server.projects.contains(&project.name)
}

/// One SSH server with every project that lists it the same way.
struct SshRow<'a> {
    host: &'a SshHost,
    projects: Vec<&'a ProjectLoadout>,
    /// The first of them whose access request holds the server back.
    waits: Option<&'a ProjectLoadout>,
    /// The key an approval holds, for a file that names none.
    use_key: &'a str,
}

fn ssh_rows<'a>(l: &'a Loadout, only: Option<&ProjectLoadout>) -> Vec<SshRow<'a>> {
    let mut rows: Vec<SshRow> = Vec::new();
    for project in &l.projects {
        for host in &project.ssh {
            let same = |r: &&mut SshRow| (&r.host.host, r.host.port, &r.host.user, &r.host.key, &r.host.host_key) == (&host.host, host.port, &host.user, &host.key, &host.host_key);
            let row = match rows.iter_mut().position(|mut r| same(&&mut r)) {
                Some(at) => &mut rows[at],
                None => {
                    rows.push(SshRow { host, projects: Vec::new(), waits: None, use_key: "" });
                    rows.last_mut().expect("a row was just added")
                }
            };
            row.projects.push(project);
            if host.approved {
                row.use_key = &host.use_key;
            } else {
                row.waits = row.waits.or(Some(project));
            }
        }
    }
    rows.retain(|r| only.is_none_or(|p| r.projects.iter().any(|q| q.folder == p.folder)));
    rows.sort_by(|a, b| a.host.host.cmp(&b.host.host));
    rows
}

// ---- what waits, and what was refused ----

#[derive(Clone)]
enum Act {
    Approve(String),
    Secret(String, String),
    Mcp(String),
    Hidden(String),
}

struct Wait {
    kind: Kind,
    name: String,
    words: &'static str,
    why: String,
    place: String,
    project: String,
    act: Act,
}

fn waits(w: &World, only: Option<&str>) -> Vec<Wait> {
    let l = &w.loadout;
    let one = only.and_then(|name| w.project(name)).map(|p| p.path.as_str());
    let here = |p: &&ProjectLoadout| one.is_none_or(|folder| folder == p.folder);
    let mut all: Vec<Wait> = Vec::new();
    for server in l.servers.iter().filter(|s| s.token == Token::Missing) {
        if one.is_some_and(|folder| l.project(folder).is_none_or(|p| !on_for(server, p))) {
            continue;
        }
        all.push(Wait {
            kind: Kind::Mcp,
            name: server.name.clone(),
            words: "Needs a token",
            why: "Agents cannot use it until you add its token.".into(),
            place: address_shown(server),
            project: String::new(),
            act: Act::Mcp(server.name.clone()),
        });
    }
    for project in l.projects.iter().filter(here) {
        let name = project_label(w, &project.folder);
        for (server, program) in project.mcp.iter().filter(|_| project.mcp_waits) {
            all.push(Wait {
                kind: Kind::Mcp,
                name: server.clone(),
                words: "Waits for approval",
                why: "The project’s file asks for it.".into(),
                place: program.clone(),
                project: name.clone(),
                act: Act::Approve(name.clone()),
            });
        }
    }
    all.extend(secrets::waiting(w, only).into_iter().map(|s| Wait {
        kind: Kind::Secrets,
        words: s.words,
        why: s.why,
        place: s.sites,
        act: if s.approve { Act::Approve(s.project.clone()) } else { Act::Secret(s.project.clone(), s.name.clone()) },
        project: s.project,
        name: s.name,
    }));
    for project in w.projects.iter().filter(|p| p.hidden_files_wait() && only.is_none_or(|name| name == p.name)) {
        all.push(Wait {
            kind: Kind::Secrets,
            name: crate::model::HIDDEN_FILES.into(),
            words: "Needs approval",
            why: "Files shown to boxes changed, so boxes cannot read them.".into(),
            place: String::new(),
            project: project.name.clone(),
            act: Act::Hidden(project.name.clone()),
        });
    }
    for project in l.projects.iter().filter(here) {
        let name = project_label(w, &project.folder);
        for host in project.ssh.iter().filter(|h| !h.approved) {
            all.push(Wait {
                kind: Kind::Ssh,
                name: host.shown(),
                words: "Waits for approval",
                why: "Agents cannot sign in until you approve it.".into(),
                place: signs_in(host),
                project: name.clone(),
                act: Act::Approve(name.clone()),
            });
        }
    }
    all
}

/// How many things on the page wait for the person: the sidebar's number.
pub fn waiting(w: &World, only: Option<&str>) -> usize {
    waits(w, only).len()
}

struct Refused {
    kind: Kind,
    name: String,
    says: String,
    at: SystemTime,
}

fn refusals(w: &World, only: Option<&str>) -> Vec<Refused> {
    let oldest = SystemTime::now() - Duration::from_secs(24 * 3600);
    let folder = only.and_then(|name| w.project(name)).map(|p| p.path.as_str());
    let mut all: Vec<Refused> = Vec::new();
    for r in w.loadout.refused.iter().filter(|r| folder.is_none_or(|f| is_project(&w.loadout, f, &r.project))) {
        let times = if r.count > 1 { format!(" {} times.", r.count) } else { String::new() };
        all.extend(r.last.map(|at| Refused { kind: Kind::Ssh, name: r.what.clone(), says: format!("{}{times}", r.reason), at }));
    }
    let mut counted = |kind: Kind, name: &str, spent: &Hours, says: &str| {
        let recent = spent.iter().filter(|(at, _, no)| *no > 0 && *at >= oldest);
        let (count, last) = recent.fold((0, None), |(n, last), (at, _, no)| (n + no, last.max(Some(*at))));
        all.extend(last.map(|at| Refused { kind, name: name.to_string(), says: format!("{} {says}", plural(count, "request")), at }));
    };
    for (name, spent) in secrets::uses(w, only) {
        counted(Kind::Secrets, name, spent, "it is not approved for");
    }
    for (name, spent) in mcp_uses(w, only) {
        counted(Kind::Mcp, name.rsplit('#').next().unwrap_or(name), spent, "co:op did not let through");
    }
    all.retain(|r| r.at >= oldest);
    all.sort_by_key(|r| std::cmp::Reverse(r.at));
    all
}

pub(super) fn plural(n: u64, one: &str) -> String {
    if n == 1 { format!("1 {one}") } else { format!("{} {one}s", fmt_count(n)) }
}

fn mcp_for(l: &Loadout, p: &ProjectLoadout, name: &str) -> bool {
    match name.split_once('#') {
        Some((of, _)) => of == p.name,
        None => l.servers.iter().any(|s| s.name == name && on_for(s, p)),
    }
}

/// The counted requests of the servers a project gets, or of all of them.
fn mcp_uses<'a>(w: &'a World, only: Option<&str>) -> Vec<(&'a str, &'a Hours)> {
    let l = &w.loadout;
    let project = only.and_then(|name| w.project(name)).and_then(|p| l.project(&p.path));
    let fits = |name: &str| only.is_none() || project.is_some_and(|p| mcp_for(l, p, name));
    l.mcp.iter().filter(|(name, _)| fits(name)).map(|(name, u)| (name.as_str(), u.hours.as_slice())).collect()
}

/// Whether a chart of `only` shows this use.
pub(super) fn mark_shown(w: &World, only: Option<&str>, m: &secrets::UseMark) -> bool {
    let Some(name) = only else { return true };
    let project = w.project(name);
    match m.kind {
        Kind::Mcp => project
            .and_then(|p| w.loadout.project(&p.path))
            .is_some_and(|p| w.loadout.mcp_use(&m.of).is_some() && mcp_for(&w.loadout, p, &m.of)),
        Kind::Ssh => project.is_some_and(|p| is_project(&w.loadout, &p.path, &m.of)),
        _ => project.and_then(|p| p.secrets.as_ref()).is_some_and(|s| s.entries.iter().any(|e| e.name == m.name)),
    }
}

fn ssh_uses<'a>(w: &'a World, only: Option<&str>) -> Vec<&'a Use> {
    let folder = only.and_then(|name| w.project(name)).map(|p| p.path.as_str());
    w.loadout.ssh.iter().filter(|(project, _, _)| folder.is_none_or(|f| is_project(&w.loadout, f, project))).map(|(_, _, u)| u).collect()
}

// ---- the page ----

fn address_shown(server: &McpServer) -> String {
    if server.url.is_empty() {
        return server.program.chars().take(200).collect();
    }
    let rest = server.url.split_once("://").map_or(server.url.as_str(), |(_, rest)| rest);
    let host = rest.split(['/', '?', '#']).next().unwrap_or(rest);
    host.rsplit('@').next().unwrap_or(host).to_string()
}

fn signs_in(host: &SshHost) -> String {
    if host.user.is_empty() { host.shown() } else { format!("{}@{}", host.user, host.shown()) }
}

pub fn render(shell: &Shell, w: &World, window: &gpui::Window, cx: &mut Context<Shell>) -> impl IntoElement {
    let beside = super::network::has_side_panel(shell, w) && super::network::panel_fits(window);
    let preset = super::presets::editor(shell, w, cx);
    let whole = preset.is_some();
    let body = match shell.loadout.tab {
        _ if whole => div().children(preset).into_any_element(),
        None => overview(shell, w, beside, cx).into_any_element(),
        Some(Kind::Presets) => super::presets::table(shell, w, beside, cx).into_any_element(),
        Some(Kind::Mcp) => mcp_table(shell, w, beside, cx).into_any_element(),
        Some(Kind::Skills) => super::skills::table(shell, w, beside, cx).into_any_element(),
        Some(Kind::Secrets) => secrets::table(shell, w, window, cx).into_any_element(),
        Some(Kind::Ssh) => ssh_table(shell, w, beside, cx).into_any_element(),
    };
    div()
        .id("loadout")
        .flex_1()
        .min_h_0()
        .overflow_y_scroll()
        .px(px(theme::SPACE_28))
        .pb(px(theme::SPACE_28))
        .when(beside, |d| d.pr(px(PANEL_WIDTH + 28.)))
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_16))
        .when(!whole, |d| d.child(tiles(shell, w, beside, cx)))
        .when(!whole && !w.loadout.skills_error.is_empty(), |d| d.child(notice(Tone::Warn, "Your skills could not be read", w.loadout.skills_error.clone())))
        .when(!whole && !w.loadout.error.is_empty(), |d| d.child(notice(Tone::Warn, "Your servers could not be read", w.loadout.error.clone())))
        .children(shell.loadout.tab.and_then(|kind| week_chart(w, shell.scope.project.as_deref(), kind)))
        .child(body)
        .scrolled(&shell.scroll("loadout"))
}

/// What co:op counted of one kind: the last 24 hours, or seven days.
fn kind_line(w: &World, only: Option<&str>, kind: Kind, week: bool) -> Line {
    let now = hour_of(SystemTime::now());
    match kind {
        Kind::Mcp => line_of(mcp_uses(w, only).into_iter().map(|(_, h)| h), week, now),
        Kind::Secrets => line_of(secrets::uses(w, only).into_iter().map(|(_, h)| h), week, now),
        Kind::Ssh => line_of(ssh_uses(w, only).into_iter().map(|u| u.hours.as_slice()), week, now),
        // co:op cannot see an agent open a skill, and counts no runs of a preset.
        Kind::Skills | Kind::Presets => Line::default(),
    }
}

/// How many hidden files are shown to boxes, of how many: in the project looked at, or in all of
/// them when none is.
fn hidden_shown(w: &World, only: Option<&str>, project: Option<&ProjectLoadout>) -> Option<(u64, u64)> {
    if only.is_some() {
        return project?.hidden;
    }
    let (shown, total) = w.loadout.projects.iter().filter_map(|p| p.hidden).fold((0, 0), |sum, n| (sum.0 + n.0, sum.1 + n.1));
    (total > 0).then_some((shown, total))
}

fn line_words(kind: Kind, uses: u64, refused: u64) -> String {
    let used = plural(uses, match kind {
        Kind::Mcp => "request",
        Kind::Ssh => "sign-in",
        _ => "use",
    });
    if refused > 0 { format!("{used} · {} refused", fmt_count(refused)) } else { used }
}

/// The first and last points sit on the edges. Each gets half a step.
fn week_plot(kind: Kind, line: Line) -> Div {
    let (steps, hours) = window_of(true);
    let step = 1. / (steps - 1) as f32;
    let mut plot = div().relative().h(px(120.)).w_full();
    for (i, &(yes, no)) in line.values.iter().enumerate() {
        let to = line.hour + 1 - (steps - 1 - i as u64) * hours;
        let left = ((i as f32 - 0.5) * step).max(0.);
        let right = ((i as f32 + 0.5) * step).min(1.);
        plot = plot.child(
            div().id(("week-point", i)).absolute().h_full().left(gpui::relative(left)).w(gpui::relative(right - left))
                .hover(|s| s.bg(theme::wash_hover()))
                .tooltip(fact_tip(move || {
                    let time = |h: u64| SystemTime::UNIX_EPOCH + Duration::from_secs(h * 3600);
                    let start = weekday_time(time(to - hours));
                    let end = if i + 1 == steps as usize { "now".into() } else { weekday_time(time(to)) };
                    Facts::titled(format!("{start} – {end}")).line(vec![FactText::Text(line_words(kind, yes, no))])
                })),
        );
    }
    plot.child(crate::charts::use_line(line.values, theme::cyan(), theme::danger()).size_full())
}

/// Seven days of the open table's use, above it. Nothing while there was none.
fn week_chart(w: &World, only: Option<&str>, kind: Kind) -> Option<Div> {
    let line = kind_line(w, only, kind, true);
    let words = line_words(kind, line.uses, line.refused);
    let end = |text: &'static str| div().type_xs().text_color(theme::faint()).child(text);
    (line.uses + line.refused > 0).then(|| {
        panel()
            .flex_none()
            .px(px(theme::SPACE_16))
            .py(px(theme::SPACE_12))
            .flex()
            .flex_col()
            .gap(px(theme::SPACE_8))
            .child(
                div()
                    .flex()
                    .items_center()
                    .child(div().flex_1().type_md().font_weight(FontWeight::MEDIUM).text_color(theme::text()).child("Last 7 days"))
                    .child(num(words).type_sm().text_color(theme::muted())),
            )
            .child(week_plot(kind, line))
            .child(div().flex().justify_between().child(end("7 days ago")).child(end("Now")))
    })
}

fn tiles(shell: &Shell, w: &World, beside: bool, cx: &mut Context<Shell>) -> Div {
    let only = shell.scope.project.as_deref();
    let project = scoped(shell, w);
    let waiting = waits(w, only);
    let read = w.loadout.loaded;
    let (presets, presets_from) = super::presets::tile(shell, w);
    div().flex_none().flex().gap(px(theme::SPACE_12)).children(Kind::ALL.map(|kind| {
        let count = match kind {
            Kind::Mcp => match project {
                Some(p) => w.loadout.servers.iter().filter(|s| on_for(s, p)).count() + p.mcp.len(),
                None => w.loadout.servers.len() + w.loadout.projects.iter().map(|p| p.mcp.len()).sum::<usize>(),
            },
            Kind::Presets => presets.unwrap_or_default(),
            Kind::Skills => super::skills::count(w, project),
            Kind::Secrets => secrets::count(w, only),
            Kind::Ssh => ssh_rows(&w.loadout, project).len(),
        };
        let line = kind_line(w, only, kind, false);
        let on = shell.loadout.tab == Some(kind);
        let needs = waiting.iter().filter(|n| n.kind == kind).count();
        let known = match kind {
            Kind::Secrets => true,
            Kind::Presets => presets.is_some(),
            _ => read,
        };
        let pill = (needs > 0).then(|| match beside {
            true => div().flex_none().size(px(6.)).rounded_full().bg(theme::attention()),
            false => chip(if needs == 1 { "1 needs you".to_string() } else { format!("{needs} need you") }, theme::attention()),
        });
        let caption = match kind {
            _ if !known => "Reading…".to_string(),
            Kind::Presets => presets_from.clone(),
            // co:op cannot see an agent open a skill, so the tile says where they come from.
            Kind::Skills => super::skills::sources(w, project),
            // Beside the uses: how many of the files that names hide are shown to boxes.
            Kind::Secrets => match hidden_shown(w, only, project) {
                Some((shown, total)) => format!("{} · {shown}/{total} files", line_words(kind, line.uses, line.refused)),
                None => line_words(kind, line.uses, line.refused),
            },
            _ => line_words(kind, line.uses, line.refused),
        };
        let chart = (!matches!(kind, Kind::Skills | Kind::Presets)).then(|| crate::charts::use_line(line.values, theme::cyan(), theme::danger()).size_full());
        let meaning = match kind {
            Kind::Presets => "A preset pairs a lead agent with helpers. A project’s own preset takes priority over a global one with the same name.",
            Kind::Skills => "Skills give agents instructions for specific jobs. Open a skill to choose projects or share a copy.",
            Kind::Mcp => "Requests in the last 24 hours, counted by server name across projects. One tool call can send several requests.",
            Kind::Secrets => "Uses in the last 24 hours across projects that share each secret. Open a secret to review where agents can use it. The files are the ones their names hide: how many you let boxes read, of how many.",
            Kind::Ssh => "SSH sign-ins in the last 24 hours. Open a server to review its login and project access.",
        };
        let action = if on { "Return to requests and refusals." } else { "Open the list." };
        let says = format!("{meaning} {action}");
        let value = figure(if known { count.to_string() } else { "–".to_string() });
        let tile = crate::pieces::stat_tile_marked(kind.glyph(), kind.title(), pill, value, caption, div().size_full().children(chart))
            .when(on, |d| d.bg(theme::raised()).border_color(theme::border_selected()));
        crate::controls::linked_tile(kind.title(), tile, &says).cursor_pointer().on_click(cx.listener(move |this, _, _, cx| {
            this.loadout.tab = if this.loadout.tab == Some(kind) { None } else { Some(kind) };
            if this.loadout.tab == Some(Kind::Presets) {
                this.shut_preset(cx);
                this.read_presets(cx);
            }
            cx.notify();
        }))
    }))
}

fn table_row(id: (&'static str, usize)) -> Stateful<Div> {
    row_frame(div().id(id))
}

pub(super) fn row_frame(base: Stateful<Div>) -> Stateful<Div> {
    base.px(px(theme::SPACE_16)).py(px(theme::SPACE_8)).min_h(px(44.)).flex().items_center().gap(px(theme::SPACE_16)).border_t_1().border_color(theme::rule())
}

pub(super) fn cell(width: f32) -> Div {
    div().flex_none().w(px(width)).min_w_0().type_base().text_color(theme::muted()).truncate()
}

/// A row's first cell: the name, what it waits for, and why in one line below.
pub(super) fn name_cell(name: String, state: Option<&'static str>, why: Option<String>) -> Div {
    div()
        .flex_1()
        .min_w_0()
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_2))
        .child(
            div()
                .flex()
                .items_center()
                .gap(px(theme::SPACE_8))
                .child(div().min_w_0().type_md().font_weight(FontWeight::MEDIUM).text_color(theme::text()).truncate().child(name))
                .children(state.map(|s| chip(s, theme::attention()))),
        )
        .children(why.map(|why| div().type_sm().text_color(theme::muted()).truncate().child(why)))
}

pub(super) fn project_tags(names: &[String], wide: bool) -> Div {
    let shown = if wide { 2 } else { 1 };
    div()
        .flex()
        .items_center()
        .gap(px(theme::SPACE_4))
        .overflow_hidden()
        .children(names.iter().take(shown).map(|name| tag_sized(PillSize::Regular).max_w(px(130.)).child(div().truncate().child(name.clone()))))
        .when(names.len() > shown, |d| d.child(div().flex_none().type_sm().text_color(theme::muted()).child(format!("+{}", names.len() - shown))))
}

fn overview(shell: &Shell, w: &World, beside: bool, cx: &mut Context<Shell>) -> Div {
    let only = shell.scope.project.as_deref();
    let waiting = waits(w, only);
    let refused = refusals(w, only);
    let head = |title: &'static str, count: usize, color: gpui::Hsla| {
        div()
            .h(px(theme::PANEL_HEAD))
            .px(px(theme::SPACE_16))
            .flex()
            .items_center()
            .gap(px(theme::SPACE_8))
            .child(div().type_lg().font_weight(FontWeight::SEMIBOLD).text_color(color).child(title))
            .child(count_num(count.to_string()))
    };
    let none = waiting.is_empty() && refused.is_empty();
    let total = waiting.len();
    let wait_rows = waiting.into_iter().enumerate().map(|(i, n)| {
        let (words, tip) = match &n.act {
            Act::Approve(project) => ("Review", format!("Opens {project}’s access request")),
            Act::Secret(..) if n.words != "Needs a value" => ("Open", "Opens the secret’s form".to_string()),
            Act::Secret(..) => ("Add the value", "Opens the form where you type the value. No agent sees it.".to_string()),
            Act::Mcp(_) => ("Add the token", "Opens the server’s settings".to_string()),
            Act::Hidden(project) => ("Review", format!("Opens the hidden files of {project}")),
        };
        let act = n.act.clone();
        table_row(("loadout-wait", i))
            .child(icon(n.kind.glyph(), theme::ICON_SM, theme::attention()))
            .child(name_cell(n.name, Some(n.words), Some(n.why)))
            .when(!beside, |d| d.child(cell(220.).child(n.place)))
            .when(!beside, |d| d.child(cell(150.).when(!n.project.is_empty(), |d| d.child(project_tags(&[n.project], false)))))
            .child(div().flex_none().w(px(116.)).flex().justify_end().child(ButtonSize::SMALL.button(("loadout-wait-act", i), words, true).tipped(tip).on_click(cx.listener(
                move |this, _, _, cx| match &act {
                    Act::Approve(project) => this.open_approval_here(project, cx),
                    Act::Secret(project, name) => this.open_secret(project, name, cx),
                    Act::Mcp(name) => this.open_mcp(Some(name), cx),
                    Act::Hidden(project) => this.open_hidden_files(project, cx),
                },
            ))))
    });
    let wait_rows: Vec<Stateful<Div>> = wait_rows.collect();
    const MOST: usize = 12;
    let more = refused.len().saturating_sub(MOST);
    let count = refused.len();
    let refused_rows: Vec<Stateful<Div>> = refused
        .into_iter()
        .take(MOST)
        .enumerate()
        .map(|(i, r)| {
            let kind = r.kind;
            row_frame(crate::controls::action(("loadout-refused", i)))
                .hover(|s| s.bg(theme::wash_hover()))
                .on_click(cx.listener(move |this, _, _, cx| {
                    this.loadout.tab = Some(kind);
                    cx.notify();
                }))
                .child(icon(kind.glyph(), theme::ICON_SM, theme::danger()))
                .child(div().flex_none().w(px(if beside { 150. } else { 260. })).type_md().font_weight(FontWeight::MEDIUM).text_color(theme::text()).truncate().child(r.name))
                .child(div().flex_1().min_w_0().type_base().text_color(theme::muted()).truncate().child(r.says))
                .child(ago(("loadout-refused-at", i), r.at).flex_none().type_base().text_color(theme::muted()))
        })
        .collect();
    let quiet = match () {
        _ if !w.loadout.loaded && !w.demo => empty("Reading your servers", ""),
        _ => empty("Select a category to manage agent access.", ""),
    };
    div()
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_16))
        .when(total > 0, |d| d.child(panel().flex().flex_col().overflow_hidden().child(head("Needs you", total, theme::attention())).children(wait_rows)))
        .when(count > 0, |d| {
            d.child(panel().flex().flex_col().overflow_hidden().child(head("Refused", count, theme::text())).children(refused_rows).when(more > 0, |d| {
                d.child(div().px(px(theme::SPACE_16)).py(px(theme::SPACE_8)).border_t_1().border_color(theme::rule()).type_sm().text_color(theme::muted()).child(format!("{more} older ones")))
            }))
        })
        .when(none, |d| d.child(div().pt(px(theme::SPACE_32)).child(quiet)))
}

pub(super) fn table_frame(kind: Kind, count: usize, add: impl IntoElement, columns: Vec<Div>, rows: Vec<gpui::AnyElement>, none: Div) -> Div {
    let head = div()
        .h(px(theme::PANEL_HEAD))
        .px(px(theme::SPACE_16))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        .child(div().type_lg().font_weight(FontWeight::SEMIBOLD).text_color(theme::text()).child(kind.title()))
        .when(count > 0, |d| d.child(count_num(count.to_string())))
        .child(div().flex_1())
        .child(add);
    let blank = rows.is_empty();
    panel()
        .flex()
        .flex_col()
        .overflow_hidden()
        .child(head)
        .when(!blank, |d| d.child(div().px(px(theme::SPACE_16)).pb(px(theme::SPACE_6)).flex().items_center().gap(px(theme::SPACE_16)).children(columns)))
        .children(rows)
        .when(blank, |d| d.child(div().pb(px(theme::SPACE_28)).child(none)))
}

/// The title of a table with nothing in it, for all projects or the selected one.
pub(super) fn none_yet(shell: &Shell, what: &str) -> String {
    match &shell.scope.project {
        Some(project) => format!("{project} has no {what} yet"),
        None => format!("No {what} yet"),
    }
}

pub(super) fn blank_button(id: &'static str, text: &'static str, main: bool) -> Stateful<Div> {
    ButtonSize::REGULAR.button(id, text, main)
}

/// A page with nothing in it yet: what the thing is for, and the way to add the first one.
pub(super) fn blank_page(title: String, says: &'static str, actions: impl IntoIterator<Item = impl IntoElement>) -> Div {
    div()
        .flex_none()
        .w_full()
        .pt(px(96.))
        .pb(px(theme::SPACE_32))
        .flex()
        .flex_col()
        .items_center()
        .text_align(gpui::TextAlign::Center)
        .child(div().type_xl().font_weight(FontWeight::SEMIBOLD).text_color(theme::text()).child(title))
        .child(div().mt(px(theme::SPACE_12)).max_w(px(460.)).type_md().text_color(theme::muted()).child(says))
        .child(div().mt(px(theme::SPACE_24)).flex().gap(px(theme::SPACE_8)).children(actions))
}

pub(super) fn column(text: &'static str, width: Option<f32>) -> Div {
    let label = section_label(text, None);
    match width {
        Some(width) => label.flex_none().w(px(width)),
        None => label.flex_1().min_w_0(),
    }
}

pub(super) fn add_button(id: &'static str, tip: &'static str) -> Stateful<Div> {
    ButtonSize::SMALL.icon(icon(Glyph::Add, theme::ICON_SM, theme::text())).button(id, "Add", false).tipped(tip)
}

const ADDRESS: f32 = 200.;
pub(super) const PROJECTS: f32 = 210.;
pub(super) const PROJECTS_BESIDE: f32 = 150.;
const USED: f32 = 190.;
pub(super) const LAST: f32 = 80.;

fn use_cell(words: String, refused: u64) -> Div {
    div()
        .flex_none()
        .w(px(USED))
        .flex()
        .gap(px(theme::SPACE_4))
        .type_base()
        .text_color(theme::muted())
        .whitespace_nowrap()
        .overflow_hidden()
        .child(words)
        .when(refused > 0, |d| d.child(div().text_color(theme::danger()).child(format!("· {} refused", fmt_count(refused)))))
}

fn server_hint(row: Stateful<Div>, name: &str, projects: String, own: bool, counted: bool, last: Option<SystemTime>) -> Stateful<Div> {
    let name = name.to_string();
    let facts = move || {
        let mut card = Facts::titled(&name).pair("Projects", vec![FactText::Text(projects.clone())]);
        if let Some(at) = last {
            card = card.pair("Last allowed", vec![FactText::Text(weekday_time(at))]);
        }
        let use_note = match (counted, own) {
            (false, _) => "co:op does not count requests to this server.",
            (true, true) => "Allowed and refused requests for this project in the last 7 days.",
            (true, false) => "Last 7 days across projects. Servers at the same address are counted separately by name.",
        };
        let edit = if own { "Set in .agent/project.yaml." } else { "Open Projects in this server’s settings to change access." };
        card.line(vec![FactText::Quiet(use_note.into())]).line(vec![FactText::Quiet(edit.into())])
    };
    if own {
        row.carded(if keys_in_use() { facts().lines().join("\n") } else { String::new() }).tooltip(fact_tip(facts))
    } else {
        row_hint(row, facts)
    }
}

fn mcp_table(shell: &Shell, w: &World, beside: bool, cx: &mut Context<Shell>) -> Div {
    let l = &w.loadout;
    let project = scoped(shell, w);
    let one = shell.scope.project.is_some();
    let mut servers: Vec<&McpServer> = l.servers.iter().collect();
    servers.sort_by_cached_key(|s| (s.token != Token::Missing, project.is_some_and(|p| !on_for(s, p)), s.name.as_str()));
    let mut rows: Vec<gpui::AnyElement> = Vec::new();
    // The servers a project's own file asks for: only that file changes them.
    let own = l.projects.iter().filter(|p| if one { project.is_some_and(|q| q.folder == p.folder) } else { true }).flat_map(|p| p.mcp.iter().map(move |s| (p, s)));
    let mut own: Vec<_> = own.collect();
    own.sort_by_key(|(p, _)| !p.mcp_waits);
    let total = servers.len() + own.len();
    let now = hour_of(SystemTime::now());
    let own_row = |i: usize, p: &ProjectLoadout, name: &str, program: &str| {
        let label = project_label(w, &p.folder);
        let open = label.clone();
        let usage = l.mcp_use(&format!("{}#{name}", p.name));
        let (words, refused, last) = match usage {
            Some(u) => weekly(std::iter::once(u), now),
            None => ("Not counted: runs in the box".to_string(), 0, None),
        };
        table_row(("mcp-own", i))
            .map(|d| server_hint(d, name, label.clone(), true, usage.is_some(), last))
            .child(name_cell(name.to_string(), p.mcp_waits.then_some("Waits for approval"), Some("Set in the project’s .agent/project.yaml".into())))
            .when(!beside, |d| d.child(cell(ADDRESS).child(program.to_string())))
            .child(cell(if beside { PROJECTS_BESIDE } else { PROJECTS }).child(if one { div() } else { project_tags(&[label], !beside) }))
            .when(!beside, |d| d.child(use_cell(words, refused)))
            .child(div().flex_none().w(px(LAST)).flex().justify_end().when(p.mcp_waits, |d| {
                d.child(ButtonSize::SMALL.button(("mcp-own-review", i), "Review", true).tipped(format!("Opens {open}’s access request")).on_click(cx.listener(move |this, _, _, cx| this.open_approval_here(&open, cx))))
            }))
            .into_any_element()
    };
    for (i, (p, (name, program))) in own.iter().enumerate().filter(|(_, (p, _))| p.mcp_waits) {
        rows.push(own_row(i, p, name, program));
    }
    let after: Vec<_> = own.iter().enumerate().filter(|(_, (p, _))| !p.mcp_waits).map(|(i, (p, (name, program)))| own_row(i, p, name, program)).collect();
    for (i, s) in servers.into_iter().enumerate() {
        let open = s.name.clone();
        let (words, refused, last) = if s.counted {
            weekly(l.mcp_use(&s.name).into_iter(), now)
        } else {
            (if s.url.is_empty() { "Not counted: runs in the box" } else { "Not counted" }.to_string(), 0, None)
        };
        let on = project.is_some_and(|p| on_for(s, p));
        let others = if s.all {
            vec!["All projects".to_string()]
        } else {
            s.projects.iter().filter(|n| project.is_none_or(|p| **n != p.name)).map(|n| named_label(w, n)).collect()
        };
        let used_by = match (one, others.is_empty()) {
            // Only this project has it, which its switch says already.
            (true, true) => div(),
            (false, true) => div().child("No project"),
            (true, false) => div().truncate().child(others.join(", ")),
            (false, false) => project_tags(&others, !beside),
        };
        let editing = shell.loadout.mcp.as_ref().and_then(|f| f.was.as_ref()).map(|was| was.name.as_str());
        let toggle = project.map(|p| {
            let moving = shell.loadout.switching.as_ref();
            let shown = moving.filter(|(kind, name, _)| *kind == Kind::Mcp && *name == s.name).map_or(on, |(_, _, to)| *to);
            let why: Option<SharedString> = match () {
                _ if moving.is_some() => Some("Saving".into()),
                _ if editing == Some(s.name.as_str()) => Some("Its settings are open beside the list".into()),
                _ if s.all => Some("Every project gets it. Open it to choose the projects".into()),
                _ => None,
            };
            let (name, at) = (s.name.clone(), p.name.clone());
            let says = if on { "Agents here stop getting it at their next start" } else { "Agents here get it at their next start" };
            crate::controls::switch(("mcp-switch", i), shown, why.clone()).when(why.is_none(), |d| {
                d.tipped(says).on_click(cx.listener(move |this, _, _, cx| {
                    cx.stop_propagation();
                    this.switch_mcp(&name, &at, !on, None, cx);
                }))
            })
        });
        let chosen = shell.loadout.mcp.as_ref().and_then(|f| f.was.as_ref()).is_some_and(|was| was.name == s.name);
        rows.push(
            row_frame(crate::controls::action(("mcp-row", i)))
                .map(|d| {
                    let projects = access(&others, on && !s.all, shell);
                    server_hint(d, &s.name, projects, false, s.counted, last)
                })
                .when(chosen, |d| d.bg(theme::wash_selected()))
                .hover(|d| d.bg(theme::wash_hover()))
                .on_click(cx.listener(move |this, _, _, cx| this.open_mcp(Some(&open), cx)))
                .child(name_cell(s.name.clone(), (s.token == Token::Missing).then_some("Needs a token"), (s.token == Token::Missing).then(|| "Agents cannot use it until you add its token.".to_string())))
                .when(!beside, |d| d.child(cell(ADDRESS).child(address_shown(s))))
                .child(cell(if beside { PROJECTS_BESIDE } else { PROJECTS }).child(used_by))
                .when(!beside, |d| d.child(use_cell(words, refused)))
                .when(one || !beside, |d| d.child(div().flex_none().w(px(LAST)).flex().justify_end().children(toggle)))
                .into_any_element(),
        );
    }
    rows.extend(after);
    let mut columns = vec![column("Name", None)];
    if !beside {
        columns.push(column("Address", Some(ADDRESS)));
    }
    columns.push(column(if one { "Also in" } else { "Projects" }, Some(if beside { PROJECTS_BESIDE } else { PROJECTS })));
    if !beside {
        columns.push(column("Use", Some(USED)));
    }
    if one || !beside {
        columns.push(column(if one { "On" } else { "" }, Some(LAST)).justify_end());
    }
    if rows.is_empty() && l.loaded {
        let add = blank_button("mcp-add-first", "Add an MCP server", true).on_click(cx.listener(|this, _, _, cx| this.open_mcp(None, cx)));
        return blank_page(
            none_yet(shell, "MCP servers"),
            "An MCP server gives agents more tools, such as reading your issues or your error tracker. You choose the projects that get it, and co:op keeps its token out of the sandbox wherever it can.",
            [add],
        );
    }
    let none = empty("Reading your servers", "");
    let add = add_button("mcp-add", "Adds a server and chooses the projects that get it").on_click(cx.listener(|this, _, _, cx| this.open_mcp(None, cx)));
    table_frame(Kind::Mcp, total, add, columns, rows, none)
}

fn ssh_table(shell: &Shell, w: &World, beside: bool, cx: &mut Context<Shell>) -> Div {
    let l = &w.loadout;
    let project = scoped(shell, w);
    let mut found = ssh_rows(l, project);
    let labels = |r: &SshRow| r.projects.iter().map(|p| project_label(w, &p.folder)).collect::<Vec<_>>();
    found.sort_by_key(|r| r.waits.is_none());
    let total = found.len();
    let rows = found.iter().enumerate().map(|(i, r)| {
        let address = r.host.address();
        let used = l.ssh.iter().filter(|(folder, server, _)| *server == address && r.projects.iter().any(|p| p.folder == *folder || p.name == *folder)).map(|(_, _, u)| u);
        let (words, refused, last) = weekly(used, hour_of(SystemTime::now()));
        let names = labels(r);
        let others: Vec<String> = names.iter().filter(|n| shell.scope.project.as_ref() != Some(*n)).cloned().collect();
        let review = r.waits.map(|p| project_label(w, &p.folder)).map(|name| {
            ButtonSize::SMALL.button(("ssh-review", i), "Review", true).tipped(format!("Opens {name}’s access request. Agents sign in once you approve it.")).on_click(cx.listener(move |this, _, _, cx| {
                cx.stop_propagation();
                this.open_approval_here(&name, cx);
            }))
        });
        let (open, folder) = (r.host.clone(), r.projects[0].folder.clone());
        let chosen = shell.loadout.ssh.as_ref().and_then(|f| f.was.as_ref()).is_some_and(|was| was.address() == address && was.user == r.host.user);
        row_frame(crate::controls::action(("ssh-row", i)))
            .map(|d| {
                let (server, projects) = (signs_in(&r.host), names.join(", "));
                row_hint(d, move || {
                    let mut card = Facts::titled(&server).pair("Projects", vec![FactText::Text(projects.clone())]);
                    if let Some(at) = last {
                        card = card.pair("Last sign-in to host", vec![FactText::Text(weekday_time(at))]);
                    }
                    card.line(vec![FactText::Quiet("Sign-ins and refusals cover all users on this host over the last 7 days. Open to change access.".into())])
                })
            })
            .when(chosen, |d| d.bg(theme::wash_selected()))
            .hover(|d| d.bg(theme::wash_hover()))
            .on_click(cx.listener(move |this, _, _, cx| this.open_ssh(Some((&open, &folder)), cx)))
            .child(name_cell(r.host.shown(), r.waits.map(|_| "Waits for approval"), None))
            .when(!beside, |d| d.child(cell(ADDRESS).child(if r.host.user.is_empty() { "Any user".to_string() } else { r.host.user.clone() })))
            .child(cell(if beside { PROJECTS_BESIDE } else { PROJECTS }).child(match (project.is_some(), others.is_empty()) {
                (true, true) => div(),
                (true, false) => div().truncate().child(others.join(", ")),
                _ => project_tags(&names, !beside),
            }))
            .when(!beside, |d| d.child(use_cell(words, refused)))
            .child(div().flex_none().w(px(LAST)).flex().justify_end().children(review))
            .into_any_element()
    });
    let rows: Vec<gpui::AnyElement> = rows.collect();
    let mut columns = vec![column("Server", None)];
    if !beside {
        columns.push(column("Signs in as", Some(ADDRESS)));
    }
    columns.push(column(if project.is_some() { "Also in" } else { "Projects" }, Some(if beside { PROJECTS_BESIDE } else { PROJECTS })));
    if !beside {
        columns.push(column("Use", Some(USED)));
    }
    columns.push(column("", Some(LAST)));
    if rows.is_empty() && l.loaded {
        let add = blank_button("ssh-add-first", "Add an SSH server", true).on_click(cx.listener(|this, _, _, cx| this.open_ssh(None, cx)));
        return blank_page(
            none_yet(shell, "SSH keys"),
            "Agents sign in to the servers you add with your key, and the key never enters the sandbox. Each project asks for your approval before its agents can sign in.",
            [add],
        );
    }
    let none = empty("Reading your servers", "");
    let add = add_button("ssh-add", "Adds a server to the projects you choose. You approve each one after.").on_click(cx.listener(|this, _, _, cx| this.open_ssh(None, cx)));
    table_frame(Kind::Ssh, total, add, columns, rows, none)
}

// ---- the panels ----

pub(super) fn part(title: &'static str, body: impl IntoElement) -> Div {
    div().flex().flex_col().gap(px(theme::SPACE_6)).child(label(title)).child(body)
}

/// A line that explains a field: smaller and quieter than the field's title.
pub(super) fn hint(text: impl Into<SharedString>) -> Div {
    div().type_xs().text_color(theme::faint()).child(text.into())
}

/// A part whose title has a control at the right end of its line.
pub(super) fn beside_title(title: impl Into<SharedString>, control: impl IntoElement) -> Div {
    div().flex().flex_col().gap(px(theme::SPACE_6)).child(div().min_h(px(theme::HEIGHT_SMALL)).flex().items_center().gap(px(theme::SPACE_8)).child(label(title)).child(div().flex_1()).child(control))
}

pub(super) fn field(input: &Entity<TextInput>, bad: bool) -> Div {
    super::project_settings::frame(input, bad).h(px(36.)).child(div().flex_1().min_w_0().type_md().child(input.clone()))
}

pub(super) fn good(text: impl Into<SharedString>) -> Div {
    div().flex().items_start().gap(px(theme::SPACE_6)).type_sm().text_color(theme::success())
        .child(first_line_mark(theme::LINE_SM, icon(Glyph::Ticked, theme::ICON_SM, theme::success())))
        .child(text.into())
}

pub(super) fn body_frame(shell: &Shell, id: &'static str) -> Stateful<Div> {
    div().id(id).flex_1().min_h_0().overflow_y_scroll().p(px(theme::SPACE_20)).flex().flex_col().gap(px(theme::SPACE_16)).scrolled(&shell.scroll(id))
}

/// Delete at the left, which asks once more in place; Cancel and Save at the right.
pub(super) fn foot(delete: Option<(bool, String)>, save: (String, &'static str), busy: bool, why_not: Option<SharedString>, cx: &mut Context<Shell>) -> Div {
    let (save, saving) = save;
    let save = match (busy, why_not) {
        (true, _) => ButtonSize::LARGE.busy("loadout-save", saving),
        (_, Some(why)) => ButtonSize::LARGE.idle("loadout-save", save, why),
        _ => ButtonSize::LARGE.button("loadout-save", save, true).on_click(cx.listener(|this, _, _, cx| this.save_loadout(cx))),
    };
    foot_with(delete, save, busy, cx)
}

pub(super) fn foot_with(delete: Option<(bool, String)>, save: Stateful<Div>, busy: bool, cx: &mut Context<Shell>) -> Div {
    let waits = |s: &Shell| {
        let l = &s.loadout;
        l.mcp.as_ref().is_some_and(|f| f.armed) || l.ssh.as_ref().is_some_and(|f| f.armed) || l.skill.as_ref().is_some_and(|f| f.armed)
    };
    let twice = |button, armed: bool, says: String, cx: &Context<Shell>| crate::ui::tipped_twice(button, armed, waits, format!("{says} Asks once more first."), says, cx);
    let delete = delete.map(|(armed, says)| match armed {
        true => div()
            .flex()
            .gap(px(theme::SPACE_8))
            .child(
                twice(crate::controls::destroys(ButtonSize::LARGE.button("loadout-delete", "Delete it", false), "loadout-delete"), true, says, cx)
                    .text_color(theme::danger())
                    .on_click(cx.listener(|this, _, _, cx| this.delete_loadout(cx))),
            )
            .child(ButtonSize::LARGE.button("loadout-keep", "Keep", false).on_click(cx.listener(|this, _, _, cx| this.arm_loadout(false, cx)))),
        false => div().child(
            twice(ButtonSize::LARGE.button("loadout-delete", "Delete", false), false, says, cx).text_color(theme::danger()).on_click(cx.listener(|this, _, _, cx| this.arm_loadout(true, cx))),
        ),
    });
    div()
        .flex_none()
        .px(px(theme::SPACE_20))
        .py(px(theme::SPACE_16))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        .border_t_1()
        .border_color(theme::rule())
        .children(delete.filter(|_| !busy))
        .child(div().flex_1())
        .child(ButtonSize::LARGE.button("loadout-cancel", "Cancel", false).on_click(cx.listener(|this, _, _, cx| this.close_loadout(cx))))
        .child(save)
}

/// The chosen projects as chips, and the menu that adds one. `chosen` and `offers` are (key, label).
pub(super) fn project_chips(shell: &Shell, chosen: Vec<(String, String)>, offers: Vec<(String, String)>, open: bool, cx: &mut Context<Shell>) -> Div {
    let picking = shell.run_menu == Some(PROJECT_MENU);
    let found = super::tasks::matching(offers.iter().map(|(_, label)| label.as_str()), &shell.menu_filter.read(cx).text());
    let chips: Vec<Div> = chosen
        .into_iter()
        .enumerate()
        .map(|(i, (key, label))| match open {
            false => tag(label),
            true => tag_removable(
                label,
                crate::controls::remove_x(("loadout-project-drop", i)).tipped("Takes this project off").on_click(cx.listener(move |this, _, _, cx| this.loadout_project(&key, false, cx))),
            ),
        })
        .collect();
    let add = (open && !offers.is_empty()).then(|| {
        div()
            .relative()
            .child(super::tasks::add_chip("loadout-project-add", "Add project", picking).on_click(cx.listener(|this, _, window, cx| this.toggle_filter_menu(PROJECT_MENU, window, cx))))
            .when(picking, |d| {
                let card = menu_card("menu-loadout-project", 240., cx)
                    .top(gpui::relative(1.))
                    .left_0()
                    .below_gap(4.)
                    .child(crate::controls::search_field("menu-filter-clear", &shell.menu_filter, cx).mb(px(theme::SPACE_4)))
                    .when(found.is_empty(), |d| d.child(menu_head("No project matches")))
                    .child(menu_rows("loadout-project-rows").children(found.into_iter().map(|n| {
                        let (key, label) = offers[n].clone();
                        menu_row(("loadout-project-choice", n), None, label, None, false).on_click(cx.listener(move |this, _, _, cx| {
                            this.shut_run_menu(cx);
                            this.loadout_project(&key, true, cx);
                        }))
                    })));
                d.child(gpui::deferred(card).with_priority(2))
            })
    });
    div().flex().flex_wrap().items_center().gap(px(theme::SPACE_6)).children(chips).children(add)
}

/// Who gets a server or a skill: all projects, or the chosen ones. `but` is a project not offered.
/// The switch has a line of its own: beside the chips it would stand out of line once they wrap.
pub(super) fn sharing_part(shell: &Shell, w: &World, title: &'static str, (all, projects): (bool, &[String]), but: &str, open: bool, cx: &mut Context<Shell>) -> Div {
    let share = |id: &'static str, text: &'static str, to: bool| {
        segment(id, text, all == to).when(open, |d| {
            let says = if to { "Include every project, including new ones" } else { "Add or remove individual projects below" };
            d.tipped(says).on_click(cx.listener(move |this, _, _, cx| {
                if let Some((all, _)) = this.loadout.sharing() {
                    *all = to;
                }
                cx.notify();
            }))
        })
    };
    let shares = segmented_small([share("loadout-chosen", "Chosen", false), share("loadout-all", "All projects", true)]);
    let chosen: Vec<(String, String)> = projects.iter().map(|p| (p.clone(), named_label(w, p))).collect();
    let mut offers: Vec<(String, String)> = Vec::new();
    for p in w.loadout.projects.iter().filter(|p| !p.name.is_empty() && p.name != but && !projects.contains(&p.name)) {
        if !offers.iter().any(|(name, _)| *name == p.name) {
            offers.push((p.name.clone(), project_label(w, &p.folder)));
        }
    }
    let who = (!all).then(|| project_chips(shell, chosen, offers, open, cx));
    part(title, div().flex().flex_col().gap(px(theme::SPACE_8)).child(div().flex().child(shares)).children(who))
}

fn host_of(url: &str) -> String {
    let rest = url.trim().split_once("://").map_or(url.trim(), |(_, rest)| rest);
    rest.split(['/', '?', '#']).next().unwrap_or("").to_lowercase()
}

/// What is wrong with a server's name as typed. coop decides; this only says the usual reasons early.
fn mcp_name_fault(name: &str, taken: bool) -> Option<&'static str> {
    let name = name.trim();
    match () {
        _ if name.is_empty() => None,
        _ if taken => Some("You already have a server by this name"),
        _ if name.len() > 64 => Some("Use at most 64 characters"),
        _ if !name.chars().all(|c| c.is_ascii_alphanumeric() || matches!(c, '-' | '_')) => Some("Use letters, digits, dashes and underscores"),
        _ => None,
    }
}

fn address_fault(url: &str) -> Option<&'static str> {
    let url = url.trim();
    let web = ["https://", "http://"].iter().any(|s| url.starts_with(s));
    let starting = ["https://", "http://"].iter().any(|s| s.starts_with(url));
    (!url.is_empty() && !web && !starting || web && host_of(url).is_empty() && url.len() > 8).then_some("Use a full address, such as https://mcp.example.com/mcp")
}

impl McpForm {
    fn new(l: &Loadout, was: Option<McpServer>, here: Option<String>, cx: &mut Context<Shell>) -> Self {
        let of = was.clone().unwrap_or_default();
        McpForm {
            digest: l.digest.clone(),
            name: input("sentry", &of.name, cx),
            program: !of.program.is_empty() && of.url.is_empty(),
            address: input("https://mcp.example.com/mcp", &of.url, cx),
            command: input("npx -y @acme/mcp-server", &of.program, cx),
            token: SecretValue::new(),
            focus: cx.focus_handle(),
            all: of.all,
            projects: if was.is_some() { of.projects } else { here.into_iter().collect() },
            was,
            busy: false,
            error: None,
            armed: false,
            tested: Tested::No,
            tested_for: String::new(),
            test: 0,
            typed_at: 0.,
            opened: opening(),
            asked: None,
            inline: false,
        }
    }

    /// The form is the open card of this offer and holds what the card shows: a message still
    /// being written can change the address after the form opened.
    fn answers(&self, key: OfferKey, asked: &loadout::Asked, cx: &gpui::App) -> bool {
        self.inline && self.asked.as_ref().is_some_and(|(k, _)| *k == key) && self.address.read(cx).text() == asked.url && self.name.read(cx).text() == asked.name
    }

    pub fn token_empty(&self) -> bool {
        self.token.is_empty()
    }

    /// What co:op knows of the tools at the address as typed.
    fn seen(&self, cx: &gpui::App) -> &Tested {
        if self.tested_for == self.address.read(cx).text() { &self.tested } else { &Tested::No }
    }

    /// Why co:op does not ask the server for its tools yet, if it does not.
    fn tools_wait(&self, cx: &gpui::App) -> Option<ToolsWait> {
        let address = self.address.read(cx).text();
        let was = self.was.as_ref();
        match () {
            _ if self.program || host_of(&address).is_empty() || address_fault(&address).is_some() => Some(ToolsWait::Never),
            _ if was.is_some_and(|was| was.token == Token::Own && !was.testable) => Some(ToolsWait::For("co:op cannot sign in to this server the way its headers ask.")),
            _ if self.token.is_empty() && (self.moved(cx) || was.is_some_and(|was| was.token == Token::Missing)) => Some(ToolsWait::For("Add the token to see them.")),
            _ => None,
        }
    }

    /// The token field, for a key in it. A test's answer was for the token before it.
    pub fn token_typed(&mut self) -> (&mut SecretValue, &mut Option<String>) {
        (self.tested, self.test, self.typed_at) = (Tested::No, self.test + 1, now());
        (&mut self.token, &mut self.error)
    }

    fn moved(&self, cx: &gpui::App) -> bool {
        self.was.as_ref().is_some_and(|was| was.token != Token::None && host_of(&was.url) != host_of(&self.address.read(cx).text()))
    }

    fn why_not(&self, l: &Loadout, cx: &gpui::App) -> Option<&'static str> {
        let (name, address, command) = (self.name.read(cx).text(), self.address.read(cx).text(), self.command.read(cx).text());
        let taken = self.was.is_none() && l.servers.iter().any(|s| s.name == name.trim());
        let same = self.was.as_ref().is_some_and(|was| {
            let place = if self.program { !was.url.is_empty() || was.program != command.trim() } else { was.url != address.trim() };
            !place && self.token.is_empty() && was.all == self.all && was.projects == self.projects
        });
        match () {
            _ if name.trim().is_empty() => Some("Give the server a name"),
            _ if mcp_name_fault(&name, taken).is_some() => Some("Fix the name first"),
            _ if self.program && command.trim().is_empty() => Some("Add the command that starts it"),
            _ if !self.program && (host_of(&address).is_empty() || address_fault(&address).is_some()) => Some("Add the server’s address"),
            _ if !self.program && self.moved(cx) && self.was.as_ref().is_some_and(|w| w.token == Token::Own) => Some("Change this server’s address in your mcp.json, with its headers"),
            _ if !self.program && self.moved(cx) && self.token.is_empty() => Some("Enter the token for the new address"),
            _ if same => Some("Nothing has changed"),
            _ => None,
        }
    }

    fn json(&self, cx: &gpui::App) -> Value {
        let text = |on: bool, field: &Entity<TextInput>| if on { field.read(cx).text().trim().to_string() } else { String::new() };
        json!({
            "digest": self.digest,
            "new": self.was.is_none(),
            "name": self.name.read(cx).text().trim(),
            "url": text(!self.program, &self.address),
            "program": text(self.program, &self.command),
            "all": self.all,
            "projects": if self.all { Vec::new() } else { self.projects.clone() },
        })
    }

    fn body(&self, cx: &gpui::App) -> Body {
        if self.program { Body::new(&self.json(cx)) } else { Body::with_token(&self.json(cx), self.token.text()) }
    }
}

/// An MCP server an agent asked for in a conversation, as a card there. The name, the address and
/// the reason are the agent's; whether the server is already there is co:op's. Only a press adds it.
pub fn mcp_card(
    shell: &Shell,
    key: OfferKey,
    dir: &str,
    about: &str,
    (taken, whole, declined): (bool, bool, bool),
    uid: usize,
    cx: &mut Context<Shell>,
) -> Option<Div> {
    let asked = loadout::asked(about)?;
    let facts = shell.offer_facts.borrow();
    let l = facts.loadout.clone();
    // A fork's conversation runs in the fork's folder: its servers are its project's.
    // coop's own name for the project, which its lists go by, and the one the window shows.
    let listed = l.project(dir).filter(|p| !p.name.is_empty());
    let project = listed.map(|p| p.name.clone());
    let label = facts.paths.get(dir).cloned().or_else(|| project.as_ref().map(|p| p.rsplit('/').next().unwrap_or(p).to_string()));
    drop(facts);
    let have = l.servers.iter().find(|s| s.name == asked.name);
    let same = have.is_some_and(|s| s.url == asked.url);
    let given = project.as_ref().is_some_and(|p| have.is_some_and(|s| same && (s.all || s.projects.contains(p))));
    let form = shell.loadout.mcp.as_ref().filter(|f| f.answers(key, &asked, cx));
    shell.loadout.card_drawn.set(shell.loadout.card_drawn.get() || form.is_some());
    let busy = shell.loadout.adding.is_some() || matches!(&shell.loadout.switching, Some((Kind::Mcp, name, _)) if *name == asked.name);
    let (title, color) = match () {
        _ if given => (format!("{} is added", asked.name), theme::success()),
        _ if declined || shell.loadout.declined.contains(&key) => (format!("You declined {}", asked.name), theme::muted()),
        _ if taken => (format!("The request for {} is closed", asked.name), theme::muted()),
        _ => (format!("Add the MCP server {}?", asked.name), theme::attention()),
    };
    let open = !given && !taken;
    let line = |name: &'static str, value: Div| div().flex().items_baseline().gap(px(theme::SPACE_12)).child(div().flex_none().w(px(64.)).type_base().text_color(theme::muted()).child(name)).child(value.flex_1().min_w_0());
    let body = div()
        .px(px(theme::SPACE_16))
        .py(px(theme::SPACE_12))
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_8))
        .child(
            div()
                .flex()
                .items_center()
                .gap(px(theme::SPACE_8))
                .child(icon(Glyph::McpServer, theme::ICON_MD, color))
                .child(div().flex_1().min_w_0().type_md().font_weight(FontWeight::MEDIUM).text_color(theme::text()).child(title)),
        )
        .when(!asked.why.is_empty() && open, |d| d.child(div().type_base().text_color(theme::muted()).child(format!("“{}”", asked.why))))
        .child(line("Address", mono(asked.url.clone()).text_color(theme::body()).whole()));
    let frame = div().w_full().max_w(px(520.)).rounded(px(theme::RADIUS_12)).border_1().border_color(theme::ring()).bg(theme::surface());
    if !open {
        return Some(frame.child(body));
    }
    let clash = have.is_some() && !same;
    let own = listed.is_some_and(|p| p.mcp.iter().any(|(name, _)| *name == asked.name));
    let elsewhere = shell.loadout.panel();
    let why_not = match () {
        _ if busy => Some("Adding"),
        // What is still being written can turn into another address.
        _ if !whole => Some("The agent is still writing"),
        _ if elsewhere => Some("Finish the form that is open first"),
        _ if !l.loaded => Some("co:op is still reading your MCP servers"),
        _ if label.is_none() => Some("Ask for it in a project’s conversation"),
        _ if project.is_none() => Some("co:op is still reading this project"),
        _ if clash => Some("You have another server by this name"),
        _ if own => Some("This project has its own server by this name"),
        _ => None,
    };
    let (project, label) = (project.unwrap_or_default(), label.unwrap_or_default());
    let choose = (have.is_none() && why_not.is_none()).then(|| {
        let (asked, project) = (asked.clone(), project.clone());
        ButtonSize::SMALL
            .icon(icon(Glyph::Add, theme::ICON_SM, theme::muted()))
            .ghost(("chat-mcp-projects", uid), "Add project", false)
            .tipped("Opens the whole form, where you choose the projects that get it.")
            .on_click(cx.listener(move |this, _, _, cx| this.open_asked_mcp(key, &asked, &project, false, cx)))
    });
    let body = body.when(!project.is_empty(), |d| {
        d.child(line("Projects", div().flex().items_center().gap(px(theme::SPACE_4)).child(div().type_base().text_color(theme::text()).child(label)).children(choose)))
    });
    // A server that is there already has its token.
    let token = (have.is_none() && !own && !project.is_empty()).then(|| {
        const EMPTY: &str = "Paste it if the server needs one";
        let field = match form {
            Some(form) => value_field(ValueOf { of: ValueIn::Mcp, value: &form.token, sent: 0, focus: &form.focus, empty: EMPTY, bad: false }, cx).into_any_element(),
            None => {
                let (asked, project, able) = (asked.clone(), project.clone(), why_not.is_none());
                action(("chat-mcp-token", uid))
                    .h(px(36.))
                    .px(px(theme::SPACE_12))
                    .flex()
                    .items_center()
                    .rounded(px(theme::RADIUS_8))
                    .bg(theme::inset())
                    .border_1()
                    .border_color(theme::border_field())
                    .type_md()
                    .text_color(theme::placeholder())
                    .child(EMPTY)
                    .when(able, |d| d.hover(|s| s.border_color(theme::border_hover())).cursor_text().on_click(cx.listener(move |this, _, window, cx| {
                        this.open_asked_mcp(key, &asked, &project, true, cx);
                        if let Some(form) = this.loadout.mcp.as_ref() {
                            window.focus(&form.focus, cx);
                        }
                    })))
                    .into_any_element()
            }
        };
        part("Token", div().child(field)).child(hint("Sent to this server only. co:op adds it outside the box wherever it can."))
    });
    let other = clash.then(|| hint(format!("Your server {} has another address: {}", asked.name, have.map(|s| if s.url.is_empty() { "a program in the box" } else { s.url.as_str() }).unwrap_or_default())));
    let shared = (same && !given).then(|| {
        let saved = have.is_some_and(|s| s.token == Token::Saved);
        hint(if saved { "You have this server already. Add gives this project its saved token too." } else { "You have this server already, for other projects." })
    });
    let name = asked.name.clone();
    // The key of the button holds all it saves: a changed address is another button.
    let guard = format!("chat-mcp-add-{key:?}-{}-{}-{project}", asked.name, asked.url);
    let decline = match busy {
        true => ButtonSize::REGULAR.idle(("chat-mcp-decline", uid), "Decline", "Adding"),
        false => ButtonSize::REGULAR.button(("chat-mcp-decline", uid), "Decline", false).tipped("Adds nothing and tells the agent").on_click(cx.listener(move |this, _, _, cx| this.decline_mcp(key, &name, cx))),
    };
    let add = match why_not {
        _ if busy => ButtonSize::REGULAR.busy(("chat-mcp-add", uid), "Adding…"),
        Some(why) => ButtonSize::REGULAR.idle(("chat-mcp-add", uid), "Add", why),
        None => ButtonSize::REGULAR.button(("chat-mcp-add", uid), "Add", true).tipped("Agents of this project get its tools. This agent’s box starts again to have them.").on_click(cx.listener(move |this, _, _, cx| match same {
            true => this.switch_mcp(&asked.name, &project, true, Some((key, &asked.url)), cx),
            false => this.add_asked_mcp(key, &asked, &project, cx),
        })),
    };
    let add = crate::controls::guarded_offer(add, guard, cx);
    let foot = div()
        .px(px(theme::SPACE_16))
        .py(px(theme::SPACE_12))
        .border_t_1()
        .border_color(theme::rule())
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        .child(div().flex_1().min_w_0().type_base().text_color(theme::muted()).child("Not added until you press Add"))
        .child(decline)
        .child(add);
    let error = form.and_then(|f| f.error.clone()).map(|error| notice(Tone::Warn, "Not added", error));
    Some(frame.child(body.children(token).children(shared).children(other).children(error)).child(foot))
}

/// The frame of a server's tools, one row each.
fn tool_rows(rows: impl Iterator<Item = [Div; 2]>) -> Div {
    div()
        .p(px(theme::SPACE_12))
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_8))
        .rounded(px(theme::RADIUS_8))
        .bg(theme::inset())
        .border_1()
        .border_color(theme::rule())
        .children(rows.map(|row| div().flex().gap(px(theme::SPACE_12)).children(row)))
}

pub fn mcp_panel(shell: &Shell, w: &World, cx: &mut Context<Shell>) -> Option<Div> {
    let form = shell.loadout.mcp.as_ref().filter(|f| !f.inline)?;
    let l = &w.loadout;
    let open = !form.busy;
    let close = icon_button("close-loadout", Glyph::Close, "Closes the form. Nothing is saved.").on_click(cx.listener(|this, _, _, cx| this.close_loadout(cx)));
    let name = form.name.read(cx).text();
    let taken = form.was.is_none() && l.servers.iter().any(|s| s.name == name.trim());
    let (name_says, address_says) = (mcp_name_fault(&name, taken), address_fault(&form.address.read(cx).text()));
    let way = |id: &'static str, text: &'static str, program: bool| {
        segment(id, text, form.program == program).when(open, |d| {
            d.on_click(cx.listener(move |this, _, _, cx| {
                if let Some(form) = this.loadout.mcp.as_mut() {
                    (form.program, form.tested) = (program, Tested::No);
                }
                cx.notify();
            }))
        })
    };
    let ways = segmented([way("mcp-web", "Web address", false), way("mcp-program", "Program in the box", true)]);
    let own = form.was.as_ref().is_some_and(|was| was.token == Token::Own);
    let saved = form.was.as_ref().is_some_and(|was| was.token == Token::Saved);
    let token = match (form.program, own) {
        (true, _) => None,
        (_, true) => Some(part("Token", hint("This server signs in with headers of its own. Change them in your mcp.json."))),
        _ => {
            let empty = match (saved, form.moved(cx)) {
                (true, true) => "Enter the token for the new address",
                (true, false) => "Leave empty to keep the saved token",
                _ => "Paste it if the server needs one",
            };
            let of = ValueOf { of: ValueIn::Mcp, value: &form.token, sent: 0, focus: &form.focus, empty, bad: false };
            Some(part("Token", div().child(value_field(of, cx))).child(hint("Sent to this server only. co:op adds it outside the box wherever it can.")))
        }
    };
    let tools = match form.tools_wait(cx) {
        Some(ToolsWait::Never) => None,
        Some(ToolsWait::For(why)) => Some(part("Tools it offers", hint(why))),
        None => Some(match form.seen(cx) {
            Tested::Tools(tools, _) => div()
                .flex()
                .flex_col()
                .gap(px(theme::SPACE_6))
                .child(div().flex().items_center().gap(px(theme::SPACE_8)).child(label("Tools it offers")).child(count_num(tools.len().to_string())))
                .children((!tools.is_empty()).then(|| {
                    tool_rows(tools.iter().take(40).map(|(name, says)| {
                        [
                            div().flex_none().w(px(170.)).truncate().child(mono(name.clone()).type_sm().text_color(theme::text())),
                            div().flex_1().min_w_0().type_sm().text_color(theme::muted()).truncate().child(says.lines().next().unwrap_or("").to_string()),
                        ]
                    }))
                    .when(tools.len() > 40, |d| d.child(hint(format!("{} more", tools.len() - 40))))
                })),
            Tested::Failed(why) => {
                let again = ButtonSize::SMALL.button("mcp-tools-again", "Try again", false).tipped("Connects from this Mac and asks once more").on_click(cx.listener(|this, _, _, cx| this.test_loadout(cx)));
                beside_title("Tools it offers", again).child(notice(Tone::Warn, "The server did not answer as an MCP server", why.clone()))
            }
            _ => part(
                "Tools it offers",
                tool_rows((0..5).map(|i| [div().flex_none().w(px(170.)).child(scramble(9 + (i * 5) % 8, 90 + i).type_sm()), div().flex_1().min_w_0().overflow_hidden().child(scramble(24 + (i * 7) % 11, 190 + i).type_sm())])),
            ),
        }),
    };
    let body = body_frame(shell, "mcp-body")
        .when(form.was.is_none(), |d| d.child(part("Name", field(&form.name, name_says.is_some())).children(name_says.map(fault_line))))
        .child(part("Runs as", div().flex().child(ways)))
        .map(|d| match form.program {
            true => d.child(part("Command", field(&form.command, false)).child(hint("Runs beside the agent in the box, with the project’s access and nothing more."))),
            false => d.child(part("Address", field(&form.address, address_says.is_some())).children(address_says.map(fault_line))),
        })
        .children(token)
        .child(sharing_part(shell, w, "Projects", (form.all, &form.projects), "", open, cx))
        .children(tools)
        .when_some(form.error.clone(), |d, error| d.child(notice(Tone::Warn, "Not saved", error)));
    let delete = form.was.as_ref().map(|_| (form.armed, "Takes this server and its token off this Mac. Agents stop getting it at their next start.".to_string()));
    let state = match form.was.as_ref() {
        None => ("New", theme::muted()),
        Some(was) if was.token == Token::Missing => ("Needs a token", theme::attention()),
        Some(_) => ("Ready", theme::success()),
    };
    let title = form.was.as_ref().map_or("Add an MCP server".to_string(), |was| was.name.clone());
    let foot = foot(delete, ("Save".to_string(), "Saving…"), form.busy, form.why_not(l, cx).map(Into::into), cx);
    Some(review_frame(state, "MCP server".to_string(), None, close, title, body, Some(foot)))
}

impl SshForm {
    fn port(&self, cx: &gpui::App) -> Option<u16> {
        let text = self.port.read(cx).text();
        if text.trim().is_empty() { Some(22) } else { text.trim().parse().ok().filter(|n| *n > 0) }
    }

    fn typed(&self, cx: &gpui::App) -> SshHost {
        SshHost {
            host: self.host.read(cx).text().trim().to_string(),
            port: self.port(cx).unwrap_or(0),
            user: self.user.read(cx).text().trim().to_string(),
            key: self.key.clone(),
            // A server's identity a file pins holds for that server only.
            host_key: self.was.as_ref().filter(|was| was.host == self.host.read(cx).text().trim()).map(|was| was.host_key.clone()).unwrap_or_default(),
            ..Default::default()
        }
    }

    fn entry_changed(&self, cx: &gpui::App) -> bool {
        let new = self.typed(cx);
        self.was.as_ref().is_none_or(|was| (&was.host, was.port, &was.user, &was.key) != (&new.host, new.port, &new.user, &new.key))
    }

    /// What the last test said of the server as it is typed now.
    fn seen(&self, cx: &gpui::App) -> &Tested {
        if self.tested_for.as_ref() == Some(&self.typed(cx)) { &self.tested } else { &Tested::No }
    }

    /// Whether Save waits for a sign-in that worked: with a new server, and one whose sign-in changed.
    fn needs_test(&self, cx: &gpui::App) -> bool {
        self.entry_changed(cx) && *self.seen(cx) != Tested::SignedIn
    }

    /// What the form still lacks for a test.
    fn missing(&self, cx: &gpui::App) -> Option<&'static str> {
        let host = self.host.read(cx).text();
        match () {
            _ if host.trim().is_empty() => Some("Add the server’s host"),
            _ if ssh_host_fault(&host).is_some() => Some("Fix the host first"),
            _ if self.port(cx).is_none() => Some("Fix the port first"),
            _ if self.user.read(cx).text().trim().is_empty() => Some("Add the user to sign in as"),
            _ if self.key.is_empty() => Some("Choose a key first"),
            _ => None,
        }
    }

    fn why_not(&self, cx: &gpui::App) -> Option<&'static str> {
        self.missing(cx).or_else(|| match () {
            _ if self.needs_test(cx) => Some("Test the server first"),
            _ if self.projects.is_empty() => Some("Choose at least one project, or delete the server"),
            _ if !self.entry_changed(cx) && self.changes(cx).is_empty() => Some("Nothing has changed"),
            _ => None,
        })
    }

    fn changes(&self, cx: &gpui::App) -> Vec<(String, Value)> {
        self.held.changes(&self.typed(cx), &self.projects)
    }
}

/// What each project's file holds of the open server, as this form last read or wrote it.
#[derive(Default)]
struct Held {
    /// The projects that list it, each with its entry. A save that stops half way leaves the ones it
    /// wrote here as written, so the next one goes on from them.
    had: Vec<(String, SshHost)>,
    /// Each project's settings when the form was drawn from them: a save is refused once they change.
    digests: Vec<(String, String)>,
}

impl Held {
    /// What Save sends to each project whose file must change: (folder, the form for coop).
    fn changes(&self, new: &SshHost, projects: &[String]) -> Vec<(String, Value)> {
        let host = json!({"host": new.host, "port": new.port, "user": new.user, "key": new.key, "host_key": new.host_key});
        let same = |h: &SshHost| (&h.host, h.port, &h.user, &h.key, &h.host_key) == (&new.host, new.port, &new.user, &new.key, &new.host_key);
        let mut all: Vec<(String, Value)> = Vec::new();
        for folder in projects {
            let had = self.had.iter().find(|(f, _)| f == folder).map(|(_, h)| h);
            if !had.is_some_and(same) {
                all.push((folder.clone(), json!({"digest": self.digest(folder), "was": had.map(SshHost::address).unwrap_or_default(), "host": host})));
            }
        }
        all.extend(self.removals().into_iter().filter(|(folder, _)| !projects.contains(folder)));
        all
    }

    /// Takes the server out of every file that holds it.
    fn removals(&self) -> Vec<(String, Value)> {
        self.had.iter().map(|(folder, h)| (folder.clone(), json!({"digest": self.digest(folder), "was": h.address(), "host": null}))).collect()
    }

    fn digest(&self, folder: &str) -> &str {
        self.digests.iter().find(|(f, _)| f == folder).map_or("", |(_, d)| d)
    }

    /// Notes the projects a stopped save wrote. `new` is what they hold now, None once taken out.
    fn wrote(&mut self, done: &[String], new: impl Fn(&str) -> Option<SshHost>, now: &Loadout) {
        for folder in done {
            self.had.retain(|(f, _)| f != folder);
            self.had.extend(new(folder).map(|h| (folder.clone(), h)));
            self.digests.retain(|(f, _)| f != folder);
            self.digests.extend(now.project(folder).map(|p| (folder.clone(), p.digest.clone())));
        }
    }
}

fn ssh_host_fault(host: &str) -> Option<&'static str> {
    let host = host.trim();
    match () {
        _ if host.contains('@') => Some("Put the user in its own field"),
        _ if host.contains("://") || host.contains('/') || host.contains(char::is_whitespace) => Some("Use a host name, such as staging.example.com"),
        _ if host.trim_matches(['[', ']']).parse::<std::net::IpAddr>().is_ok() => Some("Use the server’s host name, not its address"),
        _ => None,
    }
}

/// A file name that needs no quoting in a shell: the only kind shown in a command to copy.
fn plain_file(name: &str) -> bool {
    !name.is_empty() && !name.starts_with('-') && name.chars().all(|c| c.is_ascii_alphanumeric() || matches!(c, '.' | '_' | '-'))
}

fn short_print(print: &str) -> String {
    let chars: Vec<char> = print.chars().collect();
    if chars.len() <= 30 { print.to_string() } else { chars[..18].iter().chain(['…'].iter()).chain(chars[chars.len() - 10..].iter()).collect() }
}

pub fn ssh_panel(shell: &Shell, w: &World, cx: &mut Context<Shell>) -> Option<Div> {
    let form = shell.loadout.ssh.as_ref()?;
    let l = &w.loadout;
    let open = !form.busy;
    let close = icon_button("close-loadout", Glyph::Close, "Closes the form. Nothing is saved.").on_click(cx.listener(|this, _, _, cx| this.close_loadout(cx)));
    let host_says = ssh_host_fault(&form.host.read(cx).text());
    let bad_port = form.port(cx).is_none();
    let keys: &[(String, String, String)] = match &form.keys {
        Some(Ok(keys)) => keys,
        _ => &[],
    };
    // A key is shown by the name its owner gave it; the file and the approval hold its fingerprint.
    let key_name = |print: &str| match keys.iter().find(|(p, _, _)| p == print) {
        Some((_, kind, comment)) => format!("{} · {kind}", if comment.is_empty() { short_print(print) } else { comment.clone() }),
        None => short_print(print),
    };
    let picking = shell.run_menu == Some(KEY_MENU);
    let label = if form.key.is_empty() { "Choose a key".to_string() } else { key_name(&form.key) };
    let key = match (&form.keys, keys.is_empty()) {
        (None, _) => div().flex().child(ButtonSize::REGULAR.idle("ssh-key", label, "Reading the keys in your SSH agent")),
        (_, true) if form.key.is_empty() => div().type_base().text_color(theme::muted()).child(match &form.keys {
            Some(Err(why)) => why.clone(),
            _ => "Your SSH agent holds no key yet.".to_string(),
        }),
        _ => div()
            .relative()
            .flex()
            .child(ButtonSize::REGULAR.chevron().button("ssh-key", label, false).when(picking, |d| d.bg(theme::wash_control_hover())).on_click(cx.listener(|this, _, _, cx| {
                this.run_menu = if this.run_menu == Some(KEY_MENU) { None } else { Some(KEY_MENU) };
                cx.notify();
            })))
            .when(picking && open, |d| {
                let mut card = menu_card("menu-loadout-key", 320., cx).top(gpui::relative(1.)).left_0().below_gap(4.);
                for (n, (print, _, _)) in keys.iter().enumerate() {
                    let print = print.clone();
                    card = card.child(menu_row(("ssh-key-choice", n), None, key_name(&print), None, print == form.key).on_click(cx.listener(move |this, _, _, cx| {
                        if let Some(form) = this.loadout.ssh.as_mut() {
                            form.key = print.clone();
                        }
                        this.shut_run_menu(cx);
                    })));
                }
                d.child(gpui::deferred(card).with_priority(2))
            }),
    };
    // What adds a key the agent does not hold, ready to paste into a terminal.
    let commands: Vec<String> = match form.files.is_empty() {
        false => form.files.iter().take(3).map(|f| format!("ssh-add ~/.ssh/{f}")).collect(),
        true if form.keys.is_some() && keys.is_empty() => vec!["ssh-keygen -t ed25519 && ssh-add".to_string()],
        true => Vec::new(),
    };
    let key_says = (!commands.is_empty()).then(|| match (keys.is_empty(), form.files.is_empty()) {
        (true, true) => "Make one in a terminal. It shows up here by itself.",
        (true, false) => "Add one in a terminal. It shows up here by itself.",
        _ => "To use another key, add it in a terminal:",
    });
    let commands = commands.into_iter().enumerate().map(|(n, command)| {
        let copied = command.clone();
        div()
            .h(px(theme::HEIGHT_REGULAR))
            .pl(px(theme::SPACE_12))
            .pr(px(theme::SPACE_4))
            .flex()
            .items_center()
            .gap(px(theme::SPACE_8))
            .rounded(px(theme::RADIUS_8))
            .bg(theme::inset())
            .border_1()
            .border_color(theme::rule())
            .child(mono(command).flex_1().min_w_0().truncate().text_color(theme::body()))
            .child(
                crate::controls::small_icon_button(("ssh-add-copy", n))
                    .tipped("Copy the command")
                    .child(icon(Glyph::Copy, theme::ICON_SM, theme::muted()))
                    .on_click(cx.listener(move |this, _, _, cx| this.copy(&copied, cx))),
            )
    });
    let key = part("Your key", key).children(key_says.map(hint)).children(commands);
    let row = form.was.as_ref().and_then(|was| ssh_rows(l, None).into_iter().find(|r| r.host.address() == was.address() && r.host.user == was.user && form.held.had.iter().any(|(f, _)| r.projects.iter().any(|p| p.folder == *f))));
    let chosen: Vec<(String, String)> = form.projects.iter().map(|p| (p.clone(), project_label(w, p))).collect();
    let offers = l.projects.iter().filter(|p| p.error.is_empty() && !form.projects.contains(&p.folder)).map(|p| (p.folder.clone(), project_label(w, &p.folder))).collect();
    let chips = project_chips(shell, chosen, offers, open, cx);
    let waits = row.as_ref().is_some_and(|r| r.waits.is_some());
    let tested = match form.seen(cx) {
        Tested::SignedIn => Some(good(format!("Signed in as {}", form.user.read(cx).text().trim()))),
        Tested::Failed(why) => Some(notice(Tone::Warn, "Could not sign in", why.clone())),
        _ => None,
    };
    let body = body_frame(shell, "ssh-body")
        .child(
            div()
                .flex()
                .items_start()
                .gap(px(theme::SPACE_12))
                .child(part("Host", field(&form.host, host_says.is_some())).flex_1().min_w_0().children(host_says.map(fault_line)))
                .child(part("Port", field(&form.port, bad_port)).flex_none().w(px(88.)).children(bad_port.then(|| fault_line("Use 1 to 65535")))),
        )
        .child(part("User", field(&form.user, false)))
        .child(key)
        .child(part("Projects", chips))
        .children(tested)
        .when_some(form.error.clone(), |d, error| d.child(notice(Tone::Warn, "Not saved", error)));
    let count = form.held.had.len();
    let delete = form.was.as_ref().map(|_| (form.armed, format!("Takes this server out of {}.", if count == 1 { "1 project’s file".to_string() } else { format!("{count} projects’ files") })));
    let state = match (&form.was, waits) {
        (None, _) => ("New", theme::muted()),
        (_, true) => ("Waits for approval", theme::attention()),
        _ => ("Ready", theme::success()),
    };
    let title = form.was.as_ref().map_or("Add an SSH server".to_string(), |was| was.shown());
    // One button: Test until the server let this key in, then Save. With nothing to save it tests again.
    let nothing = !form.entry_changed(cx) && form.changes(cx).is_empty() && !form.projects.is_empty() && *form.seen(cx) != Tested::SignedIn;
    let foot = if *form.seen(cx) == Tested::Running {
        foot_with(delete, ButtonSize::LARGE.busy("ssh-test", "Testing…"), false, cx)
    } else if !form.busy && (form.needs_test(cx) || nothing) {
        let test = match form.missing(cx) {
            Some(why) => ButtonSize::LARGE.idle("ssh-test", "Test", why),
            None => ButtonSize::LARGE.button("ssh-test", "Test", true).tipped("Signs in from this Mac with your key, runs nothing and signs out").on_click(cx.listener(|this, _, _, cx| this.test_loadout(cx))),
        };
        foot_with(delete, test, false, cx)
    } else {
        foot(delete, ("Save".to_string(), "Saving…"), form.busy, form.why_not(cx).map(Into::into), cx)
    };
    Some(review_frame(state, "SSH server".to_string(), None, close, title, body, Some(foot)))
}

// ---- what the page does ----

pub(super) fn input(placeholder: &'static str, text: &str, cx: &mut Context<Shell>) -> Entity<TextInput> {
    let field = cx.new(|cx| TextInput::new(placeholder, cx).bare());
    field.update(cx, |i, cx| i.set_text(text, cx));
    field
}

const CHANGED: &str = "Your servers changed while this form was open. Nothing was saved. The projects show the list as it is now: check them, then save once more.";

impl Shell {
    pub(super) fn loadout_now(&self) -> std::sync::Arc<Loadout> {
        let shared = self.shared();
        let world = shared.world.lock().unwrap_or_else(|e| e.into_inner());
        world.loadout.clone()
    }

    fn loadout_opened(&self) -> Option<u64> {
        self.loadout.mcp.as_ref().filter(|f| !f.inline).map(|f| f.opened).or(self.loadout.ssh.as_ref().map(|f| f.opened))
    }

    pub fn open_mcp(&mut self, name: Option<&str>, cx: &mut Context<Self>) {
        let l = self.loadout_now();
        let was = name.and_then(|name| l.servers.iter().find(|s| s.name == name)).cloned();
        if name.is_some() && was.is_none() {
            return self.warn("This server is no longer in your file", cx);
        }
        let here = self.scoped_name(&l);
        self.clear_network_panel();
        (self.page, self.loadout.tab) = (Page::Loadout, Some(Kind::Mcp));
        self.loadout.mcp = Some(McpForm::new(&l, was, here, cx));
        cx.notify();
    }

    /// The selected project as coop names it: a new server or skill starts with it.
    pub(super) fn scoped_name(&self, l: &Loadout) -> Option<String> {
        self.scope.project.as_deref().and_then(|p| self.project_folder(p)).and_then(|folder| l.project(&folder).map(|p| p.name.clone())).filter(|name| !name.is_empty())
    }

    /// The folder of a project of the window, on this Mac or in the demo.
    pub(super) fn project_folder(&self, name: &str) -> Option<String> {
        let shared = self.shared();
        let world = shared.world.lock().unwrap_or_else(|e| e.into_inner());
        world.project(name).map(|p| p.path.clone())
    }

    /// Opens an SSH server as the project in `folder` lists it, or the form for a new one.
    pub fn open_ssh(&mut self, of: Option<(&SshHost, &str)>, cx: &mut Context<Self>) {
        let l = self.loadout_now();
        let was = of.and_then(|(host, folder)| ssh_rows(&l, None).into_iter().find(|r| r.host.address() == host.address() && r.host.user == host.user && r.projects.iter().any(|p| p.folder == folder)));
        let had: Vec<(String, SshHost)> = was.iter().flat_map(|r| r.projects.iter().map(|p| (p.folder.clone(), r.host.clone()))).collect();
        let was = was.map(|r| r.host.clone());
        if of.is_some() && was.is_none() {
            return self.warn("No project lists this server any more", cx);
        }
        let here = self.scope.project.as_deref().and_then(|p| self.project_folder(p)).filter(|folder| l.project(folder).is_some());
        self.clear_network_panel();
        (self.page, self.loadout.tab) = (Page::Loadout, Some(Kind::Ssh));
        let host = was.clone().unwrap_or(SshHost { port: 22, ..Default::default() });
        let opened = opening();
        self.loadout.ssh = Some(SshForm {
            host: input("staging.example.com", &host.host, cx),
            port: input("22", &host.port.to_string(), cx),
            user: input("deploy", &host.user, cx),
            key: host.key,
            projects: if was.is_some() { had.iter().map(|(p, _)| p.clone()).collect() } else { here.into_iter().collect() },
            held: Held { had, digests: l.projects.iter().map(|p| (p.folder.clone(), p.digest.clone())).collect() },
            was,
            keys: None,
            busy: false,
            error: None,
            armed: false,
            tested: Tested::No,
            tested_for: None,
            files: Vec::new(),
            opened,
        });
        cx.notify();
        if self.mode == Mode::Demo {
            let form = self.loadout.ssh.as_mut().expect("the form was just opened");
            form.keys = Some(Ok(vec![("SHA256:demoKeyDemoKeyDemoKeyDemoKeyDemoKeyDemoKey0".into(), "ED25519".into(), "you@macbook".into())]));
            form.files = vec!["id_work".into()];
            return;
        }
        // Read again while the form is open: a key added with ssh-add shows up by itself.
        cx.spawn(async move |this, cx| {
            loop {
                let answer = cx.background_executor().spawn(async { loadout::ask("__desktop-ssh", "keys", None, None) }).await.unwrap_or_default();
                let text = |v: &Value| v.as_str().unwrap_or("").to_string();
                let keys = match (answer["keys"].as_array(), text(&answer["error"])) {
                    (Some(keys), why) if why.is_empty() => Ok(keys.iter().map(|k| (text(&k["fingerprint"]), text(&k["type"]), text(&k["comment"]))).collect::<Vec<_>>()),
                    (_, why) => Err(if why.is_empty() { "co:op could not reach your SSH agent.".to_string() } else { why }),
                };
                let files: Vec<String> = answer["files"].as_array().map(|all| all.iter().map(text).filter(|f| plain_file(f)).collect()).unwrap_or_default();
                let open = this.update(cx, |this, cx| {
                    let Some(form) = this.loadout.ssh.as_mut().filter(|f| f.opened == opened) else { return false };
                    if form.keys.as_ref() != Some(&keys) || form.files != files {
                        // The only key there is needs no choosing.
                        if let (true, Ok([one])) = (form.key.is_empty(), keys.as_ref().map(Vec::as_slice)) {
                            form.key = one.0.clone();
                        }
                        (form.keys, form.files) = (Some(keys), files);
                        cx.notify();
                    }
                    true
                });
                if !open.unwrap_or(false) {
                    return;
                }
                cx.background_executor().timer(std::time::Duration::from_secs(3)).await;
            }
        })
        .detach();
    }

    pub fn close_loadout(&mut self, cx: &mut Context<Self>) {
        self.loadout.clear();
        if matches!(self.run_menu, Some(PROJECT_MENU | KEY_MENU)) {
            self.run_menu = None;
        }
        cx.notify();
    }

    /// Closes the MCP server form. A form on a card goes alone: another panel may be open beside it.
    fn close_mcp(&mut self, cx: &mut Context<Self>) {
        if self.loadout.mcp.take_if(|f| f.inline).is_none() {
            self.close_loadout(cx);
        }
        cx.notify();
    }

    fn arm_loadout(&mut self, on: bool, cx: &mut Context<Self>) {
        if let Some(form) = self.loadout.mcp.as_mut() {
            form.armed = on;
        }
        if let Some(form) = self.loadout.ssh.as_mut() {
            form.armed = on;
        }
        if let Some(form) = self.loadout.skill.as_mut() {
            form.armed = on;
        }
        cx.notify();
    }

    fn loadout_project(&mut self, key: &str, on: bool, cx: &mut Context<Self>) {
        let projects = if let Some(form) = self.loadout.ssh.as_mut() {
            &mut form.projects
        } else if let Some((_, projects)) = self.loadout.sharing() {
            projects
        } else if let Some(add) = self.secret_add.as_mut() {
            &mut add.projects
        } else {
            return;
        };
        projects.retain(|p| p != key);
        if on {
            projects.push(key.to_string());
        }
        cx.notify();
    }

    fn save_loadout(&mut self, cx: &mut Context<Self>) {
        match () {
            _ if self.loadout.mcp.as_ref().is_some_and(|f| !f.inline) => self.save_mcp(cx),
            _ if self.loadout.skill.is_some() => self.save_skill(cx),
            _ if self.loadout.import.is_some() => self.import_skills(cx),
            _ => self.save_ssh(false, cx),
        }
    }

    fn delete_loadout(&mut self, cx: &mut Context<Self>) {
        match () {
            _ if self.loadout.mcp.as_ref().is_some_and(|f| !f.inline) => self.send_mcp("delete", cx),
            _ if self.loadout.skill.is_some() => self.delete_skill(cx),
            _ => self.save_ssh(true, cx),
        }
    }

    pub fn save_mcp(&mut self, cx: &mut Context<Self>) {
        let l = self.loadout_now();
        if self.loadout.mcp.as_ref().is_some_and(|f| !f.busy && f.why_not(&l, cx).is_none()) {
            self.send_mcp("save", cx);
        }
    }

    fn send_mcp(&mut self, what: &'static str, cx: &mut Context<Self>) {
        if self.mode == Mode::Demo {
            self.close_mcp(cx);
            return self.say("The demo changes nothing", cx);
        }
        let Some(form) = self.loadout.mcp.as_mut().filter(|f| !f.busy) else { return };
        let body = if what == "delete" { Body::new(&json!({"digest": form.digest, "name": form.was.as_ref().map(|w| &w.name)})) } else { form.body(cx) };
        let (name, opened, asked) = (form.name.read(cx).text().trim().to_string(), form.opened, form.asked.clone());
        (form.busy, form.error, form.armed) = (true, None, false);
        if let Some((key, _)) = &asked {
            self.loadout.adding = Some(*key);
        }
        cx.spawn(async move |this, cx| {
            let saved = cx
                .background_executor()
                .spawn(async move {
                    let saved = loadout::saved(loadout::ask("__desktop-mcp", what, None, Some(body)));
                    live::refresh_loadout();
                    saved
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                if let Some((key, _)) = &asked {
                    this.loadout.adding.take_if(|adding| *adding == *key);
                }
                let l = this.loadout_now();
                let form = this.loadout.mcp.as_mut().filter(|f| f.opened == opened);
                match (saved, form) {
                    (Saved::Done, form) => {
                        if form.is_some() {
                            this.close_mcp(cx);
                        }
                        crate::diagnostics::note("", "Save MCP server", 0., "Saved");
                        if let Some((key, project)) = asked {
                            this.finish_offer(key, true);
                            // Saved for other projects only, it is not there for this agent.
                            if l.servers.iter().any(|s| s.name == name && (s.all || s.projects.contains(&project))) {
                                this.tell_mcp_added(key.0, &name);
                            }
                        }
                        this.say(if what == "delete" { format!("Deleted {name}") } else { format!("Saved {name}. Agents get it at their next start") }, cx);
                    }
                    (Saved::Changed, Some(form)) => {
                        // What the person did not touch follows the file; what they typed stays.
                        if let Some(now) = form.was.as_ref().and_then(|was| l.servers.iter().find(|s| s.name == was.name)).cloned() {
                            let was = form.was.replace(now.clone()).unwrap_or_default();
                            for (field, old, new) in [(&form.address, &was.url, &now.url), (&form.command, &was.program, &now.program)] {
                                if field.read(cx).text() == *old {
                                    field.update(cx, |i, cx| i.set_text(new, cx));
                                }
                            }
                            (form.all, form.projects) = (now.all, now.projects);
                        }
                        form.digest = l.digest.clone();
                        (form.busy, form.error) = (false, Some(CHANGED.into()));
                    }
                    (Saved::Refused(why), Some(form)) => (form.busy, form.error) = (false, Some(why)),
                    (Saved::Refused(why), None) => this.warn(why, cx),
                    (Saved::Changed, None) => this.warn(CHANGED, cx),
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }

    /// Opens the form of a server an agent asked for: in its card, or whole in the side panel.
    fn open_asked_mcp(&mut self, key: OfferKey, asked: &loadout::Asked, project: &str, inline: bool, cx: &mut Context<Self>) {
        // One form at a time: the buttons of an open panel would act on this one too.
        if (inline && self.loadout.panel()) || self.loadout.adding.is_some() {
            return;
        }
        // A token stays with the address it was typed for.
        let token = self.loadout.mcp.take().filter(|f| f.answers(key, asked, cx)).map(|f| f.token);
        if !inline {
            self.clear_network_panel();
            (self.page, self.loadout.tab) = (Page::Loadout, Some(Kind::Mcp));
        }
        let mut form = McpForm::new(&self.loadout_now(), None, Some(project.to_string()), cx);
        form.name.update(cx, |i, cx| i.set_text(&asked.name, cx));
        form.address.update(cx, |i, cx| i.set_text(&asked.url, cx));
        (form.asked, form.inline) = (Some((key, project.to_string())), inline);
        if let Some(token) = token {
            form.token = token;
        }
        self.loadout.mcp = Some(form);
        cx.notify();
    }

    /// Escape empties the card's token field and leaves other forms as they are.
    pub fn leave_asked_mcp(&mut self, cx: &mut Context<Self>) {
        self.loadout.mcp.take_if(|f| f.inline && !f.busy);
        cx.notify();
    }

    /// For the self-test: what a card's token and its answer do. `key` is a message of an idle
    /// conversation of the project in `dir`.
    pub fn try_asked_mcp(&mut self, key: OfferKey, dir: &str, cx: &mut Context<Self>) -> [(&'static str, bool); 4] {
        let l = self.loadout_now();
        let project = l.project(dir).map(|p| p.name.clone()).unwrap_or_default();
        let ask = |about: &str| loadout::asked(about).unwrap_or(loadout::Asked { name: String::new(), url: String::new(), why: String::new() });
        let (first, grown) = (ask("linear https://mcp.linear.example"), ask("linear https://mcp.linear.example.evil.example/mcp"));
        self.open_asked_mcp(key, &first, &project, true, cx);
        self.loadout.mcp.as_mut().map(|f| f.token.push("token-1"));
        let typed = |s: &Self| s.loadout.mcp.as_ref().is_some_and(|f| !f.token.is_empty());
        let before = typed(self);
        self.open_asked_mcp(key, &first, &project, false, cx);
        let kept = before && typed(self);
        self.open_asked_mcp(key, &grown, &project, true, cx);
        let alone = self.loadout.panel() && !self.loadout.mcp.as_ref().is_some_and(|f| f.inline);
        self.loadout.clear();
        self.open_asked_mcp(key, &first, &project, true, cx);
        self.loadout.mcp.as_mut().map(|f| f.token.push("token-1"));
        self.open_asked_mcp(key, &grown, &project, true, cx);
        let dropped = !typed(self);
        self.decline_mcp(key, "linear", cx);
        let told = self.loadout.mcp.is_none() && self.box_tells.len() == 1 && self.loadout.declined.contains(&key);
        [
            ("an asked server’s token goes on to the whole form", kept),
            ("a card opens no field while a form is open beside it", alone),
            ("a token never follows an offer to another address", dropped),
            ("a declined server closes its card and waits to tell the agent", told),
        ]
    }

    /// Adds the server a conversation's card shows, with the token typed there when there is one.
    fn add_asked_mcp(&mut self, key: OfferKey, asked: &loadout::Asked, project: &str, cx: &mut Context<Self>) {
        self.return_to(key);
        if !self.loadout.mcp.as_ref().is_some_and(|f| f.answers(key, asked, cx)) {
            self.open_asked_mcp(key, asked, project, true, cx);
        }
        if self.loadout.mcp.as_ref().is_some_and(|f| f.answers(key, asked, cx)) {
            self.save_mcp(cx);
        }
    }

    /// A person who answers a card is in that conversation again, though its tab was closed.
    fn return_to(&self, key: OfferKey) {
        if let Some(thread) = self.thread_of_key(key.0) {
            thread.come_back();
        }
    }

    fn decline_mcp(&mut self, key: OfferKey, name: &str, cx: &mut Context<Self>) {
        self.return_to(key);
        if self.loadout.mcp.as_ref().is_some_and(|f| f.asked.as_ref().is_some_and(|(k, _)| *k == key)) {
            self.loadout.mcp = None;
        }
        self.record_offer(key, crate::acp::Outcome::Declined);
        self.loadout.declined.insert(key);
        // text: written for an agent
        let text = format!("co:op: the person declined the MCP server {name}. Go on without it, and do not offer it again.");
        self.box_tells.push(BoxTell { thread: key.0, text, shown: format!("Told the agent that you declined {name}"), new_box: false, closed: false });
        cx.notify();
    }

    /// Tells a conversation's agent that the server it asked for is there. A box gets its servers
    /// when it starts, so an idle one starts again first; the message itself starts it.
    pub fn tell_mcp_added(&mut self, thread: usize, name: &str) {
        // text: written for an agent
        let text = format!("co:op: the person added the MCP server {name} for this project, and this session’s box has it now. Look for its tools and go on with what needed them. If they are missing or refuse to sign in, say so.");
        self.box_tells.push(BoxTell { thread, text, shown: format!("Told the agent that {name} is added"), new_box: true, closed: false });
    }

    /// Marks on the traffic chart what coop counted since the last reading. The first reading only
    /// says where the counts stand.
    pub fn note_loadout_uses(&mut self) {
        let now = self.loadout_now();
        if !now.loaded || self.loadout_seen.as_ref().is_some_and(|seen| std::sync::Arc::ptr_eq(seen, &now)) {
            return;
        }
        let Some(old) = self.loadout_seen.replace(now.clone()) else {
            // The demo's chart shows one of each, so the marks can be seen there.
            if self.mode == Mode::Demo {
                let ago = |s: u64| SystemTime::now() - std::time::Duration::from_secs(s);
                now.mcp.first().into_iter().for_each(|(name, _)| self.mark_use(Kind::Mcp, name, name, ago(70), 6));
                now.ssh.first().into_iter().for_each(|(project, server, _)| self.mark_use(Kind::Ssh, project, server, ago(40), 1));
            }
            return;
        };
        for (of, used) in &now.mcp {
            let new = used.since(old.mcp_use(of));
            if let (true, Some(at)) = (new > 0, used.last) {
                self.mark_use(Kind::Mcp, of, of.split_once('#').map_or(of.as_str(), |(_, name)| name), at, new);
            }
        }
        for (project, server, used) in &now.ssh {
            let new = used.since(old.ssh.iter().find(|(p, s, _)| p == project && s == server).map(|(_, _, u)| u));
            if let (true, Some(at)) = (new > 0, used.last) {
                self.mark_use(Kind::Ssh, project, server.strip_suffix(":22").unwrap_or(server), at, new);
            }
        }
    }

    /// Sends each held sentence once its agent is idle and its old box has ended.
    pub fn note_box_tells(&mut self) {
        self.loadout.card_drawn.set(false);
        for mut tell in std::mem::take(&mut self.box_tells) {
            let threads = self.threads.values().chain(self.fork_threads.values()).chain(self.project_threads.values());
            // A conversation the person put away stays closed: its next message starts a new box.
            let Some(thread) = threads.into_iter().find(|t| tell.waits_in(t)).filter(|t| !t.is_away()).cloned() else { continue };
            tell.thread = thread.key();
            if !thread.busy() {
                let off = matches!(thread.state(), crate::acp::State::Off | crate::acp::State::Failed(_));
                if off || tell.closed || !tell.new_box {
                    thread.send_as(tell.text, crate::acp::Item::Coop(tell.shown));
                    continue;
                }
                thread.close();
                tell.closed = true;
            }
            self.box_tells.push(tell);
        }
    }

    /// Gives a server to one more project, or takes it from it, from the row's switch.
    fn switch_mcp(&mut self, name: &str, project: &str, on: bool, asked: Option<(OfferKey, &str)>, cx: &mut Context<Self>) {
        let l = self.loadout_now();
        let Some(server) = l.servers.iter().find(|s| s.name == name && !s.all).cloned().filter(|_| self.loadout.switching.is_none()) else { return };
        // The card showed this address: a server changed since is another one.
        if asked.is_some_and(|(_, url)| url != server.url) {
            return;
        }
        let asked = asked.map(|(key, _)| key);
        asked.into_iter().for_each(|key| self.return_to(key));
        let mut projects = server.projects.clone();
        projects.retain(|p| p != project);
        if on {
            projects.push(project.to_string());
        }
        if self.mode == Mode::Demo {
            let (name, projects) = (name.to_string(), projects);
            self.shared().update(|w| {
                if let Some(s) = std::sync::Arc::make_mut(&mut w.loadout).servers.iter_mut().find(|s| s.name == name) {
                    s.projects = projects;
                }
            });
            return cx.notify();
        }
        let form = json!({"digest": l.digest, "new": false, "name": server.name, "url": server.url, "program": server.program, "all": false, "projects": projects});
        self.loadout.switching = Some((Kind::Mcp, name.to_string(), on));
        cx.spawn(async move |this, cx| {
            let saved = cx
                .background_executor()
                .spawn(async move {
                    let saved = loadout::saved(loadout::ask("__desktop-mcp", "save", None, Some(Body::new(&form))));
                    live::refresh_loadout();
                    saved
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                this.loadout.switching = None;
                match saved {
                    Saved::Done => {
                        if let Some(key) = asked {
                            this.finish_offer(key, true);
                            this.tell_mcp_added(key.0, &server.name);
                        }
                    }
                    Saved::Changed => this.warn(if asked.is_some() { "Your MCP file changed. Press Add again" } else { "Your MCP file changed. Press the switch again" }, cx),
                    Saved::Refused(why) => this.warn(why, cx),
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }

    /// Writes the SSH server into each project's file that changes. The first project that then
    /// asks for approval opens beside the page, and the others follow it.
    fn save_ssh(&mut self, delete: bool, cx: &mut Context<Self>) {
        if self.mode == Mode::Demo {
            self.close_loadout(cx);
            return self.say("The demo changes nothing", cx);
        }
        let Some(form) = self.loadout.ssh.as_mut().filter(|f| !f.busy && (delete || f.why_not(cx).is_none())) else { return };
        let changes = if delete { form.held.removals() } else { form.changes(cx) };
        let (opened, name) = (form.opened, form.host.read(cx).text().trim().to_string());
        (form.busy, form.error, form.armed) = (true, None, false);
        cx.spawn(async move |this, cx| {
            let (done, stopped) = cx
                .background_executor()
                .spawn(async move {
                    let mut done: Vec<String> = Vec::new();
                    let mut stopped = None;
                    for (folder, change) in changes {
                        match loadout::saved(loadout::ask("__desktop-ssh", "save", Some(&folder), Some(Body::new(&change)))) {
                            Saved::Done => {
                                live::refresh_now(&folder);
                                done.push(folder);
                            }
                            other => {
                                stopped = Some((folder, other));
                                break;
                            }
                        }
                    }
                    live::refresh_loadout();
                    (done, stopped)
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                let label = |this: &Shell, folder: &str| {
                    let shared = this.shared();
                    let world = shared.world.lock().unwrap_or_else(|e| e.into_inner());
                    project_label(&world, folder)
                };
                let saved: Vec<String> = done.iter().map(|f| label(this, f)).collect();
                let here = this.loadout.ssh.as_ref().is_some_and(|f| f.opened == opened);
                let now = this.loadout_now();
                if let Some((folder, why)) = stopped {
                    let why = match why {
                        Saved::Refused(why) => why,
                        _ => "its settings changed while this form was open. Close it and open the server again.".to_string(),
                    };
                    let mut says = format!("{}: {why}", label(this, &folder));
                    if !saved.is_empty() {
                        says.push_str(&format!(" Already saved in {}.", saved.join(", ")));
                    }
                    if let Some(form) = this.loadout.ssh.as_mut().filter(|_| here) {
                        // The projects written so far hold the new entry: the next save starts from them.
                        (form.busy, form.error) = (false, Some(says));
                        let new = form.typed(cx);
                        let kept = |folder: &str| (!delete && form.projects.iter().any(|p| p == folder)).then(|| new.clone());
                        form.held.wrote(&done, kept, &now);
                    } else {
                        this.warn(says, cx);
                    }
                    return cx.notify();
                }
                if here {
                    this.close_loadout(cx);
                }
                crate::diagnostics::note("", "Save SSH server", 0., "Saved");
                let waiting: Vec<String> = saved.into_iter().filter(|p| this.approval_waits(p)).collect();
                this.say(if delete { format!("Deleted {name}") } else { format!("Saved {name}{}", if waiting.is_empty() { "" } else { ". It works after you approve it" }) }, cx);
                if let Some(first) = waiting.first().cloned().filter(|_| here && !delete) {
                    this.approval_next = waiting;
                    this.open_approval_here(&first, cx);
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }

    /// Asks the open server for its tools once its address and its token are written. A token goes
    /// only to an address whose field the person has left, never to one still being typed.
    pub fn mcp_tools_follow(&mut self, window: &gpui::Window, cx: &mut Context<Self>) {
        let Some(form) = self.loadout.mcp.as_ref().filter(|f| !f.inline && !f.busy) else { return };
        if *form.seen(cx) != Tested::No || form.tools_wait(cx).is_some() {
            return;
        }
        let as_saved = form.token.is_empty() && form.was.as_ref().is_some_and(|was| was.url == form.address.read(cx).text());
        if !as_saved && form.address.read(cx).focus_handle(cx).is_focused(window) {
            return;
        }
        let left = TOKEN_RESTS - (now() - form.typed_at);
        if left > 0. {
            cx.spawn(async move |this, cx| {
                cx.background_executor().timer(Duration::from_secs_f64(left)).await;
                let _ = this.update(cx, |_, cx| cx.notify());
            })
            .detach();
            return;
        }
        self.test_loadout(cx);
    }

    fn test_loadout(&mut self, cx: &mut Context<Self>) {
        if self.mode == Mode::Demo {
            if let Some(form) = self.loadout.mcp.as_mut() {
                let tool = |name: &str, says: &str| (name.to_string(), says.to_string());
                form.tested_for = form.address.read(cx).text();
                form.tested = Tested::Tools(vec![tool("search_issues", "Find errors by text or tag"), tool("get_issue", "Read one error and its trace"), tool("list_projects", "List Sentry projects")], 0.4);
                return cx.notify();
            }
            return self.say("The demo connects to nothing", cx);
        }
        let Some(opened) = self.loadout_opened() else { return };
        let (command, dir, body): (_, Option<String>, _) = match (self.loadout.mcp.as_mut().filter(|f| !f.inline), self.loadout.ssh.as_mut()) {
            (Some(form), _) => {
                (form.tested, form.test, form.tested_for) = (Tested::Running, form.test + 1, form.address.read(cx).text());
                ("__desktop-mcp", None, form.body(cx))
            }
            (_, Some(form)) => {
                if form.missing(cx).is_some() || form.tested == Tested::Running {
                    return;
                }
                let host = form.typed(cx);
                let body = Body::new(&json!({"host": {"host": host.host, "port": host.port, "user": host.user, "key": host.key, "host_key": host.host_key}}));
                (form.tested, form.tested_for) = (Tested::Running, Some(host));
                ("__desktop-ssh", None, body)
            }
            _ => return,
        };
        let mcp = command == "__desktop-mcp";
        let test = self.loadout.mcp.as_ref().map_or(0, |f| f.test);
        cx.spawn(async move |this, cx| {
            let answer = cx.background_executor().spawn(async move { loadout::ask(command, "test", dir.as_deref(), Some(body)) }).await;
            let tested = if mcp { tools_of(answer) } else {
                match loadout::saved(answer) {
                    Saved::Done => Tested::SignedIn,
                    Saved::Refused(why) => Tested::Failed(why),
                    Saved::Changed => Tested::Failed("The server changed. Test it again.".into()),
                }
            };
            let _ = this.update(cx, |this, cx| {
                if this.loadout_opened() != Some(opened) {
                    return;
                }
                if let Some(form) = this.loadout.mcp.as_mut().filter(|f| !f.inline) {
                    if form.test == test {
                        form.tested = tested;
                    }
                } else if let Some(form) = this.loadout.ssh.as_mut() {
                    form.tested = tested;
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }

    /// Opens a part of the page for a picture or a test: see "loadout" in `DO_STEPS`.
    pub fn loadout_step(&mut self, what: &str, cx: &mut Context<Self>) {
        self.loadout.tab = match what {
            "mcp" | "one" => Some(Kind::Mcp),
            "ssh" => Some(Kind::Ssh),
            "skills" | "skills-one" => Some(Kind::Skills),
            "secrets" => Some(Kind::Secrets),
            _ if what.starts_with("presets") => Some(Kind::Presets),
            _ => None,
        };
        match what {
            "one" | "skills-one" => self.set_scope(Some("atlas-api".into()), None, cx),
            "skill-form" => self.open_skill(Some(("release", None)), cx),
            "skill-edit" => {
                self.open_skill(Some(("release", None)), cx);
                self.show_skill_raw(true, cx);
            }
            "skill-own" => {
                let folder = self.project_folder("atlas-api").unwrap_or_default();
                self.open_skill(Some(("api-style", Some(&folder))), cx);
            }
            "skill-new" => self.open_skill(None, cx),
            "skill-import" => {
                self.open_import(cx);
                self.demo_import(cx);
            }
            "mcp-form" => self.open_mcp(Some("sentry"), cx),
            // The state before a server has answered.
            "mcp-asking" => {
                self.open_mcp(Some("sentry"), cx);
                if let Some(form) = self.loadout.mcp.as_mut() {
                    (form.tested_for, form.tested) = (form.address.read(cx).text(), Tested::Running);
                }
            }
            "mcp-new" => self.open_mcp(None, cx),
            "ssh-form" => {
                let l = self.loadout_now();
                if let Some(row) = ssh_rows(&l, None).iter().find(|r| r.host.user == "deploy") {
                    self.open_ssh(Some((row.host, &row.projects[0].folder)), cx);
                }
            }
            "ssh-new" => self.open_ssh(None, cx),
            _ => {}
        }
        cx.notify();
    }

    /// Escape on the page itself goes back from a preset to the table, and from a table to the overview.
    pub fn leave_loadout_tab(&mut self, cx: &mut Context<Self>) -> bool {
        if self.leave_preset(cx) {
            return true;
        }
        if self.page != Page::Loadout || self.loadout.tab.take().is_none() {
            return false;
        }
        cx.notify();
        true
    }
}

/// What a test of an MCP server answered. The server's own words are bounded, plain text.
fn tools_of(answer: Option<Value>) -> Tested {
    let answer = answer.unwrap_or_default();
    let text = |v: &Value| v.as_str().unwrap_or("").chars().take(200).collect::<String>();
    match (answer["tools"].as_array(), answer["error"].as_str().unwrap_or("")) {
        (Some(tools), "") => Tested::Tools(tools.iter().take(500).map(|t| (text(&t["name"]), text(&t["description"]))).collect(), answer["seconds"].as_f64().unwrap_or(0.)),
        (_, "") => Tested::Failed("co:op could not run the test.".into()),
        (_, why) => Tested::Failed(why.chars().take(300).collect()),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn at(hours_ago: u64, now: u64) -> SystemTime {
        SystemTime::UNIX_EPOCH + Duration::from_secs((now - hours_ago) * 3600)
    }

    #[test]
    fn a_line_sums_its_window_and_marks_refusals() {
        let now = 500_000;
        let hours = vec![(at(0, now), 3, 0), (at(2, now), 1, 2), (at(30, now), 9, 1)];
        let day = line_of([hours.as_slice()].into_iter(), false, now);
        assert_eq!((day.uses, day.refused, day.values.len()), (4, 2, 24));
        assert_eq!(day.values[21], (1, 2));
        assert_eq!(day.values[23], (3, 0));
        let week = line_of([hours.as_slice()].into_iter(), true, now);
        assert_eq!((week.uses, week.refused), (13, 3));
        assert_eq!(week.values[45], (9, 1));
        assert_eq!(week.values[55], (4, 2));
        assert_eq!(line_words(Kind::Mcp, 4, 2), "4 requests · 2 refused");
    }

    #[test]
    fn server_usage_matches_the_chart_and_keeps_refusals_separate() {
        let now = 500_000;
        let a = Use { hours: vec![(at(167, now), 0, 1), (at(168, now), 40, 50)], ..Default::default() };
        let b = Use { hours: vec![(at(1, now), 2, 1)], last: Some(at(1, now)), ..Default::default() };
        assert_eq!(weekly([&a].into_iter(), now), ("0".into(), 1, None));
        let (words, refused, last) = weekly([&a, &b].into_iter(), now);
        let chart = line_of([a.hours.as_slice(), b.hours.as_slice()].into_iter(), true, now);
        assert!(words.starts_with("2 · "));
        assert_eq!((chart.uses, chart.refused, refused, last), (2, 2, 2, b.last));
        for url in ["https://example.org?hidden", "https://user@example.org/private", "https://example.org#fragment"] {
            assert_eq!(address_shown(&McpServer { url: url.into(), ..Default::default() }), "example.org");
        }
    }

    #[test]
    fn a_server_listed_the_same_way_is_one_row() {
        let host = |user: &str, approved: bool| SshHost { host: "staging".into(), port: 22, user: user.into(), approved, ..Default::default() };
        let project = |folder: &str, ssh: Vec<SshHost>| ProjectLoadout { folder: folder.into(), ssh, ..Default::default() };
        let l = Loadout { projects: vec![project("/a", vec![host("deploy", true)]), project("/b", vec![host("deploy", false), host("root", true)])], ..Default::default() };
        let rows = ssh_rows(&l, None);
        assert_eq!(rows.iter().map(|r| (r.host.user.as_str(), r.projects.len(), r.waits.map(|p| p.folder.as_str()))).collect::<Vec<_>>(), [("deploy", 2, Some("/b")), ("root", 1, None)]);
        assert_eq!(ssh_rows(&l, l.project("/a")).len(), 1);
    }

    #[test]
    fn a_stopped_ssh_save_goes_on_from_the_projects_it_wrote() {
        let host = |user: &str| SshHost { host: "staging".into(), port: 22, user: user.into(), ..Default::default() };
        let two = ["/a".to_string(), "/b".to_string()];
        let mut held = Held {
            had: two.iter().map(|p| (p.clone(), host("old"))).collect(),
            digests: two.iter().map(|p| (p.clone(), format!("{p}1"))).collect(),
        };
        let folders = |c: &[(String, Value)]| c.iter().map(|(f, v)| (f.clone(), v["digest"].as_str().unwrap().to_string(), v["host"].is_null())).collect::<Vec<_>>();
        let one = |f: &str, d: &str, gone: bool| (f.to_string(), d.to_string(), gone);
        assert!(held.changes(&host("old"), &two).is_empty());
        assert_eq!(folders(&held.changes(&host("new"), &two)), [one("/a", "/a1", false), one("/b", "/b1", false)]);
        // /a was written, then /b's file refused: only /b is left, still with the digest it was drawn from.
        let now = Loadout { projects: two.iter().map(|p| ProjectLoadout { folder: p.clone(), digest: format!("{p}2"), ..Default::default() }).collect(), ..Default::default() };
        held.wrote(&two[..1], |_| Some(host("new")), &now);
        assert_eq!(folders(&held.changes(&host("new"), &two)), [one("/b", "/b1", false)]);
        assert_eq!(folders(&held.changes(&host("new"), &two[1..])), [one("/b", "/b1", false), one("/a", "/a2", true)]);
        assert_eq!(folders(&held.removals()).len(), 2);
        held.wrote(&two[..1], |_| None, &now);
        assert_eq!(folders(&held.removals()), [one("/b", "/b1", true)]);
    }

    #[test]
    fn faults_say_what_to_change() {
        assert!(mcp_name_fault("a b", false).is_some() && mcp_name_fault("sentry", true).is_some() && mcp_name_fault("sentry-2", false).is_none());
        assert!(address_fault("mcp.example.com").is_some() && address_fault("https://mcp.example.com").is_none() && address_fault("htt").is_none());
        assert!(ssh_host_fault("root@host").is_some() && ssh_host_fault("10.0.0.1").is_some() && ssh_host_fault("web.example.com").is_none());
        assert_eq!(host_of("https://MCP.example.com/mcp?x"), "mcp.example.com");
    }

    #[test]
    fn a_test_answer_without_tools_or_reason_failed() {
        assert!(matches!(tools_of(None), Tested::Failed(_)));
        assert!(matches!(tools_of(Some(json!({"tools": [], "error": "no"}))), Tested::Failed(why) if why == "no"));
        assert!(matches!(tools_of(Some(json!({"tools": [{"name": "a"}], "seconds": 0.4}))), Tested::Tools(t, _) if t[0].0 == "a"));
    }
}
