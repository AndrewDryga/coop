//! Remember the exact PR created by this host. A fork's origin normally
//! points at the parent checkout, so it must never be used for this pull.
use super::{Draft, PrState, Source, local, publish, repository};
use crate::git::{checkout, op_view, output_within, root};
use anyhow::{Context, Result, ensure};
use serde::{Deserialize, Serialize};
use serde_json::Value;
use sha2::{Digest, Sha256};
use std::fs;
use std::os::unix::fs::MetadataExt;
use std::path::{Path, PathBuf};
use std::time::Duration;

#[derive(Clone, Deserialize, Serialize, PartialEq)]
pub struct Link {
    repo: String,
    number: u64,
    branch: String,
    base: String,
    // Only compare commits GitHub already knows. Never send a private local tip.
    synced: String,
}

#[derive(Clone, PartialEq)]
pub struct Incoming {
    pub link: Link,
    pub(super) remote: String,
    pub title: String,
    pub state: PrState,
    pub count: u64,
    pub diverged: bool,
    /// An open pull request GitHub marks as a draft.
    pub draft: bool,
}

fn record(source: &Source) -> Result<PathBuf> {
    let git = fs::symlink_metadata(Path::new(&source.workspace).join(".git"))?;
    ensure!(git.is_dir(), "Expected a fork checkout.");
    let key = serde_json::to_vec(&(&source.dir, &source.workspace, &source.fork, git.dev(), git.ino()))?;
    let key: String = Sha256::digest(key).iter().map(|b| format!("{b:02x}")).collect();
    Ok(root()?.join(format!("pr-{key}.json")))
}

impl Link {
    fn load(source: &Source) -> Result<Option<Self>> {
        if !Path::new(&source.workspace).join(".git").is_dir() {
            return Ok(None);
        }
        let path = record(source)?;
        if !path.try_exists()? {
            return Ok(None);
        }
        Ok(Some(serde_json::from_slice(&fs::read(path)?)?))
    }

    fn save(&self, source: &Source) -> Result<()> {
        let path = record(source)?;
        let tmp = path.with_extension(format!("{}.tmp", std::process::id()));
        fs::write(&tmp, serde_json::to_vec(self)?)?;
        fs::rename(tmp, path)?;
        Ok(())
    }

    // Pull advances the synced commit but keeps the branch's original suffix.
    fn matches(&self, source: &Source) -> bool {
        self.synced.len() == 40
            && self.synced.bytes().all(|b| b.is_ascii_hexdigit())
            && self.base == source.base
            && self.branch != source.base
            && self
                .branch
                .strip_prefix(&source.branch_prefix())
                .is_some_and(|id| id.len() == 12 && id.bytes().all(|b| b.is_ascii_hexdigit()))
    }

    // The receipt is private to this checkout's .git identity. It can name
    // the PR before the local diff is ready, but never authorizes an update.
    pub fn lookup(source: &Source, expected: &str) -> Result<Option<Self>> {
        let Some(link) = Self::load(source)? else { return Ok(None) };
        let repo = if expected.is_empty() { repository(&op_view(&source.dir)?)? } else { expected.to_owned() };
        if !link.matches(source) || !link.repo.eq_ignore_ascii_case(&repo) {
            return Ok(None);
        }
        ensure!(
            link.number > 0
                && crate::model::github_repo(&format!("https://github.com/{}", link.repo)).as_ref() == Some(&link.repo)
                && !link.repo.split('/').any(|part| matches!(part, "." | "..")),
            "Invalid pull request link."
        );
        Ok(Some(link))
    }

    pub fn url(&self) -> String {
        format!("https://github.com/{}/pull/{}", self.repo, self.number)
    }

    pub fn repository(&self) -> &str {
        &self.repo
    }
    pub fn number(&self) -> u64 {
        self.number
    }
    pub fn base(&self) -> &str {
        &self.base
    }
    pub fn branch(&self) -> &str {
        &self.branch
    }

    fn check(&self, source: &Source, gh: &Path) -> Result<Option<Incoming>> {
        match self.fetch(source, gh)? {
            Some(remote) => remote.compare(source, None),
            None => Ok(None),
        }
    }

