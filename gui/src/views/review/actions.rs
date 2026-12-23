//! Read GitHub Actions independently of local checks, signing and PR sync.
use std::collections::HashMap;
use std::sync::Arc;
use std::time::{Duration, Instant};

use gpui::{Context, Div, ElementId, FontWeight, Stateful, div, prelude::*, px};

use crate::git::pull_request::{
    Incoming,
    actions::{self, Outcome, Runs, Summary},
};
use crate::model::{Project, Shipped, World};
use crate::theme;
use crate::ui::*;

const MAX_REPOS: usize = 3;
const MAX_WORKFLOWS: usize = 4;
const REFRESH: Duration = Duration::from_secs(45);

#[derive(Default)]
pub struct Actions {
    repos: HashMap<String, Cached>,
    pending: HashMap<String, gpui::Task<()>>,
    panel: Option<Panel>,
    // Whether the pointer is on a checks mark and on the card, and a count of its moves on and
    // off a mark, so a rest that a later move ended opens nothing.
    hover: (bool, bool),
    rests: u64,
}

/// How long the pointer rests on a mark before its card opens and its jobs are read.
const REST: Duration = Duration::from_millis(500);
/// How long the card stays after the pointer left both the mark and the card.
const LEAVE: Duration = Duration::from_millis(240);

pub(crate) const MENU: &str = "github-checks";

#[derive(Clone, Eq, PartialEq)]
pub(in crate::views) struct Target {
    project: String,
    dir: String,
    workflows: Summary,
}

impl Target {
    fn matches(&self, project: &Project) -> bool {
        self.project == project.name && self.dir == project.path && self.workflows.repo.eq_ignore_ascii_case(&project.github)
    }
}

struct Panel {
    target: Target,
    position: gpui::Point<gpui::Pixels>,
    checks: Summary,
    scroll: gpui::UniformListScrollHandle,
    opened: Instant,
    loading: Option<gpui::Task<()>>,
    // Opened by a press, so it stays when the pointer leaves; a rest opens it unpinned.
    pinned: bool,
}

impl Panel {
    // Anchor to the known workflow count, even for a large test matrix.
    fn visible_rows(&self) -> usize {
        self.target.workflows.rows.len().clamp(3, PLACEHOLDER_WIDTHS.len())
    }

    fn reusable(&self) -> bool {
        self.loading.is_some() || (!self.checks.partial && self.opened.elapsed() < REFRESH)
    }
}

struct Cached {
    checked: Instant,
    received: Instant,
    recent: Option<Arc<Runs>>,
    details: HashMap<String, Detail>,
}

struct Detail {
    checked: Instant,
    received: Instant,
    published: bool,
    runs: Option<Runs>,
}

impl Detail {
    // Proving a PR head can make a previously private commit safe to query.
    fn covers(&self, published: bool) -> bool {
        self.checked.elapsed() < REFRESH && (self.published || !published)
    }
}

impl Actions {
    fn summary(&self, repo: &str, sha: &str, pr: Option<(u64, &str)>) -> Option<Summary> {
        let entry = self.repos.get(&repo.to_ascii_lowercase())?;
        entry
            .details
            .get(sha)
            .filter(|d| d.received.elapsed() < REFRESH * 2)
            .and_then(|d| d.runs.as_ref())
            .or_else(|| entry.recent.as_deref().filter(|_| entry.received.elapsed() < REFRESH * 2))?
            .summary(repo, sha, pr)
    }

    fn record(&mut self, repo: String, sha: Option<(String, bool)>, result: Option<Runs>) {
        let repo = repo.to_ascii_lowercase();
        let now = Instant::now();
        if let Some((sha, published)) = sha {
            if let Some(entry) = self.repos.get_mut(&repo) {
                if result.is_none()
                    && let Some(old) = entry.details.get_mut(&sha)
                {
                    old.checked = now;
                    old.published |= published;
                } else {
                    entry.details.insert(sha, Detail { checked: now, received: now, published, runs: result });
                }
            }
            return;
        }
        self.repos.retain(|name, entry| {
            if entry.received.elapsed() < REFRESH * 2 {
                return true;
            }
            entry.recent = None;
            entry.details.retain(|_, d| d.runs.is_some() && d.received.elapsed() < REFRESH * 2);
            !entry.details.is_empty() || self.pending.contains_key(name)
        });
        let entry = self.repos.entry(repo).or_insert_with(|| Cached { checked: now, received: now, recent: None, details: HashMap::new() });
        // Pace retries without losing a recent result to a network hiccup.
        entry.checked = now;
        if let Some(runs) = result {
            // A recent page says nothing about older commits outside it.
            // Keep their own freshness clocks across repository refreshes.
            entry.details.retain(|sha, detail| detail.received.elapsed() < REFRESH * 2 && runs.outside_page(sha));
            entry.received = now;
            entry.recent = Some(Arc::new(runs));
        }
    }

