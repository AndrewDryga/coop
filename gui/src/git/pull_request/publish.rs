//! Publish named objects, never a checkout's HEAD or a fork's local origin.
use super::{Draft, ExistingPr, PrState, PreviewIssue, Published, parent, read_review, repository};
use crate::git::{check_alternates, locate, op_view, output_within, pinned};
use crate::live;
use anyhow::{Context, Result, bail, ensure};
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use std::collections::{BTreeMap, BTreeSet};
use std::fs::{self, File};
use std::io::{Read, Write};
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use std::time::Duration;

fn matches_body(body: &str, actual: &str, attachments: usize) -> bool {
    if attachments == 0 {
        return actual == body;
    }
    // gh substitutes the uploaded URLs for our numbered files. Every
    // other byte, including any handwritten links, must still match.
    let Some((intro, generated)) = body.split_once(super::START) else { return false };
    let Some(mut rest) = actual.strip_prefix(intro).and_then(|s| s.strip_prefix(super::START)) else { return false };
    let mut expected = generated;
    for _ in 0..attachments {
        let Some((prefix, image)) = expected.split_once("](./") else { return false };
        let Some((name, suffix)) = image.split_once(')') else { return false };
        let Some((id, tail)) = rest
            .strip_prefix(prefix)
            .and_then(|s| s.strip_prefix("](https://github.com/user-attachments/assets/"))
            .and_then(|s| s.split_once(')'))
        else {
            return false;
        };
        if id.is_empty() || !name.ends_with(".png") {
            return false;
        }
        rest = tail;
        expected = suffix;
    }
    rest == expected
}

impl PrState {
    // Only the individual PR response reports both merge fields. A missing
    // field in the list response isn't evidence that reopening is safe.
    pub(super) fn from_detail(pr: &Value) -> Result<Self> {
        match (pr["state"].as_str(), pr["merged"].as_bool(), pr.get("merged_at")) {
            (Some("open"), _, _) => Ok(Self::Open),
            (Some("closed"), Some(false), Some(Value::Null)) => Ok(Self::Closed),
            (Some("closed"), Some(true), Some(Value::String(_))) => Ok(Self::Merged),
            _ => bail!("Could not verify the pull request’s status on GitHub."),
        }
    }
}

impl Draft {
    fn github(&self, args: &[&str]) -> Command {
        github(&self.gh, &self.view.dir, args)
    }

    // Decide at preview time. Never switch to publishing a second branch
    // behind the user's back if an attachment upload fails.
    fn can_attach(&self) -> bool {
        let action = if self.existing.is_some() { "edit" } else { "create" };
        self.gallery.count <= 50
            && self.gallery.pictures().all(|p| self.view.dir.join(&p.name).metadata().is_ok_and(|m| m.len() <= 10_000_000))
            && output_within(self.github(&["pr", action, "--help"]), Duration::from_secs(5)).is_ok_and(|out| {
                out.status.success() && String::from_utf8_lossy(&out.stdout).split_whitespace().any(|word| word == "--attach")
            })
    }

    // An empty private Git directory sees only the project's objects and
    // our own configuration. No checkout URL rewrites or implicit pushes.
    fn git(&self, args: &[&str]) -> Command {
        transport(&self.view.dir.join("publish.git"), args)
    }

    fn git_text(&self, args: &[&str]) -> Result<String> {
        run(self.git(args), "Could not read the fork’s committed files.")
    }

    pub(super) fn prepare_objects(&mut self) -> Result<()> {
        let folder = self.view.dir.join("publish.git");
        fs::create_dir_all(folder.join("objects/info"))?;
        fs::create_dir(folder.join("refs"))?;
        fs::write(folder.join("HEAD"), "ref: refs/heads/unborn\n")?;
        let mut stores = vec![self.view.repo.common.join("objects")];
        if self.source.isolated {
            let fork = locate(Path::new(&self.source.workspace), true)?;
            check_alternates(&fork)?;
            stores.push(fork.common.join("objects"));
        }
        let mut alternates = String::new();
        for store in stores {
            let path = store.to_str().context("Invalid Git object store path.")?;
            ensure!(path.starts_with('/') && !path.contains(['\r', '\n']), "Invalid Git object store path.");
            alternates.push_str(path);
            alternates.push('\n');
        }
        fs::write(folder.join("objects/info/alternates"), alternates)?;
        // In particular, a private rebase of an isolated fork can have a
        // different ancestry. Never include commits outside the review.
        let range = format!("{}..{}", self.parent, self.source.head);
        let log = self.git_text(&["log", "--format=%H%x1f%(trailers:key=Coop-Task,valueonly,unfold,separator=%x1f)", &range])?;
        let reviewed: BTreeSet<_> = self.review.commits.iter().map(|c| c.id.as_str()).collect();
        let mut commits = BTreeSet::new();
        for line in log.lines() {
            let mut fields = line.split('\x1f');
            let id = fields.next().unwrap_or_default();
            commits.insert(id);
            if reviewed.contains(id) {
                for task in fields.filter(|f| !f.is_empty()).collect::<BTreeSet<_>>() {
                    self.task_commits.entry(task.to_string()).or_default().push(id.to_string());
                }
            }
        }
        ensure!(commits == reviewed, "The fork’s commits differ from the review. Rebase and review it again.");
        Ok(())
    }