    // Only the comparison depends on the local review. Fetch the PR in
    // parallel with it, keeping the origin-checked view for both API calls.
    pub fn fetch(&self, source: &Source, gh: &Path) -> Result<Option<Remote>> {
        let view = op_view(&source.dir)?;
        ensure!(repository(&view)? == self.repo && self.base == source.base, "The project or target branch changed.");
        let pr = api(gh, &view.dir, &self.repo, &format!("pulls/{}", self.number))?;
        if pr["state"] == "closed" && (!self.matches(source) || pr["head"]["ref"] != self.branch) {
            return Ok(None);
        }
        let repo_matches = |side: &str| pr[side]["repo"]["full_name"].as_str().is_some_and(|name| self.repo.eq_ignore_ascii_case(name));
        let sha = |id: &str| id.len() == 40 && id.bytes().all(|b| b.is_ascii_hexdigit());
        let remote = pr["head"]["sha"].as_str().unwrap_or_default();
        ensure!(
            pr["number"] == self.number
                && repo_matches("head")
                && repo_matches("base")
                && pr["head"]["ref"] == self.branch
                && pr["base"]["ref"] == self.base
                && sha(remote)
                && sha(&self.synced),
            "The pull request’s source or destination changed."
        );
        let state = PrState::from_detail(&pr)?;
        let title = pr["title"].as_str().unwrap_or_default().trim().to_owned();
        let draft = state == PrState::Open && pr["draft"] == true;
        let pr = Incoming { link: self.clone(), remote: remote.to_owned(), title, count: 0, diverged: false, state, draft };
        Ok(Some(Remote { pr, view, gh: gh.to_owned() }))
    }
}

fn api(gh: &Path, dir: &Path, repo: &str, path: &str) -> Result<Value> {
    let endpoint = format!("repos/{repo}/{path}");
    let cmd = publish::github(gh, dir, &["api", "--hostname", "github.com", &endpoint]);
    let out = output_within(cmd, Duration::from_secs(15))?;
    ensure!(out.status.success(), "Could not check the pull request on GitHub.");
    Ok(serde_json::from_slice(&out.stdout)?)
}

pub struct Remote {
    pr: Incoming,
    view: super::OpView,
    gh: PathBuf,
}

impl Remote {
    // A verified title and state can be drawn while the local review or a
    // second GitHub request is pending. Only compare() supplies an action.
    pub fn heading(&self) -> &Incoming {
        &self.pr
    }

    pub fn compare(self, source: &Source, previous: Option<&Incoming>) -> Result<Option<Incoming>> {
        let Self { pr: mut incoming, view, gh } = self;
        let link = &incoming.link;
        let remote = incoming.remote.as_str();
        let state = incoming.state;
        ensure!(
            source.head.len() == 40
                && source.head.bytes().all(|b| b.is_ascii_hexdigit())
                && link.matches(source)
                && Link::load(source)?.as_ref() == Some(link),
            "The fork or pull request changed."
        );
        if state == PrState::Merged && source.head != link.synced {
            return Ok(None);
        }
        // A manual fast-forward, or a crash just after moving the ref,
        // can leave the local receipt one pull behind.
        if remote == source.head && remote != link.synced {
            let fork = op_view(&source.workspace)?;
            if local(&fork, &["symbolic-ref", "HEAD"])? == format!("refs/heads/{}", source.fork)
                && local(&fork, &["rev-parse", "HEAD"])? == remote
                && Link::load(source)?.as_ref() == Some(link)
            {
                incoming.link.synced = source.head.clone();
                incoming.link.save(source)?;
            }
        } else if remote == link.synced && source.head != link.synced {
            let fork = if source.isolated { op_view(&source.workspace)? } else { view };
            let cmd = fork.command(&["merge-base", "--is-ancestor", &link.synced, &source.head]);
            if !output_within(cmd, Duration::from_secs(10))?.status.success() {
                if state == PrState::Closed {
                    return Ok(None);
                }
                incoming.diverged = true;
            }
        } else if remote != link.synced {
            // Closed PRs may have lost their branches. A different tip
            // can't be reopened from this fork, even if it was once ahead.
            if state != PrState::Open || source.head != link.synced {
                incoming.diverged = true;
            } else if let Some(known) =
                previous.filter(|p| p.link == *link && p.remote == remote && p.state == PrState::Open && !p.diverged && p.count > 0)
            {
                // A display poll still reads the live PR. The distance between
                // the same two immutable commits cannot change. Pull passes None.
                incoming.count = known.count;
            } else {
                let range = api(&gh, &view.dir, &link.repo, &format!("compare/{}...{remote}?per_page=1", link.synced))?;
                let n = range["ahead_by"].as_u64().context("Missing GitHub commit count.")?;
                if range["status"] == "ahead"
                    && range["behind_by"] == 0
                    && range["base_commit"]["sha"] == link.synced
                    && range["merge_base_commit"]["sha"] == link.synced
                    && n > 0
                {
                    incoming.count = n;
                } else {
                    incoming.diverged = true;
                }
            }
        }
        Ok(Some(incoming))
    }
}

