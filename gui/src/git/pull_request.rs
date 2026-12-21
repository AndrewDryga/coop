//! A fork is a local checkout, not a GitHub repository. Publish the exact
//! reviewed commits to the project's origin only after a person sees the PR.
pub mod actions;
mod evidence;
mod publish;
mod sync;
mod worktree;

/// The fetch rule under which `refs/remotes/origin/<name>` is origin's branch `<name>`.
pub const DEFAULT_FETCH: &str = "+refs/heads/*:refs/remotes/origin/*";

/// Whether `origin/<branch>` can only be origin's branch of that name, from what
/// `config --get-regexp ^remote\..*\.fetch$` prints: origin's one standard rule, and no rule
/// of any remote besides it that writes under `refs/remotes/origin/`.
pub fn origin_refs_are_origins(rules: &str) -> bool {
    let mut into_origin = rules.lines().filter(|l| l.split_once(' ').is_some_and(|(_, rule)| rule.contains(":refs/remotes/origin/")));
    let mut of_origin = rules.lines().filter(|l| l.starts_with("remote.origin.fetch "));
    let standard = format!("remote.origin.fetch {DEFAULT_FETCH}");
    into_origin.next() == Some(&standard) && into_origin.next().is_none() && of_origin.next() == Some(&standard) && of_origin.next().is_none()
}
pub use sync::{Incoming, Link};
#[cfg(test)]
mod tests;

use super::{OpView, op_view, output_within};
use crate::model::{github_repo, short};
use anyhow::{Context, Result, ensure};
use evidence::Gallery;
use serde::Deserialize;
use std::collections::BTreeMap;
use std::path::{Path, PathBuf};
use std::time::Duration;

#[derive(Clone, PartialEq)]
pub struct Source {
    pub project: String,
    pub dir: String,
    pub workspace: String,
    pub fork: String,
    pub head: String,
    pub base: String,
    pub isolated: bool,
    pub done: u32,
    pub tracked: Option<worktree::Tracked>,
}

#[derive(Clone, Copy, Debug, PartialEq)]
pub enum PrState {
    Open,
    Closed,
    Merged,
}

#[derive(Clone, Debug)]
pub struct ExistingPr {
    pub number: u64,
    pub title: String,
    pub state: PrState,
    body: String,
}

