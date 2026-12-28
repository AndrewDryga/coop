//! Setting a project up for co:op: what `coop init --plan`, `--check` and `--apply` print, read
//! into the facts the setup page shows. co:op decides what a project needs and makes every
//! change; this file only asks and reads the answers.
use std::process::{Command, Stdio};

use serde_json::Value;

use crate::live;

/// What a person chose on the setup page, as the options coop takes.
#[derive(Clone, Default, PartialEq, Debug)]
pub struct Choices {
    /// The agents to set up, or `None` to let coop take the ones that are signed in.
    pub agents: Option<Vec<String>>,
    pub services: Vec<String>,
    pub git_init: bool,
    /// Add the project's languages to .tool-versions, so the agents' box can build them.
    pub pin_tools: bool,
    /// Add coop's instructions after the project's own text in its AGENTS.md.
    pub add_instructions: bool,
}

impl Choices {
    pub fn args(&self) -> Vec<String> {
        let mut out = Vec::new();
        if let Some(agents) = self.agents.as_ref().filter(|a| !a.is_empty()) {
            out.extend(["--agents".to_string(), agents.join(",")]);
        }
        if !self.services.is_empty() {
            out.extend(["--services".to_string(), self.services.join(",")]);
        }
        if self.git_init {
            out.push("--git-init".into());
        }
        if self.pin_tools {
            out.push("--pin-tools".into());
        }
        if self.add_instructions {
            out.push("--add-instructions".into());
        }
        out
    }
}

#[derive(Clone, Default, PartialEq, Debug)]
pub struct Change {
    pub path: String,
    /// A file that exists and gets new content; otherwise it is created.
    pub changes: bool,
    /// file, link or folder
    pub kind: String,
    pub target: String,
    pub before: Option<String>,
    pub after: Option<String>,
}

/// co:op's instructions for agents, which a project's own AGENTS.md lacks.
#[derive(Clone, Default, PartialEq, Debug)]
pub struct Instructions {
    /// co:op can add the section after the project's text. Otherwise `reason` says why not.
    pub available: bool,
    /// The plan adds it: AGENTS.md is among the plan's changes.
    pub selected: bool,
    pub reason: String,
    /// The section, for a person who adds it by hand.
    pub text: String,
    /// The file holds an unedited section from another co:op version: the offer replaces it.
    pub update: bool,
}

/// The project's own `.tool-versions`, which the last commit lacks while the box Dockerfile copies
/// it, as `coop init --commit <digest> --tool-versions` commits it.
#[derive(Clone, Default, PartialEq, Debug)]
pub struct ToolVersions {
    /// The file's whole content, which is what the commit holds.
    pub text: String,
    pub digest: String,
}

/// One tool of a detected language, as `coop init --check-tools` found it in the box.
#[derive(Clone, Default, PartialEq, Debug)]
pub struct Tool {
    pub name: String,
    /// found, missing, failed or unchecked
    pub state: String,
    /// The first line the version command printed.
    pub output: String,
    pub reason: String,
    /// The `.tool-versions` lines that add a missing tool.
    pub pins: Vec<String>,
    /// What to add to `coop init --plan` and `--apply` so that coop writes `pins`: `--pin-tools`
    /// when every line names its version, or nothing.
    pub option: String,
    /// The box Dockerfile to add it to, where `.tool-versions` does not decide.
    pub dockerfile: String,
    /// The commands to run next, in order.
    pub next: Vec<String>,
}

/// The last check of the project's tools in its box.
#[derive(Clone, Default, PartialEq, Debug)]
pub struct ToolCheck {
    pub ok: bool,
    pub tools: Vec<Tool>,
}

impl ToolCheck {
    /// The missing tools coop adds by itself: their pins name every version, so `--pin-tools`
    /// writes them, and the box is built from `.tool-versions`.
    pub fn fixable(&self) -> Vec<&Tool> {
        self.tools.iter().filter(|t| t.state == "missing" && t.option == "--pin-tools").collect()
    }

    /// No usable results, including a check discarded when the inputs changed.
    pub fn unchecked(&self) -> bool {
        !self.tools.is_empty() && self.tools.iter().all(|t| t.state == "unchecked")
    }
}

#[derive(Clone, Default, PartialEq, Debug)]
pub struct Plan {
    pub root: String,
    pub initialized: bool,
    pub ready: bool,
    pub git_repository: bool,
    /// A shallow clone whose history coop cannot read to check an attempt: no task runs there
    /// until the full history is fetched.
    pub history_unreadable: bool,
    /// The fork's name and its checkout, when the folder is a coop fork. The fork's agent writes
    /// its .git/config, so the app runs no Git command there.
    pub fork: Option<(String, String)>,
    /// The setup files the last commit does not hold as they are now, and the digest that names
    /// them to `coop init --commit`. A fork starts from the last commit, so it lacks these.
    pub uncommitted: Vec<String>,
    pub uncommitted_digest: String,
    /// The `.tool-versions` a fork's box needs committed, when coop can commit it alone.
    pub uncommitted_tool_versions: Option<ToolVersions>,
    /// The last tool check, while the image and the tool list it saw are unchanged.
    pub tool_check: Option<ToolCheck>,
    pub stacks: Vec<String>,
    pub tool_versions: bool,
    /// Headline and detail of coop's offer to add the project's languages to the agents' box.
    pub tools_question: Option<(String, String)>,
    pub subprojects: Vec<String>,
    pub agents_available: Vec<String>,
    pub agents: Vec<String>,
    pub services_available: Vec<String>,
    pub services: Vec<String>,
    /// Set while the project's own AGENTS.md lacks coop's instructions.
    pub instructions: Option<Instructions>,
    /// Headline and detail of each thing coop kept as it was and what to do about it.
    pub notices: Vec<(String, String)>,
    pub changes: Vec<Change>,
    /// Changes outside the project's files.
    pub effects: Vec<Effect>,
    /// A generated toolchain build the first review can approve, with its exact pins.
    pub setup_build: Option<(String, String)>,
    pub digest: String,
}

/// A change setup makes outside the project's files: coop's sentence, which names paths and Git
/// settings, and the kind that says what it is for.
#[derive(Clone, Default, PartialEq, Debug)]
pub struct Effect {
    pub kind: String,
    pub detail: String,
}

impl Effect {
    /// What the change does, for a person who does not read Git settings. coop's own sentence
    /// stays in the tooltip, and an effect of a kind this app does not know is shown as coop says it.
    pub fn outcome(&self) -> &str {
        match self.kind.as_str() {
            "git_init" => "Git keeps the history of this folder.",
            "git_config" => "Git runs the project’s checks before each commit.",
            "settings_file" => "Adds an empty list of agent tools on this Mac.",
            _ => &self.detail,
        }
    }
}

/// What a file setup writes is for. The review shows the files folded under these, in this order.
#[derive(Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Debug)]
pub enum Purpose {
    Instructions,
    Check,
    Tasks,
    Sandbox,
    Settings,
}

impl Purpose {
    pub const ALL: [Purpose; 5] = [Purpose::Instructions, Purpose::Check, Purpose::Tasks, Purpose::Sandbox, Purpose::Settings];

    /// What a file is for, read from where it is: coop writes each kind to its own place.
    pub fn of(c: &Change) -> Purpose {
        let path = c.path.as_str();
        let name = path.rsplit('/').next().unwrap_or(path);
        if path.starts_with(".githooks/") || path.contains("/hooks/") {
            Purpose::Check
        } else if path.starts_with(".agent/tasks/") {
            Purpose::Tasks
        } else if name == ".tool-versions" || name.contains("Dockerfile") || name.ends_with(".dockerignore") || name.contains("compose") {
            Purpose::Sandbox
        } else if c.kind == "link"
            || (!path.contains('/') && name.ends_with(".md"))
            || path.strip_prefix(".agent/").is_some_and(|rest| !matches!(rest.split('/').next(), Some("loop.yaml" | "project.yaml" | "presets")))
        {
            Purpose::Instructions
        } else {
            Purpose::Settings
        }
    }