    // A push can move the branch while its last check results are still
    // fresh. Keep the old badges visible until Review gets the new runs.
    pub(crate) fn pushed(&mut self, repo: &str) {
        let key = repo.to_ascii_lowercase();
        // Drop the GPUI task so a response started before the push cannot
        // mark its old snapshot fresh for another refresh interval.
        self.pending.remove(&key);
        if let Some(entry) = self.repos.get_mut(&key) {
            entry.checked = Instant::now() - REFRESH;
            for detail in entry.details.values_mut() {
                detail.checked = entry.checked;
            }
        }
    }

    pub(super) fn commit(&self, p: &Project, sha: &str) -> Option<Target> {
        let workflows = self.summary(&p.github, sha, None)?;
        Some(Target { project: p.name.clone(), dir: p.path.clone(), workflows })
    }

    pub(in crate::views) fn pr(&self, pr: &Incoming, project: &str, dir: &str) -> Option<Target> {
        let workflows = self.summary(pr.link.repository(), pr.remote_head(), Some((pr.link.number(), pr.link.branch())))?;
        Some(Target { project: project.to_owned(), dir: dir.to_owned(), workflows })
    }
}

impl Shell {
    // A slow repository shouldn't block the next selection. Reserve the
    // last slot for navigation, and never overlap two reads of one repo.
    pub(super) fn sync_actions(&mut self, w: &World, rows: &[&Shipped], start: usize, cx: &mut Context<Self>) {
        if self.actions.pending.len() >= MAX_REPOS {
            return;
        }
        self.selected_actions(w, cx);
        if self.actions.pending.len() >= MAX_REPOS - 1 || self.scope.project.is_some() || super::wide(self, w) {
            return;
        }
        // In All projects, fetch other repositories only as their commits
        // enter the visible part of the sidebar.
        let handle = self.scroll("landing").handle;
        let bounds = handle.bounds();
        let y = handle.offset().y;
        for (i, row) in rows.iter().enumerate() {
            let Some(b) = handle.bounds_for_item(start + i) else { break };
            if b.top() + y > bounds.bottom() {
                break;
            }
            if b.bottom() + y >= bounds.top()
                && let Some(p) = w.project(&row.project)
                && !p.github.is_empty()
                && !self.actions.pending.contains_key(&p.github.to_ascii_lowercase())
                && self.actions.repos.get(&p.github.to_ascii_lowercase()).is_none_or(|e| e.checked.elapsed() >= REFRESH)
            {
                self.load_actions(p, None, false, cx);
                if self.actions.pending.len() >= MAX_REPOS - 1 {
                    break;
                }
            }
        }
    }

    /// Reads the checks of one commit the recent runs do not hold, such as the newest shipped
    /// commit of a branch whose remote has moved on since.
    pub(super) fn sync_commit_actions(&mut self, p: &Project, sha: &str, cx: &mut Context<Self>) {
        let repo = p.github.to_ascii_lowercase();
        if repo.is_empty() || self.actions.pending.len() >= MAX_REPOS - 1 || self.actions.pending.contains_key(&repo) {
            return;
        }
        let Some(entry) = self.actions.repos.get(&repo) else { return };
        let Some(recent) = &entry.recent else { return };
        if recent.needs_detail(sha) && !entry.details.get(sha).is_some_and(|d| d.covers(false)) {
            let detail = Some((sha.to_owned(), false, recent.clone()));
            self.load_actions(p, detail, false, cx);
        }
    }

    fn selected_actions(&mut self, w: &World, cx: &mut Context<Self>) {
        let name = self.landing.as_ref().map(Landing::project).or(self.scope.project.as_deref());
        let Some(project) = name.and_then(|name| w.project(name)).filter(|p| !p.github.is_empty()) else { return };
        let repo = &project.github.to_ascii_lowercase();
        if self.actions.pending.contains_key(repo) {
            return;
        }
        let detail = if let Some(entry) = self.actions.repos.get(repo).filter(|e| e.checked.elapsed() < REFRESH) {
            let Some(landing) = self.landing.as_ref() else { return };
            let Some(recent) = &entry.recent else { return };
            let target = match landing {
                Landing::Commit { sha, .. } => Some((sha.as_str(), false)),
                Landing::Branch { .. } | Landing::Fork { .. } => self
                    .pr_watches
                    .selected(self.landing.as_ref())
                    .and_then(|watch| watch.heading())
                    .filter(|pr| repo.eq_ignore_ascii_case(pr.link.repository()))
                    .map(|pr| (pr.remote_head(), true))
                    .or_else(|| project.worktree_tip().map(|sha| (sha, false))),
            };
            let selected = self.fork_commit.as_ref().filter(|_| self.tab == Tab::Commits && matches!(landing, Landing::Fork { .. }));
            let Some((sha, published)) = target
                .into_iter()
                .chain(selected.map(|c| (c.sha.as_str(), false)))
                .find(|(id, published)| recent.needs_detail(id) && !entry.details.get(*id).is_some_and(|d| d.covers(*published)))
            else {
                return;
            };
            Some((sha.to_owned(), published, recent.clone()))
        } else {
            None
        };
        self.load_actions(project, detail, !self.actions.repos.contains_key(repo), cx);
    }