pub(super) fn remember(draft: &Draft, number: u64) -> Result<()> {
    Incoming::published(draft, number).link.save(&draft.source)
}

// Preview can look up a published PR by number without sending an
// unpublished branch name or commit to GitHub.
pub(super) fn saved(draft: &Draft) -> Result<Option<(u64, String, String)>> {
    Ok(Link::load(&draft.source)?
        .filter(|link| link.repo.eq_ignore_ascii_case(&draft.repository) && link.matches(&draft.source))
        .map(|link| (link.number, link.branch, link.synced)))
}

pub fn check_incoming(source: &Source) -> Result<Option<Incoming>> {
    let Some(link) = Link::load(source)? else { return Ok(None) };
    link.check(source, &crate::live::find("gh"))
}

impl Incoming {
    // Branch names can be reused. An open PR follows the branch even after
    // new pushes. Only show a historical PR for this exact upstream commit.
    pub(super) fn for_branch(repo: &str, branch: &str, head: &str, pulls: Vec<Value>) -> Result<Option<Self>> {
        let mut found = None;
        for pr in pulls {
            let same_repo = |side: &str| pr[side]["repo"]["full_name"].as_str().is_some_and(|s| s.eq_ignore_ascii_case(repo));
            if !same_repo("head") || !same_repo("base") || pr["head"]["ref"] != branch {
                continue;
            }
            let state = match (pr["state"].as_str(), pr.get("merged_at")) {
                (Some("open"), _) => PrState::Open,
                (Some("closed"), Some(Value::String(_))) => PrState::Merged,
                (Some("closed"), Some(Value::Null)) => PrState::Closed,
                _ => anyhow::bail!("Unexpected pull request state."),
            };
            let remote = pr["head"]["sha"].as_str().context("Missing GitHub commit ID.")?;
            ensure!(remote.len() == 40 && remote.bytes().all(|c| c.is_ascii_hexdigit()), "Invalid GitHub commit ID.");
            if state != PrState::Open && (remote != head || found.is_some()) {
                continue;
            }
            let number = pr["number"].as_u64().filter(|n| *n > 0).context("Missing GitHub pull request number.")?;
            let base = pr["base"]["ref"].as_str().filter(|s| !s.is_empty()).context("Missing GitHub base branch.")?;
            let title = pr["title"].as_str().unwrap_or_default().trim().to_owned();
            let link = Link { repo: repo.into(), number, branch: branch.into(), base: base.into(), synced: head.into() };
            let draft = state == PrState::Open && pr["draft"] == true;
            found = Some(Self { link, remote: remote.into(), title, count: 0, diverged: false, state, draft });
            if state == PrState::Open {
                break;
            }
        }
        Ok(found)
    }

    pub fn published(draft: &Draft, number: u64) -> Self {
        let link = Link {
            repo: draft.repository.clone(),
            number,
            branch: draft.branch.clone(),
            base: draft.source.base.clone(),
            synced: draft.source.head.clone(),
        };
        let title = draft.existing.as_ref().map_or(&draft.title, |pr| &pr.title).clone();
        // The app opens a pull request ready for review; the next read says if GitHub has it as a draft.
        Self { link, title, remote: draft.source.head.clone(), count: 0, diverged: false, state: PrState::Open, draft: false }
    }