/// Failures that require a different action than retrying the same publication.
#[derive(Debug)]
pub enum PreviewIssue {
    Changed(&'static str),
    Branch(&'static str),
    Existing(ExistingPr),
    Unavailable(&'static str),
}

impl std::fmt::Display for PreviewIssue {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::Changed(reason) | Self::Branch(reason) | Self::Unavailable(reason) => f.write_str(reason),
            Self::Existing(pr) => write!(f, "Found pull request #{} on GitHub.", pr.number),
        }
    }
}

impl std::error::Error for PreviewIssue {}

#[derive(Deserialize, PartialEq)]
pub struct Task {
    pub task_id: String,
    pub title: String,
    dir: PathBuf,
    #[serde(default)]
    pub completed: Vec<String>,
    #[serde(default)]
    screenshots: Vec<String>,
}

#[derive(Deserialize, PartialEq)]
struct Commit {
    id: String,
    subject: String,
}

#[derive(Deserialize, PartialEq)]
struct Review {
    fork: String,
    into: String,
    isolated: bool,
    commits: Vec<Commit>,
    #[serde(default)]
    tasks: Vec<Task>,
}

pub struct Draft {
    pub source: Source,
    pub repository: String,
    pub branch: String,
    pub title: String,
    pub existing: Option<ExistingPr>,
    pub edit_body: bool,
    pub outgoing: Vec<String>,
    previous: Option<String>,
    pub gallery: Gallery,
    review: Review,
    task_commits: BTreeMap<String, Vec<String>>,
    parent: String,
    gh: PathBuf,
    evidence: Option<String>,
    // Own the private preview files and scratch object database until the
    // preview is dismissed or its last background operation finishes.
    view: OpView,
}

#[derive(Debug)]
pub struct Published {
    pub number: u64,
    pub check_images: bool,
    pub tracking_failed: bool,
}

impl Review {
    /// The title a new pull request starts with, until the person types their own: the one task's
    /// title, the first task's with how many more follow, or with no task the first commit's subject.
    fn default_title(&self) -> String {
        const MAX: usize = 120;
        match &self.tasks[..] {
            [] => self.commits.first().map_or_else(String::new, |c| short(&c.subject, MAX)),
            [task] => short(&task.title, MAX),
            [first, rest @ ..] => {
                let more = format!(" and {} more", rest.len());
                format!("{}{more}", short(&first.title, MAX - more.chars().count()))
            }
        }
    }
}

fn read_review(source: &Source) -> Result<Review> {
    let args = ["coop", "fork", "review", &source.fork, "--json", "--stat"].map(String::from);
    let output = crate::ui::run_coop(&args, &source.dir)?;
    ensure!(output.status.success(), "Could not refresh this fork. Reopen its review and try again.");
    validate_review(source, &output.stdout)
}

fn validate_review(source: &Source, bytes: &[u8]) -> Result<Review> {
    let data: serde_json::Value = serde_json::from_slice(bytes)?;
    ensure!(data["uncommitted"] == false, "Save or discard the fork's edits first.");
    let reviewed = &data["reviewed"];
    ensure!(reviewed["unreviewed_fork_commit"].is_null(), "The fork changed after review. Review it again first.");
    ensure!(reviewed.is_null() || reviewed["commit"] == source.head, PreviewIssue::Changed("The reviewed commit changed."));
    ensure!(data["attention"]["merge_blocked"].as_array().is_none_or(Vec::is_empty), "Resolve the project's merge policy findings first.");
    let review: Review = serde_json::from_value(data)?;
    ensure!(
        review.fork == source.fork
            && review.into == source.base
            && review.isolated == source.isolated
            && review.commits.first().is_some_and(|c| c.id == source.head),
        PreviewIssue::Changed("The fork or target branch changed.")
    );
    ensure!(review.tasks.len() >= source.done as usize, "The review is missing completed tasks. Refresh the fork before publishing.");
    Ok(review)
}

fn local(view: &OpView, args: &[&str]) -> Result<String> {
    let out = output_within(view.command(args), Duration::from_secs(10))?;
    ensure!(out.status.success(), "Could not read the project branch or its GitHub origin.");
    Ok(String::from_utf8(out.stdout)?.trim().to_owned())
}

fn repository(view: &OpView) -> Result<String> {
    let repo = |url: String| -> Result<String> {
        let name = github_repo(&url)
            .filter(|name| name.split('/').all(|part| !matches!(part, "." | "..")))
            .context("Set origin to a GitHub repository before opening a pull request.")?;
        ensure!(!url.starts_with("http://"), "Use a secure GitHub origin.");
        Ok(name)
    };
    let origin = repo(local(view, &["config", "--get-all", "remote.origin.url"])?)?;
    for args in [&["remote", "get-url", "--all", "origin"][..], &["remote", "get-url", "--push", "--all", "origin"]] {
        ensure!(repo(local(view, args)?)?.eq_ignore_ascii_case(&origin), "The fetch and push destinations for origin differ.");
    }
    Ok(origin)
}

fn parent(view: &OpView, base: &str) -> Result<String> {
    let branch = local(view, &["symbolic-ref", "HEAD"])?;
    ensure!(branch == format!("refs/heads/{base}"), PreviewIssue::Changed("The target branch changed."));
    local(view, &["rev-parse", "--verify", "HEAD^{commit}"])
}

// Plain text only. Checklist items are agent-authored and must not be able
// to inject markup, embed tracking images or mention GitHub users.
fn plain(text: &str) -> String {
    let mut out = String::new();
    for c in text.split_whitespace().collect::<Vec<_>>().join(" ").chars() {
        match c {
            '&' => out.push_str("&amp;"),
            '<' => out.push_str("&lt;"),
            '>' => out.push_str("&gt;"),
            '@' => out.push_str("&#64;"),
            '#' => out.push_str("&#35;"),
            '\\' | '*' | '_' | '~' | '[' | ']' | '!' | '|' | '\x60' => {
                out.push_str(&format!("&#{};", c as u32));
            }
            c if !c.is_control() => out.push(c),
            _ => {}
        }
    }
    out
}

impl Source {
    fn branch_prefix(&self) -> String {
        let slug = self.fork.chars().map(|c| if c.is_ascii_alphanumeric() || c == '_' { c } else { '-' }).take(62).collect::<String>();
        format!("coop/{slug}-")
    }
}

/// A worktree's pull request goes to the branch its checkout compares against. When that is not
/// the repository's default branch on GitHub, the local guess is wrong, and the pull request would
/// target a branch nobody meant.
pub(crate) fn base_is_default(default: &str, base: &str) -> Result<()> {
    ensure!(!default.is_empty(), "GitHub did not say which branch is this repository’s default.");
    ensure!(
        default == base,
        "GitHub’s default branch is {default}, but this worktree compares against {base}. Run “git remote set-head origin --auto” in the project, then open this again."
    );
    Ok(())
}

impl Draft {
    pub fn prepare(source: Source, resume: Option<u64>) -> Result<Self> {
        let review = if source.tracked.is_none() { Some(read_review(&source)?) } else { None };
        Self::build(source, review, crate::live::find("gh"), resume)
    }