    fn load_actions(&mut self, project: &Project, detail: Option<(String, bool, Arc<Runs>)>, cold: bool, cx: &mut Context<Self>) {
        let (dir, repo) = (project.path.clone(), project.github.clone());
        // Show the newest checks first on a cold selection. Keep the same
        // slot until the full page arrives. Warm refreshes need just one read.
        let task = cx.spawn(async move |this, cx| {
            let (repo, sha, mut result, next) = cx
                .background_executor()
                .spawn(async move {
                    if let Some((sha, published, recent)) = detail {
                        let result = actions::detail(&dir, &repo, &sha, published, &recent).ok();
                        (repo, Some((sha, published)), result, None)
                    } else {
                        let reader = actions::Reader::open(crate::live::find("gh"), &dir, &repo).ok();
                        let result = reader.as_ref().and_then(|r| r.recent(cold).ok());
                        let next = reader.filter(|_| result.as_ref().is_some_and(Runs::is_preview));
                        (repo, None, result, next)
                    }
                })
                .await;
            if let Some(reader) = next {
                let Ok(()) = this.update(cx, |shell, cx| {
                    shell.actions.record(repo.clone(), None, result);
                    cx.notify();
                }) else {
                    return;
                };
                result = cx.background_executor().spawn(async move { reader.recent(false).ok() }).await;
            }
            let _ = this.update(cx, |shell, cx| {
                let cache = &mut shell.actions;
                cache.pending.remove(&repo.to_ascii_lowercase());
                cache.record(repo, sha, result);
                cx.notify();
            });
        });
        self.actions.pending.insert(project.github.to_ascii_lowercase(), task);
    }
}

impl Shell {
    fn open_checks(&mut self, target: Target, position: gpui::Point<gpui::Pixels>, cx: &mut Context<Self>) {
        // A press on the mark keeps the card that resting the pointer opened.
        if self.run_menu == Some(MENU)
            && let Some(panel) = self.actions.panel.as_mut().filter(|p| p.target == target && !p.pinned)
        {
            panel.pinned = true;
            return;
        }
        self.toggle_run_menu(MENU, "", cx);
        let same = self.actions.panel.as_mut().filter(|p| p.target == target);
        if self.run_menu != Some(MENU) {
            if same.is_some() {
                return;
            }
            // The previous card closed on mouse-down on a different badge.
            self.run_menu = Some(MENU);
        }
        if let Some(panel) = same
            && panel.reusable()
        {
            panel.position = position;
            panel.pinned = true;
            return;
        }
        self.load_checks(target, position, true, cx);
    }

    /// The pointer moved onto a checks mark or off it. Only a rest opens the card, so a pass of
    /// the pointer asks nothing of GitHub; leaving closes a card a rest opened, unless the
    /// pointer went on into it.
    fn hover_checks(&mut self, target: Target, position: gpui::Point<gpui::Pixels>, inside: bool, cx: &mut Context<Self>) {
        self.actions.hover.0 = inside;
        self.actions.rests += 1;
        if !inside {
            return self.leave_checks(cx);
        }
        let rest = self.actions.rests;
        cx.spawn(async move |this, cx| {
            cx.background_executor().timer(REST).await;
            let _ = this.update(cx, |this, cx| {
                // Another menu or card that is open stays.
                if this.actions.rests == rest && this.actions.hover.0 && this.run_menu.is_none() {
                    this.rest_on_checks(target, position, cx);
                }
            });
        })
        .detach();
    }

    fn hover_checks_card(&mut self, inside: bool, cx: &mut Context<Self>) {
        self.actions.hover.1 = inside;
        if inside {
            // The pointer is off the mark now. A mark the page drew elsewhere meanwhile never
            // says so itself, and the card would then stay open for good.
            self.actions.hover.0 = false;
        } else {
            self.leave_checks(cx);
        }
    }