    pub(super) fn prepare_images(&mut self) -> Result<()> {
        if self.gallery.count == 0 || self.can_attach() {
            return Ok(());
        }
        // Older clients and galleries above GitHub's attachment limits
        // still support images without including them in the code diff.
        // Identical pixels give identical object IDs even if a request is retried.
        // Git returns the object IDs in argument order. The gallery bounds
        // the list and generates the filenames itself.
        let mut hash = self.git(&["hash-object", "-w", "--no-filters", "--"]);
        hash.args(self.gallery.pictures().map(|picture| self.view.dir.join(&picture.name)));
        let blobs = run(hash, "Could not prepare the screenshot files.")?;
        ensure!(blobs.lines().count() == self.gallery.count, "Could not prepare the screenshot files.");
        let mut tree = String::new();
        for (picture, blob) in self.gallery.pictures().zip(blobs.lines()) {
            tree.push_str(&format!("100644 blob {blob}\t{}\n", picture.name));
        }
        let input = self.view.dir.join("tree");
        fs::write(&input, tree)?;
        let mut make = self.git(&["mktree"]);
        make.stdin(File::open(input)?);
        let tree = run(make, "Could not prepare the screenshots.")?;
        let mut commit = self.git(&["commit-tree", &tree, "-m", "Review screenshots [skip ci]"]);
        for role in ["AUTHOR", "COMMITTER"] {
            commit
                .env(format!("GIT_{role}_NAME"), "Coop") // name: the Git author name
                .env(format!("GIT_{role}_EMAIL"), "coop@users.noreply.github.com")
                .env(format!("GIT_{role}_DATE"), "@946684800 +0000");
        }
        self.evidence = Some(run(commit, "Could not prepare the screenshots.")?);
        Ok(())
    }

    pub fn image_branch(&self) -> Option<String> {
        self.evidence.as_ref().map(|sha| format!("coop-images/{}", &sha[..16]))
    }

    pub fn publish(&self, title: &str, summary: &str, images: bool) -> Result<Published> {
        let url = format!("https://github.com/{}.git", self.repository);
        if self.source.tracked.is_some() {
            return self.publish_worktree(title, summary, &url);
        }
        let current = op_view(&self.source.dir)?;
        ensure!(repository(&current)? == self.repository, PreviewIssue::Changed("The GitHub repository changed."));
        let tip = parent(&current, &self.source.base)?;
        ensure!(read_review(&self.source)? == self.review, PreviewIssue::Changed("The commits or tasks changed."));
        self.check_range(&tip, false)?;
        let result = match &self.existing {
            Some(pr) if pr.state == PrState::Merged => bail!(PreviewIssue::Existing(pr.clone())),
            Some(pr) if self.edit_body => self.refresh(pr, summary, images, &url),
            Some(pr) => self.reopen(pr.number, &url),
            None => self.send(title, summary, images, &url),
        };
        if self.previous.is_none()
            && let Err(e) = &result
            && let Some(PreviewIssue::Existing(pr)) = e.downcast_ref()
        {
            // A missing receipt shouldn't send a person back through Create.
            let _ = super::sync::remember(self, pr.number);
        }
        let mut published = result?;
        published.tracking_failed = super::sync::remember(self, published.number).is_err();
        Ok(published)
    }