    /// The group's title: `agents` counts the agents whose instructions setup writes.
    pub fn title(self, agents: usize) -> String {
        match self {
            Purpose::Instructions if agents > 0 => format!("Instructions and skills for {}", count(agents, "agent")),
            Purpose::Instructions => "Instructions and skills for agents".into(),
            Purpose::Check => "Pre-commit check".into(),
            Purpose::Tasks => "Task folder".into(),
            Purpose::Sandbox => "The sandbox’s tools".into(),
            Purpose::Settings => "co:op’s settings for this project".into(),
        }
    }

    /// What the group is for, in a sentence.
    pub fn says(self) -> &'static str {
        match self {
            Purpose::Instructions => "What each agent reads before it works, and the skills it can use.",
            Purpose::Check => "Checks the changes before each commit is made.",
            Purpose::Tasks => "Where the tasks agents work on are kept, one folder each.",
            Purpose::Sandbox => "The languages and tools the sandbox installs.",
            Purpose::Settings => "How co:op runs agents here, and the files Git leaves out.",
        }
    }

    /// The group as part of the review's first sentence.
    fn named(self) -> &'static str {
        match self {
            Purpose::Instructions => "instructions for your agents",
            Purpose::Check => "a check before each commit",
            Purpose::Tasks => "a task folder",
            Purpose::Sandbox => "the sandbox’s tools",
            Purpose::Settings => "its own settings",
        }
    }
}

/// "1 file", "3 files"; "1 try", "13 tries"; "1 box", "2 boxes": the app's one way to count things.
pub fn count(n: usize, one: &str) -> String {
    format!("{n} {}", noun(n, one))
}

/// The noun for `n` things, for a figure written another way ("1,307"): "site", "sites".
pub fn noun(n: usize, one: &str) -> String {
    if n == 1 {
        return one.to_string();
    }
    match one.strip_suffix('y').filter(|stem| !stem.ends_with(['a', 'e', 'i', 'o', 'u'])) {
        Some(stem) => format!("{stem}ies"),
        None if one.ends_with(['s', 'x']) || one.ends_with("ch") || one.ends_with("sh") => format!("{one}es"),
        None => format!("{one}s"),
    }
}

impl Plan {
    /// The files to write, grouped by what they are for, in the order of `Purpose::ALL`. A group
    /// with no file is left out.
    pub fn groups(&self) -> Vec<(Purpose, Vec<&Change>)> {
        Purpose::ALL
            .into_iter()
            .map(|p| (p, self.files().filter(|c| Purpose::of(c) == p).collect::<Vec<_>>()))
            .filter(|(_, files)| !files.is_empty())
            .collect()
    }

    /// The review's first sentence: what setup adds, in plain words.
    pub fn summary(&self) -> String {
        let named: Vec<String> = self.groups().iter().map(|(p, _)| p.named().to_string()).collect();
        if named.is_empty() {
            return "co:op changes no file in this project.".into();
        }
        format!("co:op adds {}. Your other files stay as they are.", list(&named))
    }

    /// The files the plan creates or changes, without the folders that hold them.
    pub fn files(&self) -> impl Iterator<Item = &Change> {
        self.changes.iter().filter(|c| c.kind != "folder")
    }

    /// co:op set this project up before. What the plan still lists is what setup would add now,
    /// such as files a newer co:op writes: the project works without them, so they are an offer.
    pub fn set_up(&self) -> bool {
        self.ready && self.initialized
    }

    /// Whether the page offers git fetch --unshallow: in a shallow checkout, never in a fork.
    pub fn offers_fetch(&self) -> bool {
        self.git_repository && self.history_unreadable && self.fork.is_none()
    }

    /// Nothing is left for setup to do.
    pub fn done(&self) -> bool {
        self.ready && self.initialized && self.changes.is_empty() && self.effects.is_empty()
    }
}

#[derive(Clone, Copy, PartialEq, Debug, Default)]
pub enum Runtime {
    Ready,
    Stopped,
    #[default]
    Missing,
}

#[derive(Clone, Default, PartialEq, Debug)]
pub struct Check {
    pub git_installed: bool,
    pub runtime: Runtime,
    /// docker or container, or empty when none is installed.
    pub runtime_name: String,
    pub runtime_target: String,
    pub runtime_detail: String,
    /// filtered, open or offline
    pub network: String,
    /// The command that builds what the first run needs.
    pub prepare: Vec<String>,
    /// For an open or offline project: whether its image is built.
    pub image_built: Option<bool>,
    /// Whether the next run builds the project's box image first, which can take many minutes.
    /// `None` while the runtime is not ready.
    pub rebuild: Option<bool>,
    pub network_ready: Option<bool>,
}

fn strings(v: &Value) -> Vec<String> {
    v.as_array().map(|a| a.iter().filter_map(|s| s.as_str().map(String::from)).collect()).unwrap_or_default()
}

fn text(v: &Value) -> String {
    v.as_str().unwrap_or_default().to_string()
}

pub fn parse_plan(v: &Value) -> Option<Plan> {
    // A document without a digest is not a plan: an error object, or another version's output.
    let digest = v.get("digest")?.as_str()?.to_string();
    Some(Plan {
        root: text(&v["root"]),
        initialized: v["initialized"].as_bool().unwrap_or(false),
        ready: v["ready"].as_bool().unwrap_or(false),
        git_repository: v["git"]["repository"].as_bool().unwrap_or(false),
        history_unreadable: v["git"]["history_unreadable"].as_bool().unwrap_or(false),
        fork: v["fork"]["name"].as_str().map(|name| (name.to_string(), text(&v["fork"]["checkout"]))),
        uncommitted: strings(&v["git"]["uncommitted"]),
        uncommitted_digest: text(&v["git"]["uncommitted_digest"]),
        uncommitted_tool_versions: v["git"]["tool_versions"]["digest"].as_str().filter(|d| !d.is_empty()).map(|digest| ToolVersions {
            text: text(&v["git"]["tool_versions"]["text"]),
            digest: digest.to_string(),
        }),
        tool_check: parse_tool_check(&v["tool_check"]),
        setup_build: v["setup_build"]
            .as_str()
            .zip(v["build_tools"].as_str())
            .filter(|(digest, pins)| digest.len() == 64 && digest.bytes().all(|b| b.is_ascii_hexdigit()) && !pins.is_empty())
            .map(|(digest, pins)| (digest.to_string(), pins.to_string())),
        // Every language coop recognized; a coop from before it listed them names its stacks.
        stacks: Some(strings(&v["detected"]["languages"])).filter(|l| !l.is_empty()).unwrap_or_else(|| strings(&v["detected"]["stacks"])),
        tool_versions: v["detected"]["tool_versions"].as_bool().unwrap_or(false),
        tools_question: v["questions"]
            .as_array()
            .and_then(|q| q.iter().find(|q| q["id"] == "tools"))
            .map(|q| (text(&q["headline"]), text(&q["detail"]).replace('`', ""))),
        subprojects: strings(&v["detected"]["subprojects"]),
        agents_available: strings(&v["choices"]["agents"]["available"]),
        agents: strings(&v["choices"]["agents"]["selected"]),
        services_available: strings(&v["choices"]["services"]["available"]),
        services: strings(&v["choices"]["services"]["selected"]),
        instructions: Some(&v["choices"]["instructions"]).filter(|i| i.is_object()).map(|i| Instructions {
            available: i["available"].as_bool().unwrap_or(false),
            selected: i["selected"].as_bool().unwrap_or(false),
            reason: text(&i["reason"]),
            text: text(&i["text"]),
            update: i["replaces"].as_str().is_some_and(|old| !old.is_empty()),
        }),
        notices: v["notices"]
            .as_array()
            .map(|a| {
                a.iter()
                    .map(|n| {
                        (
                            text(&n["headline"]),
                            [text(&n["reason"]), text(&n["action"])].into_iter().filter(|s| !s.is_empty()).collect::<Vec<_>>().join(" "),
                        )
                    })
                    .collect()
            })
            .unwrap_or_default(),
        changes: v["changes"]
            .as_array()
            .map(|a| {
                a.iter()
                    .map(|c| Change {
                        path: text(&c["path"]),
                        changes: c["action"] == "change",
                        kind: text(&c["kind"]),
                        target: text(&c["target"]),
                        before: c["before"].as_str().map(String::from),
                        after: c["after"].as_str().map(String::from),
                    })
                    .collect()
            })
            .unwrap_or_default(),
        effects: v["effects"]
            .as_array()
            .map(|a| a.iter().map(|e| Effect { kind: text(&e["kind"]), detail: text(&e["detail"]) }).collect())
            .unwrap_or_default(),
        digest,
    })
}