    fn leave_checks(&mut self, cx: &mut Context<Self>) {
        cx.spawn(async move |this, cx| {
            cx.background_executor().timer(LEAVE).await;
            let _ = this.update(cx, |this, cx| {
                let rested = this.actions.panel.as_ref().is_some_and(|p| !p.pinned);
                if this.actions.hover == (false, false) && this.run_menu == Some(MENU) && rested {
                    this.shut_run_menu(cx);
                }
            });
        })
        .detach();
    }

    /// Opens the card a rest on the mark asks for, with what is already loaded when it is fresh.
    fn rest_on_checks(&mut self, target: Target, position: gpui::Point<gpui::Pixels>, cx: &mut Context<Self>) {
        self.run_menu = Some(MENU);
        // A card that closed under the pointer never said the pointer left it.
        self.actions.hover.1 = false;
        cx.notify();
        if let Some(panel) = self.actions.panel.as_mut().filter(|p| p.target == target && p.reusable()) {
            panel.position = position;
            panel.pinned = false;
            return;
        }
        self.load_checks(target, position, false, cx);
    }

    fn load_checks(&mut self, target: Target, position: gpui::Point<gpui::Pixels>, pinned: bool, cx: &mut Context<Self>) {
        // Simulated data asks no GitHub: the card shows the workflows the mark knows.
        if self.mode == Mode::Demo {
            self.actions.panel = Some(Panel {
                scroll: gpui::UniformListScrollHandle::new(),
                checks: target.workflows.clone(),
                target,
                position,
                opened: Instant::now(),
                loading: None,
                pinned,
            });
            return;
        }
        let request = target.clone();
        let loading = cx.spawn(async move |this, cx| {
            let (dir, repo) = (request.dir.clone(), request.workflows.repo.clone());
            let reader = cx.background_executor().spawn(async move { actions::Reader::open(crate::live::find("gh"), &dir, &repo) }).await;
            // Refill each slot as it finishes. Keep the original workflow
            // order and publish one result so links don't move under the pointer.
            let mut checks = request.workflows.clone();
            if let Ok(reader) = reader {
                let reader = Arc::new(reader);
                let rows = &request.workflows.rows;
                let (send, done) = async_channel::unbounded();
                let mut results = HashMap::new();
                let mut next = 0;
                while results.len() < rows.len() {
                    let active = this.update(cx, |shell, _| {
                        if shell.actions.panel.as_ref().is_none_or(|panel| panel.target != request) {
                            return false;
                        }
                        if shell.run_menu != Some(MENU) {
                            shell.actions.panel = None;
                            return false;
                        }
                        true
                    });
                    if !matches!(active, Ok(true)) {
                        return;
                    }
                    while next < rows.len() && next - results.len() < MAX_WORKFLOWS {
                        let (reader, send, run, index) = (reader.clone(), send.clone(), rows[next].clone(), next);
                        cx.background_executor()
                            .spawn(async move {
                                if !send.is_closed() {
                                    let _ = send.try_send((index, reader.jobs(&run)));
                                }
                            })
                            .detach();
                        next += 1;
                    }
                    let Ok((index, jobs)) = done.recv().await else { return };
                    results.insert(index, jobs);
                }
                // OpView removes its private Git directory when dropped.
                cx.background_executor().spawn(async move { drop(reader) }).detach();
                for (index, run) in rows.iter().enumerate() {
                    if let Some(jobs) = results.remove(&index) {
                        checks.expand(run, jobs);
                    }
                }
            } else {
                checks.partial = true;
            }
            let _ = this.update(cx, |shell, cx| {
                if let Some(panel) = shell.actions.panel.as_mut().filter(|p| p.target == request) {
                    panel.checks = checks;
                    panel.loading = None;
                    cx.notify();
                }
            });
        });
        self.actions.panel = Some(Panel {
            scroll: gpui::UniformListScrollHandle::new(),
            checks: target.workflows.clone(),
            target,
            position,
            opened: Instant::now(),
            loading: Some(loading),
            pinned,
        });
    }

