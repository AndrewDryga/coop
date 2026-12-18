//! One page of workflow runs covers the commit lists. Resolve an older
//! selection only when GitHub already knows that commit.
use super::{op_view, output_within, publish, repository};
use anyhow::{Result, ensure};
use serde::Deserialize;
use std::collections::HashMap;
use std::path::Path;
use std::time::Duration;

#[derive(Clone, Copy, Debug, Eq, Ord, PartialEq, PartialOrd)]
pub enum Outcome {
    Skipped,
    Passed,
    Cancelled,
    Queued,
    Running,
    Attention,
    Failed,
}

impl Outcome {
    pub fn label(self) -> &'static str {
        match self {
            Self::Skipped => "skipped",
            Self::Passed => "passed",
            Self::Cancelled => "cancelled",
            Self::Queued => "queued",
            Self::Running => "running",
            Self::Attention => "needs attention",
            Self::Failed => "failed",
        }
    }
}

#[derive(Deserialize, PartialEq)]
struct Pull {
    number: u64,
}

#[derive(Deserialize, PartialEq)]
struct Repository {
    full_name: String,
}

#[derive(Deserialize, PartialEq)]
struct Run {
    id: u64,
    workflow_id: u64,
    name: Option<String>,
    head_sha: String,
    head_branch: Option<String>,
    head_repository: Option<Repository>,
    event: String,
    #[serde(default)]
    pull_requests: Vec<Pull>,
    status: String,
    conclusion: Option<String>,
}

impl Run {
    fn outcome(&self) -> Outcome {
        match self.status.as_str() {
            "in_progress" => Outcome::Running,
            "queued" | "requested" | "pending" => Outcome::Queued,
            "completed" => match self.conclusion.as_deref() {
                Some("success") => Outcome::Passed,
                Some("failure" | "timed_out" | "startup_failure") => Outcome::Failed,
                Some("cancelled") => Outcome::Cancelled,
                Some("neutral" | "skipped") => Outcome::Skipped,
                _ => Outcome::Attention,
            },
            _ => Outcome::Attention,
        }
    }

    fn same_trigger(&self, other: &Self) -> bool {
        self.workflow_id == other.workflow_id
            && self.event == other.event
            && self.head_branch == other.head_branch
            && self.head_repository == other.head_repository
            && self.pull_requests == other.pull_requests
    }

    fn matches_pr(&self, repo: &str, number: u64, branch: &str) -> bool {
        if !self.pull_requests.is_empty() {
            self.pull_requests.iter().any(|p| p.number == number)
        } else {
            // Closed PRs can lose their association. A branch name alone
            // isn't unique across forks of this repository.
            matches!(self.event.as_str(), "pull_request" | "pull_request_target" | "push")
                && self.head_repository.as_ref().is_some_and(|head| head.full_name.eq_ignore_ascii_case(repo))
                && self.head_branch.as_deref() == Some(branch)
        }
    }
}

#[derive(Deserialize)]
struct Page {
    total_count: usize,
    workflow_runs: Vec<Run>,
}

#[derive(Default)]
pub struct Runs {
    by_sha: HashMap<String, Vec<Run>>,
    // The oldest commit in a full page may have more workflows on the next page.
    boundary: Option<String>,
    pushes: Vec<String>,
}

pub struct Summary {
    pub outcome: Outcome,
    pub url: String,
    pub tooltip: String,
}

impl Runs {
    fn from_page(page: Page, repo: &str) -> Self {
        let mut runs = Self::default();
        if page.total_count > page.workflow_runs.len() {
            runs.boundary = page.workflow_runs.last().map(|r| r.head_sha.clone());
        }
        for run in page.workflow_runs {
            if run.event == "push"
                && runs.pushes.len() < 4
                && !runs.pushes.contains(&run.head_sha)
                && run.head_repository.as_ref().is_some_and(|r| repo.eq_ignore_ascii_case(&r.full_name))
                && valid_sha(&run.head_sha)
            {
                runs.pushes.push(run.head_sha.clone());
            }
            runs.by_sha.entry(run.head_sha.clone()).or_default().push(run);
        }
        runs
    }

    fn was_pushed(&self, dir: &str, sha: &str) -> bool {
        valid_sha(sha)
            && self.pushes.iter().any(|push| {
                crate::git::reader(dir, &["merge-base", "--is-ancestor", sha, push])
                    .and_then(|cmd| output_within(cmd, Duration::from_secs(2)))
                    .is_ok_and(|o| o.status.success())
            })
    }

