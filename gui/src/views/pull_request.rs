//! The final click is the only action that can send a branch or pictures.
use std::collections::HashMap;
use std::sync::{Arc, atomic::Ordering};
use std::time::{Duration, Instant};

use gpui::{Context, Div, Entity, FontWeight, div, prelude::*, px};

use super::draft::{self, Purpose};
use crate::git::pull_request::{Draft, ExistingPr, Incoming, Link, PrState, PreviewIssue, Source};
use crate::input::TextInput;
use crate::model::{Fork, ForkReview, Project, World};
use crate::theme::{self, DISPLAY};
use crate::ui::*;

pub(super) fn source(p: &Project, f: &Fork, review: Option<&ForkReview>) -> Source {
    Source {
        tracked: None,
        project: p.name.clone(),
        dir: p.path.clone(),
        workspace: f.path.clone(),
        fork: f.name.clone(),
        head: review.and_then(|r| r.commits.first()).map(|c| c.0.clone()).unwrap_or_default(),
        base: review
            .map(|r| r.into.clone())
            .filter(|s| !s.is_empty())
            .unwrap_or_else(|| p.branch.as_ref().map(|b| b.name.clone()).unwrap_or_else(|| "your branch".into())),
        isolated: f.isolated,
        done: f.done,
    }
}

pub(crate) const RECHECK: Duration = Duration::from_secs(30);
const MAX_RECENT: usize = 16;
const MAX_TREE_READS: usize = 3;

fn same_source(a: &Source, b: &Source) -> bool {
    if a.tracked.is_some() || b.tracked.is_some() {
        return a == b;
    }
    a.project == b.project
        && a.dir == b.dir
        && a.workspace == b.workspace
        && a.fork == b.fork
        && a.base == b.base
        && a.isolated == b.isolated
}

// Forks reread their inode-bound receipt. Reuse its comparison on a quick
// trip back from a commit.
#[derive(Clone)]
struct Recent {
    source: Source,
    incoming: Incoming,
    checked: Instant,
}

#[derive(Default)]
pub struct RecentPrs(Vec<Recent>);

impl RecentPrs {
    fn get(&self, source: &Source, link: &Link) -> Option<&Recent> {
        self.0.iter().find(|r| same_source(&r.source, source) && r.incoming.link == *link && r.checked.elapsed() < RECHECK)
    }

    fn forget(&mut self, source: &Source) {
        self.0.retain(|r| !same_source(&r.source, source) && r.checked.elapsed() < RECHECK);
    }

    fn save(&mut self, source: Source, incoming: Incoming, checked: Instant) {
        self.forget(&source);
        self.0.truncate(MAX_RECENT - 1);
        self.0.insert(0, Recent { source, incoming, checked });
    }
}

// A fork needs its selected review. A worktree already has everything
// needed to look up its PR in the list. Share each read with its detail pane.
#[derive(Default)]
pub struct Watches {
    pub(super) fork: Option<Watch>,
    trees: HashMap<String, Watch>,
    revision: Option<u64>,
}

impl Watches {
    fn sync(&mut self, w: &World) {
        if self.revision != Some(w.revision) {
            self.revision = Some(w.revision);
            self.trees.retain(|name, watch| w.project(name).and_then(Source::worktree).as_ref() == Some(&watch.source));
        }
    }

    pub(super) fn selected(&self, landing: Option<&Landing>) -> Option<&Watch> {
        match landing? {
            Landing::Branch { project } => self.trees.get(project),
            Landing::Fork { .. } => self.fork.as_ref(),
            Landing::Commit { .. } => None,
        }
    }

    fn slots(&self) -> usize {
        MAX_TREE_READS.saturating_sub(self.trees.values().filter(|w| w.task.is_some()).count())
    }

    fn get(&self, source: &Source) -> Option<&Watch> {
        let watch = if source.tracked.is_some() { self.trees.get(&source.project) } else { self.fork.as_ref() };
        watch.filter(|w| same_source(&w.source, source))
    }

    fn get_mut(&mut self, source: &Source) -> Option<&mut Watch> {
        let watch = if source.tracked.is_some() { self.trees.get_mut(&source.project) } else { self.fork.as_mut() };
        watch.filter(|w| w.matches(source))
    }

    fn set(&mut self, watch: Watch) {
        if watch.source.tracked.is_some() {
            self.trees.insert(watch.source.project.clone(), watch);
        } else {
            self.fork = Some(watch);
        }
    }
}

pub struct Watch {
    source: Source,
    repo: String,
    receipt: Option<Link>,
    heading: Option<Incoming>,
    incoming: Option<Incoming>,
    pub(super) failed: bool,
    checked: Option<Instant>,
    ready: Option<async_channel::Sender<Source>>,
    task: Option<gpui::Task<()>>,
}

impl Watch {
    fn due(&self, age: Duration) -> bool {
        self.task.is_none() && self.checked.is_some_and(|at| at.elapsed() >= age)
    }

    pub(super) fn checking(&self) -> bool {
        self.checked.is_none()
    }

    pub(super) fn current(&self) -> Option<&Incoming> {
        self.incoming.as_ref()
    }

    pub(super) fn heading(&self) -> Option<&Incoming> {
        self.current().or(self.heading.as_ref())
    }

    fn same_repo(&self, repo: &str) -> bool {
        self.repo.eq_ignore_ascii_case(repo)
            || (self.repo.is_empty()
                && self
                    .receipt
                    .as_ref()
                    .or_else(|| self.current().map(|p| &p.link))
                    .is_some_and(|link| link.repository().eq_ignore_ascii_case(repo)))
    }

    fn matches(&self, target: &Source) -> bool {
        same_source(&self.source, target) && (target.head.is_empty() || target.head == self.source.head)
    }

    fn accepts(&mut self, source: &Source) -> bool {
        if !same_source(&self.source, source) {
            return false;
        }
        if self.source.head.is_empty() && !source.head.is_empty() {
            if let Some(tx) = self.ready.take() {
                let _ = tx.try_send(source.clone());
            }
        } else if self.source.head != source.head {
            return false;
        }
        if self.source != *source {
            self.source = source.clone();
        }
        true
    }
}