    /// The jobs panel on Review with `jobs` simulated jobs of four workflows, read from no GitHub,
    /// for the demo and the self-test. The first commit not yet pushed shows a checks mark with
    /// the same workflows, so a rest on it reuses these jobs.
    pub(crate) fn stage_demo_jobs(&mut self, jobs: usize, cx: &mut Context<Self>) {
        let newest = self.shared().world.lock().ok().and_then(|w| {
            w.projects.iter().filter(|p| !p.github.is_empty()).find_map(|p| {
                let c = p.branch.as_ref()?.ahead.first()?;
                Some((p.name.clone(), p.path.clone(), p.github.clone(), c.sha.clone()))
            })
        });
        let (project, dir, repo, sha) = newest.unwrap_or_else(|| ("ledger".into(), String::new(), "acme/ledger".into(), "0a1b2c3d4e".into()));
        let runs = Runs::simulated(&repo, &sha, &[(1, "workflow 1", true), (2, "workflow 2", false), (3, "workflow 3", true), (4, "workflow 4", true)]);
        let Some(workflows) = runs.summary(&repo, &sha, None) else { return };
        let now = Instant::now();
        let recent = Some(Arc::new(runs));
        self.actions.repos.insert(repo.to_ascii_lowercase(), Cached { checked: now, received: now, recent, details: HashMap::new() });
        let check = |run, id: u64| actions::Check {
            run,
            job: Some(id),
            name: format!("test shard {id}"),
            event: "push".into(),
            outcome: if id == 1 { Outcome::Failed } else { Outcome::Passed },
            seconds: Some(95),
        };
        let rows = (1..=jobs as u64).map(|id| check(1 + id % 4, id)).collect();
        self.go(Page::Review, cx);
        self.run_menu = Some(MENU);
        self.actions.panel = Some(Panel {
            target: Target { project, dir, workflows: workflows.clone() },
            position: gpui::point(px(560.), px(160.)),
            checks: Summary { rows, ..workflows },
            scroll: gpui::UniformListScrollHandle::new(),
            opened: now,
            loading: None,
            pinned: true,
        });
        cx.notify();
    }

    // Never delay a chat turn for GitHub. Use the selected revision and
    // enrich it only with job details from those same workflow runs.
    pub(crate) fn checks_brief(&self, project: &str, dir: &str) -> Option<Summary> {
        let world = self.live.world.try_lock().ok()?;
        let p = world.project(project).filter(|p| p.path == dir)?;
        let selected = match self.landing.as_ref().filter(|l| l.project() == project) {
            Some(Landing::Commit { sha, .. }) => self.actions.commit(p, sha),
            Some(Landing::Branch { .. }) if !p.worktree_of.is_empty() => {
                match self.worktree_watch(p).and_then(|(_, watch)| watch.current()) {
                    Some(pr) => self.actions.pr(pr, project, dir),
                    None => self.actions.commit(p, p.worktree_tip()?),
                }
            }
            Some(Landing::Fork { .. }) => {
                if self.tab == Tab::Commits
                    && let Some(c) = &self.fork_commit
                {
                    self.actions.commit(p, &c.sha)
                } else {
                    let pr = self.pr_watches.fork.as_ref()?.current()?;
                    self.actions.pr(pr, project, dir)
                }
            }
            _ => world.history.iter().find(|row| row.project == project).and_then(|row| self.actions.commit(p, &row.sha)),
        }?;
        self.actions.brief(p, selected)
    }

    fn ask_about_checks(&mut self, cx: &mut Context<Self>) {
        let Some(panel) = self.actions.panel.as_ref().filter(|p| p.loading.is_none()) else { return };
        let target = &panel.target;
        if self.mode == Mode::Live
            && !self.live.world.lock().unwrap_or_else(|e| e.into_inner()).project(&target.project).is_some_and(|p| target.matches(p))
        {
            self.shut_run_menu(cx);
            self.warn("The project changed. Open its checks again.", cx);
            return;
        }
        let (project, dir) = (target.project.clone(), target.dir.clone());
        let text = format!("Explain these checks and what to investigate next.\n\n{}", panel.checks.report());
        self.shut_run_menu(cx);
        self.send_review_message(&project, &dir, text, cx);
    }
}

impl Actions {
    fn brief(&self, p: &Project, selected: Target) -> Option<Summary> {
        if !selected.matches(p) {
            return None;
        }
        if let Some(panel) = &self.panel
            && panel.target == selected
            && panel.opened.elapsed() < REFRESH * 2
            && panel.loading.is_none()
        {
            Some(panel.checks.clone())
        } else {
            Some(selected.workflows)
        }
    }
}

fn look(outcome: Outcome) -> (Glyph, gpui::Hsla) {
    match outcome {
        Outcome::Passed => (Glyph::Passed, theme::success()),
        Outcome::Failed => (Glyph::Failed, theme::danger()),
        Outcome::Attention => (Glyph::Warning, theme::warning()),
        Outcome::Queued => (Glyph::Waits, theme::muted()),
        Outcome::Running => (Glyph::Checking, theme::working()),
        Outcome::Cancelled | Outcome::Skipped => (Glyph::Idle, theme::glyph_idle()),
    }
}

/// An outcome's mark: running turns the step mark's arc, as a running step does everywhere; the
/// others are icons.
fn mark(outcome: Outcome, size: f32) -> gpui::AnyElement {
    let (symbol, color) = look(outcome);
    if outcome == Outcome::Running {
        return crate::charts::working(symbol, size, color).into_any_element();
    }
    icon(symbol, size, color).into_any_element()
}