    // A branch can move independently of the fork. Check what the PR adds,
    // including its diff base, against the range verified by prepare_objects.
    fn check_range(&self, tip: &str, remote: bool) -> Result<()> {
        if tip == self.parent {
            return Ok(());
        }
        let range = format!("{tip}..{}", self.source.head);
        let limit = format!("--max-count={}", self.review.commits.len() + 1);
        let ids = self.git_text(&["rev-list", &limit, &range])?;
        let reviewed: BTreeSet<_> = self.review.commits.iter().map(|c| c.id.as_str()).collect();
        let actual: BTreeSet<_> = ids.lines().collect();
        if actual != reviewed {
            if !remote {
                bail!(PreviewIssue::Changed("The commits on the target branch changed."));
            }
            let reason = if self.source.tracked.is_some() {
                "The target branch changed. Fetch and review the commits again."
            } else if actual.is_empty() {
                "GitHub already has all the commits in this fork."
            } else if actual.is_subset(&reviewed) {
                "GitHub already has some of these commits. Pull the target branch and review the fork again."
            } else {
                "This fork depends on local commits. Push them first or rebase the fork."
            };
            bail!(PreviewIssue::Branch(reason));
        }
        let base = |id: &str| self.git_text(&["merge-base", "--all", id, &self.source.head]);
        let original = base(&self.parent)?;
        ensure!(original.lines().count() == 1 && base(tip)? == original, PreviewIssue::Changed("The comparison base changed."));
        Ok(())
    }

    fn check_remote(&self, url: &str, base: &str, tip: &str) -> Result<()> {
        ensure!(tip.len() == 40 && tip.bytes().all(|c| c.is_ascii_hexdigit()), "Invalid GitHub branch ID.");
        if tip != self.parent
            && !output_within(self.git(&["cat-file", "-e", &format!("{tip}^{{commit}}")]), Duration::from_secs(10))?.status.success()
        {
            // Read missing ancestry only into this preview. Never advertise
            // refs from either private object store during negotiation.
            let fetch = self.git(&[
                "-c",
                "fetch.negotiationAlgorithm=noop",
                "fetch",
                "--no-tags",
                "--no-recurse-submodules",
                "--no-write-fetch-head",
                "--filter=tree:0",
                url,
                &format!("+{base}:refs/coop/base"),
            ]);
            run(fetch, "Could not read the target branch from GitHub.")?;
            ensure!(self.git_text(&["rev-parse", "refs/coop/base"])? == tip, PreviewIssue::Changed("The GitHub branch changed."));
        }
        self.check_range(tip, true)
    }

    pub(super) fn api(&self, endpoint: &str, input: Option<PathBuf>) -> Result<Value> {
        let mut cmd = self.github(&["api", "--hostname", "github.com", endpoint]);
        if let Some(file) = input {
            cmd.args(["--method", "POST", "--input"]).arg(file);
        }
        let text = run(cmd, "GitHub CLI could not access this repository. Check that it is signed in and that you can reach the repository.")?;
        Ok(serde_json::from_str(&text)?)
    }

    fn identity(&self, pr: &Value) -> Result<u64> {
        self.identity_at(pr, &self.source.head)
    }

    fn identity_at(&self, pr: &Value, head: &str) -> Result<u64> {
        let same_repo = |side: &str| pr[side]["repo"]["full_name"].as_str().is_some_and(|s| s.eq_ignore_ascii_case(&self.repository));
        ensure!(
            same_repo("head")
                && same_repo("base")
                && pr["head"]["ref"] == self.branch
                && pr["head"]["sha"] == head
                && pr["base"]["ref"] == self.source.base,
            PreviewIssue::Changed("The pull request’s branch or commit changed.")
        );
        pr["number"].as_u64().filter(|n| *n > 0).context("Missing GitHub pull request number.")
    }

    pub(super) fn pull(&self, number: u64) -> Result<(ExistingPr, Value)> {
        let pr = self.api(&format!("repos/{}/pulls/{number}", self.repository), None)?;
        // A retry after a lost reply may already see the new tip.
        let head = self.previous.as_ref().filter(|_| pr["head"]["sha"] != self.source.head).unwrap_or(&self.source.head);
        ensure!(self.identity_at(&pr, head)? == number, PreviewIssue::Changed("The pull request changed."));
        let title = pr["title"].as_str().unwrap_or_default().to_owned();
        let body = pr["body"].as_str().unwrap_or_default().replace("\r\n", "\n");
        Ok((ExistingPr { number, title, body, state: PrState::from_detail(&pr)? }, pr))
    }

    pub(super) fn saved_pr(&mut self) -> Result<Option<ExistingPr>> {
        let Some((number, branch, synced)) = super::sync::saved(self)? else { return Ok(None) };
        if synced != self.source.head {
            // prepare_objects proved this exact commit set from the private
            // object stores. A rebase cannot inherit permission to push.
            if !self.review.commits.iter().any(|c| c.id == synced) {
                return Ok(None);
            }
            let range = format!("{synced}..{}", self.source.head);
            self.outgoing =
                self.git_text(&["rev-list", "--reverse", &range, &format!("^{}", self.parent)])?.lines().map(String::from).collect();
            self.previous = Some(synced);
        }
        let fresh = std::mem::replace(&mut self.branch, branch);
        let (pr, detail) = self.pull(number)?;
        if pr.state == PrState::Merged && self.previous.is_some() {
            self.branch = fresh;
            self.previous = None;
            self.outgoing.clear();
            return Ok(None);
        }
        if detail["head"]["sha"] == self.source.head {
            self.previous = None;
            self.outgoing.clear();
        }
        Ok(Some(pr))
    }

