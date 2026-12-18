//! Read GitHub Actions independently of local checks, signing and PR sync.
use std::collections::HashMap;
use std::sync::Arc;
use std::time::{Duration, Instant};

use gpui::{Context, Div, ElementId, Stateful, prelude::*, px};

use crate::git::pull_request::{
    Incoming,
    actions::{self, Outcome, Runs, Summary},
};
use crate::model::{Project, Shipped, World};
use crate::theme;
use crate::ui::*;

const REFRESH: Duration = Duration::from_secs(45);

#[derive(Default)]
pub struct Actions {
    repos: HashMap<String, Cached>,
    pending: Option<gpui::Task<()>>,
}

struct Cached {
    checked: Instant,
    received: Instant,
    recent: Option<Arc<Runs>>,
    details: HashMap<String, Option<Runs>>,
}

impl Actions {
    fn summary(&self, repo: &str, sha: &str, pr: Option<(u64, &str)>) -> Option<Summary> {
        let entry = self.repos.get(repo)?;
        if entry.received.elapsed() > REFRESH * 2 {
            return None;
        }
        entry.details.get(sha).and_then(Option::as_ref).or(entry.recent.as_deref())?.summary(repo, sha, pr)
    }

    fn record(&mut self, repo: String, sha: Option<String>, result: Option<Runs>) {
        if let Some(sha) = sha {
            if let Some(entry) = self.repos.get_mut(&repo) {
                entry.details.insert(sha, result);
            }
            return;
        }
        let now = Instant::now();
        self.repos.retain(|_, entry| entry.received.elapsed() < REFRESH * 2);
        if result.is_none()
            && let Some(entry) = self.repos.get_mut(&repo)
        {
            // Pace retries without losing a recent result to a network hiccup.
            entry.checked = now;
        } else {
            self.repos.insert(repo, Cached { checked: now, received: now, recent: result.map(Arc::new), details: HashMap::new() });
        }
    }

    pub(super) fn commit(&self, p: &Project, sha: &str) -> Option<Summary> {
        self.summary(&p.github, sha, None)
    }

    pub(in crate::views) fn pr(&self, pr: &Incoming) -> Option<Summary> {
        self.summary(pr.repository(), pr.remote_head(), Some((pr.number(), pr.branch())))
    }
}

impl Shell {
    // Called on visible Review frames. One request at a time, even when
    // moving through many commits or switching between projects.
    pub(super) fn sync_actions(&mut self, w: &World, rows: &[&Shipped], start: usize, cx: &mut Context<Self>) {
        if self.actions.pending.is_some() {
            return;
        }
        self.selected_actions(w, cx);
        if self.actions.pending.is_some() || self.scope.project.is_some() || super::wide(self, w) {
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
                && self.actions.repos.get(&p.github).is_none_or(|e| e.checked.elapsed() >= REFRESH)
            {
                self.load_actions(p, None, cx);
                break;
            }
        }
    }

    fn selected_actions(&mut self, w: &World, cx: &mut Context<Self>) {
        let Some(landing) = self.landing.as_ref() else { return };
        let Some(project) = w.project(landing.project()).filter(|p| !p.github.is_empty()) else { return };
        let repo = &project.github;
        let detail = if let Some(entry) = self.actions.repos.get(repo).filter(|e| e.checked.elapsed() < REFRESH) {
            let Some(recent) = &entry.recent else { return };
            let target = match landing {
                Landing::Commit { sha, .. } => Some((sha.as_str(), false)),
                Landing::Fork { .. } => self
                    .pr_watch
                    .as_ref()
                    .and_then(|watch| watch.current())
                    .filter(|pr| repo.eq_ignore_ascii_case(pr.repository()))
                    .map(|pr| (pr.remote_head(), true)),
                _ => None,
            };
            let selected = self.fork_commit.as_ref().filter(|_| self.tab == Tab::Commits && matches!(landing, Landing::Fork { .. }));
            let Some((sha, published)) = target
                .into_iter()
                .chain(selected.map(|c| (c.sha.as_str(), false)))
                .find(|(id, _)| recent.needs_detail(id) && !entry.details.contains_key(*id))
            else {
                return;
            };
            Some((sha.to_owned(), published, recent.clone()))
        } else {
            None
        };
        self.load_actions(project, detail, cx);
    }

    fn load_actions(&mut self, project: &Project, detail: Option<(String, bool, Arc<Runs>)>, cx: &mut Context<Self>) {
        let (dir, repo) = (project.path.clone(), project.github.clone());
        self.actions.pending = Some(cx.spawn(async move |this, cx| {
            let (repo, sha, result) = cx
                .background_executor()
                .spawn(async move {
                    if let Some((sha, published, recent)) = detail {
                        let result = actions::detail(&dir, &repo, &sha, published, &recent);
                        (repo, Some(sha), result)
                    } else {
                        let result = actions::recent(&dir, &repo);
                        (repo, None, result)
                    }
                })
                .await;
            let _ = this.update(cx, |shell, cx| {
                let cache = &mut shell.actions;
                cache.pending = None;
                cache.record(repo, sha, result.ok());
                cx.notify();
            });
        }));
    }
}

pub(in crate::views) fn badge(id: impl Into<ElementId>, summary: Summary, compact: bool, cx: &Context<Shell>) -> Stateful<Div> {
    let (symbol, color) = match summary.outcome {
        Outcome::Passed => ("check-circle", theme::success()),
        Outcome::Failed => ("x-circle", theme::danger()),
        Outcome::Attention => ("alert", theme::warning()),
        Outcome::Queued => ("clock", theme::amber()),
        Outcome::Running => ("clock", theme::cyan()),
        Outcome::Cancelled | Outcome::Skipped => ("ban", theme::muted()),
    };
    action(id)
        .flex_none()
        .flex()
        .items_center()
        .justify_center()
        .gap(px(5.))
        .text_size(px(12.))
        .text_color(color)
        .rounded(px(4.))
        .h(px(18.))
        .when(compact, |d| d.w(px(18.)))
        .hover(|s| s.bg(theme::white(0.07)))
        .tooltip(tip(summary.tooltip))
        .on_click(cx.listener(move |_, _, _, cx| {
            cx.stop_propagation();
            cx.open_url(&summary.url);
        }))
        .child(icon(symbol, 14., color))
        .when(!compact, |d| {
            let label = match summary.outcome {
                Outcome::Attention => "Actions need attention".to_owned(),
                outcome => format!("Actions {}", outcome.label()),
            };
            d.child(label)
        })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn keep_repositories_separate_and_do_not_renew_old_results_on_failure() {
        let mut cache = Actions::default();
        let repo = "team/app";
        cache.record(repo.into(), None, Some(Runs::default()));
        cache.record("other/app".into(), None, None);
        assert!(cache.repos["other/app"].recent.is_none());
        cache.record(repo.into(), Some("selected".into()), None);
        let received = cache.repos[repo].received;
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