impl Shell {
    fn selected_pr<'a>(&self, w: &'a World) -> Option<(Source, &'a str)> {
        if self.mode != Mode::Live || self.page != Page::Review || self.standalone_checkout().is_some() {
            return None;
        }
        if let Landing::Branch { project } = self.landing.as_ref()? {
            let p = w.project(project)?;
            return Some((Source::worktree(p)?, &p.github));
        }
        let Landing::Fork { project, name } = self.landing.as_ref()? else { return None };
        let p = w.project(project)?;
        let f = p.forks.iter().find(|f| f.name == *name)?;
        let target = source(p, f, self.review.as_deref());
        if let Some(review) = &self.review {
            return (review.failed.is_empty() && target.head.len() == 40).then_some((target, &p.github));
        }
        // Preserve the last result during local rereads. On first entry the
        // branch is enough to look up a receipt while coop reads the diff.
        if let Some(last) = self.pr_watches.fork.as_ref().filter(|watch| same_source(&watch.source, &target)) {
            return Some((last.source.clone(), &p.github));
        }
        p.branch.as_ref().map(|_| (target, p.github.as_str()))
    }

    pub fn sync_pr_watch(&mut self, w: &World, cx: &mut Context<Self>) {
        self.pr_watches.sync(w);
        let Some((source, repo)) = self.selected_pr(w) else {
            // Simulated projects have no pull request to watch, except the one a demo stage set.
            if self.mode == Mode::Live {
                self.pr_watches.fork = None;
            }
            return;
        };
        if source.tracked.is_some() {
            self.pr_watches.fork = None;
            if self.pr_watches.get(&source).is_some() || self.pr_watches.slots() == 0 {
                return;
            }
        } else if self.pr_watches.fork.as_mut().is_some_and(|watch| watch.same_repo(repo) && watch.accepts(&source)) {
            return;
        }
        self.watch_pr(source, repo.to_owned(), None, cx);
    }

    pub(crate) fn refresh_linked_pr(&mut self, minimum_age: Duration, cx: &mut Context<Self>) {
        if self.page == Page::Review
            && self.standalone_checkout().is_none()
            && let Some(watch) = self.pr_watches.selected(self.landing.as_ref())
            && watch.due(minimum_age)
            && !self.publishing_pr
            && self.pulling_pr.is_none()
            && (self.review.is_some() || watch.source.tracked.is_some())
        {
            if watch.source.tracked.is_none() {
                self.recent_prs.forget(&watch.source);
            } else if self.pr_watches.slots() == 0 {
                return;
            }
            self.watch_pr(watch.source.clone(), watch.repo.clone(), watch.incoming.clone(), cx);
        }
    }

    // Start with visible rows, leaving the selected branch free to load immediately.
    pub(super) fn sync_worktree_rows(&mut self, rows: &[&Project], start: usize, cx: &mut Context<Self>) {
        let mut slots = self.pr_watches.slots().saturating_sub(1);
        if slots == 0 || self.publishing_pr {
            return;
        }
        let handle = self.scroll("landing").handle;
        let bounds = handle.bounds();
        let y = handle.offset().y;
        for (i, p) in rows.iter().enumerate() {
            let Some(row) = handle.bounds_for_item(start + i) else { break };
            if row.top() + y > bounds.bottom() {
                break;
            }
            if row.bottom() + y < bounds.top() || matches!(&self.landing, Some(Landing::Branch { project }) if *project == p.name) {
                continue;
            }
            let previous = self.pr_watches.trees.get(&p.name);
            if previous.is_some_and(|watch| !watch.due(RECHECK)) {
                continue;
            }
            let Some(source) = Source::worktree(p) else { continue };
            let incoming = previous.and_then(|watch| watch.current()).cloned();
            self.watch_pr(source, p.github.clone(), incoming, cx);
            slots -= 1;
            if slots == 0 {
                break;
            }
        }
    }

    fn watch_pr(&mut self, source: Source, repo: String, incoming: Option<Incoming>, cx: &mut Context<Self>) {
        let target = source.clone();
        let expected = repo.clone();
        let previous = incoming.clone();
        let (tx, rx) = async_channel::bounded(1);
        let ready = if source.head.is_empty() {
            Some(tx)
        } else {
            let _ = tx.try_send(source.clone());
            None
        };
        let task = cx.spawn(async move |this, cx| {
            let result: anyhow::Result<_> = async {
                let read = target.clone();
                if read.tracked.is_some() {
                    let incoming = cx.background_executor().spawn(async move { read.worktree_pr(&crate::live::find("gh")) }).await?;
                    return Ok((incoming, Instant::now()));
                }
                let Some(link) = cx.background_executor().spawn(async move { Link::lookup(&read, &expected) }).await? else {
                    return Ok((None, Instant::now()));
                };
                let cached = this
                    .update(cx, |shell, cx| {
                        let watch = shell.pr_watches.get_mut(&target)?;
                        let recent = shell.recent_prs.get(&target, &link).cloned();
                        if watch.incoming.as_ref().is_some_and(|pr| pr.link != link) {
                            watch.incoming = None;
                        }
                        if watch.heading.as_ref().is_some_and(|pr| pr.link != link) {
                            watch.heading = None;
                        }
                        watch.receipt = Some(link.clone());
                        if let Some(entry) = &recent {
                            watch.heading = Some(entry.incoming.clone());
                        }
                        cx.notify();
                        Some(recent)
                    })?
                    .ok_or_else(|| anyhow::anyhow!("Fork changed"))?;
                // Only an exact reviewed commit may reuse a comparison. Neither
                // a focus refresh nor Pull's final preflight uses this shortcut.
                let reviewed = if let Some(cached) = cached {
                    let reviewed = rx.recv().await?;
                    if cached.source.head == reviewed.head && cached.checked.elapsed() < RECHECK {
                        return Ok((Some(cached.incoming), cached.checked));
                    }
                    Some(reviewed)
                } else {
                    None
                };
                let read = target.clone();
                let remote = cx.background_executor().spawn(async move { link.fetch(&read, &crate::live::find("gh")) }).await?;
                let Some(remote) = remote else { return Ok((None, Instant::now())) };
                this.update(cx, |shell, cx| {
                    if let Some(watch) = shell.pr_watches.get_mut(&target).filter(|watch| watch.incoming.is_none()) {
                        watch.heading = Some(remote.heading().clone());
                        cx.notify();
                    }
                })?;
                let reviewed = match reviewed {
                    Some(source) => source,
                    None => rx.recv().await?,
                };
                let incoming = cx.background_executor().spawn(async move { remote.compare(&reviewed, previous.as_ref()) }).await?;
                Ok((incoming, Instant::now()))
            }
            .await;
            let _ = this.update(cx, |shell, cx| {
                let Some(watch) = shell.pr_watches.get_mut(&target) else { return };
                watch.ready = None;
                watch.task = None;
                watch.failed = result.is_err();
                watch.checked = Some(Instant::now());
                // A transient failure mustn't turn a known Pull back into Merge.
                if let Ok((incoming, checked)) = result {
                    watch.checked = Some(checked);
                    watch.receipt = None;
                    watch.heading = None;
                    watch.incoming = incoming;
                    if watch.source.tracked.is_none() {
                        if let Some(pr) = &watch.incoming {
                            shell.recent_prs.save(watch.source.clone(), pr.clone(), checked);
                            if pr.count > 0 || pr.diverged || pr.state == PrState::Merged {
                                shell.confirm_merge = false;
                            }
                        } else {
                            shell.recent_prs.forget(&watch.source);
                        }
                    }
                }
                cx.notify();
            });
        });
        let previous = self.pr_watches.get(&source).filter(|w| w.same_repo(&repo));
        let receipt = previous.and_then(|w| w.receipt.clone());
        let heading = previous.filter(|_| incoming.is_none()).and_then(|w| w.heading().cloned());
        let failed = previous.is_some_and(|w| w.failed);
        // Keep a settled empty result visible while a routine recheck runs.
        let checked = previous.and_then(|w| w.checked);
        self.pr_watches.set(Watch { source, repo, incoming, receipt, heading, failed, checked, task: Some(task), ready });
    }

    pub(super) fn worktree_watch(&self, p: &Project) -> Option<(&Source, &Watch)> {
        let watch = self.pr_watches.trees.get(&p.name)?;
        (watch.source.dir == p.path).then_some((&watch.source, watch))
    }

    pub(super) fn displayed_link(&self, source: &Source) -> Option<&Link> {
        let watch = self.pr_watches.get(source)?;
        watch.heading().map(|pr| &pr.link).or(watch.receipt.as_ref())
    }

    pub(super) fn displayed_pr(&self, source: &Source) -> Option<&Incoming> {
        self.pr_watches.get(source)?.heading()
    }

    pub(super) fn watched_pr(&self, source: &Source) -> Option<&Incoming> {
        self.pr_watches.get(source).filter(|w| w.source == *source)?.incoming.as_ref()
    }

    pub(super) fn linked_pr(&self, source: &Source) -> Option<&Incoming> {
        self.watched_pr(source).filter(|pr| pr.state == PrState::Open)
    }

    pub(super) fn pull_pr(&mut self, source: Source, incoming: Incoming, cx: &mut Context<Self>) {
        // A demo stage's pull request has nothing on GitHub to pull.
        if self.mode != Mode::Live
            || self.op_running()
            || self.pulling.contains(&source.project)
            || self.fork_agent_alive(&source.project, &source.fork)
            || self.fork_count() != Some(Ok(0))
            || !self.linked_pr(&source).is_some_and(|pr| pr.same_update(&incoming))
        {
            return;
        }
        self.recent_prs.forget(&source);
        self.pulling_pr = Some(source.clone());
        self.run_menu = None;
        self.confirm_merge = false;
        self.confirm_discard = false;
        cx.spawn(async move |this, cx| {
            let target = source.clone();
            let result = cx.background_executor().spawn(async move { incoming.pull(&target) }).await;
            let _ = this.update(cx, |shell, cx| {
                shell.pulling_pr = None;
                if shell.pr_watches.fork.as_ref().is_some_and(|watch| watch.source == source) {
                    shell.pr_watches.fork = None;
                }
                shell.live.poke.store(true, Ordering::Relaxed);
                if matches!(&shell.landing, Some(Landing::Fork { project, name }) if *project == source.project && *name == source.fork) {
                    shell.round = None;
                    shell.round_on = false;
                    shell.load_review(&source.project, &source.fork, cx);
                }
                match result {
                    Ok(()) => shell.say(format!("Updated {} from GitHub.", source.fork), cx),
                    Err(e) => shell.warn(format!("{e:#}"), cx),
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }
}

pub struct Form {
    source: Source,
    title: Entity<TextInput>,
    draft: Option<Arc<Draft>>,
    existing: Option<ExistingPr>,
    images: bool,
    error: Option<anyhow::Error>,
    pub(crate) summary: Entity<TextInput>,
    drafting: Option<Arc<()>>,
    generated: Option<String>,
    draft_error: Option<String>,
}

impl Form {
    pub(super) fn worktree(&self, p: &Project) -> Option<&Source> {
        (self.source.tracked.is_some() && self.source.project == p.name && self.source.dir == p.path).then_some(&self.source)
    }

    pub fn matches(&self, target: &Source) -> bool {
        self.source.project == target.project
            && self.source.dir == target.dir
            && self.source.fork == target.fork
            && self.source.tracked == target.tracked
            && (target.tracked.is_none() || self.source.base == target.base)
    }

    fn can_generate(&self, text: &str) -> bool {
        text.trim().is_empty() || self.draft.as_ref().is_some_and(|draft| text == draft.parts().0.trim_end())
    }

    fn issue(&self) -> Option<&PreviewIssue> {
        self.error.as_ref()?.downcast_ref()
    }
}

impl Shell {
    pub(crate) fn close_pr_preview(&mut self) {
        if self.run_menu == Some(draft::SUMMARY_MENU) {
            self.run_menu = None;
        }
        self.pull_request = None;
    }

    /// The demo's "pr-preview": the open fork's pull request panel while its preview is prepared.
    pub(crate) fn stage_pr_preview(&mut self, cx: &mut Context<Self>) {
        let Some(Landing::Fork { project, name }) = self.landing.clone() else { return };
        let source = {
            let w = self.shared().world.lock().unwrap_or_else(|e| e.into_inner());
            let Some((p, f)) = w.project(&project).and_then(|p| p.forks.iter().find(|f| f.name == name).map(|f| (p, f))) else { return };
            source(p, f, self.review.as_deref())
        };
        let title = cx.new(|cx| TextInput::new("Pull request title", cx));
        let summary = cx.new(|cx| TextInput::new("Describe what changed and why", cx).area().bare().low());
        self.pull_request = Some(Form {
            source,
            title,
            draft: None,
            existing: None,
            images: true,
            error: None,
            summary,
            drafting: None,
            generated: None,
            draft_error: None,
        });
        cx.notify();
    }

    /// The demo's "pr:<state>": the open fork's pull request in that state, built in memory from
    /// the simulated fork. It runs no git or gh and reaches no network; on live projects it does
    /// nothing. gui/README.md lists the states.
    pub(crate) fn stage_pr(&mut self, state: &str, cx: &mut Context<Self>) {
        if self.mode != Mode::Demo {
            return;
        }
        let Some(Landing::Fork { project, name }) = self.landing.clone() else { return };
        let Some((source, repo, done)) = ({
            let w = self.shared().world.lock().unwrap_or_else(|e| e.into_inner());
            w.project(&project)
                .and_then(|p| p.forks.iter().find(|f| f.name == name).map(|f| (source(p, f, self.review.as_deref()), p.github.clone(), f.done)))
        }) else {
            return;
        };
        let commits = self.review.as_ref().map(|r| r.commits.clone()).unwrap_or_default();
        let tasks: Vec<_> = crate::demo::fork_plan(&name).iter().take(done.max(1) as usize).copied().collect();
        let number = 128;
        let pr_title = tasks.first().map_or("Pull request", |t| t.0);
        // GitHub's branch: two commits past the fork, or the fork's own commits from the second on.
        let ahead = "9f3c2a17be0d4c5e8a6b1f2d3c4e5a6b7c8d9e0f";
        let older = commits.get(1).map_or(ahead, |c| c.0.as_str()).to_owned();
        let head = source.head.clone();
        let draft = |existing: Option<PrState>, outgoing: usize| {
            Draft::demo(source.clone(), &repo, &commits, &tasks, existing.map(|s| (number, pr_title, s)), outgoing)
        };
        // The header's states: what the watch over the fork's pull request found.
        let found = match state {
            "published" => Some((PrState::Open, head.as_str(), head.as_str(), 0, false)),
            "incoming" => Some((PrState::Open, ahead, head.as_str(), 2, false)),
            "diverged" => Some((PrState::Open, ahead, head.as_str(), 0, true)),
            "ahead" => Some((PrState::Open, older.as_str(), older.as_str(), 0, false)),
            "reopen" => Some((PrState::Closed, head.as_str(), head.as_str(), 0, false)),
            "merged-tip" => Some((PrState::Merged, head.as_str(), head.as_str(), 0, false)),
            "pulling" => Some((PrState::Open, ahead, head.as_str(), 2, false)),
            "verifying" | "unchecked" => Some((PrState::Open, head.as_str(), head.as_str(), 0, false)),
            _ => None,
        };
        if let Some((pr_state, remote, synced, count, diverged)) = found {
            let mut pr = Incoming::demo(&draft(None, 0), number, pr_title, pr_state, remote, synced);
            pr.count = count;
            pr.diverged = diverged;
            let known = !matches!(state, "verifying" | "unchecked");
            self.close_pr_preview();
            self.pr_watches.set(Watch {
                source: source.clone(),
                repo,
                receipt: Some(pr.link.clone()),
                heading: None,
                incoming: known.then(|| pr.clone()),
                failed: state == "unchecked",
                checked: Some(Instant::now()),
                ready: None,
                // A finished task in hand keeps the watch from ever reading GitHub again.
                task: Some(gpui::Task::ready(())),
            });
            match state {
                "published" => self.say(format!("{} #{number} is open on GitHub.", pr.link.repository()), cx),
                "pulling" => self.pulling_pr = Some(source),
                _ => {}
            }
            return cx.notify();
        }
        // The panel's states.
        let (draft, error): (Option<Draft>, Option<anyhow::Error>) = match state {
            "draft" | "drafting" | "summary-error" | "publishing" => (Some(draft(None, 0)), None),
            "failed-preview" => (None, Some(anyhow::anyhow!("Set origin to a GitHub repository before opening a pull request."))),
            "publish-failed" => (Some(draft(None, 0)), Some(anyhow::anyhow!("Could not verify the pull request’s status on GitHub."))),
            "changed" => (Some(draft(None, 0)), Some(PreviewIssue::Changed("The commits on the target branch changed.").into())),
            "unavailable" => {
                (Some(draft(Some(PrState::Open), 0)), Some(PreviewIssue::Unavailable("The GitHub branch now points to a different commit.").into()))
            }
            "existing" => {
                let mut d = draft(Some(PrState::Open), 0);
                d.edit_body = true;
                (Some(d), None)
            }
            "closed" => (Some(draft(Some(PrState::Closed), 0)), None),
            "push" | "pushing" => (Some(draft(Some(PrState::Open), 2)), None),
            "merged" => (Some(draft(Some(PrState::Merged), 0)), None),
            _ => return,
        };
        let title = cx.new(|cx| TextInput::new("Pull request title", cx));
        let summary = cx.new(|cx| TextInput::new("Describe what changed and why", cx).area().bare().low());
        if let Some(d) = &draft {
            title.update(cx, |input, cx| input.set_text(&d.title, cx));
            // A summary being written, or one that could not be, leaves the field empty.
            if d.edit_body && !matches!(state, "drafting" | "summary-error") {
                let text = "Clients over their quota now get 429 with a Retry-After header, so they can wait and try again instead of failing.";
                summary.update(cx, |input, cx| input.set_text(text, cx));
            }
        }
        let summary_error = (state == "summary-error").then(|| "The agent stopped before it wrote a summary. Try again.".to_owned());
        self.pull_request = Some(Form {
            source,
            title,
            existing: draft.as_ref().and_then(|d| d.existing.clone()),
            draft: draft.map(Arc::new),
            images: true,
            error,
            summary,
            drafting: (state == "drafting").then(|| Arc::new(())),
            generated: None,
            draft_error: summary_error,
        });
        self.publishing_pr = matches!(state, "publishing" | "pushing");
        cx.notify();
    }

    pub fn preview_pr(&mut self, source: Source, cx: &mut Context<Self>) {
        if self.mode != Mode::Live || self.op_running() {
            return;
        }
        self.run_menu = None;
        self.confirm_discard = false;
        self.confirm_merge = false;
        let previous = self.pull_request.as_ref().filter(|f| f.matches(&source));
        let images = previous.is_none_or(|f| f.images);
        let existing = previous
            .and_then(|f| f.existing.clone().filter(|pr| pr.state == PrState::Closed || f.draft.as_ref().is_none_or(|d| d.edit_body)));
        let resume = existing.as_ref().map(|pr| pr.number);
        let keep_summary = previous.and_then(|f| {
            let text = f.summary.read(cx).text();
            let original = f.draft.as_ref().map_or("", |draft| draft.parts().0.trim_end());
            (text != original && f.generated.as_ref() != Some(&text)).then_some(text)
        });
        let edited = previous.and_then(|f| {
            let text = f.title.read(cx).text();
            f.draft.as_ref().map_or(!text.is_empty(), |d| d.title != text).then_some(text)
        });
        // A fresh input also identifies the request if an earlier read finishes late.
        let title = cx.new(|cx| TextInput::new("Pull request title", cx));
        if let Some(text) = &edited {
            title.update(cx, |input, cx| input.set_text(text, cx));
        }
        cx.observe(&title, |_, _, cx| cx.notify()).detach();
        let summary = cx.new(|cx| TextInput::new("Describe what changed and why", cx).area().bare().low());
        if let Some(text) = &keep_summary {
            summary.update(cx, |input, cx| input.set_text(text, cx));
        }
        cx.observe(&summary, |_, _, cx| cx.notify()).detach();
        self.pull_request = Some(Form {
            source: source.clone(),
            title: title.clone(),
            draft: None,
            existing,
            images,
            error: None,
            summary,
            drafting: None,
            generated: None,
            draft_error: None,
        });
        cx.spawn(async move |this, cx| {
            let result = cx.background_executor().spawn(async move { Draft::prepare(source, resume) }).await;
            let _ = this.update(cx, |this, cx| {
                let Some(form) = this.pull_request.as_mut().filter(|f| f.title == title) else { return };
                match result {
                    Ok(draft) => {
                        if let Some(pr) = &draft.existing
                            && draft.outgoing.is_empty()
                            && let Some(watch) = this.pr_watches.get_mut(&draft.source).filter(|w| w.source == draft.source)
                        {
                            let mut found = Incoming::published(&draft, pr.number);
                            found.state = pr.state;
                            watch.task = None;
                            let now = Instant::now();
                            watch.checked = Some(now);
                            watch.failed = false;
                            if draft.source.tracked.is_none() {
                                this.recent_prs.save(draft.source.clone(), found.clone(), now);
                            }
                            watch.incoming = Some(found);
                            if pr.state == PrState::Open && !draft.edit_body {
                                this.close_pr_preview();
                                this.say(format!("Pull request #{} is already open on GitHub.", pr.number), cx);
                                return;
                            }
                        }
                        form.existing = draft.existing.clone();
                        if keep_summary.is_none() && draft.edit_body {
                            form.summary.update(cx, |input, cx| input.set_text(draft.parts().0.trim_end(), cx));
                        }
                        if edited.is_none() {
                            title.update(cx, |input, cx| input.set_text(&draft.title, cx));
                        }
                        form.draft = Some(Arc::new(draft));
                    }
                    Err(e) => form.error = Some(e),
                }
                this.refresh_pr_source(cx);
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }

    fn refresh_pr_source(&mut self, cx: &mut Context<Self>) {
        if let Some(form) = &self.pull_request
            && matches!(form.issue(), Some(PreviewIssue::Changed(_)))
        {
            let source = form.source.clone();
            if source.tracked.is_some() {
                crate::live::refresh_worktree(&source.dir);
                self.refresh_linked_pr(Duration::ZERO, cx);
            } else {
                self.load_review(&source.project, &source.fork, cx);
            }
        }
    }

    pub(super) fn cancel_pr_draft(&mut self) {
        if let Some(form) = &mut self.pull_request {
            form.drafting = None;
        }
    }

    pub(super) fn draft_pr_summary(&mut self, target: String, cx: &mut Context<Self>) {
        if self.publishing_pr {
            return;
        }
        let Some(form) = &mut self.pull_request else { return };
        let Some(draft) = form.draft.clone() else { return };
        let original = form.summary.read(cx).text();
        if form.drafting.is_some() || !form.can_generate(&original) || form.issue().is_some() {
            return;
        }
        let field = form.summary.clone();
        let ticket = Arc::downgrade(form.drafting.insert(Arc::new(())));
        form.draft_error = None;
        cx.spawn(async move |this, cx| {
            let worker = ticket.clone();
            let requested = target.clone();
            let result = cx
                .background_executor()
                .spawn(async move { draft::run_draft(&draft.source.dir, draft.summary_input(&requested), &worker) })
                .await;
            let _ = this.update(cx, |shell, cx| {
                let same_target = {
                    let w = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                    Purpose::Summary.target(shell, &w).as_ref() == Some(&target)
                };
                let Some(form) = shell.pull_request.as_mut().filter(|f| f.summary == field && ticket.strong_count() > 0) else { return };
                form.drafting = None;
                if same_target && field.read(cx).text() == original {
                    match result {
                        Ok(text) => {
                            field.update(cx, |input, cx| input.set_text(&text, cx));
                            form.generated = Some(text);
                        }
                        Err(error) => form.draft_error = Some(format!("{error:#}")),
                    }
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }

    fn publish_pr(&mut self, cx: &mut Context<Self>) {
        if self.mode != Mode::Live || self.op_running() {
            return;
        }
        let Some(form) = &mut self.pull_request else { return };
        if form.issue().is_some() || form.drafting.is_some() {
            return;
        }
        let Some(draft) = form.draft.clone() else { return };
        let title = form.title.read(cx).text();
        let summary = form.summary.read(cx).text();
        let images = form.images;
        if form.existing.as_ref().is_some_and(|pr| pr.state == PrState::Merged || (!draft.edit_body && draft.outgoing.is_empty())) {
            return;
        }
        form.error = None;
        self.publishing_pr = true;
        cx.spawn(async move |this, cx| {
            let copy = draft.clone();
            let submitted_title = title.trim().to_owned();
            let result = cx.background_executor().spawn(async move { copy.publish(&title, &summary, images) }).await;
            let _ = this.update(cx, |this, cx| {
                this.publishing_pr = false;
                this.recent_prs.forget(&draft.source);
                let active = this.pull_request.as_ref().is_some_and(|form| form.draft.as_ref().is_some_and(|d| Arc::ptr_eq(d, &draft)));
                match result {
                    Ok(pr) => {
                        this.actions.pushed(&draft.repository);
                        // Return to the same fork and tab without stealing focus if
                        // the user hid the preview or switched forks during upload.
                        if active {
                            this.close_pr_preview();
                        }
                        if let Some(watch) = this.pr_watches.get_mut(&draft.source).filter(|w| w.source == draft.source) {
                            let mut linked = Incoming::published(&draft, pr.number);
                            if draft.existing.is_none() {
                                linked.title = submitted_title;
                            }
                            if pr.tracking_failed {
                                // There's no saved record to poll. Keep the verified
                                // link usable while the person is still on this fork.
                                watch.task = None;
                                watch.checked = None;
                                watch.failed = false;
                                watch.incoming = Some(linked);
                            } else {
                                this.watch_pr(draft.source.clone(), draft.repository.clone(), Some(linked), cx);
                            }
                        }
                        let link = format!("{} #{}", draft.repository, pr.number);
                        if pr.tracking_failed {
                            this.warn(format!("{link} is open. Could not save its link for updates."), cx);
                        } else if pr.check_images {
                            this.warn(format!("{link} is open. Check GitHub for missing screenshots."), cx);
                        } else if !draft.outgoing.is_empty() {
                            let n = draft.outgoing.len();
                            this.say(format!("Pushed {n} {} to pull request #{}.", if n == 1 { "commit" } else { "commits" }, pr.number), cx);
                        } else {
                            this.say(format!("{link} is open on GitHub."), cx);
                        }
                    }
                    Err(e) if active => {
                        if let Some(form) = &mut this.pull_request {
                            match e.downcast::<PreviewIssue>() {
                                Ok(PreviewIssue::Existing(pr)) if draft.source.tracked.is_some() => {
                                    this.close_pr_preview();
                                    this.refresh_linked_pr(Duration::ZERO, cx);
                                    this.say(format!("Found pull request #{} on GitHub.", pr.number), cx);
                                }
                                Ok(PreviewIssue::Existing(pr)) => {
                                    form.existing = Some(pr.clone());
                                    if pr.state == PrState::Closed && draft.existing.is_none() {
                                        this.preview_pr(draft.source.clone(), cx);
                                        return;
                                    }
                                    if draft.outgoing.is_empty() && this.pr_watches.fork.as_ref().is_some_and(|w| w.source == draft.source)
                                    {
                                        let mut found = Incoming::published(&draft, pr.number);
                                        found.state = pr.state;
                                        found.title = pr.title;
                                        this.watch_pr(draft.source.clone(), draft.repository.clone(), Some(found), cx);
                                    }
                                }
                                Ok(issue) => form.error = Some(issue.into()),
                                Err(e) => form.error = Some(e),
                            }
                        }
                        this.refresh_pr_source(cx);
                    }
                    Err(e) => this.warn(format!("{e:#}"), cx),
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }
}

impl PrState {
    fn look(self) -> (&'static str, Glyph, gpui::Hsla) {
        match self {
            Self::Open => ("Open", Glyph::PullRequest, theme::success()),
            Self::Closed => ("Closed", Glyph::PullRequestClosed, theme::danger()),
            Self::Merged => ("Merged", Glyph::Merged, theme::success()),
        }
    }

    fn glyph(self, size: f32) -> gpui::Svg {
        let (_, symbol, color) = self.look();
        icon(symbol, size, color)
    }

    /// `draft` is GitHub's mark on an open pull request: it reads "Draft", in a quiet colour.
    pub(super) fn badge(self, number: Option<u64>, draft: bool) -> Div {
        let (label, _, color) = self.look();
        let (label, color) = if draft && self == Self::Open { ("Draft", theme::muted()) } else { (label, color) };
        match number {
            Some(n) => status(format!("PR\u{a0}#{n}\u{a0}· {label}"), color),
            None => status(label, color).text_color(theme::body()),
        }
    }
}

fn linked_title(title: &str, number: u64, url: String, size: f32, cx: &Context<Shell>) -> gpui::Stateful<Div> {
    let title = if title.is_empty() { "Pull request" } else { title };
    // A title at the side-panel size is a title (Inter Display, semibold); smaller, it names a destination.
    let (family, weight) = if size >= theme::TEXT_XL { (DISPLAY, FontWeight::SEMIBOLD) } else { (theme::SANS, FontWeight::MEDIUM) };
    header_text(action("linked-pr-title"), family, size, weight)
        .flex()
        .min_w_0()
        .items_center()
        .gap(px(theme::SPACE_4))
        .text_color(theme::text())
        .hover(|s| s.text_color(theme::cyan()).underline())
        .tipped(format!("{title}\u{a0}(#{number})\u{a0}· Open on GitHub"))
        .on_click(cx.listener(move |_, _, _, cx| cx.open_url(&url)))
        .child(div().min_w_0().clipped(title.to_owned()))
        .child(div().flex_none().text_color(theme::muted()).child(format!("(#{number})")))
}

pub(super) fn visit(url: String, primary: bool, cx: &Context<Shell>) -> gpui::Stateful<Div> {
    button("visit-pr", "Open on GitHub", primary)
        .gap(px(theme::SPACE_6))
        .child(icon(Glyph::OpenOutside, theme::ICON_SM, if primary { theme::on_accent() } else { theme::muted() }))
        .on_click(cx.listener(move |_, _, _, cx| cx.open_url(&url)))
}

/// Why a project cannot publish to GitHub at all: its origin is no GitHub repository. A preview
/// could only say so, so the buttons that open one are held instead.
pub(super) const NO_GITHUB: &str = "This project’s origin is not a GitHub repository. Set origin to one to open a pull request.";

pub(super) fn publish_button(source: &Source, github: &str, label: &'static str, cx: &Context<Shell>) -> gpui::Stateful<Div> {
    if github.is_empty() {
        return crate::controls::idle_button("update-pr", label, NO_GITHUB);
    }
    let source = source.clone();
    button("update-pr", label, true).on_click(cx.listener(move |this, _, _, cx| this.preview_pr(source.clone(), cx)))
}

fn branch_target(repo: &str, base: &str) -> Div {
    div()
        .flex()
        .items_center()
        .min_w_0()
        .gap(px(theme::SPACE_6))
        .text_color(theme::muted())
        .child(div().min_w_0().clipped(repo.to_owned()))
        .child(super::review::branch_label(base).flex_none().max_w(gpui::relative(0.5)))
}

fn branch_details(repo: &str, base: &str, head: &str) -> String {
    format!("{repo}  {base} ← {head}")
}

pub(super) fn destination(shell: &Shell, project: &Project, link: &Link, pr: Option<&Incoming>, cx: &Context<Shell>) -> (Div, Div) {
    let checks = pr.and_then(|pr| shell.actions.pr(pr, &project.name, &project.path));
    let (glyph, hint) = match pr {
        Some(pr) => (pr.state.glyph(theme::ICON_MD), format!("Pull request #{} · {}", link.number(), pr.state.look().0)),
        None => (icon(Glyph::PullRequest, theme::ICON_MD, theme::muted()), format!("Pull request #{}", link.number())),
    };
    let title = linked_title(pr.map_or("", |pr| &pr.title), link.number(), link.url(), theme::TEXT_LG, cx).text_color(theme::body());
    let identity = super::review::destination_title(shell, glyph, hint, title, checks, cx)
        .when(pr.is_some_and(|pr| pr.diverged), |d| d.child(status("Versions differ", theme::warning())));
    let target = branch_target(link.repository(), link.base()).id("pr-target").tipped(branch_details(
        link.repository(),
        link.base(),
        link.branch(),
    ));
    (identity, div().flex().min_w_0().child(target.max_w_full()))
}

fn preview_heading(shell: &Shell, draft: &Draft, existing: Option<&ExistingPr>, cx: &Context<Shell>) -> Div {
    let mut title = div().flex_1().min_w_0().flex().items_end().gap(px(theme::SPACE_8));
    let mut details = div().flex().items_center().gap(px(theme::SPACE_8)).min_w_0().text_color(theme::body());
    let name = header_text(div(), DISPLAY, theme::TEXT_XL, FontWeight::SEMIBOLD).min_w_0().text_color(theme::text());
    let glyph = if let Some(pr) = existing {
        let url = format!("https://github.com/{}/pull/{}", draft.repository, pr.number);
        title = title.child(linked_title(&pr.title, pr.number, url, theme::TEXT_XL, cx));
        details = details.child(pr.state.badge(None, false));
        if let Some(watched) = shell.displayed_pr(&draft.source).filter(|w| w.link.number() == pr.number)
            && let Some(summary) = shell.actions.pr(watched, &draft.source.project, &draft.source.dir)
        {
            details = details.child(super::review::actions::badge(shell, "preview-actions", summary, false, cx));
        }
        pr.state.glyph(theme::ICON_LG)
    } else {
        title = title.child(name.child("New pull request"));
        icon(Glyph::PullRequest, theme::ICON_LG, theme::body())
    };
    let route = div()
        .id("pr-branches")
        .flex()
        .min_w_0()
        .items_center()
        .gap(px(theme::SPACE_6))
        .tipped(branch_details(&draft.repository, &draft.source.base, &draft.branch))
        .child(branch_target(&draft.repository, &draft.source.base).flex_none().max_w(gpui::relative(0.62)))
        .child(icon(Glyph::Back, theme::ICON_SM, theme::muted()))
        .child(
            header_text(div(), theme::MONO, theme::TEXT_SM, FontWeight::NORMAL).min_w_0().text_color(theme::muted()).clipped(draft.branch.clone()),
        );
    div().flex_none().flex().flex_col().gap(px(theme::SPACE_6)).child(super::review::review_heading(glyph, title, None)).child(details.child(route))
}

pub fn render(shell: &Shell, w: &World, form: &Form, source: &Source, held: Option<String>, cx: &mut Context<Shell>) -> Div {
    // One close at the top right in every state: it cancels a preview being prepared, and hides
    // the panel while a publish goes on.
    let close = icon_button("close-pr", Glyph::Close, "Close").on_click(cx.listener(|this, _, _, cx| {
        this.close_pr_preview();
        cx.notify();
    }));
    let with_close = |heading: Div| div().flex_none().flex().items_start().gap(px(theme::SPACE_12)).child(heading.flex_1().min_w_0()).child(probe(div().flex_none().mt(px(theme::SPACE_4)), || "pr close").child(close));
    let pane = div().flex_1().min_w_0().min_h_0().flex().flex_col().px(px(theme::SPACE_20)).pb(px(theme::SPACE_16)).gap(px(theme::SPACE_16));
    let reload = |cx: &mut Context<Shell>| {
        let source = source.clone();
        if let Some(why) = &held {
            idle_button("reload-pr", "Reload preview", why.clone())
        } else {
            button("reload-pr", "Reload preview", true).on_click(cx.listener(move |this, _, _, cx| this.preview_pr(source.clone(), cx)))
        }
    };
    let Some(draft) = &form.draft else {
        let heading = super::review::review_heading(
            icon(Glyph::PullRequest, theme::ICON_LG, theme::body()),
            header_text(div(), DISPLAY, theme::TEXT_XL, FontWeight::SEMIBOLD).child("Pull request"),
            None,
        );
        return pane.child(with_close(heading)).child(match &form.error {
            Some(e) if source.tracked.is_some() && matches!(form.issue(), Some(PreviewIssue::Branch(_))) => {
                notice(Tone::Warn, "Preview unavailable", format!("{e:#}"))
            }
            Some(e) => notice(Tone::Warn, "Preview unavailable", format!("{e:#}")).items_center().child(reload(cx)),
            None => shell.loading_state("Preparing preview…"),
        });
    };
    // The review temporarily has no head during its background refresh.
    let stale = match form.issue() {
        Some(PreviewIssue::Changed(why)) => Some(*why),
        _ if !source.head.is_empty() && form.source != *source => {
            Some(if source.tracked.is_some() { "The branch changed." } else { "The fork changed." })
        }
        _ => None,
    };
    let branch = match form.issue() {
        Some(PreviewIssue::Branch(why)) => Some(*why),
        _ => None,
    };
    let push = !draft.outgoing.is_empty() && form.existing.as_ref().is_some_and(|pr| pr.state != PrState::Merged);
    let merged = form.existing.as_ref().is_some_and(|pr| pr.state == PrState::Merged);
    let unavailable = match form.issue() {
        Some(PreviewIssue::Unavailable(reason)) => Some(*reason),
        _ => None,
    };
    let body = div()
        .id("pr-preview")
        .flex_1()
        .min_h_0()
        .overflow_y_scroll()
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_16))
        .when(merged, |d| {
            d.child(notice(Tone::Info, "Merged", format!("Merged into {} in {}.", draft.source.base, draft.repository)))
        })
        .when_some(unavailable, |d, reason| d.child(notice(Tone::Warn, "Cannot be updated from here", reason)))
        .when(push && (!draft.edit_body || !draft.tasks().is_empty()), |d| {
            d.child(section("Commits to push", draft.outgoing.len()))
                .child(commit_rows(draft.outgoing.iter().map(|id| (id.as_str(), draft.subject(id), false))))
        });
    let body = if draft.edit_body && !merged {
        compose(body, shell, w, form, draft, stale.is_none() && branch.is_none(), cx)
    } else {
        body
    }
    .scrolled(&shell.scroll("pr-preview"));
    let view_only =
        unavailable.is_some() || (!push && !draft.edit_body) || form.existing.as_ref().is_some_and(|pr| pr.state == PrState::Merged);
    let footer = div()
        .flex_none()
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        .pt(px(theme::SPACE_12))
        .border_t_1()
        .border_color(theme::rule())
        .child(div().flex_1().min_w_0().text_color(theme::muted()).type_sm().child(if let Some(reason) = stale {
            // Reload preview stands beside it, as the footer's button.
            notice(Tone::Warn, "The preview is out of date", reason)
        } else if let Some(reason) = branch {
            div().text_color(theme::body()).child(reason)
        } else if form.existing.is_some() || source.tracked.is_some() {
            div()
        } else {
            div().child("Keeps your local fork open.")
        }))
        .children(if shell.publishing_pr {
            Some(busy_button(
                "pr-busy",
                if push {
                    "Pushing…"
                } else if form.existing.as_ref().is_some_and(|pr| pr.state == PrState::Closed) {
                    "Reopening…"
                } else if form.existing.is_some() {
                    "Updating…"
                } else {
                    "Publishing…"
                },
            ))
        } else if let Some(pr) = shell.watched_pr(source).filter(|_| source.tracked.is_some()) {
            Some(visit(pr.link.url(), true, cx))
        } else if stale.is_some() {
            Some(reload(cx))
        } else if branch.is_some() {
            let project = source.project.clone();
            Some(button("pr-review-base", "Review branch", true).on_click(cx.listener(move |this, _, _, cx| {
                this.close_pr_preview();
                this.open_branch(&project, cx)
            })))
        } else if let Some(pr) = &form.existing {
            // Nothing to do on a merged or view-only pull request: the header's close ends it.
            if view_only {
                None
            } else {
                let label = if push {
                    if pr.state == PrState::Closed { "Reopen and push" } else { "Push" }
                } else if pr.state == PrState::Closed {
                    "Reopen PR"
                } else {
                    "Update PR"
                };
                let action = match &held {
                    Some(why) => idle_button("reopen-pr", label, why.clone()),
                    None if form.drafting.is_some() => idle_button("reopen-pr", label, "Wait for the summary draft."),
                    None => button("reopen-pr", label, true)
                        .when(pr.state == PrState::Closed, |b| {
                            b.tipped("If the branch was deleted, co:op restores it at the last published commit.")
                        })
                        .on_click(cx.listener(|this, _, _, cx| this.publish_pr(cx))),
                };
                let suffix = match draft.outgoing.len() {
                    0 => format!("#{}", pr.number),
                    1 => "1 commit".to_owned(),
                    n => format!("{n} commits"),
                };
                Some(action.gap(px(theme::SPACE_4)).child(suffix))
            }
        } else if let Some(why) = &held {
            Some(idle_button("publish-pr", "Create pull request", why.clone()))
        } else if form.drafting.is_some() {
            Some(idle_button("publish-pr", "Create pull request", "Wait for the summary draft."))
        } else if form.title.read(cx).content.trim().is_empty() {
            Some(idle_button("publish-pr", "Create pull request", "Enter a title."))
        } else {
            Some(button("publish-pr", "Create pull request", true).on_click(cx.listener(|this, _, _, cx| this.publish_pr(cx))))
        });
    pane.child(with_close(preview_heading(shell, draft, form.existing.as_ref(), cx)))
        .child(body)
        .when_some(form.error.as_ref().filter(|_| form.issue().is_none()), |d, error| {
            d.child(notice(Tone::Fail, "Could not confirm the pull request", format!("{error:#}")))
        })
        .child(footer)
}

/// A heading over a list in the panel's body, with the list's length.
fn section(label: &'static str, count: usize) -> Div {
    section_label(label, Some(count.to_string())).flex_none()
}

fn commit_rows<'a>(rows: impl Iterator<Item = (&'a str, &'a str, bool)>) -> Div {
    panel().flex().flex_col().children(rows.enumerate().map(|(i, (id, subject, outgoing))| {
        div()
            .flex()
            .items_center()
            .gap(px(theme::SPACE_8))
            .px(px(theme::SPACE_12))
            .h(px(38.))
            .flex_none()
            .when(i > 0, |row| row.border_t_1().border_color(theme::rule()))
            .child(short_id(id, 7).text_color(theme::muted()))
            .child(div().min_w_0().flex_1().clipped(subject.to_string()))
            .when(outgoing, |row| row.child(status("To push", theme::warning())))
    }))
}

fn compose(
    body: gpui::Stateful<Div>,
    shell: &Shell,
    w: &World,
    form: &Form,
    draft: &Draft,
    current: bool,
    cx: &mut Context<Shell>,
) -> gpui::Stateful<Div> {
    let mut body = body.when(form.existing.is_none(), |d| d.child(div().flex_none().child(form.title.clone())));
    let can_generate = form.can_generate(&form.summary.read(cx).text());
    let held = if !current || shell.publishing_pr || form.issue().is_some() {
        Some("Wait for a current preview.")
    } else if !can_generate {
        Some("Clear the summary to generate another draft.")
    } else {
        None
    };
    // While a summary is drafted, the field says so, as the commit message field does.
    let tools = Purpose::Summary.tools(shell, w, held, form.drafting.as_ref(), cx).when(form.drafting.is_some(), |d| {
        d.child(
            div()
                .flex()
                .flex_none()
                .items_center()
                .gap(px(theme::SPACE_6))
                .ml(px(theme::SPACE_8))
                .type_sm()
                .text_color(theme::working())
                .child(crate::charts::working(Glyph::Ai, theme::ICON_SM, theme::working()))
                .child("Writing a summary…"),
        )
    });
    body = body
        .child(crate::pieces::compose_card(form.summary.clone(), Some(tools.children(crate::voice::tools(shell, 10, cx))), div(), 8.).flex_none())
        .when_some(form.draft_error.as_ref().filter(|_| can_generate), |d, e| {
            // Try again starts the same draft the wand in the field starts.
            let again = match (held, Purpose::Summary.target(shell, w)) {
                (Some(why), _) => idle_button("retry-draft", "Try again", why),
                (None, None) => idle_button("retry-draft", "Try again", "Choose a signed-in provider first."),
                (None, Some(target)) => button("retry-draft", "Try again", false)
                    .on_click(cx.listener(move |this, _, _, cx| this.draft_pr_summary(target.clone(), cx))),
            };
            d.child(notice(Tone::Warn, "Could not draft a summary", e.clone()).items_center().child(again))
        });
    let gallery = &draft.gallery;
    if gallery.count > 0 {
        body = body.child(
            div()
                .flex_none()
                .flex()
                .items_center()
                .gap(px(theme::SPACE_12))
                .child(toggle_chip("pr-images", "Include screenshots", Some(gallery.count), form.images, theme::cyan()).on_click(
                    cx.listener(|this, _, _, cx| {
                        if !this.publishing_pr
                            && let Some(form) = &mut this.pull_request
                        {
                            form.images = !form.images;
                            cx.notify();
                        }
                    }),
                ))
                .child(div().flex_1().min_w_0().type_sm().text_color(theme::muted()).child(if form.images {
                    match draft.image_branch() {
                        Some(branch) => format!("Screenshots go to {branch} in this repository, outside the code diff."),
                        None => "Attached to the pull request description.".to_string(),
                    }
                } else {
                    "No screenshots will be uploaded.".to_string()
                })),
        );
    }
    let previous = draft.previous_images();
    let included = if form.images { gallery.count } else { 0 };
    if previous > included {
        let message = if included == 0 {
            "The updated description will have no screenshots.".to_string()
        } else {
            format!("The {included} screenshots below will replace the {previous} on GitHub.")
        };
        body = body.child(status(message, theme::warning()));
    } else if gallery.skipped > 0 {
        body = body.child(notice(
            Tone::Warn,
            "Some screenshots are unavailable",
            format!("{} skipped. Only the screenshots shown here can be published.", gallery.skipped),
        ));
    }
    if draft.tasks().is_empty() {
        body = body
            .child(section_label("Changes", None).flex_none())
            .child(commit_rows(draft.changes().map(|(id, subject)| (id, subject, draft.outgoing.iter().any(|s| s == id)))));
    } else {
        body = body.child(section("Completed tasks", draft.tasks().len()));
    }
    for (i, task) in draft.tasks().iter().enumerate() {
        let mut card =
            panel()
                .flex()
                .flex_col()
                .gap(px(theme::SPACE_8))
                .p(px(theme::PAD_CARD))
                .type_md()
                .text_color(theme::body())
                .child(
                    div().flex().items_start().gap(px(theme::SPACE_8)).child(first_line_mark(theme::LINE_MD, icon(Glyph::TaskDone, theme::ICON_MD, theme::success()))).child(
                        div().flex_1().min_w_0().font_weight(FontWeight::MEDIUM).text_color(theme::text()).child(task.title.clone()),
                    ),
                )
                .children(task.completed.iter().map(|line| {
                    div()
                        .flex()
                        .gap(px(theme::SPACE_8))
                        .pl(px(theme::ICON_MD + theme::SPACE_8))
                        .child(first_line_mark(theme::LINE_MD, icon(Glyph::Ticked, theme::ICON_SM, theme::muted())))
                        .child(div().flex_1().min_w_0().child(line.clone()))
                }));
        if form.images {
            for group in &gallery.tasks[i] {
                let paths: Vec<_> = group.pictures.iter().map(|p| p.path.to_string_lossy().into_owned()).collect();
                let mut tiles = group.pictures.iter().enumerate().filter_map(|(at, p)| {
                    let file = p.thumbnail.as_ref()?;
                    shell.drawn_thumbs.borrow_mut().draw(file);
                    let paths = paths.clone();
                    let picture = super::tasks::screenshot_tile(format!("pr-shot-{}", p.name), Some(file.clone().into()), 128.)
                        .on_click(cx.listener(move |this, _, _, cx| this.open_lightbox(paths.clone(), at, cx)));
                    Some((picture, p.stage.clone().unwrap_or_else(|| p.label.into())))
                });
                let Some(one) = tiles.next() else { continue };
                let (first, latest) = match tiles.next() {
                    Some(two) => (Some(one), two),
                    None => (None, one),
                };
                card = card.child(super::tasks::screenshot_group(&group.view, 1, first, latest, group.pictures.len() > 1, None));
            }
        }
        if !draft.commits_for(task).is_empty() {
            card = card.child(
                div()
                    .flex()
                    .flex_wrap()
                    .items_center()
                    .gap(px(theme::SPACE_6))
                    .text_color(theme::muted())
                    .type_xs()
                    .child(icon(Glyph::Commit, theme::ICON_SM, theme::muted()))
                    .children(draft.commits_for(task).iter().map(|sha| {
                        mono(sha.chars().take(7).collect::<String>())
                            .id(gpui::SharedString::from(format!("pr-commit-{i}-{sha}")))
                            .tipped(draft.subject(sha).to_owned())
                    })),
            );
        }
        body = body.child(card);
    }
    let mut extra = draft.other_commits().peekable();
    if !draft.tasks().is_empty() && extra.peek().is_some() {
        body = body
            .child(section_label("Other changes", None).flex_none())
            .children(extra.map(|c| div().flex_none().child(c.to_string())));
    }
    if form.existing.is_some() {
        let tail = draft.parts().1.trim();
        if !tail.is_empty() {
            body = body.child(div().flex_none().text_color(theme::body()).child(tail.to_string()));
        }
    }
    body
}

#[cfg(test)]
mod watch_tests {
    use super::*;

    #[test]
    fn worktree_results_survive_navigation_but_never_follow_a_changed_checkout() {
        use crate::model::{Branch, Worktree};

        let tree = |name: &str| {
            let upstream = format!("origin/{name}");
            Project {
                name: name.into(),
                path: format!("/repo-{name}"),
                worktree_of: "/repo".into(),
                github: "owner/repo".into(),
                branch: Some(Branch { name: name.into(), upstream: upstream.clone(), ..Default::default() }),
                worktree: Some(Worktree { base: "main".into(), upstream: Some((upstream, "a".repeat(40))), ..Default::default() }),
                ..Default::default()
            }
        };
        let mut world = World { projects: vec![tree("patch"), tree("topic")], ..Default::default() };
        let mut watches = Watches::default();
        for p in &world.projects {
            watches.set(Watch {
                source: Source::worktree(p).unwrap(),
                repo: p.github.clone(),
                receipt: None,
                heading: None,
                incoming: None,
                failed: p.name == "topic",
                checked: Some(Instant::now()),
                ready: None,
                task: None,
            });
        }
        watches.sync(&world);
        let patch = Source::worktree(&world.projects[0]).unwrap();
        let topic = Source::worktree(&world.projects[1]).unwrap();
        for source in [&topic, &patch, &topic] {
            let landing = Landing::Branch { project: source.project.clone() };
            let selected = watches.selected(Some(&landing)).unwrap();
            assert!(std::ptr::eq(selected, watches.get(source).unwrap()));
            assert!(!selected.due(RECHECK), "cache a miss or failure between selections");
            assert!(watches.get(&patch).is_some() && watches.get(&topic).is_some());
        }

        let upstream = world.projects[0].worktree.as_mut().unwrap().upstream.as_mut().unwrap();
        upstream.1 = "b".repeat(40);
        world.revision += 1;
        watches.sync(&world);
        assert!(watches.get_mut(&patch).is_none(), "reject an out-of-date reply");
        assert!(watches.get(&topic).is_some());
        world.projects[1].github = "other/repo".into();
        world.revision += 1;
        watches.sync(&world);
        assert!(watches.trees.is_empty());
    }

    #[test]
    fn a_review_supplies_the_head_once_and_only_for_its_own_fork() {
        let mut source = Source {
            tracked: None,
            project: "project".into(),
            dir: "/project".into(),
            workspace: "/work/topic".into(),
            fork: "topic".into(),
            head: String::new(),
            base: "main".into(),
            isolated: false,
            done: 2,
        };
        let (tx, rx) = async_channel::bounded(1);
        let mut watch = Watch {
            source: source.clone(),
            repo: "org/project".into(),
            receipt: None,
            heading: None,
            incoming: None,
            failed: false,
            checked: None,
            ready: Some(tx),
            task: None,
        };
        assert!(watch.same_repo("org/Project"));
        assert!(!watch.same_repo("other/project"));
        assert!(watch.accepts(&source));
        source.head = "a".repeat(40);
        assert!(!watch.accepts(&Source { workspace: "/replacement".into(), ..source.clone() }));
        assert!(!watch.accepts(&Source { base: "release".into(), ..source.clone() }));
        assert!(rx.is_empty());
        assert!(watch.accepts(&source));
        assert!(rx.try_recv().unwrap() == source);
        source.done += 1;
        assert!(watch.accepts(&source));
        assert!(rx.is_closed());
        source.head = "b".repeat(40);
        assert!(!watch.accepts(&source));
    }
}
