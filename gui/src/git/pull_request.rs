//! A fork is a local checkout, not a GitHub repository. Publish the exact
//! reviewed commits to the project's origin only after a person sees the PR.
mod evidence;
mod publish;
mod sync;
pub use sync::{Incoming, check_incoming};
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

fn read_review(source: &Source) -> Result<Review> {
    let args = ["coop", "fork", "review", &source.fork, "--json", "--stat"].map(String::from);
    let output = crate::ui::run_coop(&args, &source.dir)?;
    ensure!(output.status.success(), "Could not refresh this fork. Reopen its review and try again.");
    validate_review(source, &output.stdout)
}

fn validate_review(source: &Source, bytes: &[u8]) -> Result<Review> {
    let data: serde_json::Value = serde_json::from_slice(bytes)?;
    ensure!(data["uncommitted"] == false, "Commit or discard the fork's uncommitted changes first.");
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
// to close a details block, embed tracking images or mention GitHub users.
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

impl Draft {
    pub fn prepare(source: Source) -> Result<Self> {
        let review = read_review(&source)?;
        Self::from_review(source, review, crate::live::find("gh"))
    }

    fn from_review(source: Source, review: Review, gh: PathBuf) -> Result<Self> {
        let view = op_view(&source.dir)?;
        let repository = repository(&view)?;
        let parent = parent(&view, &source.base)?;
        ensure!(source.head.len() == 40 && source.head.bytes().all(|c| c.is_ascii_hexdigit()), "Expected a full GitHub commit ID.");
        let branch = format!("{}{}", source.branch_prefix(), &source.head[..12]);
        ensure!(source.base != branch, "Choose a different target branch.");
        let title = match &review.tasks[..] {
            [task] => short(&task.title, 120),
            [] => short(&review.commits[0].subject, 120),
            _ => short(&source.fork.replace(['-', '_'], " "), 120),
        };
        let mut draft = Self {
            source,
            repository,
            branch,
            title,
            existing: None,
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
        draft.existing = draft.saved_pr()?;
        if draft.existing.is_none() {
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

    fn body(&self, summary: &str, images: bool) -> Result<String> {
        let body = description(self, summary, images);
        // gh replaces each local path with an asset URL after uploading.
        let reserve = if images && self.evidence.is_none() { self.gallery.count * 80 } else { 0 };
        ensure!(
            body.len() + reserve <= 65536,
            "The pull request description is too long for GitHub. Shorten the summary or omit screenshots."
        );
        Ok(body)
    }
}

fn description(draft: &Draft, summary: &str, images: bool) -> String {
    let mut out = String::new();
    for paragraph in summary.split("\n\n").filter(|s| !s.trim().is_empty()) {
        out.push_str(&format!("{}\n\n", plain(paragraph)));
    }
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
        if task.completed.is_empty() && commits.is_empty() && (!images || views.is_empty()) {
            out.push_str(&format!("**{title}**\n\n"));
            continue;
        }
        out.push_str(&format!("<details>\n<summary><strong>{title}</strong></summary>\n\n"));
        for step in &task.completed {
            out.push_str(&format!("- [x] {}\n", plain(step)));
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
                    out.push_str(&format!("\n#### {}\n\n", plain(&group.caption())));
                }
                if let Some(pair) = group.comparison() {
                    out.push_str(&format!("{}\n\n", image(pair)));
                    out.push_str("<details>\n<summary>Original screenshots</summary>\n\n");
                    out.push_str(&format!(
                        "| Before | After |\n| --- | --- |\n| {} | {} |\n\n</details>\n\n",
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
            out.push_str("\n");
            out.push_str(if commits.len() == 1 { "Commit " } else { "Commits " });
            let links = commits.iter().map(|sha| format!("[{}](https://github.com/{}/commit/{sha})", &sha[..8], draft.repository));
            out.push_str(&links.collect::<Vec<_>>().join(" · "));
            out.push('\n');
        }
        out.push_str("\n</details>\n\n");
    }
    out
}