    fn check_link(&self, number: u64, previous: &str) -> Result<()> {
        ensure!(
            super::sync::saved(self)? == Some((number, self.branch.clone(), previous.to_owned())),
            PreviewIssue::Changed("The linked pull request changed.")
        );
        Ok(())
    }

    pub(super) fn refresh(&self, preview: &ExistingPr, summary: &str, images: bool, url: &str) -> Result<Published> {
        let number = preview.number;
        let body = self.body(summary, images)?;
        let attach = images && self.gallery.count > 0 && self.evidence.is_none();
        let (current, _) = self.pull(number)?;
        ensure!(current.state != PrState::Merged, PreviewIssue::Existing(current));
        let attachments = if attach { self.gallery.count } else { 0 };
        let saved = |actual: &str| matches_body(&body, actual, attachments);
        ensure!(current.body == preview.body || saved(&current.body), PreviewIssue::Changed("The pull request’s description changed on GitHub."));
        let published = self.reopen(number, url)?;
        if self.previous.is_some() {
            // Keep the new tip even if only the description needs a retry.
            let _ = super::sync::remember(self, number);
        }
        if images && self.evidence.is_some() {
            self.push_refs(url, true, false).context("The pull request is open. Could not publish its screenshots.")?;
        }
        // Reopening and pushing can take time. A concurrent edit belongs to
        // its author even if the branch still points at the reviewed commit.
        let (current, detail) = self.pull(number)?;
        ensure!(current.state == PrState::Open && self.identity(&detail)? == number, PreviewIssue::Changed("The pull request changed."));
        if saved(&current.body) && (!attach || current.body != preview.body) {
            return Ok(published);
        }
        ensure!(current.body == preview.body, PreviewIssue::Changed("Pull request opened. The description changed on GitHub."));
        fs::write(self.view.dir.join("body.md"), &body)?;
        let mut edit = self.github(&["pr", "edit", &number.to_string(), "--repo", &self.repository, "--body-file", "body.md"]);
        if attach {
            self.attach_images(&mut edit);
        }
        // A lost response can follow a successful edit. Verify the stored
        // description without issuing another edit or uploading pictures twice.
        let success = output_within(edit, Duration::from_secs(120)).is_ok_and(|out| out.status.success());
        let (updated, detail) = self.pull(number).context("The pull request is open. Could not check the new description.")?;
        ensure!(updated.state == PrState::Open && self.identity(&detail)? == number, PreviewIssue::Changed("The pull request changed."));
        ensure!(
            saved(&updated.body) && (updated.body != preview.body || success),
            "The pull request is open. GitHub did not confirm the new description. Try again."
        );
        Ok(published)
    }

    // An empty lease allows creation only. If the response is lost, read
    // back the branch and its base before deciding whether to retry.
    fn push_head(&self, url: &str, head: &str, old: Option<&str>, target: &str) -> Result<()> {
        let push = self.git(&[
            "push",
            "--no-follow-tags",
            &format!("--force-with-lease={head}:{}", old.unwrap_or_default()),
            url,
            &format!("{target}:{head}"),
        ]);
        let message = if old.is_none() {
            "Could not restore the pull request’s branch. Check your permission to create branches on GitHub."
        } else {
            "The pull request is open. GitHub did not confirm the push."
        };
        let result = run(push, message);
        let pushed = self.remote_refs(url, std::iter::once(head))?;
        match pushed.get(head).map(String::as_str) {
            Some(actual) if actual == target => Ok(()),
            actual => {
                if actual == old {
                    result?;
                }
                bail!(PreviewIssue::Changed("The GitHub branch changed."))
            }
        }
    }

