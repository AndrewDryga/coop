//! A worktree follows a real upstream. It never needs a fork receipt or a staging branch.
use super::{Commit, Incoming, OpView, PreviewIssue, Review, Source, local, op_view, publish, repository};
use crate::git::output_within;
use crate::model::Project;
use anyhow::{Context, Result, ensure};
use std::path::Path;
use std::time::Duration;

#[derive(Clone, PartialEq)]
pub struct Tracked {
    repository: String,
    local: String,
    pub(super) branch: String,
    /// Found by the checkout's own branch name on origin, not by its upstream: the checkout
    /// follows the base branch or nothing. Its pull request is shown; nothing is published.
    own: bool,
}

impl Source {
    pub fn worktree(p: &Project) -> Option<Self> {
        let base = &p.worktree.as_ref()?.base;
        let local = &p.branch.as_ref()?.name;
        let followed = p.tracked_branch().and_then(|(upstream, head)| Some((upstream.strip_prefix("origin/")?, head, false)));
        // A branch pushed under its own name that follows the base branch, or nothing.
        let own = || {
            let upstream = &p.branch.as_ref()?.upstream;
            let head = p.worktree.as_ref()?.own.as_deref()?;
            (upstream.is_empty() || upstream.strip_prefix("origin/") == Some(base)).then_some((local.as_str(), head, true))
        };
        let (branch, head, own) = followed.filter(|(branch, ..)| branch != base).or_else(own)?;
        if p.worktree_of.is_empty()
            || p.github.is_empty()
            || local.is_empty()
            || local == "HEAD"
            || branch.is_empty()
            || branch == base
            || base.is_empty()
        {
            return None;
        }
        Some(Self {
            project: p.name.clone(),
            dir: p.path.clone(),
            workspace: p.path.clone(),
            fork: String::new(),
            head: head.into(),
            base: base.clone(),
            isolated: false,
            done: 0,
            tracked: Some(Tracked { repository: p.github.clone(), local: local.clone(), branch: branch.into(), own }),
        })
    }

    pub fn worktree_pr(&self, gh: &Path) -> Result<Option<Incoming>> {
        let view = op_view(&self.dir)?;
        self.tracked.as_ref().context("Expected a worktree.")?.lookup(&view, gh, &self.head)
    }
}

impl Tracked {
    // A custom fetch refspec can map an unrelated remote or branch to
    // refs/remotes/origin/<name>. Check the source before asking GitHub.
    fn check_mapping(&self, view: &OpView) -> Result<()> {
        if self.own {
            let rules = local(view, &["config", "--get-regexp", r"^remote\..*\.fetch$"])?;
            ensure!(super::origin_refs_are_origins(&rules), PreviewIssue::Branch("Check how this repository fetches from origin."));
            return Ok(());
        }
        let remote = local(
            view,
            &["for-each-ref", "--format=%(upstream:remotename)%0a%(upstream:remoteref)", &format!("refs/heads/{}", self.local)],
        )?;
        ensure!(remote == format!("origin\nrefs/heads/{}", self.branch), PreviewIssue::Branch("Check the worktree’s upstream branch."));
        Ok(())
    }

    pub(super) fn lookup(&self, view: &OpView, gh: &Path, head: &str) -> Result<Option<Incoming>> {
        let repo = repository(view)?;
        ensure!(repo.eq_ignore_ascii_case(&self.repository), "The GitHub repository changed.");
        self.check_mapping(view)?;
        let owner = repo.split_once('/').unwrap().0;
        // gh encodes the field, including any '+' or '&' in a branch name.
        let cmd = publish::github(
            gh,
            &view.dir,
            &[
                "api",
                "--hostname",
                "github.com",
                "--method",
                "GET",
                &format!("repos/{repo}/pulls"),
                "-f",
                &format!("head={owner}:{}", self.branch),
                "-f",
                "state=all",
                "-f",
                "per_page=100",
            ],
        );
        let out = output_within(cmd, Duration::from_secs(15))?;
        ensure!(out.status.success(), "Could not check pull requests on GitHub.");
        let found = Incoming::for_branch(&repo, &self.branch, head, serde_json::from_slice(&out.stdout)?)?;
        // By name alone, a finished pull request is this checkout's only when it ended at the
        // commit the checkout is on.
        if self.own && found.as_ref().is_some_and(|pr| pr.state != super::PrState::Open) {
            let tip = local(view, &["rev-parse", "--verify", "HEAD^{commit}"])?;
            return Ok(found.filter(|pr| pr.remote == tip));
        }
        Ok(found)
    }

    pub(super) fn verify(&self, view: &OpView, head: &str) -> Result<()> {
        ensure!(!self.own, PreviewIssue::Branch("Set this branch to follow its own branch on origin before creating a pull request."));
        self.check_mapping(view)?;
        let refs = local(view, &["rev-parse", "--revs-only", "HEAD", "@{upstream}", "--symbolic-full-name", "HEAD", "@{upstream}", "--"])?;
        ensure!(
            refs == format!("{head}\n{head}\nrefs/heads/{}\nrefs/remotes/origin/{}", self.local, self.branch),
            PreviewIssue::Branch("Sync the worktree with its upstream before creating a pull request.")
        );
        Ok(())
    }

    pub(super) fn review(&self, view: &OpView, source: &Source, repo: &str) -> Result<(String, String, Review)> {
        ensure!(repo.eq_ignore_ascii_case(&self.repository), PreviewIssue::Changed("The GitHub repository changed."));
        self.verify(view, &source.head)?;
        let base = local(view, &["rev-parse", "--verify", &format!("refs/remotes/origin/{}^{{commit}}", source.base)])?;
        // The list in Review omits merge commits and equivalent patches. The
        // PR preview must instead show every commit in the published range.
        let log = local(view, &["log", "--format=%H%x00%s", &format!("{base}..{}", source.head), "--"])?;
        let commits = log
            .lines()
            .map(|line| {
                let (id, subject) = line.split_once('\0').context("Unreadable commit.")?;
                Ok(Commit { id: id.into(), subject: subject.into() })
            })
            .collect::<Result<Vec<_>>>()?;
        ensure!(!commits.is_empty(), PreviewIssue::Branch("The target branch already has these commits."));
        let review = Review { fork: String::new(), into: source.base.clone(), isolated: false, commits, tasks: Vec::new() };
        Ok((base, self.branch.clone(), review))
    }
}