pub(in crate::views) fn badge(
    shell: &Shell,
    id: impl Into<ElementId>,
    target: Target,
    compact: bool,
    cx: &Context<Shell>,
) -> Stateful<Div> {
    let outcome = target.workflows.outcome;
    let open = shell.run_menu == Some(MENU) && shell.actions.panel.as_ref().is_some_and(|p| p.target == target);
    probe(action(id), || "github checks mark")
        .flex_none()
        .flex()
        .items_center()
        .justify_center()
        .gap(px(theme::SPACE_6))
        .type_sm()
        .text_color(theme::body())
        .rounded(px(theme::RADIUS_4))
        .h(px(18.))
        .when(compact, |d| d.w(px(18.)))
        .hover(|s| s.bg(theme::wash_control_hover()))
        .when(open, |d| d.bg(theme::wash_control_hover()))
        // Resting the pointer here opens the same card a press opens.
        .on_hover(cx.listener({
            let target = target.clone();
            move |this, inside: &bool, window, cx| this.hover_checks(target.clone(), window.mouse_position(), *inside, cx)
        }))
        .on_click(cx.listener(move |this, e: &gpui::ClickEvent, _, cx| {
            cx.stop_propagation();
            this.open_checks(target.clone(), e.position(), cx);
        }))
        .child(mark(outcome, theme::ICON_SM))
        .when(!compact, |d| {
            let label = match outcome {
                Outcome::Attention => "Actions need attention".to_owned(),
                outcome => format!("Actions {}", outcome.label()),
            };
            d.child(label)
        })
}

pub(crate) fn panel(shell: &Shell, cx: &mut Context<Shell>) -> Option<gpui::AnyElement> {
    if shell.run_menu != Some(MENU) || shell.page != Page::Review {
        return None;
    }
    let panel = shell.actions.panel.as_ref()?;
    let summary = &panel.checks;
    let target = summary.pr.map_or_else(|| summary.sha.chars().take(7).collect::<String>(), |n| format!("PR\u{a0}#{n}"));
    let ready = panel.loading.is_none();
    let ask = ButtonSize::SMALL.icon(icon(Glyph::Ai, theme::ICON_SM, theme::text()));
    let ask = if ready {
        ask.button("ask-about-checks", "Ask Super Agent", false)
            .tipped("Sends these checks to the project Super Agent")
            .on_click(cx.listener(|this, _, _, cx| this.ask_about_checks(cx)))
    } else {
        ask.idle("ask-about-checks", "Ask Super Agent", "Wait for the checks to load")
    };
    let heading = div()
        .flex_none()
        .px(px(theme::SPACE_8))
        .py(px(theme::SPACE_8))
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_2))
        .child(
            div()
                .flex()
                .items_center()
                .gap(px(theme::SPACE_6))
                .child(mark(summary.outcome, theme::ICON_MD))
                .child(div().type_lg().font_weight(FontWeight::SEMIBOLD).text_color(theme::text()).child("GitHub Actions"))
                .child(div().text_color(theme::muted()).child(target))
                .child(div().flex_1())
                .child(ask),
        )
        .child(
            div()
                .flex()
                .h(px(18.))
                .items_center()
                .gap(px(theme::SPACE_6))
                .text_color(theme::body())
                .when(!ready, |d| d.child(crate::charts::working(Glyph::Loading, theme::ICON_SM, theme::working())).child("Loading checks…"))
                .when(ready, |d| d.child(div().min_w_0().clipped(summary.counts())))
                .when(ready && summary.partial, |d| d.child(div().flex_none().text_color(theme::muted()).child("· Partial results"))),
        );
    let visible = panel.visible_rows();
    let rows = probe(div(), || "github jobs list")
        .relative()
        .border_t_1()
        .border_color(theme::rule())
        .h(px(JOB_HEIGHT * visible as f32 + 1.))
        .when(!ready, |d| d.children(PLACEHOLDER_WIDTHS.into_iter().take(visible).map(job_placeholder)))
        .when(ready, |d| {
            // The jobs keep the bar's strip clear while they overflow, as menu rows do.
            let (long, check) = crate::pieces::menu_overflow(&panel.scroll.0.borrow().base_handle);
            let list = gpui::uniform_list(
                "github-jobs",
                summary.rows.len(),
                cx.processor(|shell: &mut Shell, range: std::ops::Range<usize>, _, cx| {
                    let Some(panel) = &shell.actions.panel else { return Vec::new() };
                    range.filter_map(|i| panel.checks.rows.get(i)).map(|check| probe(job_row(check, &panel.checks.repo, cx), || "github job")).collect::<Vec<_>>()
                }),
            )
            .track_scroll(&panel.scroll)
            .reveals_uniform(&panel.scroll)
            .when(long, |l| l.pr(px(crate::pieces::MENU_BAR_STRIP)));
            d.child(list.size_full()).child(check).child(shell.scroll("github-jobs").uniform_bar(&panel.scroll))
        });
    let card = crate::pieces::menu_card(MENU, 450., cx)
        .on_hover(cx.listener(|this, inside: &bool, _, cx| this.hover_checks_card(*inside, cx)))
        .relative().type_sm().max_h(px(380.)).child(heading).child(rows);
    let position = gpui::point(panel.position.x - px(14.), panel.position.y + px(15.));
    Some(
        gpui::deferred(gpui::anchored().position(position).snap_to_window_with_margin(px(10.)).child(card))
            .with_priority(3)
            .into_any_element(),
    )
}

