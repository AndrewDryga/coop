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
struct Link {
    repo: String,
    number: u64,
    branch: String,
    base: String,
    // Only compare commits GitHub already knows. Never send a private local tip.
    synced: String,
}

#[derive(Clone, PartialEq)]
pub struct Incoming {
    link: Link,
    remote: String,
    pub title: String,
    pub state: PrState,
    pub count: u64,
    pub diverged: bool,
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

    fn check(&self, source: &Source, gh: &Path) -> Result<Option<Incoming>> {
        let view = op_view(&source.dir)?;
        ensure!(repository(&view)? == self.repo && self.base == source.base, "The project or base branch changed.");
        let api = |path: &str| -> Result<Value> {
            let endpoint = format!("repos/{}/{path}", self.repo);
            let cmd = publish::github(gh, &view.dir, &["api", "--hostname", "github.com", &endpoint]);
            let out = output_within(cmd, Duration::from_secs(15))?;
            ensure!(out.status.success(), "Could not check the pull request on GitHub.");
            Ok(serde_json::from_slice(&out.stdout)?)
        };
        let pr = api(&format!("pulls/{}", self.number))?;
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
                && sha(&source.head)
                && sha(remote)
                && sha(&self.synced),
            "The pull request's source or destination changed."
        );
        let state = PrState::from_detail(&pr)?;
        if state == PrState::Merged && source.head != self.synced {
            return Ok(None);
        }
        let title = pr["title"].as_str().unwrap_or_default().trim().to_owned();
        let mut incoming = Incoming { link: self.clone(), remote: remote.to_owned(), title, count: 0, diverged: false, state };
        // A manual fast-forward, or a crash just after moving the ref,
        // can leave the local receipt one pull behind.
        if remote == source.head && remote != self.synced {
            let fork = op_view(&source.workspace)?;
            if local(&fork, &["symbolic-ref", "HEAD"])? == format!("refs/heads/{}", source.fork)
                && local(&fork, &["rev-parse", "HEAD"])? == remote
                && Self::load(source)?.as_ref() == Some(self)
            {
                incoming.link.synced = source.head.clone();
                incoming.link.save(source)?;
            }
        } else if remote == self.synced && source.head != self.synced {
            let fork = if source.isolated { op_view(&source.workspace)? } else { view };
            let cmd = fork.command(&["merge-base", "--is-ancestor", &self.synced, &source.head]);
            if !output_within(cmd, Duration::from_secs(10))?.status.success() {
                if state == PrState::Closed {
                    return Ok(None);
                }
                incoming.diverged = true;
            }
        } else if remote != self.synced {
            // Closed PRs may have lost their branches. A different tip
            // can't be reopened from this fork, even if it was once ahead.
            if state != PrState::Open || source.head != self.synced {
                incoming.diverged = true;
            } else {
                let range = api(&format!("compare/{}...{remote}?per_page=1", self.synced))?;
                let n = range["ahead_by"].as_u64().context("Missing GitHub commit count.")?;
                if range["status"] == "ahead"
                    && range["behind_by"] == 0
                    && range["base_commit"]["sha"] == self.synced
                    && range["merge_base_commit"]["sha"] == self.synced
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
    pub fn published(draft: &Draft, number: u64) -> Self {
        let link = Link {
            repo: draft.repository.clone(),
            number,
            branch: draft.branch.clone(),
            base: draft.source.base.clone(),
            synced: draft.source.head.clone(),
        };
        let title = draft.existing.as_ref().map_or(&draft.title, |pr| &pr.title).clone();
        Self { link, title, remote: draft.source.head.clone(), count: 0, diverged: false, state: PrState::Open }
    }

    pub fn local_changes(&self, source: &Source) -> bool {
        !self.diverged && self.link.synced == self.remote && self.remote != source.head
    }

    pub fn url(&self) -> String {
        format!("https://github.com/{}/pull/{}", self.link.repo, self.link.number)
    }

    pub fn repository(&self) -> &str {
        &self.link.repo
    }

    pub fn remote_head(&self) -> &str {
        &self.remote
    }

    pub fn base(&self) -> &str {
        &self.link.base
    }

    pub fn branch(&self) -> &str {
        &self.link.branch
    }

    pub fn number(&self) -> u64 {
        self.link.number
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
        ensure!(counts == format!("0\t{}", self.count), "The branches diverged. No changes were applied.");
        let new = format!("{}..{}", source.head, self.remote);
        ensure!(
            local(&view, &["rev-list", "--merges", "--max-count=1", &new])?.is_empty(),
            "The PR includes a merge commit. Rebase the PR branch before pulling."
        );
        let raw = local(&view, &["diff", "--raw", "--ignore-submodules=none", "--no-renames", &source.head, &self.remote, "--"])?;
        ensure!(
            !raw.lines().any(|line| line.starts_with(":160000 ") || line.split_whitespace().nth(1) == Some("160000")),
            "This update changes a submodule. Pull it manually."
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
        ensure!(merge.output()?.status.success(), "Git could not fast-forward the fork. Check for local files in the way.");
        view.finish();
        ensure!(local(&view, &["rev-parse", "HEAD"])? == self.remote, stale);
        let mut updated = self.link.clone();
        updated.synced = self.remote.clone();
        updated.save(source).context("Pulled the commits, but could not save the new PR tip.")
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
        let update = link.check(&source, &gh).unwrap().unwrap();
        assert_eq!(update.count, 2);
        assert!(!update.diverged);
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
        assert_eq!((done.number(), done.state, done.count), (42, PrState::Merged, 0));
        pr["state"] = "open".into();
        pr["merged"] = false.into();
        pr["merged_at"] = Value::Null;
        respond(&pr, &comparison);
        assert!(link.check(&source, &gh).unwrap().as_ref() == Some(&update));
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
        assert_eq!(pulled.number(), 42);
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
        };
        assert!(merged.advance(&source, url).unwrap_err().to_string().contains("merge commit"));
        assert_eq!(s.ok(&fork, &["rev-parse", "HEAD"]), new);
        fs::remove_file(path).unwrap();
    }
}