pub fn parse_tool_check(v: &Value) -> Option<ToolCheck> {
    let tools = v["tools"].as_array()?;
    Some(ToolCheck {
        ok: v["ok"].as_bool().unwrap_or(false),
        tools: tools
            .iter()
            .map(|t| Tool {
                name: text(&t["name"]),
                state: text(&t["state"]),
                output: text(&t["output"]),
                reason: text(&t["reason"]),
                pins: strings(&t["pins"]),
                option: text(&t["option"]),
                dockerfile: text(&t["dockerfile"]),
                next: strings(&t["next"]),
            })
            .collect(),
    })
}

pub fn parse_check(v: &Value) -> Option<Check> {
    let state = v["runtime"]["state"].as_str()?;
    Some(Check {
        git_installed: v["git"]["installed"].as_bool().unwrap_or(false),
        runtime: match state {
            // Older CLIs can run commands on Apple Container without an agent broker.
            "ready" if v["runtime"]["name"].as_str() == Some("container") && v["runtime"]["filters"] != true => Runtime::Missing,
            "ready" => Runtime::Ready,
            "stopped" => Runtime::Stopped,
            _ => Runtime::Missing,
        },
        runtime_name: text(&v["runtime"]["name"]),
        runtime_target: text(&v["runtime"]["target"]),
        runtime_detail: text(&v["runtime"]["detail"]),
        network: text(&v["image"]["network"]),
        prepare: strings(&v["image"]["prepare"]),
        image_built: v["image"]["built"].as_bool(),
        rebuild: v["image"]["rebuild"].as_bool(),
        network_ready: v["image"]["network_ready"].as_bool(),
    })
}

/// Why a `--json` command failed, as coop's own headline and cause.
fn failure(v: &Value, stderr: &str) -> String {
    let e = &v["error"];
    let said: Vec<String> = [text(&e["headline"]), text(&e["cause"])].into_iter().filter(|s| !s.is_empty()).collect();
    if !said.is_empty() {
        // The rows are what to do next, such as the command that fixes the cause.
        let rows = e["rows"].as_array().into_iter().flatten().map(|r| {
            let words: Vec<String> = strings(r).into_iter().filter(|s| !s.is_empty()).collect();
            words.join(" ")
        });
        let mut out = said.join(". ").replace("..", ".");
        for row in rows.filter(|r| !r.is_empty()) {
            out.push_str(if out.ends_with('.') { " " } else { ". " });
            out.push_str(&row);
        }
        return out;
    }
    let last = stderr.lines().rev().find(|l| !l.trim().is_empty()).unwrap_or("co:op did not answer").trim();
    last.trim_start_matches('✗').trim().to_string()
}

fn init_json(dir: &str, args: &[String]) -> Result<(Value, bool), String> {
    if let Some(why) = live::damaged() {
        return Err(why);
    }
    init_json_with(&live::find("coop"), dir, args)
}

/// `init_json` with the coop to run, which a test replaces.
fn init_json_with(coop: &std::path::Path, dir: &str, args: &[String]) -> Result<(Value, bool), String> {
    let out = Command::new(coop)
        .arg("init")
        .args(args)
        .current_dir(dir)
        .env("PATH", live::child_path())
        .env("NO_COLOR", "1")
        .stdin(Stdio::null())
        .output()
        .map_err(|err| format!("Could not run coop: {err}"))?;
    let stderr = String::from_utf8_lossy(&out.stderr);
    let v: Value = serde_json::from_slice(&out.stdout).map_err(|_| failure(&Value::Null, &stderr))?;
    if v.get("error").is_some() {
        return Err(failure(&v, &stderr));
    }
    Ok((v, out.status.success()))
}

/// What setting the folder up would change. Nothing in the folder is written or run.
pub fn plan(dir: &str, choices: &Choices) -> Result<Plan, String> {
    let mut args = vec!["--plan".to_string(), "--json".into()];
    args.extend(choices.args());
    let (v, _) = init_json(dir, &args)?;
    parse_plan(&v).ok_or_else(|| "co:op printed a plan this app cannot read. Update the app.".to_string())
}

/// Whether Git, the container runtime and the image are ready.
pub fn check(dir: &str) -> Result<Check, String> {
    let (v, _) = init_json(dir, &["--check".to_string(), "--json".into()])?;
    parse_check(&v).ok_or_else(|| "co:op printed a check this app cannot read. Update the app.".to_string())
}

/// Runs each detected language's version command in the project's box, with no network. co:op
/// builds no image and changes no project file for it.
pub fn check_tools(dir: &str) -> Result<ToolCheck, String> {
    let (v, _) = init_json(dir, &["--check-tools".to_string(), "--json".into()])?;
    parse_tool_check(&v).ok_or_else(|| "co:op printed a tool check this app cannot read. Update the app.".to_string())
}

pub enum Committed {
    /// The commit holds this many setup files.
    Done(usize),
    /// The setup files changed since the plan listed them: nothing was committed.
    Stale,
}

/// Commits the setup files the plan listed under this digest, and nothing else. co:op runs no
/// commit hook for it.
pub fn commit(dir: &str, digest: &str) -> Result<Committed, String> {
    let (v, _) = init_json(dir, &["--commit", digest, "--sign", "--json"].map(String::from))?;
    if v["stale"].as_bool() == Some(true) {
        return Ok(Committed::Stale);
    }
    if v["committed"].as_bool() != Some(true) {
        return Err("co:op did not commit the setup files and gave no reason.".into());
    }
    Ok(Committed::Done(strings(&v["paths"]).len()))
}

/// Commits the project's own `.tool-versions` as shown under this digest, and nothing else. co:op
/// runs no commit hook for it, and refuses another version that is staged.
pub fn commit_tool_versions(dir: &str, digest: &str) -> Result<Committed, String> {
    if let Some(why) = live::damaged() {
        return Err(why);
    }
    commit_tool_versions_with(&live::find("coop"), dir, digest)
}

fn commit_tool_versions_with(coop: &std::path::Path, dir: &str, digest: &str) -> Result<Committed, String> {
    let args = ["--commit", digest, "--tool-versions", "--sign", "--json"].map(String::from);
    let (v, _) = init_json_with(coop, dir, &args)?;
    if v["stale"].as_bool() == Some(true) {
        return Ok(Committed::Stale);
    }
    if v["committed"].as_bool() != Some(true) || strings(&v["paths"]) != [".tool-versions"] {
        return Err("co:op did not commit .tool-versions and gave no reason.".into());
    }
    Ok(Committed::Done(1))
}

pub enum Applied {
    /// The files were written. A failed commit is reported separately.
    Done(Option<String>),
    /// The project or the choices changed since the plan: nothing was written, and this is
    /// the plan to show now.
    Stale(Box<Plan>),
    /// The changes were made, and these paths do not hold what the plan said.
    Differs(Vec<String>),
}