    pub(super) fn reopen(&self, number: u64, url: &str) -> Result<Published> {
        let head = format!("refs/heads/{}", self.branch);
        let previous = self.previous.as_deref();
        let (current, mut pr) = self.pull(number)?;
        ensure!(current.state != PrState::Merged, PreviewIssue::Existing(current));
        if current.state == PrState::Open && pr["head"]["sha"] == self.source.head {
            return self.confirm_open(&pr, url, false);
        }
        if let Some(old) = previous {
            self.check_link(number, old)?;
            self.git_text(&["merge-base", "--is-ancestor", old, &self.source.head])?;
        }
        // Closed PRs can retain the old SHA after a deletion or force push.
        let tips = self.remote_refs(url, std::iter::once(head.as_str()))?;
        let remote = previous.unwrap_or(&self.source.head);
        ensure!(pr["head"]["sha"] == remote, PreviewIssue::Changed("The pull request’s commit changed."));
        if let Some(tip) = tips.get(&head) {
            ensure!(tip == remote, PreviewIssue::Unavailable("The GitHub branch now points to a different commit."));
        } else {
            ensure!(
                current.state == PrState::Closed
                    && self.existing.as_ref().is_some_and(|p| p.number == number && p.state == PrState::Closed),
                PreviewIssue::Unavailable("The pull request branch is missing.")
            );
            // Only restore what was already published. New commits wait
            // until GitHub confirms this same PR has reopened.
            self.push_head(url, &head, None, remote)?;
            let (restored, detail) = self.pull(number)?;
            ensure!(
                restored.state == PrState::Closed && detail["head"]["sha"] == remote,
                PreviewIssue::Changed("The pull request changed.")
            );
        }
        if current.state == PrState::Closed {
            ensure!(
                self.existing.as_ref().is_none_or(|p| p.state == PrState::Closed),
                PreviewIssue::Changed("The pull request was closed.")
            );
            let cmd = self.github(&["pr", "reopen", &number.to_string(), "--repo", &self.repository]);
            // Verify even after a timeout before publishing newer commits.
            let _ = output_within(cmd, Duration::from_secs(120));
            let (updated, detail) = self.pull(number)?;
            ensure!(updated.state != PrState::Merged, PreviewIssue::Existing(updated));
            if updated.state != PrState::Open {
                let restored = if tips.contains_key(&head) { "" } else { "Branch restored. No new commits were pushed. " };
                bail!("{restored}Pull request #{number} is still closed. Check your permission to reopen it on GitHub.");
            }
            pr = detail;
        }
        if let Some(old) = previous {
            self.push_lfs(url)?;
            self.check_link(number, old)?;
            let (latest, detail) = self.pull(number)?;
            ensure!(latest.state == PrState::Open && detail["head"]["sha"] == old, PreviewIssue::Changed("The pull request changed."));
            ensure!(
                self.remote_refs(url, std::iter::once(head.as_str()))?.get(&head).is_some_and(|tip| tip == old),
                PreviewIssue::Changed("The GitHub branch changed.")
            );
            self.push_head(url, &head, Some(old), &self.source.head)?;
            // GitHub may report the previous SHA briefly after Git confirms
            // the update. Poll only that exact PR, never repeat the write.
            for delay in [0, 300, 900, 1800] {
                std::thread::sleep(Duration::from_millis(delay));
                let (updated, detail) = self.pull(number)?;
                ensure!(updated.state == PrState::Open, PreviewIssue::Changed("Pushed the commits. The pull request was closed."));
                pr = detail;
                if pr["head"]["sha"] == self.source.head {
                    break;
                }
            }
            ensure!(
                pr["head"]["sha"] == self.source.head,
                PreviewIssue::Changed("Pushed the commits. GitHub is still updating the pull request.")
            );
        }
        self.confirm_open(&pr, url, false)
    }

    fn confirm_open(&self, pr: &Value, url: &str, attach: bool) -> Result<Published> {
        let number = self.identity(pr)?;
        if pr["state"] == "closed" {
            // The receipt may be missing, or the PR closed during creation.
            // Present a new action. A create click never authorizes a reopen.
            bail!(PreviewIssue::Existing(self.pull(number)?.0));
        }
        ensure!(pr["state"] == "open", "Could not verify the pull request’s status on GitHub.");
        let tip = pr["base"]["sha"].as_str().context("Missing GitHub base commit.")?;
        self.check_remote(url, &format!("refs/heads/{}", self.source.base), tip)
            .map_err(|_| anyhow::anyhow!("Pull request #{number} is open. Check its target branch on GitHub."))?;
        let description = pr["body"].as_str().unwrap_or_default();
        let check_images = attach && description.matches("](https://github.com/user-attachments/assets/").count() < self.gallery.count;
        Ok(Published { number, tracking_failed: false, check_images })
    }