    pub fn needs_detail(&self, sha: &str) -> bool {
        self.boundary.as_ref().is_some_and(|last| last == sha || !self.by_sha.contains_key(sha))
    }

    pub fn summary(&self, repo: &str, sha: &str, pr: Option<(u64, &str)>) -> Option<Summary> {
        let mut latest = Vec::<&Run>::new();
        for run in self.by_sha.get(sha)? {
            if pr.is_some_and(|(number, branch)| !run.matches_pr(repo, number, branch)) {
                continue;
            }
            // Re-running a workflow replaces the previous result for that
            // trigger. A passing push must not cover a failing PR workflow.
            if let Some(old) = latest.iter_mut().find(|r| r.same_trigger(run)) {
                if old.id < run.id {
                    *old = run;
                }
            } else {
                latest.push(run);
            }
        }
        latest.sort_by_key(|r| std::cmp::Reverse((r.outcome(), r.id)));
        let first = latest.first()?;
        if self.needs_detail(sha) && first.outcome() != Outcome::Failed {
            return None;
        }
        let mut tooltip = String::from("GitHub Actions");
        for run in latest.iter().take(6) {
            let name = crate::model::short(run.name.as_deref().unwrap_or("Workflow"), 62);
            tooltip.push_str(&format!("\n{name} · {}", run.outcome().label()));
        }
        if latest.len() > 6 {
            tooltip.push_str(&format!("\n{} more", latest.len() - 6));
        }
        let url = format!("https://github.com/{repo}/actions/runs/{}", first.id);
        Some(Summary { outcome: first.outcome(), url, tooltip })
    }
}

fn valid_sha(sha: &str) -> bool {
    sha.len() == 40 && sha.bytes().all(|b| b.is_ascii_hexdigit())
}

pub fn recent(dir: &str, repo: &str) -> Result<Runs> {
    read(&crate::live::find("gh"), dir, repo, None)
}

// Never use a local branch or arbitrary checkout SHA as an API parameter.
// For a historical commit, prove ancestry of a GitHub-reported push first.
pub fn detail(dir: &str, repo: &str, sha: &str, published: bool, recent: &Runs) -> Result<Runs> {
    if !published && recent.boundary.as_deref() != Some(sha) && !recent.was_pushed(dir, sha) {
        return Ok(Runs::default());
    }
    read(&crate::live::find("gh"), dir, repo, Some(sha))
}