/// Makes the changes of the plan with this digest, and no others.
pub fn apply(dir: &str, digest: &str, choices: &Choices, commit_changes: bool) -> Result<Applied, String> {
    let mut args = vec!["--apply".to_string(), digest.to_string(), "--json".into()];
    if commit_changes {
        args.extend(["--commit-changes", "--sign"].map(String::from));
    }
    args.extend(choices.args());
    let (v, _) = init_json(dir, &args)?;
    if v["stale"].as_bool() == Some(true) {
        return parse_plan(&v["plan"])
            .map(|p| Applied::Stale(Box::new(p)))
            .ok_or_else(|| "The project changed, and co:op printed no new plan. Try again.".to_string());
    }
    if v["applied"].as_bool() != Some(true) {
        return Err("co:op did not set the project up and gave no reason.".into());
    }
    let differs = strings(&v["differences"]);
    if !differs.is_empty() {
        return Ok(Applied::Differs(differs));
    }
    Ok(Applied::Done(v["commit_error"].as_str().map(str::to_owned)))
}

/// A change as unified diff text, which the diff rows are read from. A new file is all added
/// lines; a changed file shows the lines that differ with three lines around them.
pub fn diff_text(change: &Change) -> String {
    let after: Vec<&str> = change.after.as_deref().unwrap_or_default().lines().collect();
    let before: Vec<&str> = change.before.as_deref().unwrap_or_default().lines().collect();
    let mut out = format!("diff --git a/{0} b/{0}\n", change.path);
    if !change.changes {
        out.push_str(&format!("new file mode 100644\n--- /dev/null\n+++ b/{}\n@@ -0,0 +1,{} @@\n", change.path, after.len()));
        for line in &after {
            out.push('+');
            out.push_str(line);
            out.push('\n');
        }
        return out;
    }
    out.push_str(&format!("--- a/{0}\n+++ b/{0}\n", change.path));
    // An instructions append can follow tens of thousands of short lines.
    // Keep unchanged ends out of the quadratic comparison.
    let prefix = before.iter().zip(&after).take_while(|(a, b)| a == b).count();
    // Only the three lines next to a change can appear in a hunk.
    let skipped = prefix.saturating_sub(3);
    let mut ops: Vec<_> = before[skipped..prefix].iter().map(|&l| (' ', l)).collect();
    let (before, after) = (&before[prefix..], &after[prefix..]);
    let suffix = before.iter().rev().zip(after.iter().rev()).take_while(|(a, b)| a == b).count();
    let (n, m) = (before.len() - suffix, after.len() - suffix);
    if n * m > 1_000_000 {
        // A whole replacement is still an exact diff, with bounded memory.
        ops.extend(before[..n].iter().map(|&l| ('-', l)));
        ops.extend(after[..m].iter().map(|&l| ('+', l)));
    } else {
        changed_lines(&before[..n], &after[..m], &mut ops);
    }
    ops.extend(before[n..].iter().take(3).map(|&l| (' ', l)));
    // Hunks: each changed line with up to three unchanged lines on either side.
    let keep: Vec<bool> = (0..ops.len()).map(|k| ops[k.saturating_sub(3)..(k + 4).min(ops.len())].iter().any(|o| o.0 != ' ')).collect();
    let (mut old, mut new) = (skipped + 1, skipped + 1);
    let mut k = 0;
    while k < ops.len() {
        if !keep[k] {
            old += 1;
            new += 1;
            k += 1;
            continue;
        }
        let end = (k..ops.len()).find(|&e| !keep[e]).unwrap_or(ops.len());
        let olds = ops[k..end].iter().filter(|o| o.0 != '+').count();
        let news = ops[k..end].iter().filter(|o| o.0 != '-').count();
        out.push_str(&format!("@@ -{old},{olds} +{new},{news} @@\n"));
        for (sign, line) in &ops[k..end] {
            out.push(*sign);
            out.push_str(line);
            out.push('\n');
            if *sign != '+' {
                old += 1;
            }
            if *sign != '-' {
                new += 1;
            }
        }
        k = end;
    }
    out
}

fn changed_lines<'a>(before: &[&'a str], after: &[&'a str], ops: &mut Vec<(char, &'a str)>) {
    let (n, m) = (before.len(), after.len());
    let mut table = vec![vec![0u32; m + 1]; n + 1];
    for i in (0..n).rev() {
        for j in (0..m).rev() {
            table[i][j] = if before[i] == after[j] { table[i + 1][j + 1] + 1 } else { table[i + 1][j].max(table[i][j + 1]) };
        }
    }
    let (mut i, mut j) = (0, 0);
    while i < n || j < m {
        if i < n && j < m && before[i] == after[j] {
            ops.push((' ', before[i]));
            i += 1;
            j += 1;
        } else if j < m && (i == n || table[i][j + 1] > table[i + 1][j]) {
            ops.push(('+', after[j]));
            j += 1;
        } else {
            ops.push(('-', before[i]));
            i += 1;
        }
    }
}

/// One tool of the check as a sentence: what the box has, or what adds it. The commands coop
/// names for it are never in the sentence: the line's buttons run them (`next_actions`).
pub fn tool_line(t: &Tool) -> String {
    match t.state.as_str() {
        "found" => format!("{}: {}", t.name, if t.output.is_empty() { "found" } else { &t.output }),
        "missing" if t.option == "--pin-tools" => {
            format!("{}: missing. Fix missing tools adds {} to .tool-versions and rebuilds the sandbox.", t.name, list(&t.pins))
        }
        "missing" if !t.dockerfile.is_empty() => format!("{}: missing. Add it to {}, then build the sandbox again.", t.name, t.dockerfile),
        "missing" if t.reason.contains("COOP_IMAGE") => {
            format!("{}: missing. {} Update the custom image or select one that has this tool.", t.name, t.reason)
        }
        "missing" if t.pins.iter().any(|p| p.contains("<version>")) => {
            format!("{}: missing. Choose a version for {} in .tool-versions, then check again.", t.name, list(&t.pins))
        }
        "missing" if !t.reason.is_empty() => format!("{}: missing. {}", t.name, t.reason),
        "missing" => format!("{}: missing.", t.name),
        "failed" => format!("{}: the version command failed. {}", t.name, if t.reason.is_empty() { &t.output } else { &t.reason }),
        _ => format!("{}: not checked. {}", t.name, t.reason).trim_end().to_string(),
    }
}

/// The buttons for what coop names next for the tools a check did not find, in the order the
/// tools are listed. A missing tool coop can pin has Fix missing tools instead. One Run the fix
/// runs every tool's other commands.
pub fn next_for(tools: &[Tool]) -> Vec<NextAction> {
    let mut next: Vec<NextAction> = Vec::new();
    for tool in tools.iter().filter(|t| t.state != "found" && !(t.state == "missing" && t.option == "--pin-tools")) {
        for action in next_actions(&tool.next) {
            if let (NextAction::Run(steps), Some(NextAction::Run(all))) = (&action, next.iter_mut().find(|a| matches!(a, NextAction::Run(_)))) {
                for step in steps {
                    if !all.contains(step) {
                        all.push(step.clone());
                    }
                }
                continue;
            }
            if !next.contains(&action) {
                next.push(action);
            }
        }
    }
    next
}

/// What a button on a setup line does for the commands coop names under `next`.
#[derive(Clone, Debug, PartialEq)]
pub enum NextAction {
    /// `coop build …`: the page's own build of the project's sandbox.
    Build,
    /// `coop init --check-tools`: the line's Check again.
    CheckTools,
    /// `container system start`: Start Apple Container.
    StartApple,
    /// Commands the app has no button of its own for: run one after another in a tab of the
    /// app, each as its own argument list.
    Run(Vec<Vec<String>>),
}