    #[cfg(test)]
    fn from_review(source: Source, review: Review, gh: PathBuf) -> Result<Self> {
        Self::build(source, Some(review), gh, None)
    }

    /// The demo's draft, built in memory from the fork's commits: `tasks` are titles with their
    /// completed steps, `existing` the pull request found for the branch, and the first `outgoing`
    /// commits are not on it yet. It runs no git or gh and reads no file; the panel never publishes
    /// it, as publishing waits for live projects. Its `existing` has no description.
    pub fn demo(
        source: Source,
        repository: &str,
        commits: &[(String, String)],
        tasks: &[(&str, &[&str])],
        existing: Option<(u64, &str, PrState)>,
        outgoing: usize,
    ) -> Self {
        let commits: Vec<Commit> = commits.iter().map(|(id, subject)| Commit { id: id.clone(), subject: subject.clone() }).collect();
        let tasks: Vec<Task> = tasks
            .iter()
            .enumerate()
            .map(|(i, (title, done))| Task {
                task_id: format!("demo-task-{i}"),
                title: (*title).to_owned(),
                dir: PathBuf::new(),
                completed: done.iter().map(|s| (*s).to_owned()).collect(),
                screenshots: Vec::new(),
            })
            .collect();
        // Each commit belongs to one task in turn, as a loop's commits do.
        let mut task_commits = BTreeMap::<String, Vec<String>>::new();
        for (i, commit) in commits.iter().enumerate().filter(|_| !tasks.is_empty()) {
            task_commits.entry(tasks[i % tasks.len()].task_id.clone()).or_default().push(commit.id.clone());
        }
        let branch = format!("{}{}", source.branch_prefix(), source.head.get(..12).unwrap_or(&source.head));
        let existing = existing.map(|(number, title, state)| ExistingPr { number, title: title.to_owned(), state, body: String::new() });
        // As a first preview decides it; a stage of a reload after a partial reopen sets it again.
        let edit_body = existing.as_ref().is_none_or(|pr| pr.state == PrState::Closed);
        let outgoing = commits.iter().take(outgoing).map(|c| c.id.clone()).collect();
        // No pictures: a gallery with an empty list for each task, as one is drawn per task.
        let mut gallery = Gallery::default();
        gallery.tasks = tasks.iter().map(|_| Vec::new()).collect();
        let review = Review { fork: source.fork.clone(), into: source.base.clone(), isolated: source.isolated, commits, tasks };
        let title = review.default_title();
        Self {
            source,
            repository: repository.to_owned(),
            branch,
            title,
            existing,
            edit_body,
            outgoing,
            previous: None,
            gallery,
            review,
            task_commits,
            parent: String::new(),
            gh: PathBuf::new(),
            evidence: None,
            view: super::inert_view(),
        }
    }