    pub(super) fn send(&self, title: &str, summary: &str, images: bool, url: &str) -> Result<Published> {
        ensure!(self.existing.is_none(), "Review the existing pull request first.");
        Self::validate_title(title)?;
        let attach = images && self.gallery.count > 0 && self.evidence.is_none();
        let owner = self.repository.split_once('/').unwrap().0;
        let pulls = format!("repos/{}/pulls", self.repository);
        let query = format!("{pulls}?state=all&head={owner}:{}", self.branch);
        let existing = || -> Result<Option<Published>> {
            let response = self.api(&query, None)?;
            let pulls = response.as_array().context("Unexpected GitHub response.")?;
            let candidate = pulls.iter().filter(|pr| self.identity(pr).is_ok()).min_by_key(|pr| pr["state"] != "open");
            ensure!(
                pulls.is_empty() || candidate.is_some(),
                "A pull request for this branch has a different commit or target. Check it on GitHub."
            );
            candidate.map(|pr| self.confirm_open(pr, url, attach)).transpose()
        };
        if let Some(pr) = existing()? {
            return Ok(pr);
        }
        let body = self.body(summary, images)?;
        self.push(url, images)?;
        if attach {
            fs::write(self.view.dir.join("body.md"), body)?;
            // Explicit --head keeps gh from pushing or forking on our behalf.
            let mut cmd = self.github(&[
                "pr",
                "create",
                "--repo",
                &self.repository,
                "--head",
                &self.branch,
                "--base",
                &self.source.base,
                "--title",
                title.trim(),
                "--body-file",
                "body.md",
            ]);
            self.attach_images(&mut cmd);
            // gh can create a PR even when a subset of the images failed.
            // Resolve the exact head again, including on timeout or nonzero exit.
            let success = output_within(cmd, Duration::from_secs(120)).is_ok_and(|out| out.status.success());
            let mut pr = existing()?.context("Could not find the new pull request on GitHub. Try again or turn off screenshots.")?;
            pr.check_images |= !success;
            return Ok(pr);
        }
        let created = self
            .create(title, body)
            .context("Branch pushed. Could not confirm the pull request. Try again to look for it on GitHub.")?;
        self.confirm_open(&created, url, attach)
    }

    fn validate_title(title: &str) -> Result<()> {
        ensure!(
            !title.trim().is_empty() && title.chars().count() <= 256 && !title.chars().any(char::is_control),
            "Enter a one-line title of up to 256 characters."
        );
        Ok(())
    }

    fn create(&self, title: &str, body: String) -> Result<Value> {
        let request = self.view.dir.join("pull.json");
        fs::write(
            &request,
            serde_json::to_vec(&json!({
                "base": self.source.base, "head": self.branch, "title": title.trim(), "body": body,
            }))?,
        )?;
        self.api(&format!("repos/{}/pulls", self.repository), Some(request))
    }

    // The branch is already published. Never push, sign, or write a fork
    // receipt here. Recheck both ends before creating a PR by branch name.
    pub(super) fn publish_worktree(&self, title: &str, summary: &str, url: &str) -> Result<Published> {
        Self::validate_title(title)?;
        let body = self.body(summary, false)?;
        let tracked = self.source.tracked.as_ref().context("Expected a worktree.")?;
        let existing = || tracked.lookup(&self.view, &self.gh, &self.source.head);
        if let Some(pr) = existing()? {
            bail!(PreviewIssue::Existing(ExistingPr { number: pr.link.number(), state: pr.state, title: pr.title, body: String::new() }));
        }
        let head = format!("refs/heads/{}", self.branch);
        let tips = self.remote_refs(url, std::iter::once(head.as_str()))?;
        ensure!(tips.get(&head) == Some(&self.source.head), PreviewIssue::Branch("The remote branch changed. Fetch before trying again."));
        let current = op_view(&self.source.dir)?;
        ensure!(repository(&current)? == self.repository, PreviewIssue::Changed("The GitHub repository changed."));
        tracked.verify(&current, &self.source.head)?;
        let number = match self.create(title, body) {
            Ok(pr) => {
                let number = self.identity(&pr)?;
                ensure!(pr["state"] == "open", "GitHub did not return an open pull request.");
                number
            }
            // The server may have accepted the request before a timeout.
            Err(e) => match existing()? {
                Some(pr) if pr.state == PrState::Open && pr.remote_head() == self.source.head && pr.link.base() == self.source.base => {
                    pr.link.number()
                }
                _ => return Err(e),
            },
        };
        Ok(Published { number, tracking_failed: false, check_images: false })
    }