    /// The demo's pull request for a fork, built in memory: GitHub's branch is at `remote`, and
    /// `synced` is the commit this Mac last sent or took. It reads nothing and reaches no network.
    pub fn demo(draft: &Draft, number: u64, title: &str, state: PrState, remote: &str, synced: &str) -> Self {
        let mut pr = Self::published(draft, number);
        pr.link.synced = synced.to_owned();
        pr.remote = remote.to_owned();
        pr.title = title.to_owned();
        pr.state = state;
        pr
    }

    /// A prior merge on a branch that has moved is not evidence that the current tip shipped.
    pub fn merged_at_tip(&self) -> bool {
        self.state == PrState::Merged && !self.diverged && self.link.synced == self.remote
    }

    pub fn local_changes(&self, source: &Source) -> bool {
        !self.diverged && self.link.synced == self.remote && self.remote != source.head
    }

    pub fn remote_head(&self) -> &str {
        &self.remote
    }

    // Renaming a PR changes its display, not the update being approved.
    pub fn same_update(&self, other: &Self) -> bool {
        self.link == other.link
            && self.remote == other.remote
            && self.state == other.state
            && self.count == other.count
            && self.diverged == other.diverged
    }

    pub fn pull(&self, source: &Source) -> Result<()> {
        ensure!(
            self.count > 0 && check_incoming(source)?.is_some_and(|fresh| self.same_update(&fresh)),
            "The pull request changed. Check the new commit count."
        );
        checkout::ensure_idle(&source.workspace)?;
        let _lock = checkout::ForkWrite::lock(&source.dir, &source.fork, &source.workspace, source.isolated, "pull")?;
        self.advance(source, &format!("https://github.com/{}.git", self.link.repo))
    }