    fn build(source: Source, review: Option<Review>, gh: PathBuf, resume: Option<u64>) -> Result<Self> {
        let view = op_view(&source.dir)?;
        let repository = repository(&view)?;
        ensure!(source.head.len() == 40 && source.head.bytes().all(|c| c.is_ascii_hexdigit()), "Expected a full GitHub commit ID.");
        let (parent, branch, review) = if let Some(tracked) = &source.tracked {
            tracked.review(&view, &source, &repository)?
        } else {
            let branch = format!("{}{}", source.branch_prefix(), &source.head[..12]);
            (parent(&view, &source.base)?, branch, review.context("Missing fork review.")?)
        };
        ensure!(source.base != branch, "Choose a different target branch.");
        let title = review.default_title();
        let mut draft = Self {
            source,
            repository,
            branch,
            title,
            existing: None,
            edit_body: false,
            outgoing: Vec::new(),
            previous: None,
            gallery: Gallery::default(),
            review,
            task_commits: BTreeMap::new(),
            parent,
            gh,
            evidence: None,
            view,
        };
        draft.prepare_objects()?;
        if draft.source.tracked.is_some() {
            // A worktree's target is read from origin/HEAD, which a clone can lack or have wrong.
            let repo = draft.api(&format!("repos/{}", draft.repository), None)?;
            base_is_default(repo["default_branch"].as_str().unwrap_or_default(), &draft.source.base)?;
            draft.edit_body = true;
            return Ok(draft);
        }
        draft.existing = draft.saved_pr()?;
        if let Some(number) = resume {
            // A create can discover a missing receipt. A reload after a partial
            // reopen can find an already open PR that still needs its edit.
            if draft.existing.is_none() {
                draft.existing = Some(draft.pull(number)?.0);
            }
            ensure!(draft.existing.as_ref().is_some_and(|pr| pr.number == number), "The linked pull request changed. Open its preview again.");
        }
        draft.edit_body = match &draft.existing {
            Some(pr) if pr.state == PrState::Merged => false,
            Some(pr) if pr.state == PrState::Open => resume.is_some(),
            _ => true,
        };
        if draft.edit_body {
            draft.gallery = Gallery::build(Path::new(&draft.source.workspace), draft.tasks(), &draft.view.dir)?;
            draft.prepare_images()?;
        }
        Ok(draft)
    }

    pub fn tasks(&self) -> &[Task] {
        &self.review.tasks
    }

    pub fn commits(&self) -> impl Iterator<Item = &str> {
        self.review.commits.iter().map(|c| c.subject.as_str())
    }

    pub fn changes(&self) -> impl Iterator<Item = (&str, &str)> {
        self.review.commits.iter().map(|c| (c.id.as_str(), c.subject.as_str()))
    }

    pub fn subject(&self, id: &str) -> &str {
        self.review.commits.iter().find(|c| c.id == id).map_or("", |c| c.subject.as_str())
    }

    pub fn commits_for(&self, task: &Task) -> &[String] {
        self.task_commits.get(&task.task_id).map_or(&[], Vec::as_slice)
    }

    pub fn summary_input(&self, target: &str) -> serde_json::Value {
        // Whitelist the same human-readable evidence as the preview. No
        // local paths, screenshots, logs, or uncommitted checkout data.
        let tasks = self.tasks().iter().map(|t| serde_json::json!({"title":t.title,"completed":t.completed})).collect::<Vec<_>>();
        serde_json::json!({"target":target,"pr":{"tasks":tasks,"commits":self.commits().collect::<Vec<_>>()}})
    }

    pub fn other_commits(&self) -> impl Iterator<Item = &str> {
        let linked: std::collections::BTreeSet<_> = self.tasks().iter().flat_map(|t| self.commits_for(t)).collect();
        self.review.commits.iter().filter(move |c| !linked.contains(&c.id)).map(|c| c.subject.as_str())
    }