    fn remote_refs<'a>(&self, url: &str, refs: impl Iterator<Item = &'a str>) -> Result<BTreeMap<String, String>> {
        let base = format!("refs/heads/{}", self.source.base);
        let mut check = self.git(&["ls-remote", "--refs", url, &base]);
        check.args(refs);
        let existing = run(check, "Could not read the destination branches. Check GitHub CLI access.")?;
        let tips: BTreeMap<_, _> =
            existing.lines().filter_map(|s| s.split_once('\t')).map(|(id, r)| (r.to_owned(), id.to_owned())).collect();
        let target = tips.get(&base).with_context(|| format!("GitHub has no branch named {}.", self.source.base))?;
        self.check_remote(url, &base, target)?;
        Ok(tips)
    }

    fn attach_images(&self, cmd: &mut Command) {
        for picture in self.gallery.pictures() {
            cmd.arg("--attach").arg(format!("./{}", picture.name));
        }
    }

    fn push(&self, url: &str, images: bool) -> Result<()> {
        self.push_refs(url, images, true)
    }

    fn push_refs(&self, url: &str, images: bool, code: bool) -> Result<()> {
        let mut refs = Vec::new();
        if code {
            refs.push((format!("refs/heads/{}", self.branch), &self.source.head));
        }
        if images && let (Some(branch), Some(sha)) = (self.image_branch(), self.evidence.as_ref()) {
            refs.push((format!("refs/heads/{branch}"), sha));
        }
        let read_refs = || self.remote_refs(url, refs.iter().map(|(name, _)| name.as_str()));
        let existing = read_refs()?;
        let mut push = self.git(&["push", "--atomic", "--no-follow-tags"]);
        let mut specs = Vec::new();
        for (name, sha) in &refs {
            match existing.get(name) {
                Some(old) if old == *sha => continue,
                Some(_) => bail!("{name} already exists at another commit. Nothing was overwritten."),
                None => {
                    // An explicit empty lease permits creation only, even if
                    // a competing push lands between ls-remote and push.
                    push.arg(format!("--force-with-lease={name}:"));
                    specs.push(format!("{sha}:{name}"));
                }
            }
        }
        if specs.is_empty() {
            return Ok(());
        }
        if code && !existing.contains_key(&refs[0].0) {
            self.push_lfs(url)?;
        }
        push.arg(url).args(specs);
        run(push, "GitHub did not confirm the push. Check your branch permissions and try again.")?;
        // The base isn't one of the refs protected by our leases. It can
        // move while Git or LFS uploads the branch.
        let pushed = read_refs()?;
        ensure!(refs.iter().all(|(name, sha)| pushed.get(name) == Some(*sha)), "The published branches changed. Check GitHub.");
        Ok(())
    }

    // An LFS cache can exist in any checkout. Only new pointer blobs in
    // the reviewed history require uploads, including intermediate versions
    // that disappeared before the tip. The screenshot tree is unrelated.
    pub(super) fn lfs_ids(&self) -> Result<BTreeMap<String, u64>> {
        let base = self.git_text(&["merge-base", &self.parent, &self.source.head])?;
        let range = format!("{base}..{}", self.source.head);
        let mut args = vec![
            "rev-list",
            "--objects",
            "--no-object-names",
            "--filter-provided-objects",
            "--filter=object:type=blob",
            "--filter=blob:limit=1025",
            &range,
        ];
        if let Some(previous) = &self.previous {
            args.extend(["--not", previous.as_str()]);
        }
        let blobs = self.git_text(&args)?;
        let mut ids = BTreeMap::new();
        if blobs.is_empty() {
            return Ok(ids);
        }
        let input = self.view.dir.join("blobs");
        fs::write(&input, format!("{blobs}\n"))?;
        let mut batch = self.git(&["cat-file", "--batch=%(objectsize)"]);
        batch.stdin(File::open(input)?);
        let out = output_within(batch, Duration::from_secs(120))?;
        let invalid = "Could not check the fork for Git LFS files.";
        ensure!(out.status.success(), invalid);
        let mut bytes = out.stdout.as_slice();
        for _ in blobs.lines() {
            let newline = bytes.iter().position(|b| *b == b'\n').context(invalid)?;
            let size = std::str::from_utf8(&bytes[..newline])?.parse::<usize>().context(invalid)?;
            let (blob, rest) = bytes[newline + 1..].split_at_checked(size).context(invalid)?;
            bytes = rest.strip_prefix(b"\n").context(invalid)?;
            if let Some((id, len)) = lfs_pointer(blob) {
                ensure!(ids.insert(id.to_owned(), len).is_none_or(|old| old == len), "Inconsistent Git LFS file sizes.");
            }
        }
        Ok(ids)
    }

    fn push_lfs(&self, url: &str) -> Result<()> {
        let ids = self.lfs_ids()?;
        if ids.is_empty() {
            return Ok(());
        }
        ensure!(crate::git::lfs_program().is_some(), "Install Git LFS to publish this fork.");
        let fork = locate(Path::new(&self.source.workspace), true)?;
        // Never let git-lfs follow links or read changing bytes in a writable fork.
        let storage = self.view.dir.join("upload-lfs");
        let result = self.upload_lfs(url, &fork.common, &storage, &ids);
        let _ = fs::remove_dir_all(storage);
        result
    }

    fn upload_lfs(&self, url: &str, common: &Path, storage: &Path, ids: &BTreeMap<String, u64>) -> Result<()> {
        let root = File::open(common)?;
        let input = self.view.dir.join("lfs-ids");
        let mut list = File::create(&input)?;
        for (id, size) in ids {
            copy_lfs_object(&root, storage, id, *size).context("A Git LFS file is missing or changed in the fork.")?;
            writeln!(list, "{id}")?;
        }
        drop(list);
        let mut lfs = self.git(&[]);
        lfs.arg("-c")
            .arg(format!("remote.origin.url={url}"))
            .arg("-c")
            .arg(format!("lfs.url={url}/info/lfs"))
            .arg("-c")
            .arg(format!("lfs.storage={}", storage.display()))
            .args(["lfs", "push", "--object-id", "origin", "--stdin"])
            .stdin(File::open(input)?);
        run(lfs, "Could not upload the fork’s Git LFS files. Check that the files are available in the fork.")?;
        Ok(())
    }
}

