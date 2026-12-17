//! Publish named objects, never a checkout's HEAD or a fork's local origin.
use super::{Draft, PreviewIssue, Published, parent, read_review, repository};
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

impl Draft {
    fn github(&self, args: &[&str]) -> Command {
        github(&self.gh, &self.view.dir, args)
    }

    // Decide at preview time. Never switch to publishing a second branch
    // behind the user's back if an attachment upload fails.
    fn can_attach(&self) -> bool {
        self.gallery.count <= 50
            && self.gallery.pictures().all(|p| self.view.dir.join(&p.name).metadata().is_ok_and(|m| m.len() <= 10_000_000))
            && output_within(self.github(&["pr", "create", "--help"]), Duration::from_secs(5)).is_ok_and(|out| {
                out.status.success() && String::from_utf8_lossy(&out.stdout).split_whitespace().any(|word| word == "--attach")
            })
    }

    // An empty private Git directory sees only the project's objects and
    // our own configuration. No checkout URL rewrites or implicit pushes.
    fn git(&self, args: &[&str]) -> Command {
        transport(&self.view.dir.join("publish.git"), args)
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
            if self.review.commits.iter().any(|c| c.id == id) {
                for task in fields.filter(|f| !f.is_empty()).collect::<BTreeSet<_>>() {
                    self.task_commits.entry(task.to_string()).or_default().push(id.to_string());
                }
            }
        }
        ensure!(
            commits == self.review.commits.iter().map(|c| c.id.as_str()).collect(),
            "The fork's Git history differs from the review. Rebase and review it again."
        );
        if self.gallery.count == 0 || self.can_attach() {
            return Ok(());
        }
        // Older clients and galleries above GitHub's attachment limits
        // still support images without including them in the code diff.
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

    pub fn publish(&self, title: &str, summary: &str, images: bool) -> Result<Published> {
        let current = op_view(&self.source.dir)?;
        ensure!(repository(&current)? == self.repository, PreviewIssue::Changed("The GitHub repository changed."));
        let tip = parent(&current, &self.source.base)?;
        ensure!(read_review(&self.source)? == self.review, PreviewIssue::Changed("The commits or tasks changed."));
        self.check_range(&tip, false)?;
        let url = format!("https://github.com/{}.git", self.repository);
        let mut published = self.send(title, summary, images, &url)?;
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
            let reason = if actual.is_empty() {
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
        ensure!(original.lines().count() == 1 && base(tip)? == original, PreviewIssue::Changed("The fork's starting point changed."));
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

    pub(super) fn send(&self, title: &str, summary: &str, images: bool, url: &str) -> Result<Published> {
        ensure!(
            !title.trim().is_empty() && title.chars().count() <= 256 && !title.chars().any(char::is_control),
            "Enter a one-line title of up to 256 characters."
        );
        let body = self.body(summary, images)?;
        let attach = images && self.gallery.count > 0 && self.evidence.is_none();
        let owner = self.repository.split_once('/').unwrap().0;
        let pulls = format!("repos/{}/pulls", self.repository);
        let query = format!("{pulls}?state=all&head={owner}:{}", self.branch);
        let api = |endpoint: &str, input: Option<PathBuf>| -> Result<Value> {
            let mut cmd = self.github(&["api", "--hostname", "github.com", endpoint]);
            if let Some(file) = input {
                cmd.args(["--method", "POST", "--input"]).arg(file);
            }
            let text = run(cmd, "GitHub CLI could not access this repository. Check gh auth status and your repository permissions.")?;
            Ok(serde_json::from_str(&text)?)
        };
        let matching = |pr: &Value| -> Result<Published> {
            let branch = &pr["head"];
            ensure!(
                branch["repo"]["full_name"].as_str().is_some_and(|s| s.eq_ignore_ascii_case(&self.repository))
                    && branch["ref"] == self.branch
                    && branch["sha"] == self.source.head
                    && pr["base"]["ref"] == self.source.base,
                "GitHub reports a different head or base. Check the pull request on GitHub."
            );
            let number = pr["number"].as_u64().context("Missing GitHub pull request number.")?;
            ensure!(pr["state"] == "open", "Pull request #{number} for this commit is already closed or merged.");
            let tip = pr["base"]["sha"].as_str().context("Missing GitHub base commit.")?;
            self.check_remote(url, &format!("refs/heads/{}", self.source.base), tip)
                .map_err(|_| anyhow::anyhow!("Pull request #{number} is open. Check its target branch on GitHub."))?;
            let description = pr["body"].as_str().unwrap_or_default();
            let check_images = attach && description.matches("](https://github.com/user-attachments/assets/").count() < self.gallery.count;
            Ok(Published { number, tracking_failed: false, check_images })
        };
        let existing = || -> Result<Option<Published>> {
            api(&query, None)?.as_array().context("Unexpected GitHub response.")?.first().map(matching).transpose()
        };
        if let Some(pr) = existing()? {
            return Ok(pr);
        }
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
            for picture in self.gallery.pictures() {
                cmd.arg("--attach").arg(format!("./{}", picture.name));
            }
            // gh can create a PR even when a subset of the images failed.
            // Resolve the exact head again, including on timeout or nonzero exit.
            let success = output_within(cmd, Duration::from_secs(120)).is_ok_and(|out| out.status.success());
            let mut pr = existing()?.context("Could not find the new pull request on GitHub. Retry or turn off screenshots.")?;
            pr.check_images |= !success;
            return Ok(pr);
        }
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
        let read_refs = || -> Result<BTreeMap<String, String>> {
            let mut check = self.git(&["ls-remote", "--refs", url, &base]);
            check.args(refs.iter().map(|(name, _)| name));
            let existing = run(check, "Could not read the destination branches. Check GitHub CLI access.")?;
            let tips: BTreeMap<_, _> =
                existing.lines().filter_map(|s| s.split_once('\t')).map(|(id, r)| (r.to_owned(), id.to_owned())).collect();
            let target = tips.get(&base).with_context(|| format!("GitHub has no branch named {}.", self.source.base))?;
            self.check_remote(url, &base, target)?;
            Ok(tips)
        };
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
        if !existing.contains_key(&refs[0].0) {
            self.push_lfs(url)?;
        }
        push.arg(url).args(specs);
        run(push, "GitHub did not confirm the push. Check branch permissions and retry.")?;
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
        let blobs = self.git_text(&[
            "rev-list",
            "--objects",
            "--no-object-names",
            "--filter-provided-objects",
            "--filter=object:type=blob",
            "--filter=blob:limit=1025",
            &format!("{base}..{}", self.source.head),
        ])?;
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
        run(lfs, "Could not upload the fork's Git LFS files. Check that the files are available in the fork.")?;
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
