//! Publish named objects, never a checkout's HEAD or a fork's local origin.
use super::{Draft, parent, read_review, repository};
use crate::git::{check_alternates, locate, op_view, output_within, pinned, uses_lfs};
use crate::live;
use anyhow::{Context, Result, bail, ensure};
use serde_json::{Value, json};
use std::collections::BTreeSet;
use std::fs::{self, File};
use std::path::{Path, PathBuf};
use std::process::Command;
use std::time::Duration;

impl Draft {
    // An empty private Git directory sees only the project's objects and
    // our own configuration. No checkout URL rewrites or implicit pushes.
    fn git(&self, args: &[&str]) -> Command {
        let mut cmd = pinned();
        cmd.current_dir(self.view.dir.join("publish.git"))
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

    fn git_text(&self, args: &[&str]) -> Result<String> {
        run(self.git(args), "Could not read the fork's committed files.")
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
        let mut commits = BTreeSet::new();
        for line in log.lines() {
            let mut fields = line.split('\x1f');
            let id = fields.next().unwrap_or_default();
            commits.insert(id);
            if let Some(commit) = self.review.commits.iter().find(|c| c.id == id) {
                for task in fields.filter(|f| !f.is_empty()) {
                    self.task_commits.entry(task.to_string()).or_default().push(format!("{} · {}", &id[..12], commit.subject));
                }
            }
        }
        ensure!(
            commits == self.review.commits.iter().map(|c| c.id.as_str()).collect(),
            "The fork's Git history differs from the review. Rebase and review it again."
        );
        if self.gallery.count == 0 {
            return Ok(());
        }
        // A parentless evidence commit keeps screenshots out of the PR diff.
        // Identical pixels give identical object IDs even if a request is retried.
        let mut tree = String::new();
        for picture in self.gallery.pictures() {
            let path = self.view.dir.join(&picture.name);
            let blob = self.git_text(&["hash-object", "-w", "--no-filters", path.to_str().context("Invalid image path.")?])?;
            tree.push_str(&format!("100644 blob {blob}\t{}\n", picture.name));
        }
        let input = self.view.dir.join("tree");
        fs::write(&input, tree)?;
        let mut make = self.git(&["mktree"]);
        make.stdin(File::open(input)?);
        let tree = run(make, "Could not prepare the screenshot tree.")?;
        let mut commit = self.git(&["commit-tree", &tree, "-m", "Review screenshots [skip ci]"]);
        for role in ["AUTHOR", "COMMITTER"] {
            commit
                .env(format!("GIT_{role}_NAME"), "Coop")
                .env(format!("GIT_{role}_EMAIL"), "coop@users.noreply.github.com")
                .env(format!("GIT_{role}_DATE"), "@946684800 +0000");
        }
        self.evidence = Some(run(commit, "Could not prepare the screenshot commit.")?);
        Ok(())
    }

    pub fn image_branch(&self) -> Option<String> {
        self.evidence.as_ref().map(|sha| format!("coop-images/{}", &sha[..16]))
    }

    pub fn publish(&self, title: &str, images: bool) -> Result<u64> {
        let current = op_view(&self.source.dir)?;
        ensure!(
            repository(&current)? == self.repository
                && parent(&current, &self.source.base)? == self.parent
                && read_review(&self.source)? == self.review,
            "The fork, tasks or destination changed. Open a new preview."
        );
        let url = format!("https://github.com/{}.git", self.repository);
        self.send(title, images, &url, &live::find("gh"))
    }

    pub(super) fn send(&self, title: &str, images: bool, url: &str, gh: &Path) -> Result<u64> {
        ensure!(
            !title.trim().is_empty() && title.chars().count() <= 256 && !title.chars().any(char::is_control),
            "Enter a one-line title of up to 256 characters."
        );
        let body = self.body(images)?;
        let owner = self.repository.split_once('/').unwrap().0;
        let pulls = format!("repos/{}/pulls", self.repository);
        let query = format!("{pulls}?state=all&head={owner}:{}", self.branch);
        let api = |endpoint: &str, input: Option<PathBuf>| -> Result<Value> {
            let mut cmd = Command::new(gh);
            cmd.current_dir(&self.view.dir)
                .env("PATH", live::child_path())
                .env("GH_HOST", "github.com")
                .env("GH_PROMPT_DISABLED", "1")
                .env_remove("GH_REPO")
                .args(["api", "--hostname", "github.com", endpoint]);
            if let Some(file) = input {
                cmd.args(["--method", "POST", "--input"]).arg(file);
            }
            let text = run(cmd, "GitHub CLI could not access this repository. Check gh auth status and your repository permissions.")?;
            Ok(serde_json::from_str(&text)?)
        };
        let matching = |pr: &Value| -> Result<u64> {
            let branch = &pr["head"];
            ensure!(
                branch["repo"]["full_name"].as_str().is_some_and(|s| s.eq_ignore_ascii_case(&self.repository))
                    && branch["ref"] == self.branch
                    && branch["sha"] == self.source.head
                    && pr["base"]["ref"] == self.source.base,
                "GitHub reports a different head or base. Check the pull request on GitHub."
            );
            pr["number"].as_u64().context("Missing GitHub pull request number.")
        };
        let existing = api(&query, None)?;
        if let Some(pr) = existing.as_array().context("Unexpected GitHub response.")?.first() {
            let number = matching(pr)?;
            ensure!(pr["state"] == "open", "Pull request #{number} for this commit is already closed or merged.");
            return Ok(number);
        }
        self.push(url, images)?;
        let request = self.view.dir.join("pull.json");
        fs::write(
            &request,
            serde_json::to_vec(&json!({
                "base": self.source.base, "head": self.branch, "title": title.trim(), "body": body,
            }))?,
        )?;
        let created = api(&pulls, Some(request))
            .context("Branch pushed. Could not confirm the pull request. Retry to check GitHub before creating one.")?;
        matching(&created)
    }

    fn push(&self, url: &str, images: bool) -> Result<()> {
        let base = format!("refs/heads/{}", self.source.base);
        let mut refs = vec![(format!("refs/heads/{}", self.branch), &self.source.head)];
        if images && let (Some(branch), Some(sha)) = (self.image_branch(), self.evidence.as_ref()) {
            refs.push((format!("refs/heads/{branch}"), sha));
        }
        let mut check = self.git(&["ls-remote", "--refs", url, &base]);
        for (name, _) in &refs {
            check.arg(name);
        }
        let existing = run(check, "Could not read the destination branches. Check GitHub CLI access.")?;
        let tip = |name: &str| existing.lines().filter_map(|s| s.split_once('\t')).find(|(_, r)| *r == name).map(|(id, _)| id);
        ensure!(
            tip(&base) == Some(self.parent.as_str()),
            "The GitHub base differs from your checkout. Sync the project branch and review again."
        );
        let mut push = self.git(&["push", "--atomic", "--no-follow-tags"]);
        let mut specs = Vec::new();
        for (name, sha) in refs {
            match tip(&name) {
                Some(old) if old == sha => continue,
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
        // Newly committed LFS objects belong to the fork. A normal local
        // fetch brings over the pointer files only, even for a non-isolated fork.
        let fork = locate(Path::new(&self.source.workspace), true)?;
        let storage = if uses_lfs(&fork) { &fork } else { &self.view.repo };
        if uses_lfs(storage) {
            ensure!(crate::git::lfs_program().is_some(), "Install Git LFS to publish this fork.");
            let mut lfs = self.git(&[]);
            lfs.arg("-c")
                .arg(format!("lfs.url={url}/info/lfs"))
                .arg("-c")
                .arg(format!("lfs.storage={}", storage.common.join("lfs").display()))
                .args(["lfs", "push", url, &self.source.head]);
            run(lfs, "Git LFS could not publish the fork's objects. Check Git LFS and GitHub access.")?;
        }
        push.arg(url).args(specs);
        run(push, "GitHub did not confirm the push. Check branch permissions and retry.")?;
        Ok(())
    }
}

fn run(command: Command, message: &str) -> Result<String> {
    let out = output_within(command, Duration::from_secs(120)).context(message.to_owned())?;
    ensure!(out.status.success(), "{message}");
    Ok(String::from_utf8(out.stdout)?.trim().to_owned())
}