const JOB_HEIGHT: f32 = 50.;

const PLACEHOLDER_WIDTHS: [f32; 5] = [188., 148., 206., 158., 180.];

fn job_placeholder(width: f32) -> Div {
    let line = |width, opacity| div().h(px(8.)).w(px(width)).rounded(px(theme::RADIUS_2)).bg(theme::white(opacity));
    div()
        .flex()
        .items_center()
        .h(px(JOB_HEIGHT))
        .pl(px(theme::SPACE_8))
        .gap(px(theme::SPACE_8))
        .child(div().size(px(15.)).rounded_full().bg(theme::white(0.06))) // wash: a loading job's skeleton, quieter than placeholder() so a list of them stays calm
        .child(div().flex().flex_col().gap(px(theme::SPACE_8)).child(line(width, 0.09)).child(line(112., 0.05)))
}

fn job_row(check: &actions::Check, repo: &str, cx: &Context<Shell>) -> Stateful<Div> {
    let url = check.url(repo);
    let opened = url.clone();
    let key = format!("{}-{}", check.run, check.job.unwrap_or_default());
    action(gpui::SharedString::from(format!("github-job-{key}")))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        .rounded(px(theme::RADIUS_6))
        .w_full()
        .h(px(JOB_HEIGHT))
        .pl(px(theme::SPACE_8))
        .pr(px(theme::SPACE_12))
        .hover(|s| s.bg(theme::wash_hover()))
        .when(check.name.chars().count() > 40, |d| d.tipped(check.name.clone()))
        .on_click(cx.listener(move |this, _, _, cx| {
            this.shut_run_menu(cx);
            cx.open_url(&url)
        }))
        .child(mark(check.outcome, theme::ICON_MD))
        .child(
            div()
                .flex_1()
                .min_w_0()
                .flex()
                .flex_col()
                .gap(px(theme::SPACE_2))
                .child(div().type_md().text_color(theme::text()).font_weight(FontWeight::MEDIUM).clipped(check.name.clone()))
                .child(div().text_color(theme::muted()).clipped(check.detail())),
        )
        .child(
            icon_button(gpui::SharedString::from(format!("github-job-show-{key}")), Glyph::OpenOutside, "Shows this job’s run on GitHub")
                .on_click(cx.listener(move |this, _, _, cx| {
                    cx.stop_propagation();
                    this.shut_run_menu(cx);
                    cx.open_url(&opened)
                })),
        )
}

#[cfg(test)]
mod tests {
    use super::*;

    fn fixture() -> (Project, Panel) {
        let p = Project { name: "app".into(), path: "/project".into(), github: "org/App".into(), ..Default::default() };
        let workflows =
            Summary { repo: "org/app".into(), sha: "abc".into(), pr: Some(8), outcome: Outcome::Failed, rows: vec![], partial: false };
        let target = Target { project: p.name.clone(), dir: p.path.clone(), workflows: workflows.clone() };
        let panel = Panel {
            target: target.clone(),
            scroll: gpui::UniformListScrollHandle::new(),
            position: gpui::point(px(0.), px(0.)),
            opened: Instant::now(),
            checks: Summary { partial: true, ..workflows },
            loading: None,
            pinned: true,
        };
        (p, panel)
    }

    #[test]
    fn expanding_workflows_keeps_the_same_panel_size_and_only_reuses_fresh_results() {
        let (_, mut panel) = fixture();
        let workflow =
            actions::Check { run: 1, job: None, name: "ci".into(), event: "push".into(), outcome: Outcome::Failed, seconds: None };
        panel.target.workflows.rows = (1..=4).map(|id| actions::Check { run: id, ..workflow.clone() }).collect();
        panel.checks = panel.target.workflows.clone();
        let before = panel.visible_rows();
        assert_eq!(before, 4);
        panel.checks.rows = (1..=22).map(|id| actions::Check { job: Some(id), ..workflow.clone() }).collect();
        assert_eq!(panel.visible_rows(), before);
        assert!(panel.reusable());
        panel.checks.partial = true;
        assert!(!panel.reusable());
        panel.checks.partial = false;
        panel.opened -= REFRESH;
        assert!(!panel.reusable());
    }