    fn advance(&self, source: &Source, url: &str) -> Result<()> {
        let stale = "The fork changed. Review its changes before pulling.";
        let current = Link::load(source)?.context(stale)?;
        ensure!(current == self.link && repository(&op_view(&source.dir)?)? == current.repo, stale);
        let view = op_view(&source.workspace)?;
        let branch = format!("refs/heads/{}", source.fork);
        ensure!(
            source.head == self.link.synced
                && self.count > 0
                && local(&view, &["symbolic-ref", "HEAD"])? == branch
                && local(&view, &["rev-parse", "HEAD"])? == source.head,
            stale
        );
        checkout::ensure_no_operation(&view.repo.git_dir)?;
        ensure!(checkout::list(&source.workspace)?.is_empty(), stale);

        // Negotiate from only the published tip. Fetch objects into the fork,
        // but never update its refs, remotes or FETCH_HEAD during transfer.
        let scratch = view.dir.join("incoming.git");
        fs::create_dir_all(scratch.join("refs/heads"))?;
        fs::create_dir(scratch.join("objects"))?;
        fs::write(scratch.join("HEAD"), "ref: refs/heads/synced\n")?;
        fs::write(scratch.join("refs/heads/synced"), format!("{}\n", source.head))?;
        let object_dir = view.repo.common.join("objects");
        let git = |args: &[&str]| {
            let mut cmd = publish::transport(&scratch, args);
            cmd.env("GIT_OBJECT_DIRECTORY", &object_dir);
            cmd
        };
        let spec = format!("refs/heads/{}:refs/coop/incoming", self.link.branch);
        let fetch = git(&[
            "-c",
            "fetch.fsckObjects=true",
            "fetch",
            "--no-tags",
            "--no-recurse-submodules",
            "--no-write-fetch-head",
            "--no-auto-maintenance",
            "--no-write-commit-graph",
            url,
            &spec,
        ]);
        let result = output_within(fetch, Duration::from_secs(120))?;
        ensure!(result.status.success(), "Could not fetch the pull request branch.");
        let tip = output_within(git(&["rev-parse", "refs/coop/incoming"]), Duration::from_secs(5))?;
        ensure!(
            tip.status.success() && String::from_utf8_lossy(&tip.stdout).trim() == self.remote,
            "The pull request changed. Review it again."
        );

        let range = format!("{}...{}", source.head, self.remote);
        let counts = local(&view, &["rev-list", "--left-right", "--count", &range])?;
        ensure!(counts == format!("0\t{}", self.count), "The fork and the pull request both have new commits. Nothing was pulled.");
        let new = format!("{}..{}", source.head, self.remote);
        ensure!(
            local(&view, &["rev-list", "--merges", "--max-count=1", &new])?.is_empty(),
            "The pull request has a merge commit. Rebase its branch before pulling."
        );
        let raw = local(&view, &["diff", "--raw", "--ignore-submodules=none", "--no-renames", &source.head, &self.remote, "--"])?;
        ensure!(
            !raw.lines().any(|line| line.starts_with(":160000 ") || line.split_whitespace().nth(1) == Some("160000")),
            "This update changes a submodule. Pull it in a terminal."
        );
        let lfs = local(
            &view,
            &[
                "diff",
                "--no-ext-diff",
                "--no-textconv",
                "--name-only",
                "-G^version https://git-lfs.github.com/spec/",
                &source.head,
                &self.remote,
                "--",
            ],
        )?;
        ensure!(lfs.is_empty(), "This update changes Git LFS files. Pull it with Git LFS.");
        checkout::ensure_no_operation(&view.repo.git_dir)?;
        ensure!(
            fs::read(view.repo.git_dir.join("HEAD"))? == view.head
                && local(&view, &["rev-parse", "HEAD"])? == source.head
                && checkout::list(&source.workspace)?.is_empty(),
            stale
        );
        let mut merge =
            view.command(&["-c", "merge.autoStash=false", "merge", "--ff-only", "--no-overwrite-ignore", "--no-edit", &self.remote]);
        merge.env("GIT_ALLOW_PROTOCOL", "none");
        ensure!(crate::live::local_git(merge, None)?.status.success(), "Git could not update the fork. A local file may block the update.");
        view.finish();
        ensure!(local(&view, &["rev-parse", "HEAD"])? == self.remote, stale);
        let mut updated = self.link.clone();
        updated.synced = self.remote.clone();
        updated.save(source).context("Pulled the commits. Could not save the pull request’s latest commit.")
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::git::tests::{Scratch, write_program};
    use serde_json::json;

    #[test]
    fn only_pull_the_counted_branch_into_the_original_clean_fork() {
        let s = Scratch::new("pr-sync");
        let repo = s.dir.join("project");
        let fork = s.dir.join("topic");
        let other = s.dir.join("other");
        let remote = s.dir.join("remote.git");
        let url = remote.to_str().unwrap();
        s.ok(&s.dir, &["init", "-q", "-b", "main", "project"]);
        s.ok(&repo, &["commit", "--allow-empty", "-qm", "base"]);
        s.ok(&repo, &["remote", "add", "origin", "https://github.com/example/product.git"]);
        s.ok(&s.dir, &["clone", "-q", "project", "topic"]);
        s.ok(&fork, &["switch", "-qc", "topic"]);
        s.ok(&fork, &["commit", "--allow-empty", "-qm", "first"]);
        s.ok(&s.dir, &["clone", "-q", "topic", "other"]);
        s.ok(&s.dir, &["init", "-q", "--bare", "remote.git"]);
        let parent = s.ok(&repo, &["rev-parse", "HEAD"]);
        let old = s.ok(&fork, &["rev-parse", "HEAD"]);
        let mut source = Source {
            tracked: None,
            project: "project".into(),
            dir: repo.to_str().unwrap().into(),
            workspace: fork.to_str().unwrap().into(),
            fork: "topic".into(),
            head: old.clone(),
            base: "main".into(),
            isolated: false,
            done: 1,
        };
        let link = Link {
            repo: "example/product".into(),
            branch: format!("coop/topic-{}", &old[..12]),
            base: "main".into(),
            number: 42,
            synced: old.clone(),
        };
        let path = record(&source).unwrap();
        let _ = fs::remove_file(&path);
        assert!(check_incoming(&source).unwrap().is_none());
        link.save(&source).unwrap();
        fs::write(repo.join("mine"), "untouched").unwrap();
        for file in ["first", "second"] {
            fs::write(other.join(file), file).unwrap();
            s.ok(&other, &["add", file]);
            s.ok(&other, &["commit", "-qm", file]);
        }
        let push = format!("HEAD:refs/heads/{}", link.branch);
        s.ok(&other, &["push", url, &push]);
        let new = s.ok(&other, &["rev-parse", "HEAD"]);
        let gh = s.dir.join("gh");
        let repository = json!({"full_name":link.repo});
        let mut pr = json!({"number":42,"state":"open","head":{"ref":link.branch,"sha":new,"repo":repository},
            "base":{"ref":"main","repo":repository}});
        let mut comparison = json!({"status":"ahead","ahead_by":2,"behind_by":0,
            "base_commit":{"sha":old},"merge_base_commit":{"sha":old}});
        let respond = |pr: &Value, range: &Value| {
            write_program(
                &gh,
                &format!(
                    "case \"$4\" in repos/example/product/pulls/42) echo '{pr}';; repos/example/product/compare/*) echo '{range}';; *) exit 1;; esac"
                ),
            )
        };
        respond(&pr, &comparison);
        let mut waiting = source.clone();
        waiting.head.clear();
        let early = Link::lookup(&waiting, "example/product").unwrap().unwrap();
        assert_eq!(early.number(), 42);
        assert!(Link::lookup(&waiting, "other/project").unwrap().is_none());
        waiting.base = "other".into();
        assert!(Link::lookup(&waiting, "example/product").unwrap().is_none());
        waiting.base = source.base.clone();
        let pending = early.fetch(&waiting, &gh).unwrap().unwrap();
        assert_eq!(pending.heading().state, PrState::Open);
        assert!(pending.compare(&waiting, None).is_err());
        let pending = early.fetch(&waiting, &gh).unwrap().unwrap();
        // A delayed response cannot follow a replacement checkout.
        fs::rename(fork.join(".git"), fork.join(".previous")).unwrap();
        fs::create_dir(fork.join(".git")).unwrap();
        assert!(Link::lookup(&waiting, "example/product").unwrap().is_none());
        assert!(pending.compare(&source, None).is_err());
        fs::remove_dir(fork.join(".git")).unwrap();
        fs::rename(fork.join(".previous"), fork.join(".git")).unwrap();
        let update = early.fetch(&waiting, &gh).unwrap().unwrap().compare(&source, None).unwrap().unwrap();
        assert_eq!(update.count, 2);
        assert!(!update.diverged);
        // A renamed PR needs only one request when both commit IDs are
        // unchanged. A changed tip and the final preflight must compare again.
        pr["title"] = "Renamed".into();
        respond(&pr, &Value::Null);
        let refreshed = early.fetch(&source, &gh).unwrap().unwrap().compare(&source, Some(&update)).unwrap().unwrap();
        assert_eq!((refreshed.title.as_str(), refreshed.count), ("Renamed", 2));
        assert!(link.check(&source, &gh).is_err());
        let mut stale = update.clone();
        stale.remote = old.clone();
        assert!(early.fetch(&source, &gh).unwrap().unwrap().compare(&source, Some(&stale)).is_err());
        // The same visible fork can close, reopen, or merge between reads.
        // GitHub may no longer be able to compare a deleted source branch.
        pr["state"] = "closed".into();
        pr["merged"] = false.into();
        pr["merged_at"] = Value::Null;
        respond(&pr, &Value::Null);
        let closed = link.check(&source, &gh).unwrap().unwrap();
        assert_eq!((closed.state, closed.count), (PrState::Closed, 0));
        assert!(closed.diverged);
        pr["merged"] = true.into();
        pr["merged_at"] = "2026-12-17T12:00:00Z".into();
        respond(&pr, &Value::Null);
        let done = link.check(&source, &gh).unwrap().unwrap();
        assert_eq!((done.link.number(), done.state, done.count), (42, PrState::Merged, 0));
        assert!(!done.merged_at_tip(), "a different remote tip must not offer local cleanup");
        pr["head"]["sha"] = source.head.clone().into();
        respond(&pr, &Value::Null);
        assert!(link.check(&source, &gh).unwrap().unwrap().merged_at_tip());
        pr["head"]["sha"] = done.remote.clone().into();
        pr["state"] = "open".into();
        pr["merged"] = false.into();
        pr["merged_at"] = Value::Null;
        respond(&pr, &comparison);
        assert!(link.check(&source, &gh).unwrap().as_ref() == Some(&refreshed));
        comparison["behind_by"] = 1.into();
        respond(&pr, &comparison);
        assert!(link.check(&source, &gh).unwrap().unwrap().diverged);
        pr["head"]["ref"] = "other".into();
        respond(&pr, &comparison);
        assert!(link.check(&source, &gh).is_err());
        pr["state"] = "closed".into();
        respond(&pr, &comparison);
        assert!(link.check(&source, &gh).unwrap().is_none());

        fs::write(fork.join("mine"), "keep").unwrap();
        assert!(update.advance(&source, url).is_err());
        fs::remove_file(fork.join("mine")).unwrap();
        let mut wrong = update.clone();
        wrong.title = "Rename this PR".into();
        assert!(update.same_update(&wrong) && update != wrong);
        wrong.count = 1;
        assert!(!update.same_update(&wrong));
        assert!(wrong.advance(&source, url).is_err());
        wrong.remote = old.clone();
        assert!(wrong.advance(&source, url).is_err());
        assert_eq!(s.ok(&fork, &["rev-parse", "HEAD"]), old);
        assert!(!fork.join("first").exists());
        update.advance(&source, url).unwrap();
        assert_eq!(s.ok(&fork, &["rev-parse", "HEAD"]), new);
        assert_eq!(s.ok(&fork, &["branch", "--show-current"]), "topic");
        assert_eq!(fs::read_to_string(fork.join("second")).unwrap(), "second");
        assert_eq!(s.ok(&repo, &["rev-parse", "HEAD"]), parent);
        assert_eq!(fs::read_to_string(repo.join("mine")).unwrap(), "untouched");
        assert!(!fork.join(".git/refs/coop/incoming").exists());
        assert!(update.advance(&source, url).is_err());
        let saved: Link = serde_json::from_slice(&fs::read(&path).unwrap()).unwrap();
        assert_eq!(saved.synced, new);
        assert_eq!(saved.branch, link.branch);
        source.head = new.clone();
        pr["title"] = "Improve sign-in".into();
        pr["head"]["ref"] = saved.branch.clone().into();
        pr["merged"] = false.into();
        pr["merged_at"] = Value::Null;
        respond(&pr, &comparison);
        let pulled = saved.check(&source, &gh).unwrap().unwrap();
        assert_eq!(pulled.state, PrState::Closed);
        assert!(!pulled.diverged);
        assert_eq!(pulled.link.number(), 42);
        assert_eq!(pulled.title, "Improve sign-in");
        link.save(&source).unwrap();
        pr["state"] = "open".into();
        pr["head"]["ref"] = link.branch.clone().into();
        respond(&pr, &comparison);
        assert_eq!(link.check(&source, &gh).unwrap().unwrap().count, 0);
        assert_eq!(Link::load(&source).unwrap().unwrap().synced, new);
        s.ok(&other, &["switch", "-qc", "side"]);
        s.ok(&other, &["commit", "--allow-empty", "-qm", "side"]);
        s.ok(&other, &["switch", "topic"]);
        s.ok(&other, &["merge", "--no-ff", "-m", "merge", "side"]);
        s.ok(&other, &["push", url, &push]);
        let merged = Incoming {
            link: saved,
            title: String::new(),
            remote: s.ok(&other, &["rev-parse", "HEAD"]),
            count: 2,
            diverged: false,
            state: PrState::Open,
            draft: false,
        };
        assert!(merged.advance(&source, url).unwrap_err().to_string().contains("merge commit"));
        assert_eq!(s.ok(&fork, &["rev-parse", "HEAD"]), new);
        fs::remove_file(path).unwrap();
    }
}