/// The buttons for coop's `next` commands. Commands the page has a button for map to it, but only
/// when every command does: a list with any other command runs whole and in order, so a build
/// never starts before the step it follows. A command written for a shell (a redirect, a pipe, a
/// variable or a placeholder such as `<version>`) is never run: then nothing is offered. Run the
/// fix starts only `coop` and `git`, named exactly: a row could one day carry a word from the
/// project's files, which an agent in the box can write, and the host must not run it.
pub fn next_actions(next: &[String]) -> Vec<NextAction> {
    let mut steps = Vec::new();
    for command in next {
        let Some(parts) = command_steps(command) else { return Vec::new() };
        steps.extend(parts);
    }
    let known = |argv: &[String]| match argv.iter().map(String::as_str).collect::<Vec<_>>().as_slice() {
        ["coop", "build", ..] => Some(NextAction::Build),
        ["coop", "init", "--check-tools", ..] => Some(NextAction::CheckTools),
        ["container", "system", "start"] => Some(NextAction::StartApple),
        _ => None,
    };
    let mapped: Option<Vec<NextAction>> = steps.iter().map(|s| known(s)).collect();
    match mapped {
        Some(mut actions) => {
            actions.dedup();
            actions
        }
        None if steps.iter().all(|s| matches!(s.first().map(String::as_str), Some("coop" | "git"))) => vec![NextAction::Run(steps)],
        None => Vec::new(),
    }
}

/// One command as coop prints it, split into argument lists at `&&`. Quotes group words; any
/// other character a shell reads makes it `None`.
fn command_steps(command: &str) -> Option<Vec<Vec<String>>> {
    let (mut steps, mut argv, mut word, mut quoted) = (Vec::new(), Vec::new(), String::new(), false);
    let mut chars = command.trim().chars().peekable();
    while let Some(c) = chars.next() {
        match c {
            '"' | '\'' => {
                quoted = true;
                loop {
                    match chars.next() {
                        Some(q) if q == c => break,
                        Some('$' | '`' | '\\') if c == '"' => return None,
                        // A placeholder such as <version> is for a person to fill in.
                        Some('<' | '>') => return None,
                        Some(q) => word.push(q),
                        None => return None,
                    }
                }
            }
            '&' if chars.peek() == Some(&'&') => {
                chars.next();
                if !word.is_empty() || quoted {
                    argv.push(std::mem::take(&mut word));
                }
                quoted = false;
                if argv.is_empty() {
                    return None;
                }
                steps.push(std::mem::take(&mut argv));
            }
            '|' | ';' | '<' | '>' | '$' | '`' | '&' | '\\' | '(' | ')' | '*' | '?' | '~' | '#' | '\n' => return None,
            c if c.is_whitespace() => {
                if !word.is_empty() || quoted {
                    argv.push(std::mem::take(&mut word));
                }
                quoted = false;
            }
            c => word.push(c),
        }
    }
    if !word.is_empty() || quoted {
        argv.push(word);
    }
    if argv.is_empty() {
        return None;
    }
    steps.push(argv);
    Some(steps)
}

/// The sentence under the page's title: what coop found, from files that are there.
pub fn found(plan: &Plan) -> String {
    // Nothing recognized: "co:op found a project" says nothing, so the page says nothing.
    if plan.stacks.is_empty() && plan.subprojects.is_empty() {
        return String::new();
    }
    let stack = match plan.stacks.as_slice() {
        [] => "a project".to_string(),
        [one] => format!("{} project", article(&stack_name(one))),
        many => format!("a project with {}", list(&many.iter().map(|s| stack_name(s)).collect::<Vec<_>>())),
    };
    let mut said = format!("co:op found {stack}");
    if !plan.subprojects.is_empty() {
        said.push_str(&format!(" with {} subproject{}", plan.subprojects.len(), if plan.subprojects.len() == 1 { "" } else { "s" }));
    }
    said.push('.');
    said
}

fn stack_name(lang: &str) -> String {
    match lang {
        "go" => "Go".into(),
        "rust" => "Rust".into(),
        "elixir" => "Elixir".into(),
        "terraform" => "Terraform".into(),
        "node" | "javascript" => "JavaScript".into(),
        "typescript" => "TypeScript".into(),
        "python" => "Python".into(),
        "ruby" => "Ruby".into(),
        "java" => "Java".into(),
        "php" => "PHP".into(),
        "dotnet" => ".NET".into(),
        other => other.to_string(),
    }
}

fn article(noun: &str) -> String {
    let an = noun.chars().next().is_some_and(|c| "AEIOUaeiou".contains(c));
    format!("{} {noun}", if an { "an" } else { "a" })
}

pub fn list(items: &[String]) -> String {
    match items {
        [] => String::new(),
        [one] => one.clone(),
        [a, b] => format!("{a} and {b}"),
        [rest @ .., last] => format!("{} and {last}", rest.join(", ")),
    }
}

/// Like `list`, for a line that could name every project: past three it counts the rest, so a
/// toast stays a sentence.
pub fn list_few(items: &[String]) -> String {
    match items {
        [a, b, c, rest @ ..] if !rest.is_empty() => format!("{a}, {b}, {c} and {} more", rest.len()),
        _ => list(items),
    }
}

/// An agent's name as its maker writes it.
pub fn agent_name(agent: &str) -> String {
    match agent {
        "claude" => "Claude".into(),
        "codex" => "Codex".into(),
        "grok" => "Grok".into(),
        "antigravity" => "Antigravity".into(),
        other => other.to_string(),
    }
}

/// The app that runs containers on this Mac, when one is installed: its name and how to
/// open it. co:op works with any Docker engine; these two are the ones with an app to start.
pub fn runtime_app() -> Option<(&'static str, &'static str)> {
    [("OrbStack", "/Applications/OrbStack.app"), ("Docker Desktop", "/Applications/Docker.app")]
        .into_iter()
        .find(|(_, path)| std::path::Path::new(path).is_dir())
}

/// How far an image build is, from what Docker printed: the step it reached and how many the
/// longest stage has. Docker names each step as `#7 [stage-1  3/21] RUN …`.
pub fn build_step(lines: &[String], from: (u32, u32)) -> (u32, u32) {
    lines.iter().filter_map(|line| step_of(line)).fold(from, |best, (n, of)| match of.cmp(&best.1) {
        std::cmp::Ordering::Greater => (n, of),
        std::cmp::Ordering::Equal => (n.max(best.0), of),
        std::cmp::Ordering::Less => best,
    })
}

fn step_of(line: &str) -> Option<(u32, u32)> {
    let open = line.strip_prefix('#')?.find('[')? + 2;
    let close = line[open..].find(']')? + open;
    let (n, of) = line[open..close].split_whitespace().last()?.split_once('/')?;
    let (n, of): (u32, u32) = (n.parse().ok()?, of.parse().ok()?);
    (of > 0 && n <= of).then_some((n, of))
}

/// The external agent may have no co:op skill, internet access or CLI on PATH.
pub fn agent_prompt(dir: &str, choices: &Choices) -> String {
    let coop = live::find("coop");
    let executable = coop.to_string_lossy();
    setup_prompt(dir, if coop.is_absolute() { &executable } else { "coop" }, choices)
}

// The product skill and desktop share the entire setup procedure. Only its
// two command lines need the local executable and the setup page's choices.
const SETUP_GUIDE: &str = include_str!("../../skills/coop/references/setup.md");