pub(super) fn copy_lfs_object(root: &File, storage: &Path, oid: &str, len: u64) -> Result<()> {
    let path = Path::new("objects").join(&oid[..2]).join(&oid[2..4]).join(oid);
    let file = super::evidence::open_file(root, &Path::new("lfs").join(&path))?;
    ensure!(file.metadata()?.len() == len, "Wrong Git LFS file size.");
    let dest = storage.join(path);
    fs::create_dir_all(dest.parent().unwrap())?;
    let mut out = File::create(dest)?;
    let mut hash = Sha256::new();
    let mut buf = [0; 65536];
    let mut input = file.take(len);
    loop {
        let n = input.read(&mut buf)?;
        if n == 0 {
            break;
        }
        hash.update(&buf[..n]);
        out.write_all(&buf[..n])?;
    }
    let digest: String = hash.finalize().iter().map(|byte| format!("{byte:02x}")).collect();
    ensure!(input.limit() == 0 && digest == oid, "Wrong Git LFS file contents.");
    Ok(())
}

fn lfs_pointer(blob: &[u8]) -> Option<(&str, u64)> {
    let mut lines = std::str::from_utf8(blob).ok()?.lines();
    if !matches!(
        lines.next()?,
        "version https://git-lfs.github.com/spec/v1" | "version https://hawser.github.com/spec/v1" | "version http://git-media.io/v/2"
    ) {
        return None;
    }
    let oid = lines.find(|line| !line.starts_with("ext-"))?.strip_prefix("oid sha256:")?;
    let size = lines.next()?.strip_prefix("size ")?.parse().ok()?;
    (oid.len() == 64 && oid.bytes().all(|c| c.is_ascii_hexdigit()) && lines.next().is_none()).then_some((oid, size))
}

fn run(command: Command, message: &str) -> Result<String> {
    let out = output_within(command, Duration::from_secs(120)).context(message.to_owned())?;
    ensure!(out.status.success(), "{message}");
    Ok(String::from_utf8(out.stdout)?.trim().to_owned())
}

pub(super) fn github(gh: &Path, dir: &Path, args: &[&str]) -> Command {
    let mut cmd = Command::new(gh);
    cmd.current_dir(dir)
        .env("PATH", live::child_path())
        .env("GH_HOST", "github.com")
        .env("GH_PROMPT_DISABLED", "1")
        .env("GH_NO_UPDATE_NOTIFIER", "1")
        .env_remove("GH_REPO")
        .stdin(Stdio::null())
        .args(args);
    cmd
}

pub(super) fn transport(dir: &Path, args: &[&str]) -> Command {
    let mut cmd = pinned();
    cmd.current_dir(dir)
        .env("GIT_CONFIG_NOSYSTEM", "1")
        .env("GIT_CONFIG_GLOBAL", "/dev/null")
        .env("GIT_TERMINAL_PROMPT", "0")
        .env("GIT_ALLOW_PROTOCOL", if cfg!(test) { "file" } else { "https" })
        .env("GH_HOST", "github.com")
        .env("GH_PROMPT_DISABLED", "1")
        .args(["-c", "credential.helper=!gh auth git-credential"])
        .args(args);
    cmd
}