    #[test]
    fn attach_jobs_only_to_the_matching_project_checkout_and_selection() {
        let (p, panel) = fixture();
        let target = panel.target.clone();
        let mut cache = Actions { panel: Some(panel), ..Default::default() };
        assert!(cache.brief(&p, target.clone()).unwrap().partial);
        let mut next = target.clone();
        next.workflows.sha = "def".into();
        assert!(!cache.brief(&p, next.clone()).unwrap().partial);
        next.workflows.sha = "abc".into();
        next.workflows.pr = Some(9);
        assert!(!cache.brief(&p, next.clone()).unwrap().partial);
        next.dir = "/old".into();
        assert!(cache.brief(&p, next).is_none());
        cache.panel.as_mut().unwrap().opened -= REFRESH * 3;
        assert!(!cache.brief(&p, target.clone()).unwrap().partial);
        assert!(cache.brief(&Project { github: "other/project".into(), ..p }, target).is_none());
    }

    #[test]
    fn simulated_runs_give_the_commit_its_mark_and_nothing_else() {
        let (p, _) = fixture();
        let sha = "d".repeat(40);
        let mut cache = Actions::default();
        cache.record(p.github.clone(), None, Some(Runs::simulated(&p.github, &sha, &[(1, "ci", true), (2, "lint", false)])));
        let target = cache.commit(&p, &sha).unwrap();
        assert_eq!(target.workflows.outcome, Outcome::Failed);
        assert_eq!(target.workflows.rows.len(), 2);
        assert!(!target.workflows.partial);
        assert!(cache.commit(&p, &"e".repeat(40)).is_none());
    }

    #[test]
    fn historical_results_age_independently_and_yield_to_a_new_page() {
        let mut cache = Actions::default();
        let repo = "team/app";
        let key = || Some(("old".to_string(), true));
        cache.record(repo.into(), None, Some(Runs::truncated()));
        cache.record(repo.into(), key(), Some(Runs::default()));
        let received = cache.repos[repo].details["old"].received;
        cache.record(repo.into(), None, Some(Runs::truncated()));
        assert!(cache.repos[repo].details["old"].covers(true));
        cache.repos.get_mut(repo).unwrap().received -= REFRESH * 2;
        cache.record(repo.into(), None, None);
        assert!(cache.repos[repo].recent.is_none());
        assert_eq!(cache.repos[repo].details["old"].received, received);
        cache.pushed(repo);
        assert!(!cache.repos[repo].details["old"].covers(true));
        cache.record(repo.into(), key(), None);
        assert_eq!(cache.repos[repo].details["old"].received, received);
        assert!(cache.repos[repo].details["old"].runs.is_some());
        cache.record(repo.into(), None, Some(Runs::default()));
        assert!(cache.repos[repo].details.is_empty());
    }

    #[test]
    fn keep_repositories_separate_and_do_not_renew_old_results_on_failure() {
        let mut cache = Actions::default();
        let repo = "team/app";
        cache.record("Team/App".into(), None, Some(Runs::default()));
        cache.record("other/app".into(), None, None);
        assert!(cache.repos["other/app"].recent.is_none());
        cache.record(repo.into(), Some(("selected".into(), false)), None);
        assert!(cache.repos[repo].details["selected"].covers(false));
        assert!(!cache.repos[repo].details["selected"].covers(true));
        cache.record(repo.into(), Some(("selected".into(), true)), None);
        assert!(cache.repos[repo].details["selected"].covers(true));
        let received = cache.repos[repo].received;
        cache.pushed("Team/App");
        assert!(cache.repos[repo].checked.elapsed() >= REFRESH);
        assert!(cache.repos["other/app"].checked.elapsed() < REFRESH);
        assert_eq!(cache.repos[repo].received, received);
        cache.record(repo.into(), None, None);
        assert!(cache.repos[repo].recent.is_some());
        assert!(cache.repos[repo].details.contains_key("selected"));
        assert_eq!(cache.repos[repo].received, received);
        cache.repos.get_mut(repo).unwrap().received -= REFRESH * 3;
        cache.record(repo.into(), None, None);
        assert!(cache.repos[repo].recent.is_none());
        assert!(cache.repos[repo].details.is_empty());
    }
}