    fn body(&self, summary: &str, images: bool) -> Result<String> {
        let (original, tail) = self.parts();
        let mut body = if summary.trim() == original.trim() {
            original.trim_end().to_owned()
        } else {
            summary.split("\n\n").filter(|s| !s.trim().is_empty()).map(plain).collect::<Vec<_>>().join("\n\n")
        };
        if !body.is_empty() {
            body.push_str("\n\n");
        }
        let generated = description(self, images);
        body.push_str(&format!("{START}\n{}\n{END}{tail}", generated.trim_end()));
        // gh replaces each local path with an asset URL after uploading.
        let reserve = if images && self.evidence.is_none() { self.gallery.count * 80 } else { 0 };
        ensure!(
            body.len() + reserve <= 65536,
            "The pull request description is too long for GitHub. Shorten the summary or omit screenshots."
        );
        Ok(body)
    }
}

const START: &str = "<!-- coop:changes -->";
const END: &str = "<!-- /coop:changes -->";

impl Draft {
    // Only replace our generated section. Keep prose on either side, including
    // Markdown that was written directly on GitHub.
    pub fn parts(&self) -> (&str, &str) {
        let Some(pr) = &self.existing else { return ("", "") };
        let text = pr.body.as_str();
        if let Some((intro, rest)) = text.split_once(START)
            && let Some((_, footer)) = rest.split_once(END)
        {
            return (intro, footer);
        }
        // Older releases wrote one trailing section with no markers. Avoid
        // treating a handwritten Changes list as a generated commit list.
        for (i, _) in text.match_indices("## ") {
            if i > 0 && !text[..i].ends_with("\n\n") {
                continue;
            }
            let section = &text[i..];
            if let Some(rest) = section.strip_prefix("## Changes\n\n") {
                let subjects: std::collections::BTreeSet<_> = self.commits().map(plain).collect();
                let list = rest.split("\n\n").next().unwrap_or_default();
                if !list.is_empty() && list.lines().all(|line| line.strip_prefix("- ").is_some_and(|s| subjects.contains(s))) {
                    return (&text[..i], &rest[list.trim_end().len()..]);
                }
            }
            if let Some(rest) = section.strip_prefix("## Completed tasks\n\n") {
                let mut tail = rest;
                loop {
                    let next = tail.trim_start();
                    if let Some(name) = next.strip_prefix("**")
                        && let Some((title, end)) = name.split_once("**")
                        && self.tasks().iter().any(|t| plain(&t.title) == title)
                    {
                        tail = end;
                        continue;
                    }
                    let Some(task) = next.strip_prefix("<details>\n<summary>") else { break };
                    let Some((first, mut end)) = task.split_once("</details>") else { break };
                    if !first.starts_with("<strong>") && !first.contains("\nTask &#183; ") {
                        break;
                    }
                    if first.contains("<details>\n<summary>Original screenshots</summary>") {
                        let Some((_, after)) = end.split_once("</details>") else { break };
                        end = after;
                    }
                    tail = end;
                }
                if tail.len() < rest.len() {
                    return (&text[..i], tail);
                }
            }
        }
        (text, "")
    }

    pub fn previous_images(&self) -> usize {
        let Some(pr) = &self.existing else { return 0 };
        let (before, after) = self.parts();
        pr.body[before.len()..pr.body.len() - after.len()].matches("![").count()
    }
}

fn description(draft: &Draft, images: bool) -> String {
    let mut out = String::new();
    if draft.tasks().is_empty() {
        out.push_str("## Changes\n\n");
        out.push_str(&draft.commits().map(|c| format!("- {}", plain(c))).collect::<Vec<_>>().join("\n"));
        return out;
    }

    out.push_str("## Completed tasks\n\n");
    for (i, task) in draft.tasks().iter().enumerate() {
        let title = plain(&task.title);
        let commits = draft.commits_for(task);
        let views = &draft.gallery.tasks[i];
        out.push_str(&format!("### {title}\n\n"));
        for step in &task.completed {
            out.push_str(&format!("- [x] {}\n", plain(step)));
        }
        if !task.completed.is_empty() {
            out.push('\n');
        }
        if images {
            for group in views {
                let image = |pic: &evidence::Picture| {
                    let path = match &draft.evidence {
                        Some(sha) => format!("../blob/{sha}/{}?raw=true", pic.name),
                        None => format!("./{}", pic.name),
                    };
                    format!("![{}]({path})", pic.label)
                };
                if !group.view.is_empty() {
                    out.push_str(&format!("#### {}\n\n", plain(&group.caption())));
                }
                if let Some(pair) = group.comparison() {
                    out.push_str(&format!("{}\n\n", image(pair)));
                    out.push_str(&format!(
                        "| Before | After |\n| --- | --- |\n| {} | {} |\n\n",
                        image(&group.pictures[0]),
                        image(&group.pictures[1])
                    ));
                } else {
                    for picture in &group.pictures {
                        out.push_str(&format!("{}\n\n", image(picture)));
                    }
                }
            }
        }
        if !commits.is_empty() {
            out.push_str(if commits.len() == 1 { "Commit " } else { "Commits " });
            let links = commits.iter().map(|sha| format!("[{}](https://github.com/{}/commit/{sha})", &sha[..8], draft.repository));
            out.push_str(&links.collect::<Vec<_>>().join(" · "));
            out.push_str("\n\n");
        }
    }
    let extra = draft.other_commits().map(|s| format!("- {}", plain(s))).collect::<Vec<_>>();
    if !extra.is_empty() {
        out.push_str(&format!("## Other changes\n\n{}", extra.join("\n")));
    }
    out
}