fn read(gh: &Path, dir: &str, repo: &str, sha: Option<&str>) -> Result<Runs> {
    let view = op_view(dir)?;
    ensure!(repo.eq_ignore_ascii_case(&repository(&view)?), "The GitHub repository changed.");
    let mut path = format!("repos/{repo}/actions/runs?per_page=100");
    if let Some(id) = sha {
        ensure!(valid_sha(id), "Invalid GitHub commit.");
        path.push_str(&format!("&head_sha={id}"));
    }
    let cmd = publish::github(gh, &view.dir, &["api", "--hostname", "github.com", &path]);
    let out = output_within(cmd, Duration::from_secs(15))?;
    ensure!(out.status.success(), "Could not read GitHub Actions.");
    Ok(Runs::from_page(serde_json::from_slice(&out.stdout)?, repo))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::git::tests::{Scratch, write_program};
    use serde_json::{Value, json};

    const REPO: &str = "example/product";
    const SHA: &str = "0123456789012345678901234567890123456789";

    fn run(id: u64, workflow: u64, state: &str) -> Value {
        json!({
            "id": id, "workflow_id": workflow, "name": format!("CI {workflow}"),
            "head_sha": SHA, "head_branch": "coop/topic", "event": "pull_request",
            "status": if state == "in_progress" {state} else {"completed"},
            "conclusion": state, "pull_requests": [{"number": 32}],
            "html_url": "https://unexpected.invalid"
        })
    }

    fn page(rows: Vec<Value>) -> Runs {
        let page = json!({"total_count": rows.len(), "workflow_runs": rows});
        Runs::from_page(serde_json::from_value(page).unwrap(), REPO)
    }

    #[test]
    fn pr_checks_track_the_tested_head_and_the_matching_pr() {
        let mut other = run(4, 2, "failure");
        other["pull_requests"] = json!([{"number": 44}]);
        let mut push = run(5, 3, "failure");
        push["event"] = json!("push");
        push["head_branch"] = json!("main");
        push["pull_requests"] = json!([]);
        let runs = page(vec![other, push, run(2, 1, "success")]);
        let pr = runs.summary(REPO, SHA, Some((32, "coop/topic"))).unwrap();
        assert_eq!(pr.outcome, Outcome::Passed);
        assert_eq!(pr.url, "https://github.com/example/product/actions/runs/2");
        assert_eq!(runs.summary(REPO, SHA, None).unwrap().outcome, Outcome::Failed);
        assert!(runs.summary(REPO, &SHA[..8], None).is_none());
        assert!(runs.summary(REPO, SHA, Some((8, "some-other-branch"))).is_none());
    }

    #[test]
    fn another_branch_or_fork_cannot_override_a_pr_result() {
        let mut pr = run(1, 1, "failure");
        pr["pull_requests"] = json!([]);
        pr["head_repository"] = json!({"full_name": REPO});
        let mut external = pr.clone();
        external["id"] = json!(2);
        external["head_repository"]["full_name"] = json!("someone/product");
        external["conclusion"] = json!("success");
        let mut branch = external.clone();
        branch["head_branch"] = json!("main");
        branch["head_repository"]["full_name"] = json!(REPO);
        let wrong = page(vec![external.clone(), branch.clone()]);
        assert!(wrong.summary(REPO, SHA, Some((32, "coop/topic"))).is_none());
        let runs = page(vec![pr, external, branch]);
        assert_eq!(runs.summary(REPO, SHA, None).unwrap().outcome, Outcome::Failed);
        assert_eq!(runs.summary(REPO, SHA, Some((32, "coop/topic"))).unwrap().outcome, Outcome::Failed);
    }

    #[test]
    fn latest_attempt_per_workflow_and_trigger_with_actionable_run_first() {
        let mut push = run(8, 1, "success");
        push["event"] = json!("push");
        let runs = page(vec![run(6, 1, "failure"), push, run(7, 2, "in_progress"), run(5, 1, "success")]);
        let summary = runs.summary(REPO, SHA, None).unwrap();
        assert_eq!(summary.outcome, Outcome::Failed);
        assert!(summary.tooltip.contains("CI 2 · running"));
        assert!(summary.url.ends_with("/6"));
        let runs = page(vec![run(9, 1, "success"), run(7, 2, "in_progress"), run(6, 1, "failure")]);
        assert_eq!(runs.summary(REPO, SHA, None).unwrap().outcome, Outcome::Running);
        for (state, outcome) in [
            ("skipped", Outcome::Skipped),
            ("cancelled", Outcome::Cancelled),
            ("timed_out", Outcome::Failed),
            ("unknown", Outcome::Attention),
        ] {
            assert_eq!(page(vec![run(1, 1, state)]).summary(REPO, SHA, None).unwrap().outcome, outcome);
        }
    }

    #[test]
    fn the_repository_read_uses_no_checkout_sha_and_partial_results_cannot_claim_success() {
        let s = Scratch::new("actions");
        let dir = s.dir.join("project");
        s.ok(&s.dir, &["init", "-q", "-b", "main", "project"]);
        s.ok(&dir, &["remote", "add", "origin", "https://github.com/example/product.git"]);
        s.ok(&dir, &["commit", "--allow-empty", "-qm", "base"]);
        let base = s.ok(&dir, &["rev-parse", "HEAD"]);
        s.ok(&dir, &["commit", "--allow-empty", "-qm", "published"]);
        let published = s.ok(&dir, &["rev-parse", "HEAD"]);
        s.ok(&dir, &["commit", "--allow-empty", "-qm", "local"]);
        let private = s.ok(&dir, &["rev-parse", "HEAD"]);
        let gh = s.dir.join("gh");
        let partial = json!({"total_count": 101, "workflow_runs": [run(1, 1, "success")]});
        write_program(
            &gh,
            &format!(
                r#"
case "$*" in
    "api --hostname github.com repos/example/product/actions/runs?per_page=100") echo '{partial}' ;;
    *) exit 1 ;;
esac"#
            ),
        );
        let dir = dir.to_str().unwrap();
        let history = Runs { pushes: vec![SHA.into(), published], ..Default::default() };
        assert!(history.was_pushed(dir, &base));
        assert!(!history.was_pushed(dir, &private));
        let runs = read(&gh, dir, REPO, None).unwrap();
        assert!(runs.needs_detail(SHA));
        assert!(runs.summary(REPO, SHA, None).is_none());
        assert!(read(&gh, dir, "example/other", None).is_err());
        assert!(read(&gh, dir, REPO, Some("bad&key")).is_err());
        assert!(read(&gh, dir, REPO, Some(SHA)).is_err());
        assert!(page(vec![]).summary(REPO, SHA, None).is_none());
    }
}