fn setup_prompt(dir: &str, executable: &str, choices: &Choices) -> String {
    let project = Value::String(dir.to_string());
    let mut prompt = format!(
        "Use the guide below to prepare my project for co:op. Stop once, at the proposal, for my review. After I approve it, finish the whole setup.\nProject folder (JSON string)\n{project}\n\n"
    );
    let cli = crate::model::shell_quote(executable);
    let options = choices.args();
    for line in SETUP_GUIDE.lines() {
        if let Some(args) = line.strip_prefix("coop init ") {
            prompt.push_str(&format!("{cli} init {args}"));
            for arg in &options {
                prompt.push(' ');
                prompt.push_str(&crate::model::shell_quote(arg));
            }
        } else {
            prompt.push_str(line);
        }
        prompt.push('\n');
    }
    prompt
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn counts_say_one_thing_and_many_things() {
        assert_eq!(count(1, "site"), "1 site");
        assert_eq!(count(2, "site"), "2 sites");
        assert_eq!(count(0, "site"), "0 sites");
        assert_eq!(count(1, "try"), "1 try");
        assert_eq!(count(13, "try"), "13 tries");
        assert_eq!(count(3, "day"), "3 days");
        assert_eq!(count(2, "box"), "2 boxes");
        assert_eq!(count(2, "editor session"), "2 editor sessions");
        assert_eq!(noun(1, "site"), "site");
        assert_eq!(noun(1_307, "try"), "tries");
    }

    fn sample() -> Value {
        json!({
            "version": 1, "root": "/work/atlas", "initialized": false, "ready": true,
            "git": {"repository": true, "init": false},
            "detected": {"stacks": ["go", "rust"], "tool_versions": true, "subprojects": ["web"]},
            "choices": {"agents": {"available": ["claude", "codex"], "selected": ["claude"]}, "services": {"available": ["postgres", "redis"], "selected": []}},
            "questions": [
                {"id": "tools", "headline": "Agents cannot build Go", "detail": "co:op can add `golang 1.27.0`.", "option": "--pin-tools"}
            ],
            "notices": [{"headline": "co:op kept your AGENTS.md", "reason": "It already existed.", "action": "Move it aside."}],
            "changes": [
                {"path": ".agent", "action": "create", "kind": "folder"},
                {"path": ".gitignore", "action": "change", "kind": "file", "mode": "0644", "before": "bin/\n", "after": "bin/\n\n# coop\n.agent/tasks/\n"},
                {"path": "CLAUDE.md", "action": "create", "kind": "link", "target": "AGENTS.md"},
                {"path": "AGENTS.md", "action": "create", "kind": "file", "mode": "0644", "after": "# Agents\nline two\n"}
            ],
            "effects": [{"kind": "git_config", "detail": "Set core.hooksPath"}],
            "digest": "abc"
        })
    }

    /// The offer is read only when coop sends it, with the reason it gives when it will not edit.
    #[test]
    fn the_offer_to_add_instructions_is_read_from_the_choices() {
        assert_eq!(parse_plan(&sample()).unwrap().instructions, None);
        let mut v = sample();
        v["choices"]["instructions"] =
            json!({"path": "AGENTS.md", "available": true, "selected": false, "option": "--add-instructions", "text": "<!-- start -->\n"});
        let offer = parse_plan(&v).unwrap().instructions.unwrap();
        assert!(!offer.update);
        v["choices"]["instructions"]["replaces"] = json!("<!-- old -->");
        assert!(parse_plan(&v).unwrap().instructions.unwrap().update);
        v["choices"]["instructions"].as_object_mut().unwrap().remove("replaces");
        assert_eq!((offer.available, offer.selected, offer.reason.as_str(), offer.text.as_str()), (true, false, "", "<!-- start -->\n"));
        v["choices"]["instructions"] =
            json!({"path": "AGENTS.md", "available": false, "selected": false, "reason": "AGENTS.md is a link.", "text": "t"});
        let refused = parse_plan(&v).unwrap().instructions.unwrap();
        assert_eq!((refused.available, refused.reason.as_str()), (false, "AGENTS.md is a link."));
    }

    #[test]
    fn the_review_groups_files_by_what_they_are_for() {
        let file = |path: &str| Change { path: path.into(), kind: "file".into(), ..Default::default() };
        let of = |path: &str| Purpose::of(&file(path));
        assert_eq!(of("AGENTS.md"), Purpose::Instructions);
        assert_eq!(of(".agent/skills/work/SKILL.md"), Purpose::Instructions);
        assert_eq!(of(".agent/claude/settings.json"), Purpose::Instructions);
        assert_eq!(Purpose::of(&Change { path: "CLAUDE.md".into(), kind: "link".into(), ..Default::default() }), Purpose::Instructions);
        assert_eq!(of(".githooks/pre-commit"), Purpose::Check);
        assert_eq!(of(".agent/claude/hooks/commit-gate.sh"), Purpose::Check);
        assert_eq!(of(".agent/tasks/README.md"), Purpose::Tasks);
        assert_eq!(of(".tool-versions"), Purpose::Sandbox);
        assert_eq!(of(".agent/Dockerfile"), Purpose::Sandbox);
        assert_eq!(of(".agent/loop.yaml"), Purpose::Settings);
        assert_eq!(of(".gitignore"), Purpose::Settings);
        let mut plan = parse_plan(&sample()).unwrap();
        let groups: Vec<(Purpose, usize)> = plan.groups().iter().map(|(p, f)| (*p, f.len())).collect();
        assert_eq!(groups, [(Purpose::Instructions, 2), (Purpose::Settings, 1)], "in a fixed order, with no empty group");
        assert_eq!(plan.summary(), "co:op adds instructions for your agents and its own settings. Your other files stay as they are.");
        plan.agents = vec!["claude".into()];
        assert_eq!(Purpose::Instructions.title(plan.agents.len()), "Instructions and skills for 1 agent");
        assert_eq!(Purpose::Instructions.title(4), "Instructions and skills for 4 agents");
        plan.changes.clear();
        assert_eq!(plan.summary(), "co:op changes no file in this project.");
    }

    #[test]
    fn an_effect_reads_as_what_it_does_and_keeps_coop_s_words() {
        let effect = |kind: &str| Effect { kind: kind.into(), detail: "Set core.hooksPath to .githooks".into() };
        assert_eq!(effect("git_config").outcome(), "Git runs the project’s checks before each commit.");
        assert_eq!(effect("settings_file").outcome(), "Adds an empty list of agent tools on this Mac.");
        assert_eq!(effect("something_new").outcome(), "Set core.hooksPath to .githooks", "a kind this app does not know is shown as coop says it");
    }

    #[test]
    fn a_short_list_names_three_and_counts_the_rest() {
        let names = |n: usize| (1..=n).map(|i| format!("p{i}")).collect::<Vec<_>>();
        assert_eq!(list_few(&names(3)), "p1, p2 and p3");
        assert_eq!(list_few(&names(4)), "p1, p2, p3 and 1 more");
        assert_eq!(list_few(&names(20)), "p1, p2, p3 and 17 more");
    }

    #[test]
    fn a_plan_is_read_with_its_changes_and_choices() {
        let plan = parse_plan(&sample()).unwrap();
        assert_eq!((plan.root.as_str(), plan.ready, plan.initialized, plan.digest.as_str()), ("/work/atlas", true, false, "abc"));
        assert_eq!(plan.files().map(|c| c.path.as_str()).collect::<Vec<_>>(), [".gitignore", "CLAUDE.md", "AGENTS.md"]);
        assert!(plan.changes[1].changes && !plan.changes[3].changes);
        assert_eq!(plan.notices, [("co:op kept your AGENTS.md".to_string(), "It already existed. Move it aside.".to_string())]);
        assert_eq!(plan.effects, [Effect { kind: "git_config".into(), detail: "Set core.hooksPath".into() }]);
        assert_eq!(plan.tools_question, Some(("Agents cannot build Go".to_string(), "co:op can add golang 1.27.0.".to_string())));
        assert_eq!(found(&plan), "co:op found a project with Go and Rust with 1 subproject.");
        assert!(!plan.done());
        // A project set up before is set up whatever a newer co:op would still add to it.
        let mut again = plan.clone();
        (again.ready, again.initialized) = (true, true);
        assert!(again.set_up() && !again.done());
        again.initialized = false;
        assert!(!again.set_up());
        // An error object is not a plan.
        assert!(parse_plan(&json!({"error": {"headline": "no"}})).is_none());
    }

    #[test]
    fn a_plan_lists_the_setup_files_that_are_not_committed_and_the_last_tool_check() {
        let plan = parse_plan(&sample()).unwrap();
        assert!(plan.uncommitted.is_empty() && plan.tool_check.is_none());
        let mut v = sample();
        v["git"]["uncommitted"] = json!(["AGENTS.md", ".agent/project.yaml"]);
        v["git"]["uncommitted_digest"] = json!("abc");
        v["tool_check"] = json!({"ok": false, "tools": [
            {"name": "go", "state": "found", "output": "go version go1.27.5 linux/arm64", "next": []},
            {"name": "cargo", "state": "missing", "pins": ["rust 1.90.0"], "next": ["coop build"]},
        ]});
        let plan = parse_plan(&v).unwrap();
        assert_eq!((plan.uncommitted.len(), plan.uncommitted_digest.as_str()), (2, "abc"));
        let check = plan.tool_check.unwrap();
        assert!(!check.ok && !check.unchecked());
        assert_eq!(check.tools[1].pins, ["rust 1.90.0"]);
        let none = json!({"ok": false, "tools": [{"name": "go", "state": "unchecked", "reason": "Image x is not built."}]});
        assert!(parse_tool_check(&none).unwrap().unchecked());
    }

    #[test]
    fn only_a_missing_tool_coop_can_pin_is_fixed_by_the_app() {
        let check = parse_tool_check(&json!({"ok": false, "tools": [
            {"name": "go", "state": "found", "output": "go version go1.27.5"},
            {"name": "cargo", "state": "missing", "pins": ["rust 1.90.0"], "option": "--pin-tools"},
            {"name": "ruby", "state": "missing", "pins": ["ruby <version>"]},
            {"name": "java", "state": "missing", "dockerfile": ".agent/Dockerfile", "next": ["coop build"]},
        ]}))
        .unwrap();
        assert_eq!(check.fixable().iter().map(|t| t.name.as_str()).collect::<Vec<_>>(), ["cargo"]);
        assert!(tool_line(&check.tools[2]).contains("ruby <version>"));
        // A line names what to do in words; the commands are the line's buttons.
        let java = tool_line(&check.tools[3]);
        assert!(java.contains(".agent/Dockerfile") && !java.contains("coop build"));
        assert_eq!(next_actions(&check.tools[3].next), [NextAction::Build]);
        let custom = Tool { state: "missing".into(), reason: "COOP_IMAGE names this image.".into(), ..Tool::default() };
        assert!(tool_line(&custom).contains("Update the custom image"));
        for state in ["failed", "unchecked"] {
            let row = Tool { state: state.into(), next: vec!["coop build".into()], ..Tool::default() };
            assert!(!tool_line(&row).contains("coop build"));
        }
        // A row that is not missing is never fixed, whatever it names.
        let failed = json!({"ok": false, "tools": [{"name": "go", "state": "failed", "option": "--pin-tools"}]});
        let failed = parse_tool_check(&failed).unwrap();
        assert!(failed.fixable().is_empty());
    }

    /// Commands the page has a button for map to it; a list with any other runs whole, in order,
    /// as argument lists; one written for a shell is never run.
    #[test]
    fn next_commands_become_buttons_and_shell_text_is_never_run() {
        let next = |cmds: &[&str]| next_actions(&cmds.iter().map(|c| c.to_string()).collect::<Vec<_>>());
        let argv = |words: &[&str]| words.iter().map(|w| w.to_string()).collect::<Vec<_>>();
        assert_eq!(next(&["coop build", "coop build --egress filtered"]), [NextAction::Build]);
        assert_eq!(next(&["container system start"]), [NextAction::StartApple]);
        assert_eq!(next(&["coop init --check-tools --json"]), [NextAction::CheckTools]);
        assert_eq!(
            next(&["git add .tool-versions && git commit -m \"Add .tool-versions\" -- .tool-versions"]),
            [NextAction::Run(vec![argv(&["git", "add", ".tool-versions"]), argv(&["git", "commit", "-m", "Add .tool-versions", "--", ".tool-versions"])])]
        );
        // A known command after an unknown one runs in the same order, not on its own button.
        assert_eq!(
            next(&["coop init --stack asdf", "coop build"]),
            [NextAction::Run(vec![argv(&["coop", "init", "--stack", "asdf"]), argv(&["coop", "build"])])]
        );
        for shell in ["echo \"rust 1.90.0\" >> .tool-versions", "echo \"ruby <version>\"", "a | b", "a; b", "echo $HOME", "rm -rf *", "a & b", "\"open"] {
            assert_eq!(next(&[shell, "coop build"]), [], "{shell}");
        }
        assert_eq!(next(&[]), []);
        assert_eq!(next(&["  "]), []);
        assert_eq!(next(&["&& coop build"]), []);
        // Run the fix starts coop and git only, named exactly; the commands coop prints today pass.
        assert_eq!(next(&["coop init --stack asdf"]), [NextAction::Run(vec![argv(&["coop", "init", "--stack", "asdf"])])]);
        assert_eq!(next(&["git add -f .tool-versions"]), [NextAction::Run(vec![argv(&["git", "add", "-f", ".tool-versions"])])]);
        for other in ["sh -c x", "/tmp/coop build", "coop-x build", "env coop build", "./git add .", "COOP build"] {
            assert_eq!(next(&[other]), [], "{other}");
            assert_eq!(next(&["coop init --stack asdf", other]), [], "{other}");
        }
    }

    #[test]
    fn a_plan_says_when_no_task_can_run_in_a_shallow_clone() {
        assert!(!parse_plan(&sample()).unwrap().history_unreadable);
        let mut shallow = sample();
        shallow["git"] = json!({"repository": true, "init": false, "history_unreadable": true});
        let plan = parse_plan(&shallow).unwrap();
        assert!(plan.git_repository && plan.history_unreadable && plan.offers_fetch());
    }

    #[test]
    fn a_shallow_fork_names_its_checkout_and_offers_no_fetch() {
        let mut fork = sample();
        fork["git"] = json!({"repository": true, "init": false, "history_unreadable": true});
        fork["fork"] = json!({"name": "api", "checkout": "/Users/me/atlas"});
        let plan = parse_plan(&fork).unwrap();
        assert_eq!(plan.fork, Some(("api".into(), "/Users/me/atlas".into())));
        assert!(plan.history_unreadable && !plan.offers_fetch());
    }

    #[test]
    fn a_new_file_is_all_added_lines_and_a_changed_one_shows_only_what_differs() {
        let plan = parse_plan(&sample()).unwrap();
        let new = diff_text(&plan.changes[3]);
        assert!(new.contains("@@ -0,0 +1,2 @@\n+# Agents\n+line two\n"), "{new}");
        let changed = diff_text(&plan.changes[1]);
        assert!(changed.contains("@@ -1,1 +1,4 @@\n bin/\n+\n+# coop\n+.agent/tasks/\n"), "{changed}");
        let rows = crate::model::parse_diff(&changed, 1000);
        assert_eq!((rows.added, rows.removed), (3, 0));
        // A change in the middle of a long file keeps three lines around it.
        let before: String = (1..=20).map(|n| format!("line {n}\n")).collect();
        let after = before.replace("line 10\n", "line ten\n");
        let middle = diff_text(&Change {
            path: "f".into(),
            changes: true,
            kind: "file".into(),
            before: Some(before),
            after: Some(after),
            ..Default::default()
        });
        assert!(
            middle.contains("@@ -7,7 +7,7 @@\n line 7\n line 8\n line 9\n-line 10\n+line ten\n line 11\n line 12\n line 13\n"),
            "{middle}"
        );
    }

    #[test]
    fn a_check_names_the_runtime_state() {
        let check = parse_check(&json!({"git": {"installed": true, "repository": true}, "runtime": {"name": "docker", "state": "stopped", "detail": "Docker is installed, and it is not running."}, "image": {"network": "filtered", "prepare": ["coop", "net", "setup"]}})).unwrap();
        assert_eq!((check.runtime, check.git_installed, check.image_built), (Runtime::Stopped, true, None));
        assert_eq!(check.prepare, ["coop", "net", "setup"]);
        assert!(parse_check(&json!({"error": {}})).is_none());
        // Require an explicit agent-capable CLI on Apple Container.
        let apple =
            parse_check(&json!({"git": {"installed": true}, "runtime": {"name": "container", "state": "ready"}, "image": {}})).unwrap();
        assert_eq!(apple.runtime, Runtime::Missing);
        let current =
            parse_check(&json!({"runtime": {"name": "container", "state": "ready", "filters": true}, "image": {"rebuild": false}}))
                .unwrap();
        assert_eq!(current.runtime, Runtime::Ready);
        assert_eq!(current.network_ready, None);
        let base_only = parse_check(
            &json!({"runtime":{"name":"container","state":"ready","filters":true},"image":{"rebuild":false,"network_ready":false}}),
        )
        .unwrap();
        assert_eq!(base_only.network_ready, Some(false));
        let ready = parse_check(&json!({"runtime": {"name": "docker", "state": "ready"}, "image": {"rebuild": true}})).unwrap();
        assert_eq!((ready.rebuild, check.rebuild), (Some(true), None));
    }

    #[test]
    fn a_build_is_as_far_as_the_longest_stage_got() {
        let lines: Vec<String> = [
            "#1 [internal] load build definition from Dockerfile",
            "#4 [build 1/3] FROM docker.io/library/golang:1.27.5-bookworm@sha256:d428",
            "#5 [stage-1  1/21] FROM docker.io/library/node:26-trixie-slim@sha256:d1bc",
            "#5 sha256:9a5baa01 446B / 446B 0.3s done",
            "#6 [build 3/3] RUN go build ./...",
            "#9 [stage-1  4/21] RUN apt-get update",
            "#8 [stage-1  2/21] COPY a b",
            "a line with [9/9] that Docker did not number",
        ]
        .iter()
        .map(|l| l.to_string())
        .collect();
        assert_eq!(build_step(&lines, (0, 0)), (4, 21));
        assert_eq!(build_step(&lines[..2], (0, 0)), (1, 3));
        assert_eq!(build_step(&[], (4, 21)), (4, 21));
    }

    #[test]
    fn choices_become_the_options_coop_takes() {
        assert!(Choices::default().args().is_empty());
        let c = Choices {
            agents: Some(vec!["claude".into(), "codex".into()]),
            services: vec!["postgres".into()],
            git_init: true,
            pin_tools: true,
            add_instructions: true,
        };
        assert_eq!(c.args(), ["--agents", "claude,codex", "--services", "postgres", "--git-init", "--pin-tools", "--add-instructions"]);
        // An empty agent list is left to coop, which refuses an empty --agents value.
        assert!(Choices { agents: Some(Vec::new()), ..Default::default() }.args().is_empty());
    }

    #[test]
    fn setup_prompt_preserves_target_and_options_without_requiring_an_installed_skill() {
        let dir = "/work/a project\nwith a \"quote\" and $USER";
        let choices = Choices {
            agents: Some(vec!["claude".into(), "codex".into()]),
            services: vec!["postgres".into(), "redis".into()],
            git_init: true,
            pin_tools: true,
            add_instructions: true,
        };
        let prompt = setup_prompt(dir, "/Apps/Pat's Coop/coop", &choices); // name: a folder path
        let folder: String = serde_json::from_str(prompt.lines().nth(2).unwrap()).unwrap();
        assert_eq!(folder, dir);
        let commands =
            |text: &str| text.split("```sh\n").skip(1).map(|block| block.split_once("\n```").unwrap().0.to_string()).collect::<Vec<_>>();
        let executable = r"'/Apps/Pat'\''s Coop/coop'"; // name: a folder path
        let options = choices.args().join(" ");
        assert_eq!(
            commands(&prompt),
            [format!("{executable} init --plan --json {options}"), format!("{executable} init --apply REVIEWED_DIGEST --json {options}")]
        );
        let defaults = setup_prompt("/work", "coop", &Choices::default());
        assert_eq!(commands(&defaults), ["coop init --plan --json", "coop init --apply REVIEWED_DIGEST --json"]);
        assert!(defaults.trim_end().ends_with(SETUP_GUIDE.trim_end()));
    }

    /// A fake coop that answers `init --commit <digest> --tool-versions --sign --json` with `answer`,
    /// and records the arguments it was given.
    fn fake_coop(name: &str, answer: &str, status: i32) -> (std::path::PathBuf, std::path::PathBuf) {
        use std::os::unix::fs::PermissionsExt;
        let dir = std::env::temp_dir().join(format!("coop-gui-setup-{name}-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        std::fs::write(dir.join("answer.json"), answer).unwrap();
        let script = format!("#!/bin/sh\nd=$(dirname \"$0\")\necho \"$*\" > \"$d/args\"\ncat \"$d/answer.json\"\nexit {status}\n");
        let program = dir.join("coop");
        std::fs::write(&program, script).unwrap();
        std::fs::set_permissions(&program, std::fs::Permissions::from_mode(0o755)).unwrap();
        (dir, program)
    }

    #[test]
    fn a_plan_carries_the_tool_versions_a_fork_needs_committed() {
        assert_eq!(parse_plan(&sample()).unwrap().uncommitted_tool_versions, None);
        let mut v = sample();
        v["git"]["tool_versions"] = json!({"path": ".tool-versions", "text": "golang 1.27.5\n", "digest": "d1"});
        let shown = parse_plan(&v).unwrap().uncommitted_tool_versions.unwrap();
        assert_eq!((shown.text.as_str(), shown.digest.as_str()), ("golang 1.27.5\n", "d1"));
    }

    #[test]
    fn committing_tool_versions_sends_the_digest_and_reads_every_answer() {
        let (dir, coop) = fake_coop("tv-done", r#"{"committed": true, "paths": [".tool-versions"], "hooks_run": false}"#, 0);
        let folder = dir.to_str().unwrap();
        assert!(matches!(commit_tool_versions_with(&coop, folder, "d1"), Ok(Committed::Done(1))));
        let args = std::fs::read_to_string(dir.join("args")).unwrap();
        assert_eq!(args.trim(), "init --commit d1 --tool-versions --sign --json");
        let (dir, coop) = fake_coop("tv-stale", r#"{"committed": false, "stale": true, "paths": []}"#, 1);
        assert!(matches!(commit_tool_versions_with(&coop, dir.to_str().unwrap(), "d1"), Ok(Committed::Stale)));
        // A refusal is coop's own words, with what to do next.
        let refused = r#"{"error": {"headline": "Could not commit .tool-versions", "cause": "Another version of .tool-versions is staged.",
            "rows": [["", "Stage the file as it is: git add .tool-versions"], ["", "No files were changed."]], "exit_code": 1}}"#;
        let (dir, coop) = fake_coop("tv-refused", refused, 1);
        let Err(why) = commit_tool_versions_with(&coop, dir.to_str().unwrap(), "d1") else { panic!("a refusal was read as a commit") };
        assert_eq!(
            why,
            "Could not commit .tool-versions. Another version of .tool-versions is staged. \
             Stage the file as it is: git add .tool-versions. No files were changed."
        );
        // A commit of anything else is not taken for this one.
        let (dir, coop) = fake_coop("tv-other", r#"{"committed": true, "paths": ["AGENTS.md"]}"#, 0);
        assert!(commit_tool_versions_with(&coop, dir.to_str().unwrap(), "d1").is_err());
    }

    #[test]
    fn a_failure_is_coops_own_words() {
        assert_eq!(
            failure(&json!({"error": {"headline": "Could not read .tool-versions", "cause": "It is a folder."}}), ""),
            "Could not read .tool-versions. It is a folder."
        );
        assert_eq!(failure(&Value::Null, "\n✗ This folder is your home folder\n\n"), "This folder is your home folder");
    }
}
