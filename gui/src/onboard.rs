//! The first launch and a new project's setup: opening a folder, the checks before an agent can
//! run in it, the preview of what setup writes, and the simulated project a person can try
//! first. `setup.rs` asks coop; this file is what the window does with the answers.
use std::sync::Arc;
use std::sync::atomic::Ordering;
use std::time::Duration;

use gpui::{AppContext, ClipboardItem, Context, Window};

use crate::live;
use crate::model::{self, World};
use crate::setup::{self, Applied, Check, Choices, Plan, Runtime};
use crate::ui::{Console, Mode, Page, Shell};

/// One project being set up. Nothing here is saved: opening the folder again starts from what
/// the folder holds then.
pub struct Setup {
    /// The project folder, as coop names it.
    pub dir: String,
    pub name: String,
    pub choices: Choices,
    pub plan: Option<Plan>,
    /// The project had no co:op files when this page opened: finishing files its setup task.
    pub fresh: bool,
    pub plan_error: Option<String>,
    pub planning: bool,
    pub check: Option<Check>,
    /// The file list and the diff are open.
    pub reviewing: bool,
    /// Review the files was pressed and the page has not moved to the list yet: the first
    /// frame that lays the list out moves it there and clears this (`views::setup::files_reveal`).
    /// Shared with that frame's paint step, which cannot reach the page's state.
    pub reveal_files: std::rc::Rc<std::cell::Cell<bool>>,
    /// The file whose content is shown, by its path in the plan.
    pub open_file: Option<String>,
    /// The groups of files unfolded by a press, besides the one holding the open file.
    pub unfolded: std::collections::BTreeSet<setup::Purpose>,
    /// When the setup prompt was copied: its link says Copied for a moment.
    pub prompt_copied: Option<std::time::Instant>,
    /// What the person wants to build, typed in New project: New task opens with it after setup.
    pub idea: Option<String>,
    pub applying: bool,
    /// Why the last attempt to write the files did not finish.
    /// What went wrong with the last write: a title and a sentence.
    pub apply_error: Option<(&'static str, String)>,
    /// Why coop could not say whether Git and the runtime are ready.
    pub check_error: Option<String>,
    /// The commit of the setup files is being made.
    pub committing: bool,
    /// Why the last commit of the setup files was not made.
    pub commit_error: Option<String>,
    /// The tool check this page ran, which a later build makes out of date.
    pub tool_check: Option<setup::ToolCheck>,
    pub checking_tools: bool,
    /// Why the last tool check gave no answer.
    pub tools_error: Option<String>,
    /// The sign-in running in the console, with the agent it signs in to.
    pub login: Option<(String, Arc<Console>)>,
    /// The command preparing the sandbox.
    pub prepare: Option<Arc<Console>>,
    /// The words of the command `prepare` runs or ran last, and of the one that finished well
    /// here. A plan that changes afterwards asks for another command, and then this one built
    /// something else.
    pub prepare_cmd: Vec<String>,
    /// Single-use approval from this page's successful write. Never restored on reopen.
    pub reviewed_build: Option<String>,
    tool_generation: u64,
    pub built: Option<Vec<String>>,
    /// The images of a project with no Dockerfile of its own were all there at the last check.
    pub images_ready: bool,
    /// A build ended well and coop has not been asked since: the line says it is checking.
    pub confirming: bool,
    /// The preparation the last check asked for. When it changes, the page may start it again.
    prepare_seen: Vec<String>,
    pub prepare_failed: bool,
    /// The person stopped the preparation (or the rebuild of a tool fix): its line says so.
    pub prepare_stopped: bool,
    /// When `prepare` started, for the time its line shows.
    pub prepare_at: Option<std::time::Instant>,
    /// The page started the preparation by itself once: after that it is the person's to start.
    pub prepare_started: bool,
    /// The build of the box image every agent starts from, which the page starts by itself.
    pub base: Option<Arc<Console>>,
    pub base_failed: bool,
    /// The person stopped that build: its line says so.
    pub base_stopped: bool,
    /// When `base` started, for the time its line shows.
    pub base_at: Option<std::time::Instant>,
    /// The page started that build once: after that it is the person's to start again.
    pub base_started: bool,
    /// What `base` runs now or ran last: the box image's build, then the images and checks a
    /// sign-in and a filtered run need (`coop net setup`).
    pub base_network: bool,
    /// The step that build reached, and how many of its lines were read for it.
    base_step: std::cell::Cell<(usize, (u32, u32))>,
    /// The open file's rows, kept for the plan and file they were read from.
    rows: std::cell::RefCell<Option<(String, Arc<Vec<crate::model::DiffRow>>)>>,
    /// Where the open file's content is scrolled to.
    pub scroll: gpui::UniformListScrollHandle,
    /// A screenshot or test asked for the look of a Mac with no account signed in.
    pub staged_signed_out: bool,
    /// co:op's instructions for AGENTS.md, shown for reading and not chosen: the plan's files
    /// stay as they are until the person accepts the change.
    pub instructions_preview: Option<Proposal>,
    /// The AGENTS.md change the person accepted. A plan that would write anything else to the file
    /// takes the choice back, so only what was read is ever written.
    pub accepted_instructions: Option<setup::Change>,
    /// Why an accepted change to AGENTS.md was taken back, or a preview was read again.
    pub instructions_note: Option<String>,
    /// The repair of tools the box lacks, from its preview to the check after the rebuild.
    pub fix: Option<ToolFix>,
    /// The step the project sandbox's build reached, and how many of its lines were read for it.
    prepare_step: std::cell::Cell<(usize, (u32, u32))>,
    /// The project's own .tool-versions as shown for its commit: the commit is of this digest only.
    pub tool_versions_preview: Option<setup::ToolVersions>,
    pub committing_tool_versions: bool,
    pub tool_versions_scroll: gpui::UniformListScrollHandle,
    /// Why the last commit of .tool-versions was not made, or its preview closed.
    pub tool_versions_error: Option<String>,
    /// Counts plans asked for, so an answer to an older question is dropped.
    asked: u64,
    /// Counts the plans asked for beside the page's own, a preview's, so a new one drops an older
    /// answer and never the page's plan.
    previews: u64,
    /// Told apart from another setup opened later for the same folder.
    opened: u64,
}

/// Captured by the button that was actually drawn, including the selected build destination.
#[derive(PartialEq, Debug)]
pub struct SetupReview {
    digest: String,
    pub build: Option<String>,
}

/// A change shown for reading before it is chosen: the plan coop gives for these choices, kept
/// apart from the plan the page writes.
pub struct Proposal {
    pub choices: Choices,
    pub plan: Option<Plan>,
    pub error: Option<String>,
    /// The proposed file as diff rows, read once when the plan arrives.
    pub rows: Arc<Vec<crate::model::DiffRow>>,
    pub scroll: gpui::UniformListScrollHandle,
    /// Told apart from a later preview, so an older answer is dropped.
    asked: u64,
}

impl Proposal {
    fn new(choices: Choices, asked: u64) -> Proposal {
        Proposal { choices, plan: None, error: None, rows: Arc::default(), scroll: gpui::UniformListScrollHandle::new(), asked }
    }

    /// The AGENTS.md change of the proposed plan.
    pub fn change(&self) -> Option<&setup::Change> {
        self.plan.as_ref().and_then(instructions_change).filter(|c| c.changes && !self.incomplete())
    }

    pub fn incomplete(&self) -> bool {
        self.plan.as_ref().and_then(instructions_change).is_some_and(|c| {
            c.changes
                && (c.before.is_none()
                    || c.after.is_none()
                    || self.rows.is_empty()
                    || self.rows.iter().any(|r| r.kind == crate::model::RowKind::Note))
        })
    }

    fn read(&mut self, plan: Plan) {
        self.rows = instructions_change(&plan)
            .filter(|c| c.changes && c.before.is_some() && c.after.is_some())
            .map(change_rows)
            .unwrap_or_default();
        self.plan = Some(plan);
    }
}

/// Where a repair of the box's missing tools is.
#[derive(Clone, Copy, PartialEq, Debug)]
pub enum FixStage {
    /// co:op works out which files change.
    Planning,
    /// The changes are on screen, waiting for the person's yes.
    Review,
    Applying,
    Building,
    /// The rebuilt box runs each tool's version command.
    Checking,
    Failed,
}

/// Adding the tools the box lacks: the plan that pins them, the build of the project's sandbox
/// after the person's yes, and the check that decides whether they are there.
pub struct ToolFix {
    pub stage: FixStage,
    /// The missing tools the fix adds, by the names the check gave them.
    pub tools: Vec<String>,
    pub choices: Choices,
    pub plan: Option<Plan>,
    /// The file whose change is shown, by its path in the plan, and its lines.
    pub open_file: Option<String>,
    /// The groups of files unfolded by a press, besides the one holding the open file.
    pub unfolded: std::collections::BTreeSet<setup::Purpose>,
    pub rows: Arc<Vec<crate::model::DiffRow>>,
    pub scroll: gpui::UniformListScrollHandle,
    /// Why it stopped, or what to know before the yes: a title and what to do next.
    pub note: Option<(&'static str, String)>,
    /// It stopped at the build, and Try again builds again.
    pub retry_build: bool,
    /// What coop named next for the tools the check after the rebuild did not find, as the
    /// failed stage's buttons (`setup::next_actions`): the note says why, never the command.
    pub next: Vec<setup::NextAction>,
    /// A build or tool check the fix did not start is running: its result does not count, and the
    /// fix starts its own when it ends.
    pub waits: bool,
    asked: u64,
}

/// What the page does next for a fix, after a build or a tool check ended.
#[derive(Debug, PartialEq)]
pub enum FixNext {
    Nothing,
    Build,
    Check,
    /// Every tool was found: what each one's version command printed.
    Done(String),
}

impl ToolFix {
    fn new(tools: Vec<String>, choices: Choices, asked: u64) -> Self {
        let scroll = gpui::UniformListScrollHandle::new();
        let (plan, rows, note) = (None, Arc::default(), None);
        let next = Vec::new();
        let (open_file, unfolded) = (None, Default::default());
        ToolFix { stage: FixStage::Planning, tools, choices, plan, open_file, unfolded, rows, scroll, note, retry_build: false, next, waits: false, asked }
    }

    fn fail(&mut self, title: &'static str, why: impl Into<String>) {
        (self.stage, self.note, self.next) = (FixStage::Failed, Some((title, why.into())), Vec::new());
    }

    /// Shows the change of one file of the plan: the first when `path` is none.
    fn show(&mut self, path: Option<&str>) {
        let Some(plan) = &self.plan else { return };
        let Some(c) = plan.files().find(|c| path.is_none_or(|p| c.path == p)) else { return };
        (self.open_file, self.rows) = (Some(c.path.clone()), change_rows(c));
    }

    /// The box Dockerfile the plan writes, which the rebuild builds from.
    pub fn dockerfile(&self) -> Option<&str> {
        self.plan.as_ref()?.files().find(|c| c.path.ends_with("Dockerfile")).map(|c| c.path.as_str())
    }
}

/// Folds or unfolds a group of a change viewer's files. A group shows unfolded when it was
/// unfolded or holds the open file; folding it closes that file. True when the open file closed.
pub fn toggle_group(plan: &Plan, unfolded: &mut std::collections::BTreeSet<setup::Purpose>, open: &mut Option<String>, group: setup::Purpose) -> bool {
    let holds_open = open.as_ref().is_some_and(|path| plan.files().any(|c| &c.path == path && setup::Purpose::of(c) == group));
    if unfolded.contains(&group) || holds_open {
        unfolded.remove(&group);
        if holds_open {
            *open = None;
        }
        return holds_open;
    }
    unfolded.insert(group);
    false
}

/// How long the setup prompt's link says Copied.
pub const PROMPT_COPIED: Duration = Duration::from_secs(2);

/// Why a fix stopped at a build the person stopped.
const BUILD_STOPPED: &str = "You stopped the build after some files were changed.";

/// Why a fix stopped at a build that failed.
const BUILD_FAILED: &str = "The files were changed. The build’s output says why it stopped.";

/// A fix at the stage a screenshot names: the changes for a yes, a rebuild, or a failed build.
#[cfg(feature = "shots")]
fn fix_staged(plan: Plan, stage: &str) -> ToolFix {
    let mut fix = ToolFix::new(vec!["Cargo".into()], Choices { pin_tools: true, ..Choices::default() }, 0);
    fix.plan = Some(plan);
    fix.show(None);
    fix.stage = match stage {
        "tools-fix-building" => FixStage::Building,
        "tools-fix-failed" => FixStage::Failed,
        _ => FixStage::Review,
    };
    if fix.stage == FixStage::Failed {
        (fix.note, fix.retry_build) = (Some(("The sandbox was not rebuilt", BUILD_FAILED.into())), true);
    }
    fix
}

/// A change as the rows the setup page draws: a new file is all added lines, with no note above.
fn change_rows(c: &setup::Change) -> Arc<Vec<crate::model::DiffRow>> {
    let rows = crate::model::parse_diff(&setup::diff_text(c), 4000).rows;
    Arc::new(rows.iter().filter(|r| r.kind != crate::model::RowKind::File && !crate::model::is_file_kind_note(r)).cloned().collect())
}

/// The AGENTS.md change a plan writes.
/// A Fetch the full history of project `name` in `dir`, not started yet.
fn history_op(name: &str, dir: &str) -> Arc<model::Op> {
    Arc::new(model::Op {
        kind: model::OpKind::History,
        project: name.to_string(),
        target: dir.to_string(),
        projects: Vec::new(),
        started: std::time::SystemTime::now(),
        basis: String::new(),
        size: (0, 0),
        state: Default::default(),
    })
}

fn instructions_change(plan: &Plan) -> Option<&setup::Change> {
    plan.changes.iter().find(|c| c.path == "AGENTS.md")
}

/// What the setup page's main button does next.
#[derive(Clone, Copy, PartialEq, Debug)]
pub enum Step {
    /// Still reading the folder.
    Reading,
    InstallGit,
    CreateRepository,
    GetRuntime,
    StartRuntime,
    Connect,
    /// Write the files, after looking at them.
    Write,
    Prepare,
    Open,
}

impl Setup {
    /// Finishing files the setup task: the project had no co:op files when the page opened, and
    /// has them now. A project that had them is left without a default first task.
    pub fn files_task(&self) -> bool {
        self.fresh && self.plan.as_ref().is_some_and(|p| p.initialized)
    }

    /// A setup that has read the plan and nothing else yet.
    pub(crate) fn new(plan: Plan, choices: Choices, opened: u64) -> Setup {
        Setup {
            dir: plan.root.clone(),
            name: folder_name(&plan.root),
            choices,
            fresh: !plan.initialized,
            plan: Some(plan),
            plan_error: None,
            planning: false,
            check: None,
            reviewing: false,
            reveal_files: Default::default(),
            open_file: None,
            unfolded: Default::default(),
            prompt_copied: None,
            idea: None,
            applying: false,
            apply_error: None,
            check_error: None,
            committing: false,
            commit_error: None,
            tool_check: None,
            checking_tools: false,
            tools_error: None,
            login: None,
            prepare: None,
            prepare_cmd: Vec::new(),
            reviewed_build: None,
            tool_generation: 0,
            built: None,
            images_ready: false,
            confirming: false,
            prepare_seen: Vec::new(),
            prepare_failed: false,
            prepare_stopped: false,
            prepare_at: None,
            prepare_started: false,
            base: None,
            base_failed: false,
            base_stopped: false,
            base_at: None,
            base_started: false,
            base_network: false,
            base_step: Default::default(),
            rows: Default::default(),
            scroll: gpui::UniformListScrollHandle::new(),
            staged_signed_out: false,
            instructions_preview: None,
            accepted_instructions: None,
            instructions_note: None,
            tool_versions_preview: None,
            fix: None,
            prepare_step: Default::default(),
            committing_tool_versions: false,
            tool_versions_scroll: gpui::UniformListScrollHandle::new(),
            tool_versions_error: None,
            asked: 0,
            previews: 0,
            opened,
        }
    }

    /// Asks for the page's plan again: an answer to an earlier question is dropped from now on.
    fn ask_plan(&mut self) -> u64 {
        self.asked += 1;
        self.planning = true;
        self.asked
    }

    /// The answer to the plan asked for as `asked`. `None` when a later question replaced it;
    /// otherwise whether the plan must be asked for again, without a change nobody read.
    fn planned(&mut self, asked: u64, plan: Result<Plan, String>) -> Option<bool> {
        if self.asked != asked {
            return None;
        }
        self.planning = false;
        match plan {
            Ok(plan) => {
                let kept = self.keep_accepted(&plan);
                self.check_tool_versions_preview(&plan);
                // A file the new plan does not write closes; its group's summary shows instead.
                if self.open_file.as_ref().is_some_and(|open| !plan.changes.iter().any(|c| &c.path == open)) {
                    self.open_file = None;
                }
                (self.plan, self.plan_error) = (Some(plan), None);
                Some(!kept)
            }
            Err(why) => {
                self.plan_error = Some(why);
                Some(false)
            }
        }
    }

    /// Opens the AGENTS.md preview, read for the choices as they are with the change in them.
    fn preview_instructions(&mut self) -> (Choices, u64) {
        self.previews += 1;
        let choices = Choices { add_instructions: true, ..self.choices.clone() };
        self.instructions_preview = Some(Proposal::new(choices.clone(), self.previews));
        (choices, self.previews)
    }

    /// The accounts that are signed in, as "claude", from the window's own account list.
    pub fn signed_in(&self, w: &World) -> Vec<String> {
        if self.staged_signed_out {
            return Vec::new();
        }
        Self::accounts(w)
    }

    fn accounts(w: &World) -> Vec<String> {
        w.providers.iter().filter(|p| p.accounts.iter().any(|a| a.ok)).map(|p| p.name.to_lowercase()).collect()
    }

    /// The open file as diff rows: a new file is all added lines.
    pub fn open_rows(&self) -> Arc<Vec<crate::model::DiffRow>> {
        let (Some(plan), Some(path)) = (&self.plan, &self.open_file) else { return Arc::default() };
        let key = format!("{}:{path}", plan.digest);
        let mut kept = self.rows.borrow_mut();
        if let Some((_, rows)) = kept.as_ref().filter(|(k, _)| *k == key) {
            return rows.clone();
        }
        let rows = plan.changes.iter().find(|c| &c.path == path).map(change_rows).unwrap_or_default();
        *kept = Some((key, rows.clone()));
        rows
    }

    /// The page has files to write: the project is not set up yet, or the person accepted a change
    /// to a project that is.
    pub fn writes(&self, plan: &Plan) -> bool {
        !plan.set_up() || self.choices.add_instructions
    }

    /// Accepts the AGENTS.md change on screen: the plan it was read from becomes the plan to
    /// write. Refused when the choices changed since it was read, or it has no change.
    pub fn accept_instructions(&mut self) -> Result<(), &'static str> {
        let Some(preview) = self.instructions_preview.as_ref() else { return Err("Nothing is shown to accept.") };
        let change = preview.change().cloned().ok_or("co:op has no change for AGENTS.md now.")?;
        let chosen = Choices { add_instructions: true, ..self.choices.clone() };
        if preview.choices != chosen {
            return Err("The choices changed, so co:op read the change again. Look at it before you accept it.");
        }
        let plan = self.instructions_preview.take().and_then(|p| p.plan);
        // A plan asked for before this one is older than the change accepted here.
        self.asked += 1;
        self.planning = false;
        (self.choices, self.plan, self.accepted_instructions, self.instructions_note) = (chosen, plan, Some(change), None);
        (self.reviewing, self.open_file) = (true, Some("AGENTS.md".into()));
        Ok(())
    }

    /// Takes the accepted AGENTS.md change back when this plan would write something else to the
    /// file. True when the choice stands, or there was none.
    pub fn keep_accepted(&mut self, plan: &Plan) -> bool {
        if !self.choices.add_instructions {
            return true;
        }
        let same = match (instructions_change(plan), &self.accepted_instructions) {
            (Some(now), Some(read)) => now.before == read.before && now.after == read.after,
            _ => false,
        };
        if !same {
            (self.choices.add_instructions, self.accepted_instructions) = (false, None);
            let why = "AGENTS.md changed after you accepted co:op’s instructions, so they were taken out of the files to write. \
                       Preview the change again.";
            self.instructions_note = Some(why.into());
        }
        same
    }

    /// The plan that pins the missing tools arrived. It is shown for a yes only when it adds them
    /// to `.tool-versions`; otherwise the fix stops with what to do instead.
    pub fn fix_planned(&mut self, plan: Result<Plan, String>) {
        let Some(fix) = self.fix.as_mut().filter(|f| f.stage == FixStage::Planning) else { return };
        let plan = match plan {
            Ok(plan) => plan,
            Err(why) => return fix.fail("co:op could not work out the change", why),
        };
        if !plan.ready || !plan.files().any(|c| c.path == ".tool-versions") {
            // co:op will not write the pins: it names why, as a notice, where it can.
            let why = plan.notices.iter().find(|(title, _)| title.starts_with("Agents cannot build")).map(|(_, why)| why.clone());
            let why = why.unwrap_or_else(|| {
                "Add them to .tool-versions yourself, then check again.".into()
            });
            fix.plan = Some(plan);
            return fix.fail("co:op cannot add these tools by itself", why);
        }
        (fix.plan, fix.stage) = (Some(plan), FixStage::Review);
        fix.show(None);
    }

    /// The files were written, or not. True when the sandbox is to be built now.
    pub fn fix_applied(&mut self, done: Result<Applied, String>) -> bool {
        let Some(fix) = self.fix.as_mut().filter(|f| f.stage == FixStage::Applying) else { return false };
        match done {
            Ok(Applied::Done(_)) => {
                fix.stage = FixStage::Building;
                return true;
            }
            Ok(Applied::Stale(plan)) => {
                // Shown again for a new yes, never written unseen.
                fix.stage = FixStage::Planning;
                self.fix_planned(Ok(*plan));
                if let Some(fix) = self.fix.as_mut().filter(|f| f.stage == FixStage::Review) {
                    let why = "The project changed since the preview, so nothing was written. These are the changes now.";
                    fix.note = Some(("Look at the changes again", why.into()));
                }
            }
            Ok(Applied::Differs(paths)) => {
                let which = if paths.len() == 1 { "One file does" } else { "Some files do" };
                let why = format!("{which} not hold what was shown, so the sandbox was not rebuilt: {}.", paths.join(", "));
                fix.fail("The files were written, with a difference", why);
            }
            Err(why) => fix.fail("The files were not changed", why),
        }
        false
    }

    /// The choices the fix plans with: the page's, with the pins. An AGENTS.md change accepted for
    /// the page's files stays out of it: only the setup review writes that.
    pub fn fix_choices(&self) -> Choices {
        Choices { pin_tools: true, add_instructions: false, ..self.choices.clone() }
    }

    /// The sandbox's build ended. After the fix's own build the tools are checked: only that check
    /// says whether they are there, whatever the build said. After a build that was running before
    /// it, the fix builds its own.
    pub fn fix_built(&mut self, code: i32) -> FixNext {
        let Some(fix) = self.fix.as_mut().filter(|f| f.stage == FixStage::Building) else { return FixNext::Nothing };
        if fix.waits {
            fix.waits = false;
            return FixNext::Build;
        }
        if code != 0 {
            fix.fail("The sandbox was not rebuilt", BUILD_FAILED);
            fix.retry_build = true;
            return FixNext::Nothing;
        }
        fix.stage = FixStage::Checking;
        FixNext::Check
    }

    /// A tool check answered. The fix is done only when every tool it added was found by its own
    /// check; a check that was running before it is followed by the fix's own.
    pub fn fix_checked(&mut self, check: &Result<setup::ToolCheck, String>) -> FixNext {
        let Some(fix) = self.fix.as_mut().filter(|f| f.stage == FixStage::Checking) else { return FixNext::Nothing };
        if fix.waits {
            fix.waits = false;
            return FixNext::Check;
        }
        let check = match check {
            Ok(check) => check,
            Err(why) => {
                fix.fail("The tools were not checked after the rebuild", why.clone());
                return FixNext::Nothing;
            }
        };
        let rows: Vec<&setup::Tool> = fix.tools.iter().filter_map(|name| check.tools.iter().find(|t| &t.name == name)).collect();
        if check.ok && rows.len() == fix.tools.len() && check.tools.iter().all(|t| t.state == "found") {
            let found: Vec<String> =
                rows.iter().map(|t| format!("{}: {}", t.name, if t.output.is_empty() { "found" } else { &t.output })).collect();
            self.fix = None;
            return FixNext::Done(found.join(", "));
        }
        let unchecked = check.tools.iter().find(|t| t.state == "unchecked").map(setup::tool_line);
        // The note says why in words; coop's next commands become the failed stage's buttons.
        match unchecked {
            Some(why) => fix.fail("The tools were not checked after the rebuild", why),
            None => {
                let mut lines: Vec<_> = check.tools.iter().filter(|t| t.state != "found").map(setup::tool_line).collect();
                if lines.is_empty() {
                    lines.push(format!("Check again to verify {} in the rebuilt sandbox.", fix.tools.join(", ")));
                }
                fix.fail("A tool is still missing after the rebuild", lines.join("\n"));
            }
        }
        fix.next = setup::next_for(&check.tools);
        FixNext::Nothing
    }

    /// The step the project sandbox's build reached and how many it has, once Docker named one.
    /// Takes the build of the box image (`image`) or of the project's sandbox off the page as
    /// stopped by the person, and gives back its console, whose command the caller ends. A tool
    /// fix whose rebuild it was stops with it, offering to build again.
    pub fn stop_build(&mut self, image: bool) -> Option<Arc<Console>> {
        if image {
            let console = self.base.take()?;
            (self.base_failed, self.base_stopped, self.base_at) = (true, true, None);
            return Some(console);
        }
        let console = self.prepare.take()?;
        (self.prepare_failed, self.prepare_stopped, self.prepare_at) = (true, true, None);
        if let Some(fix) = self.fix.as_mut().filter(|f| f.stage == FixStage::Building) {
            fix.waits = false;
            fix.fail("The rebuild was stopped", BUILD_STOPPED);
            fix.retry_build = true;
        }
        Some(console)
    }

    pub fn prepare_progress(&self) -> Option<(u32, u32)> {
        let console = self.prepare.as_ref()?;
        let text = console.text.lock().unwrap_or_else(|e| e.into_inner());
        let (seen, step) = self.prepare_step.get();
        let step = setup::build_step(text.lines.get(seen..).unwrap_or_default(), step);
        self.prepare_step.set((text.lines.len(), step));
        (step.1 > 0).then_some(step)
    }

    /// Closes the preview of .tool-versions when this plan names other content for the file: the
    /// commit would be of something nobody read.
    pub fn check_tool_versions_preview(&mut self, plan: &Plan) {
        let Some(shown) = &self.tool_versions_preview else { return };
        if plan.uncommitted_tool_versions.as_ref() != Some(shown) {
            self.tool_versions_preview = None;
            let why = ".tool-versions changed while it was shown, so the preview closed and nothing was committed. Look at it again.";
            self.tool_versions_error = Some(why.into());
        }
    }

    /// The preview's content as the rows of a new file.
    pub fn tool_versions_rows(&self) -> Arc<Vec<crate::model::DiffRow>> {
        let Some(shown) = &self.tool_versions_preview else { return Arc::default() };
        let after = Some(shown.text.clone());
        let file = setup::Change { path: ".tool-versions".into(), kind: "file".into(), after, ..Default::default() };
        change_rows(&file)
    }

    /// Why the shown .tool-versions cannot be committed from here, or `None` when every line of
    /// it is on screen as it is: a cut-off preview, or a character drawn as nothing or as
    /// something else, would commit bytes nobody saw.
    pub fn tool_versions_unseen(&self) -> Option<&'static str> {
        let shown = self.tool_versions_preview.as_ref()?;
        let lines = shown.text.split_terminator('\n').count();
        let drawn = self.tool_versions_rows().iter().filter(|r| r.kind == crate::model::RowKind::Add).count();
        let invisible = |c: char| matches!(c, '\u{200B}'..='\u{200F}' | '\u{202A}'..='\u{202E}' | '\u{2066}'..='\u{2069}' | '\u{FEFF}');
        let hidden = |c: char| (c.is_control() && c != '\t' && c != '\n') || invisible(c);
        match () {
            _ if drawn != lines => Some("The preview does not show the whole file, so it is not committed from here."),
            _ if shown.text.contains(hidden) => Some("The file has a character the preview cannot show, so it is not committed from here."),
            _ => None,
        }
    }

    /// A sign-in runs in the box, so it waits while the box's image is being built.
    pub fn sign_in_waits(&self) -> bool {
        self.base.is_some()
    }

    /// The step the box image's build reached and how many it has, once Docker named one.
    pub fn base_progress(&self) -> Option<(u32, u32)> {
        let console = self.base.as_ref()?;
        let text = console.text.lock().unwrap_or_else(|e| e.into_inner());
        let (seen, step) = self.base_step.get();
        let step = setup::build_step(text.lines.get(seen..).unwrap_or_default(), step);
        self.base_step.set((text.lines.len(), step));
        (step.1 > 0).then_some(step)
    }

    /// Whether a first run in this project would start at once. Where coop says so itself, as
    /// for a project with a Dockerfile, its answer decides in both directions, so a plan changed
    /// during setup cannot leave an old result standing. A build that failed is never ready.
    pub fn sandbox_ready(&self) -> bool {
        let Some(check) = &self.check else { return false };
        if self.prepare_failed || self.confirming || (check.network == "filtered" && check.network_ready == Some(false)) {
            return false;
        }
        match check.image_built {
            Some(built) => built,
            None => self.images_ready || self.built.as_ref() == Some(&check.prepare),
        }
    }

    pub fn needs_build_approval(&self) -> bool {
        self.check.as_ref().is_some_and(|c| c.prepare == ["coop", "build", "--egress", "filtered"])
    }

    /// Whether the tools row offers a working **Fix missing tools**. While it does, that is the
    /// page's one filled button and the footer's goes neutral.
    pub fn fix_tools_offered(&self, w: &World) -> bool {
        let Some(plan) = self.plan.as_ref().filter(|p| p.set_up() && !p.stacks.is_empty() && p.fork.is_none()) else {
            return false;
        };
        let ready = !self.checking_tools && self.fix.is_none() && self.tools_error.is_none();
        let idle = self.prepare.is_none() && self.base.is_none() && !matches!(self.step(w), Step::GetRuntime | Step::StartRuntime);
        let check = self.tool_check.as_ref().or(plan.tool_check.as_ref());
        ready && idle && check.is_some_and(|c| !c.unchecked() && !c.fixable().is_empty())
    }

    pub fn build_offer(&self) -> Option<(&str, &str)> {
        let check = self.check.as_ref()?;
        let (digest, pins) = self.plan.as_ref()?.setup_build.as_ref()?;
        (check.runtime == Runtime::Ready && check.runtime_target.len() == 64 && check.network == "filtered" && self.check_error.is_none())
            .then_some((digest, pins))
    }

    pub fn review_action(&self) -> Option<SetupReview> {
        let digest = self.plan.as_ref()?.digest.clone();
        let build = self.build_offer().zip(self.check.as_ref()).map(|((digest, _), check)| format!("{digest}:{}", check.runtime_target));
        Some(SetupReview { digest, build })
    }

    fn invalidate_tools(&mut self) {
        self.tool_generation += 1;
        self.tool_check = None;
        self.tools_error = None;
        if let Some(plan) = self.plan.as_mut() {
            plan.tool_check = None;
        }
    }

    fn can_continue(&self) -> bool {
        !self.applying
            && !self.planning
            && self.plan_error.is_none()
            && self.check_error.is_none()
            && self.check.as_ref().is_some_and(|c| c.runtime == Runtime::Ready)
            && self.plan.as_ref().is_some_and(|p| p.set_up() && p.fork.is_none())
            && self.prepare.is_none()
            && self.base.is_none()
            && !self.confirming
            && self.fix.is_none()
    }

    fn should_check_tools(&self) -> bool {
        self.can_continue()
            && self.sandbox_ready()
            && !self.checking_tools
            && self.tools_error.is_none()
            && self.tool_check.is_none()
            && self.plan.as_ref().is_some_and(|p| !p.stacks.is_empty() && p.tool_check.as_ref().is_none_or(|c| c.unchecked()))
    }

    fn should_prepare(&self) -> bool {
        self.can_continue()
            && !self.prepare_started
            && !self.sandbox_ready()
            && self.check.as_ref().is_some_and(|c| {
                if self.reviewed_build.is_some() {
                    return self.needs_build_approval() && c.image_built != Some(true);
                }
                !self.needs_build_approval()
                    && !c.prepare.is_empty()
                    && c.prepare != ["coop", "net", "setup"]
                    && c.image_built != Some(true)
            })
    }

    /// The first thing still missing, in the order a person has to do them.
    pub fn step(&self, w: &World) -> Step {
        let (Some(plan), Some(check)) = (&self.plan, &self.check) else {
            return if self.plan_error.is_some() { Step::Write } else { Step::Reading };
        };
        if !check.git_installed {
            return Step::InstallGit;
        }
        if !plan.ready {
            return Step::CreateRepository;
        }
        match check.runtime {
            Runtime::Missing => return Step::GetRuntime,
            Runtime::Stopped => return Step::StartRuntime,
            Runtime::Ready => {}
        }
        if self.signed_in(w).is_empty() {
            return Step::Connect;
        }
        if self.writes(plan) {
            return Step::Write;
        }
        if !self.sandbox_ready() {
            return Step::Prepare;
        }
        Step::Open
    }
}

/// What the setup commit says when the files changed after they were listed.
pub const SETUP_FILES_CHANGED: &str = "The setup files changed since they were listed, so nothing was committed. The list is read again.";

impl Shell {
    /// The first launch: this Mac's coop lists no project and none was added here.
    pub fn welcome(&self, w: &World) -> bool {
        self.setup.is_none() && (self.staged_bare || (self.mode == Mode::Live && w.projects.is_empty() && w.fresh && !self.opened_project))
    }

    /// The window shows a page of its own with no rail: the welcome, or the setup of a first
    /// project. While another project is set up the rail stays, so a question or an approval in
    /// the projects already there shows during a long build; leaving through it leaves the setup.
    pub fn bare(&self, w: &World) -> bool {
        self.welcome(w) || self.setup.as_ref().is_some_and(|s| self.staged_bare || !w.projects.iter().any(|p| p.path != s.dir))
    }

    /// The name the sidebar lists, selected, for a folder being set up while the sidebar shows:
    /// it is not a project until setup finishes. None when it is listed already, or no setup is open.
    pub fn setup_row<'a>(&'a self, w: &World) -> Option<&'a str> {
        let s = self.setup.as_ref().filter(|_| !self.bare(w))?;
        (!w.projects.iter().any(|p| p.path == s.dir)).then_some(s.name.as_str())
    }

    /// `bare`, for a caller that does not hold the world.
    pub fn is_bare(&self) -> bool {
        let shared = self.shared().clone();
        let w = shared.world.lock().unwrap_or_else(|e| e.into_inner());
        self.bare(&w)
    }

    /// Opens folders as projects. One co:op already set up joins the list at once; any other
    /// opens the setup page, where nothing is written until the person has seen it.
    pub fn open_folders(&mut self, folders: Vec<String>, cx: &mut Context<Self>) {
        for dir in folders {
            let choices = Choices::default();
            // Reading a large project takes a moment, and the page would otherwise stand still.
            self.opening = Some(folder_name(&dir));
            cx.notify();
            cx.spawn(async move |this, cx| {
                let asked = dir.clone();
                let plan = cx.background_executor().spawn(async move { setup::plan(&asked, &Choices::default()) }).await;
                let _ = this.update(cx, |this, cx| {
                    this.opening = None;
                    match route_opened(&dir, plan, live::has_tasks(&dir)) {
                        Opened::Ready(root) => this.add_ready_project(&root, cx),
                        Opened::Setup(plan) => this.open_setup(*plan, choices, cx),
                        Opened::Refused(why) => this.warn(format!("{}: {why}", folder_name(&dir)), cx),
                    }
                    cx.notify();
                });
            })
            .detach();
        }
    }

    /// Opens again the setup page the last window was closed on. Its lines are read from the
    /// folder and this Mac as they are now, so what was finished shows as done, and a build the
    /// quit stopped starts again.
    pub fn resume_setup(&mut self, dir: String, cx: &mut Context<Self>) {
        if self.mode == Mode::Demo || !std::path::Path::new(&dir).is_dir() {
            return;
        }
        self.opening = Some(folder_name(&dir));
        cx.spawn(async move |this, cx| {
            let plan = cx.background_executor().spawn(async move { setup::plan(&dir, &Choices::default()) }).await;
            let _ = this.update(cx, |this, cx| {
                this.opening = None;
                // The person opened another folder meanwhile, or coop cannot read this one now:
                // the welcome page or the list of projects is where they continue.
                if let (Ok(plan), None) = (plan, this.setup.as_ref()) {
                    this.open_setup(plan, Choices::default(), cx);
                }
                cx.notify();
            });
        })
        .detach();
    }

    fn add_ready_project(&mut self, root: &str, cx: &mut Context<Self>) {
        live::add_project(root);
        self.opened_project = true;
        // Another folder's setup stays open: narrowing to the new project would close it.
        if self.setup.is_some() {
            self.live.poke.store(true, Ordering::Relaxed);
            return self.say(format!("Added {}", folder_name(root)), cx);
        }
        self.live.poke.store(true, Ordering::Relaxed);
        let name = folder_name(root);
        self.set_scope(Some(name.clone()), None, cx);
        self.say(format!("Added {name}"), cx);
    }

    fn open_setup(&mut self, plan: Plan, choices: Choices, cx: &mut Context<Self>) {
        // A second folder waits its turn: one setup at a time keeps every button's meaning plain.
        if let Some(open) = self.setup.as_ref().filter(|s| s.dir != plan.root) {
            return self.say(format!("Finish setting up {} first, then open {}.", open.name, folder_name(&plan.root)), cx);
        }
        // The same folder opened again keeps its page, with the sign-in or build it is running.
        if self.setup.is_some() {
            return;
        }
        self.setup_seq += 1;
        self.dismiss_transient_controls();
        self.setup = Some(Setup::new(plan, choices, self.setup_seq));
        self.setup_watch(cx);
        cx.notify();
    }

    /// Shows a setup page from a plan and a check given as they are, for the screenshot and
    /// self-test modes: nothing is asked of coop and nothing is polled.
    #[cfg(feature = "shots")]
    pub fn show_setup(&mut self, plan: Plan, check: Option<Check>, reviewing: bool, cx: &mut Context<Self>) {
        self.setup_seq += 1;
        let mut setup = Setup::new(plan, Choices::default(), self.setup_seq);
        (setup.check, setup.reviewing) = (check, reviewing);
        self.setup = Some(setup);
        cx.notify();
    }

    /// A build without screenshot support has no staged pages.
    #[cfg(not(feature = "shots"))]
    pub fn stage_setup(&mut self, _stage: &str, _cx: &mut Context<Self>) {}

    /// Puts the window in one stage of a first launch, from a plan saved from a real project:
    /// welcome, first (no runtime, no account), stopped, building, connect, tools, review, prepare, ready,
    /// shallow (ready, in a shallow clone), shallow-fork (the same in a fork's folder), shallow-auth
/// (shallow, after Fetch the full history failed for sign-in), or add
    /// (a second project, on a Mac that lists others).
    #[cfg(feature = "shots")]
    pub fn stage_setup(&mut self, stage: &str, cx: &mut Context<Self>) {
        let Some(mut plan) = serde_json::from_str(include_str!("../fixtures/setup-plan.json")).ok().and_then(|v| setup::parse_plan(&v))
        else {
            return;
        };
        self.staged_bare = stage != "add";
        let mut staged_change = None;
        let mut check = Check {
            git_installed: true,
            runtime: Runtime::Ready,
            runtime_name: "docker".into(),
            network: "filtered".into(),
            prepare: vec!["coop".into(), "net".into(), "setup".into()],
            ..Check::default()
        };
        match stage {
            "welcome" => {
                self.setup = None;
                cx.notify();
                return;
            }
            // The New project form: empty, filled in, on a folder that holds files, or after the
            // folder could not be made. Nothing on this Mac is looked at or made.
            "new-project" | "new-project-ready" | "new-project-exists" | "new-project-failed" => {
                self.setup = None;
                self.new_project_open(cx);
                if stage != "new-project"
                    && let Some(form) = self.new_project.as_mut()
                {
                    form.parent = Some("/Users/you/Projects".into());
                    form.staged = Some(if stage == "new-project-exists" { Found::Holds } else { Found::Free });
                    if stage == "new-project-failed" {
                        let denied = std::io::Error::from(std::io::ErrorKind::PermissionDenied);
                        form.error = Some(not_made("/Users/you/Projects/recipe-box", &denied));
                    }
                    let (name, idea) = (form.name.clone(), form.idea.clone());
                    name.update(cx, |i, cx| i.set_text("recipe-box", cx));
                    // text: stands for what a person typed
                    idea.update(cx, |i, cx| i.set_text("A small web app where my family saves recipes and plans the week's meals.", cx));
                }
                cx.notify();
                return;
            }
            // Clone from a URL: empty, filled in, a refused address, running, and after the
            // server said no. Nothing is copied or made.
            "clone" | "clone-ready" | "clone-refused" | "clone-running" | "clone-failed" => {
                self.setup = None;
                self.clone_open(cx);
                if stage != "clone"
                    && let Some(form) = self.new_project.as_mut()
                {
                    form.parent = Some("/Users/you/Projects".into());
                    form.staged = Some(Found::Free);
                    let address = if stage == "clone-refused" { "file:///Users/you/secret" } else { "https://git.example.com/team/recipe-box.git" };
                    if stage == "clone-running" {
                        let progress = Arc::new(std::sync::Mutex::new("Receiving objects:  42% (1260/3000), 1.18 MiB | 2.40 MiB/s".to_string()));
                        let started = std::time::Instant::now() - Duration::from_secs(14);
                        form.cloning = Some(Cloning { stop: Arc::default(), progress, started });
                    }
                    if stage == "clone-failed" {
                        form.failure = Some(live::clone_failure("remote: Repository not found.\nfatal: repository 'https://git.example.com/team/recipe-box.git/' not found"));
                    }
                    if let Some(url) = form.url.clone() {
                        url.update(cx, |i, cx| i.set_text(address, cx));
                    }
                }
                cx.notify();
                return;
            }
            "first" => check.runtime = Runtime::Missing,
            "no-git" => (plan.ready, plan.git_repository) = (false, false),
            "stopped" => check.runtime = Runtime::Stopped,
            // Apple Container is selected, and too old for coop.
            "apple-update" => (check.runtime, check.runtime_name) = (Runtime::Missing, "container".into()),
            "tools" => {
                // text: stands for coop init's words, drawn as it prints them
                let detail = "The box has no Go toolchain. co:op can add golang 1.27.0 to .tool-versions and write the box's Dockerfile, \
                              which coop build then builds.";
                plan.tools_question = Some(("Agents cannot build Go in this project's box".into(), detail.into())); // text: coop init's words
            }
            // A project that had its own AGENTS.md, which coop kept.
            "instructions" | "instructions-added" | "instructions-refused" | "instructions-update" | "instructions-preview" => {
                // text: stands for coop init's words, drawn as it prints them
                let why = "It already existed, so it lacks co:op's instructions for agents: the task queue and one commit per task. \
                           To see them and add them below your own text, run coop init --add-instructions.";
                plan.notices.push(("co:op kept your AGENTS.md".into(), why.into()));
                let section = "<!-- coop:instructions:start sha256:5d41402a -->\n## BOOT\n\
                               On a fresh start, read this file, then .agent/tasks/.\n\n\
                               ## The contract\nA task is a folder under .agent/tasks/. One implemented task is one commit.\n\
                               <!-- coop:instructions:end -->\n";
                let own = "# acme-api\n\nRun make test before every commit.\nNever edit the generated files under api/gen/.\n";
                plan.instructions = Some(setup::Instructions {
                    available: stage != "instructions-refused",
                    selected: stage == "instructions-added",
                    reason: if stage == "instructions-refused" {
                        "AGENTS.md is a link, and co:op edits only a regular file.".into()
                    } else {
                        String::new()
                    },
                    text: section.into(),
                    update: stage == "instructions-update",
                });
                plan.changes.retain(|c| c.path != "AGENTS.md" && c.path != "CLAUDE.md");
                let change = setup::Change {
                    path: "AGENTS.md".into(),
                    changes: true,
                    kind: "file".into(),
                    target: String::new(),
                    before: Some(own.into()),
                    after: Some(format!("{own}\n{section}")),
                };
                if stage == "instructions-added" {
                    plan.changes.insert(0, change.clone());
                }
                staged_change = Some(change);
            }
            "prepare" | "ready" | "shallow" | "shallow-fork" | "shallow-auth" | "uncommitted" | "commit-failed" | "commit-unchecked" | "read-failed" | "tool-versions" | "tool-versions-preview"
            | "tool-versions-failed" | "tools-unchecked" | "tools-check-failed" | "tools-found" | "tools-missing" | "tools-other" | "tools-fix" | "tools-fix-building" | "tools-fix-failed" => {
                if stage.starts_with("tool-versions") {
                    let text = "golang 1.27.5\nnodejs 26.2.0\n".to_string();
                    plan.uncommitted_tool_versions = Some(setup::ToolVersions { text, digest: "shown".into() });
                    // text: holds a command a person types
                    let why = "The box Dockerfile copies .tool-versions, and a fork starts from the last commit, \
                               which does not have the file. \
                               Commit it: git add .tool-versions && git commit -m \"Add .tool-versions\" -- .tool-versions";
                    plan.notices.push(("A fork's box cannot be built until .tool-versions is committed".into(), why.into())); // text: coop init's own headline, matched in views/setup.rs
                }
                if matches!(stage, "uncommitted" | "commit-failed") {
                    plan.uncommitted = [".agent/project.yaml", ".agent/tasks/README.md", ".githooks/pre-commit", ".gitignore", "AGENTS.md"]
                        .map(String::from)
                        .to_vec();
                    plan.uncommitted_digest = "staged".into();
                }
                let tool = |name: &str, state: &str, output: &str| setup::Tool {
                    name: name.into(),
                    state: state.into(),
                    output: output.into(),
                    ..setup::Tool::default()
                };
                let go = tool("Go", "found", "go version go1.27.5 linux/arm64");
                if stage == "tools-found" {
                    plan.tool_check = Some(setup::ToolCheck { ok: true, tools: vec![go.clone(), tool("Node", "found", "v26.2.0")] });
                }
                if stage.starts_with("tools-missing") || stage.starts_with("tools-fix") {
                    // text: commands a person types
                    let next = ["echo \"rust 1.90.0\" >> .tool-versions", "coop init --stack asdf", "coop build"];
                    let (pins, next) = (vec!["rust 1.90.0".into()], next.map(String::from).to_vec());
                    let missing = setup::Tool { pins, next, option: "--pin-tools".into(), ..tool("Cargo", "missing", "") };
                    plan.tool_check = Some(setup::ToolCheck { ok: false, tools: vec![go.clone(), missing] });
                }
                // Tools the page does not add by itself: their commands are the line's buttons.
                if stage == "tools-other" {
                    let next = |cmds: &[&str]| cmds.iter().map(|c| c.to_string()).collect::<Vec<_>>();
                    let java = setup::Tool { dockerfile: ".agent/Dockerfile".into(), next: next(&["coop build"]), ..tool("Java", "missing", "") };
                    let zig = setup::Tool {
                        reason: "No asdf plugin is set up for it.".into(),
                        next: next(&["coop init --stack asdf", "coop build"]),
                        ..tool("Zig", "missing", "")
                    };
                    plan.tool_check = Some(setup::ToolCheck { ok: false, tools: vec![go, java, zig] });
                }
                plan.history_unreadable = stage.starts_with("shallow");
                if stage == "shallow-fork" {
                    plan.fork = Some(("api".into(), plan.root.clone()));
                    plan.root = format!("{}-forks/api", plan.root);
                }
                plan.initialized = true;
                plan.changes.clear();
                plan.effects.clear();
            }
            _ => {}
        }
        let proposed = staged_change.map(|change| {
            let mut proposed = plan.clone();
            proposed.changes.retain(|c| c.path != "AGENTS.md");
            proposed.changes.insert(0, change);
            proposed
        });
        self.show_setup(plan, Some(check), matches!(stage, "review" | "add" | "instructions"), cx);
        // Fetch the full history ended as Git needs a password it cannot ask for in the app.
        if stage == "shallow-auth"
            && let Some(s) = &self.setup
        {
            let op = history_op(&s.name, &s.dir);
            op.say("Fetching the full history");
            op.say("fatal: could not read Username for 'https://github.com': terminal prompts disabled");
            op.state.lock().unwrap_or_else(|e| e.into_inner()).push_failure =
                Some(model::PushFailure { project: s.name.clone(), branch: String::new(), reason: model::AUTH_FAILED });
            op.end(128);
            self.history_fetch = Some(op.clone());
            self.fetched_history(&op, 128, cx);
        }
        if let Some(s) = &mut self.setup {
            if stage == "instructions-added" {
                (s.choices.add_instructions, s.reviewing, s.open_file) = (true, true, Some("AGENTS.md".into()));
                s.accepted_instructions = proposed.as_ref().and_then(|p| instructions_change(p).cloned());
            }
            if stage == "instructions-preview" {
                let mut preview = Proposal::new(Choices { add_instructions: true, ..s.choices.clone() }, 0);
                preview.read(proposed.unwrap_or_default());
                s.instructions_preview = Some(preview);
            }
            if stage.starts_with("tools-fix") {
                let mut pinned = s.plan.clone().unwrap_or_default();
                let file = |path: &str, before: Option<&str>, after: &str| setup::Change {
                    path: path.into(),
                    changes: before.is_some(),
                    kind: "file".into(),
                    target: String::new(),
                    before: before.map(String::from),
                    after: Some(after.into()),
                };
                let dockerfile = "FROM coop-box\nCOPY .tool-versions /home/coop/.tool-versions\nRUN coop-asdf-install\n";
                pinned.changes = vec![
                    file(".tool-versions", Some("golang 1.27.5\n"), "golang 1.27.5\nrust 1.90.0\n"),
                    file(".agent/Dockerfile", None, dockerfile),
                ];
                s.fix = Some(fix_staged(pinned, stage));
                s.prepare_cmd = ["coop", "build", "--egress", "filtered"].map(String::from).to_vec();
                // The rebuild runs: its step and how long it has run show on the line.
                if stage == "tools-fix-building" {
                    let lines = ["#4 [stage-1  2/9] COPY .tool-versions /home/coop/.tool-versions", "#7 [stage-1  5/9] RUN coop-asdf-install"];
                    s.prepare = Some(Console::canned("Prepare the sandbox", &lines));
                    s.prepare_at = std::time::Instant::now().checked_sub(Duration::from_secs(75));
                }
            }
            if stage == "tool-versions-preview" {
                s.tool_versions_preview = s.plan.as_ref().and_then(|p| p.uncommitted_tool_versions.clone());
            }
            let prepared = [
                "ready", "shallow", "shallow-fork", "uncommitted", "commit-failed", "commit-unchecked", "read-failed", "tool-versions", "tool-versions-preview",
                "tool-versions-failed", "tools-unchecked", "tools-check-failed", "tools-found", "tools-missing", "tools-other",
            ];
            let built = prepared.contains(&stage);
            s.built = built.then(|| s.check.as_ref().map(|c| c.prepare.clone())).flatten();
            s.staged_signed_out = matches!(stage, "first" | "stopped" | "building" | "connect" | "no-git");
            // The setup commit failed: Git could not sign it.
            if stage == "commit-failed" {
                s.commit_error = Some("error: gpg failed to sign the data\nfatal: failed to write commit object".into());
            }
            // Every setup file is committed, but reading the last commit failed.
            if stage == "commit-unchecked" {
                s.commit_error = Some("fatal: unable to read tree 4b825dc642cb6eb9a060e54bf8d69288fbee4904".into());
            }
            // Reading the project again failed.
            if stage == "read-failed" {
                s.plan_error = Some("fatal: not a git repository (or any of the parent directories): .git".into());
            }
            // Committing .tool-versions alone failed.
            if stage == "tool-versions-failed" {
                s.tool_versions_error = Some("error: gpg failed to sign the data\nfatal: failed to write commit object".into());
            }
            // The check of the project's tools in the built sandbox failed.
            if stage == "tools-check-failed" {
                s.tools_error = Some("The container runtime did not answer within 20 seconds.".into());
            }
            if stage == "check-failed" {
                (s.check, s.check_error) = (None, Some("The container runtime did not answer within 20 seconds.".into()));
            }
            if matches!(stage, "building" | "no-git") {
                // Apple Container names no steps before its build starts.
                let lines = ["#5 [stage-1  1/21] FROM docker.io/library/node:26-trixie-slim", "#9 [stage-1  8/21] RUN apt-get install"];
                s.base = Some(Console::canned("Build the client image", if stage == "no-git" { &[] } else { &lines }));
                s.base_started = true;
                s.base_at = std::time::Instant::now().checked_sub(Duration::from_secs(190));
            }
        }
    }

    /// While a setup is open: asks coop whether Git and the runtime are ready every few
    /// seconds, so starting Docker or installing Git shows without a button press, and notices
    /// when a sign-in or the sandbox preparation ends.
    fn setup_watch(&mut self, cx: &mut Context<Self>) {
        let Some(opened) = self.setup.as_ref().map(|s| s.opened) else { return };
        cx.spawn(async move |this, cx| {
            let mut accounts = None::<Vec<String>>;
            loop {
                let Ok(Some((dir, asked))) =
                    this.update(cx, |this, _| this.setup.as_ref().filter(|s| s.opened == opened).map(|s| (s.dir.clone(), s.asked)))
                else {
                    return;
                };
                let (check, clients) = cx
                    .background_executor()
                    .spawn(async move {
                        let check = setup::check(&dir);
                        let clients = check.as_ref().ok().and_then(|check| check.network_ready);
                        (check, clients)
                    })
                    .await;
                let ended = this.update(cx, |this, cx| {
                    let signed_in = {
                        let world = this.live.world.lock().unwrap_or_else(|e| e.into_inner());
                        Setup::accounts(&world)
                    };
                    let s = this.setup.as_mut().filter(|s| s.opened == opened)?;
                    // A poll begun before apply may describe the shared image instead of the new project box.
                    if asked != s.asked || s.applying {
                        return Some(!s.applying);
                    }
                    match check {
                        Ok(check) => {
                            // A plan changed during setup asks for another preparation: what
                            // was started or failed before was for the old one.
                            if s.prepare_seen != check.prepare
                                || s.check
                                    .as_ref()
                                    .is_some_and(|old| old.runtime_name != check.runtime_name || old.runtime_target != check.runtime_target)
                            {
                                if s.check.is_some() {
                                    s.invalidate_tools();
                                }
                                s.built = None;
                                s.images_ready = false;
                                s.prepare_seen = check.prepare.clone();
                                (s.prepare_started, s.prepare_failed) = (false, false);
                            }
                            if s.reviewed_build.is_some()
                                && check.runtime == Runtime::Ready
                                && check.prepare != ["coop", "build", "--egress", "filtered"]
                            {
                                s.reviewed_build = None;
                                if check.prepare != ["coop", "build", "--approved-only"] {
                                    // Never downgrade a reviewed snapshot to an unrestricted build.
                                    (s.prepare_started, s.prepare_failed) = (true, true);
                                }
                            }
                            (s.check, s.check_error, s.confirming) = (Some(check), None, false);
                        }
                        // coop could not say: the line goes back to what the last check knew.
                        Err(why) => (s.check_error, s.confirming) = (Some(why), false),
                    }
                    // A tab closed by hand stopped its command: it counts as ended, and failed.
                    let open: Vec<Arc<Console>> = this.consoles.clone();
                    let exit = |c: &Arc<Console>| {
                        let code = c.text.lock().unwrap_or_else(|e| e.into_inner()).exit;
                        code.or_else(|| (!open.iter().any(|o| Arc::ptr_eq(o, c))).then_some(-1))
                    };
                    // A finished sign-in: the account list is read again, and the plan with it,
                    // because the agents coop sets up are the ones signed in.
                    let (mut replan, mut again, mut fix_next) = (false, false, FixNext::Nothing);
                    if s.login.as_ref().is_some_and(|(_, c)| exit(c).is_some()) {
                        s.login = None;
                        this.live.poke.store(true, Ordering::Relaxed);
                    }
                    if accounts.as_ref() != Some(&signed_in) {
                        replan = accounts.is_some() && s.choices.agents.is_none();
                        accounts = Some(signed_in);
                    }
                    if let Some(code) = s.prepare.as_ref().and_then(exit) {
                        s.prepare = None;
                        s.prepare_failed = code != 0;
                        s.built = (code == 0).then(|| s.prepare_cmd.clone());
                        // coop is asked once more before the line turns green.
                        (s.confirming, again) = (code == 0, code == 0);
                        fix_next = s.fix_built(code);
                    }
                    let mut network = false;
                    if let Some(code) = s.base.as_ref().and_then(exit) {
                        s.base = None;
                        s.base_failed = code != 0;
                        // The image is built: next come the images and checks of filtered
                        // networking, which a sign-in would otherwise build while the person waits.
                        network = code == 0 && !s.base_network;
                        // That was the whole preparation of a project with no Dockerfile of its own.
                        if code == 0 && s.base_network {
                            s.built = Some(["coop", "net", "setup"].map(String::from).to_vec());
                        }
                    }
                    // Every sign-in and every agent starts from co:op's box image, and a Mac that
                    // never ran co:op takes minutes to build it. So the build starts as soon as it
                    // can, while the person reads the page. It builds co:op's own image only: a
                    // project's Dockerfile is built after the person has seen it.
                    let ready = s.check.as_ref().is_some_and(|c| c.runtime == Runtime::Ready);
                    let first = !s.base_started && s.login.is_none() && s.prepare.is_none() && s.plan.is_some() && ready;
                    let net_only = s.check.as_ref().is_some_and(|c| c.prepare == ["coop", "net", "setup"]);
                    // Nothing to build: the images are there, and a run checks the rest itself.
                    // Said again at every check, so it follows a plan that changes.
                    s.images_ready = net_only && clients == Some(true) && s.check.as_ref().is_some_and(|c| c.rebuild == Some(false));
                    let prepare = !replan && s.should_prepare();
                    let check_tools = !replan && s.should_check_tools();
                    if s.sandbox_ready() {
                        s.reviewed_build = None;
                    }
                    let build = first && s.check.as_ref().is_some_and(|c| c.rebuild == Some(true));
                    network |= first && !build && clients == Some(false);
                    if replan {
                        this.setup_replan(cx);
                    }
                    match fix_next {
                        FixNext::Build => this.setup_fix_build(cx),
                        FixNext::Check => this.setup_fix_check(cx),
                        _ => {}
                    }
                    if build {
                        this.setup_build_base(cx);
                    } else if network {
                        this.setup_build_network(cx);
                    } else if prepare {
                        this.setup_prepare_with(false, cx);
                    } else if check_tools {
                        this.setup_check_tools(cx);
                    }
                    cx.notify();
                    Some(again)
                });
                match ended {
                    // A build just ended: coop is asked at once whether the image runs.
                    Ok(Some(true)) => continue,
                    Ok(Some(false)) => {}
                    _ => return,
                }
                cx.background_executor().timer(Duration::from_millis(2500)).await;
            }
        })
        .detach();
    }

    /// Asks coop for the plan again, with the choices as they are now.
    pub fn setup_replan(&mut self, cx: &mut Context<Self>) {
        let Some(s) = self.setup.as_mut() else { return };
        let asked = s.ask_plan();
        let (dir, choices, opened) = (s.dir.clone(), s.choices.clone(), s.opened);
        cx.spawn(async move |this, cx| {
            let plan = cx.background_executor().spawn(async move { setup::plan(&dir, &choices) }).await;
            let _ = this.update(cx, |this, cx| {
                // An answer for another folder, or to a question asked before the last change.
                let Some(s) = this.setup.as_mut().filter(|s| s.opened == opened) else { return };
                // That plan writes a change to AGENTS.md nobody read: the files are asked for
                // again without it, and nothing can be written meanwhile.
                if s.planned(asked, plan) == Some(true) {
                    this.setup_replan(cx);
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }

    pub fn setup_toggle_service(&mut self, service: &str, cx: &mut Context<Self>) {
        let Some(s) = self.setup.as_mut() else { return };
        match s.choices.services.iter().position(|a| a == service) {
            Some(at) => drop(s.choices.services.remove(at)),
            None => s.choices.services.push(service.to_string()),
        }
        self.setup_replan(cx);
    }

    /// The person agreed to make the folder a Git repository. It is created with the files.
    pub fn setup_create_repository(&mut self, cx: &mut Context<Self>) {
        let Some(s) = self.setup.as_mut() else { return };
        s.choices.git_init = true;
        self.setup_replan(cx);
    }

    /// The person agreed to add the project's languages to the agents' box. The pin is written
    /// with the project files, so it shows in the same review.
    pub fn setup_pin_tools(&mut self, cx: &mut Context<Self>) {
        let Some(s) = self.setup.as_mut() else { return };
        s.choices.pin_tools = true;
        self.setup_replan(cx);
    }

    /// Shows the change co:op's instructions make to the project's own AGENTS.md, for reading. It
    /// is asked for as a plan of its own: the plan the page writes stays as it is until the person
    /// accepts the change.
    pub fn setup_preview_instructions(&mut self, cx: &mut Context<Self>) {
        if self.mode == Mode::Demo {
            return self.say("Simulated data. On this Mac it would run  coop init --plan --json --add-instructions", cx);
        }
        let Some(s) = self.setup.as_mut() else { return };
        let (choices, asked) = s.preview_instructions();
        let (dir, opened) = (s.dir.clone(), s.opened);
        cx.spawn(async move |this, cx| {
            let plan = cx.background_executor().spawn(async move { setup::plan(&dir, &choices) }).await;
            let _ = this.update(cx, |this, cx| {
                let Some(s) = this.setup.as_mut().filter(|s| s.opened == opened) else { return };
                // Closed, or another preview was asked for since.
                let Some(preview) = s.instructions_preview.as_mut().filter(|p| p.asked == asked) else { return };
                match plan {
                    Ok(plan) => preview.read(plan),
                    Err(why) => preview.error = Some(why),
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }

    /// Closes the preview. Nothing was chosen, so nothing changes.
    pub fn setup_close_instructions(&mut self, cx: &mut Context<Self>) {
        if let Some(s) = self.setup.as_mut() {
            (s.instructions_preview, s.instructions_note) = (None, None);
            cx.notify();
        }
    }

    /// The person accepted the change they read: it joins the files to write, which open on it.
    /// A change read for other choices is read again and shown, never accepted unseen.
    pub fn setup_accept_instructions(&mut self, cx: &mut Context<Self>) {
        let Some(s) = self.setup.as_mut() else { return };
        match s.accept_instructions() {
            Ok(()) => {
                cx.notify();
                self.setup_review_open(cx);
            }
            Err(why) => {
                if s.instructions_preview.is_some() {
                    self.setup_preview_instructions(cx);
                }
                if let Some(s) = self.setup.as_mut() {
                    s.instructions_note = Some(why.into());
                }
                cx.notify();
            }
        }
    }

    /// The person took the accepted change back: AGENTS.md is left as it is.
    pub fn setup_leave_instructions(&mut self, cx: &mut Context<Self>) {
        let Some(s) = self.setup.as_mut() else { return };
        (s.choices.add_instructions, s.accepted_instructions, s.instructions_note) = (false, None, None);
        self.setup_replan(cx);
    }

    /// Commits the setup files the plan lists, and only them, on the person's press. A fork
    /// starts from the last commit, so the first fork has them after this.
    pub fn setup_commit_files(&mut self, cx: &mut Context<Self>) {
        if self.mode == Mode::Demo {
            return self.say("Simulated data. On this Mac it would run  coop init --commit <digest> --sign --json", cx);
        }
        let Some(s) = self.setup.as_mut() else { return };
        let Some(plan) = s.plan.as_ref().filter(|p| !s.committing && !s.planning && !p.uncommitted.is_empty()) else { return };
        (s.committing, s.commit_error) = (true, None);
        let (dir, digest, opened) = (s.dir.clone(), plan.uncommitted_digest.clone(), s.opened);
        cx.spawn(async move |this, cx| {
            let done = cx.background_executor().spawn(async move { setup::commit(&dir, &digest) }).await;
            let _ = this.update(cx, |this, cx| {
                let Some(s) = this.setup.as_mut().filter(|s| s.opened == opened) else { return };
                s.committing = false;
                match done {
                    Ok(setup::Committed::Done(n)) => {
                        this.say(format!("Committed {n} setup file{} as “Set up co:op”.", if n == 1 { "" } else { "s" }), cx);
                        this.setup_replan(cx);
                    }
                    Ok(setup::Committed::Stale) => {
                        s.commit_error = Some(SETUP_FILES_CHANGED.into());
                        this.setup_replan(cx);
                    }
                    Err(why) => s.commit_error = Some(why),
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }

    /// Starts the repair of the tools the box lacks: asks coop for the plan that pins them, which
    /// is shown before anything is written or built.
    pub fn setup_fix_tools(&mut self, cx: &mut Context<Self>) {
        if self.mode == Mode::Demo {
            return self.say("Simulated data. On this Mac it would run  coop init --plan --json --pin-tools", cx);
        }
        let Some(s) = self.setup.as_mut() else { return };
        let check = s.tool_check.as_ref().or(s.plan.as_ref().and_then(|p| p.tool_check.as_ref()));
        let tools: Vec<String> = check.map(|c| c.fixable().iter().map(|t| t.name.clone()).collect()).unwrap_or_default();
        if tools.is_empty() || s.prepare.is_some() || s.base.is_some() {
            return;
        }
        // Its own count: a new fix drops an older fix's answer, never the page's plan.
        s.previews += 1;
        let choices = s.fix_choices();
        s.fix = Some(ToolFix::new(tools, choices.clone(), s.previews));
        let (dir, asked, opened) = (s.dir.clone(), s.previews, s.opened);
        cx.spawn(async move |this, cx| {
            let plan = cx.background_executor().spawn(async move { setup::plan(&dir, &choices) }).await;
            let _ = this.update(cx, |this, cx| {
                let ours = |s: &&mut Setup| s.opened == opened && s.fix.as_ref().is_some_and(|f| f.asked == asked);
                let Some(s) = this.setup.as_mut().filter(ours) else { return };
                s.fix_planned(plan);
                this.scroll("setup-page").handle.scroll_to_bottom();
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }

    /// Closes the repair. Before the yes nothing was written; after a failure what was done stays.
    pub fn setup_close_fix(&mut self, cx: &mut Context<Self>) {
        let idle = |s: &&mut Setup| {
            s.fix.as_ref().is_some_and(|f| matches!(f.stage, FixStage::Review | FixStage::Failed | FixStage::Planning))
        };
        if let Some(s) = self.setup.as_mut().filter(idle) {
            s.fix = None;
            cx.notify();
        }
    }

    /// The person's yes: writes the plan on screen, and nothing else, then builds the project's
    /// sandbox with the command coop names for its network mode, then checks the tools.
    pub fn setup_confirm_fix(&mut self, cx: &mut Context<Self>) {
        let Some(s) = self.setup.as_mut() else { return };
        let Some(fix) = s.fix.as_mut().filter(|f| f.stage == FixStage::Review) else { return };
        let Some(digest) = fix.plan.as_ref().map(|p| p.digest.clone()) else { return };
        (fix.stage, fix.note) = (FixStage::Applying, None);
        let (dir, choices, opened) = (s.dir.clone(), fix.choices.clone(), s.opened);
        cx.spawn(async move |this, cx| {
            let done = cx
                .background_executor()
                .spawn(async move {
                    let done = setup::apply(&dir, &digest, &choices, false);
                    // The files decide the build: a project with a box Dockerfile now builds it.
                    let check = matches!(done, Ok(Applied::Done(None))).then(|| setup::check(&dir));
                    (done, check)
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                let Some(s) = this.setup.as_mut().filter(|s| s.opened == opened) else { return };
                let (done, check) = done;
                let written = matches!(done, Ok(Applied::Done(None)) | Ok(Applied::Differs(_)));
                let build = s.fix_applied(done);
                if build {
                    match check {
                        Some(Ok(check)) if !check.prepare.is_empty() => {
                            s.prepare_seen = check.prepare.clone();
                            s.check = Some(check);
                        }
                        Some(Err(why)) => {
                            if let Some(fix) = s.fix.as_mut() {
                                let why = format!("The files were changed. co:op could not say how to build the sandbox: {why}");
                                fix.fail("The sandbox was not rebuilt", why);
                            }
                        }
                        _ => {
                            if let Some(fix) = s.fix.as_mut() {
                                fix.fail("The sandbox was not rebuilt", "The files were changed, but co:op did not say how to build this project.");
                            }
                        }
                    }
                }
                if written {
                    this.setup_replan(cx);
                }
                if build && this.setup.as_ref().is_some_and(|s| s.fix.as_ref().is_some_and(|f| f.stage == FixStage::Building)) {
                    this.setup_fix_build(cx);
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }

    /// Builds the project's sandbox for the fix: on the yes, and again after a failed build.
    pub fn setup_fix_build(&mut self, cx: &mut Context<Self>) {
        let Some(s) = self.setup.as_mut() else { return };
        let builds = |f: &&mut ToolFix| f.stage == FixStage::Building || (f.stage == FixStage::Failed && f.retry_build);
        let base = s.base.is_some();
        let Some(fix) = s.fix.as_mut().filter(builds) else { return };
        (fix.stage, fix.note, fix.retry_build) = (FixStage::Building, None, false);
        if base {
            fix.fail("The sandbox was not rebuilt", "co:op’s client image is being built. Try again when it is done.");
            fix.retry_build = true;
            return cx.notify();
        }
        // A build that was running before the fix's own: the fix waits for it, then builds.
        if s.prepare.is_some() {
            fix.waits = true;
            return cx.notify();
        }
        s.prepare_step.set(Default::default());
        self.setup_prepare_with(false, cx);
        if let Some(s) = self.setup.as_mut().filter(|s| s.prepare.is_none())
            && let Some(fix) = s.fix.as_mut()
        {
            let why = "The build did not start. Check that the container runtime is running, then try again.";
            fix.fail("The sandbox was not rebuilt", why);
            fix.retry_build = true;
        }
        cx.notify();
    }

    /// Checks the tools for the fix after its build, or waits for a check that was running already.
    pub fn setup_fix_check(&mut self, cx: &mut Context<Self>) {
        let Some(s) = self.setup.as_mut() else { return };
        if s.checking_tools {
            if let Some(fix) = s.fix.as_mut() {
                fix.waits = true;
            }
            return cx.notify();
        }
        self.setup_check_tools(cx);
    }

    /// Shows the project's own .tool-versions as the commit would hold it. Nothing is committed
    /// before the person presses the preview's own commit button.
    pub fn setup_preview_tool_versions(&mut self, cx: &mut Context<Self>) {
        let Some(s) = self.setup.as_mut() else { return };
        s.tool_versions_preview = s.plan.as_ref().and_then(|p| p.uncommitted_tool_versions.clone());
        s.tool_versions_error = None;
        cx.notify();
    }

    /// Closes the preview. Nothing was committed.
    pub fn setup_close_tool_versions(&mut self, cx: &mut Context<Self>) {
        if let Some(s) = self.setup.as_mut().filter(|s| !s.committing_tool_versions) {
            (s.tool_versions_preview, s.tool_versions_error) = (None, None);
            cx.notify();
        }
    }

    /// Commits the .tool-versions on screen, and only it, under the digest it was shown with. co:op
    /// refuses when the file changed since, and then the page reads the plan again.
    pub fn setup_commit_tool_versions(&mut self, cx: &mut Context<Self>) {
        let Some(s) = self.setup.as_mut() else { return };
        let ready = !s.committing_tool_versions && !s.planning && s.tool_versions_unseen().is_none();
        let Some(shown) = s.tool_versions_preview.clone().filter(|_| ready) else { return };
        if self.mode == Mode::Demo {
            return self.say("Simulated data. On this Mac it would run  coop init --commit <digest> --tool-versions --sign --json", cx);
        }
        (s.committing_tool_versions, s.tool_versions_error) = (true, None);
        let (dir, opened) = (s.dir.clone(), s.opened);
        cx.spawn(async move |this, cx| {
            let done = cx.background_executor().spawn(async move { setup::commit_tool_versions(&dir, &shown.digest) }).await;
            let _ = this.update(cx, |this, cx| {
                let Some(s) = this.setup.as_mut().filter(|s| s.opened == opened) else { return };
                s.committing_tool_versions = false;
                match done {
                    Ok(setup::Committed::Done(_)) => {
                        s.tool_versions_preview = None;
                        this.say("Committed .tool-versions as “Add .tool-versions”. A fork’s box can be built now.", cx);
                        this.setup_replan(cx);
                    }
                    Ok(setup::Committed::Stale) => {
                        s.tool_versions_preview = None;
                        let why = ".tool-versions changed since it was shown, so nothing was committed. Look at it again.";
                        s.tool_versions_error = Some(why.into());
                        this.setup_replan(cx);
                    }
                    // The commit may have landed before Git refused a conflicting index edit.
                    // Close the preview so replanning cannot report it as an uncommitted edit.
                    Err(why) => {
                        s.tool_versions_preview = None;
                        s.tool_versions_error = Some(why.clone());
                        // A failure toast as well: if the commit landed after all, replanning
                        // drops the line whose notice holds the reason.
                        this.warn(why, cx);
                        this.setup_replan(cx);
                    }
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }

    /// Asks coop to run each detected language's version command in the project's box. co:op
    /// gives the box no network, builds nothing and changes no file.
    pub fn setup_check_tools(&mut self, cx: &mut Context<Self>) {
        if self.mode == Mode::Demo {
            return self.say("Simulated data. On this Mac it would run  coop init --check-tools --json", cx);
        }
        let Some(s) = self.setup.as_mut().filter(|s| !s.checking_tools) else { return };
        (s.checking_tools, s.tools_error) = (true, None);
        let generation = s.tool_generation;
        let (dir, opened) = (s.dir.clone(), s.opened);
        cx.spawn(async move |this, cx| {
            let done = cx.background_executor().spawn(async move { setup::check_tools(&dir) }).await;
            let _ = this.update(cx, |this, cx| {
                let Some(s) = this.setup.as_mut().filter(|s| s.opened == opened) else { return };
                s.checking_tools = false;
                if generation != s.tool_generation && s.fix.is_none() {
                    cx.notify();
                    return;
                }
                let next = s.fix_checked(&done);
                match done {
                    Ok(check) => s.tool_check = Some(check),
                    // A fix that was waiting for this check says why itself.
                    Err(why) if s.fix.is_none() => s.tools_error = Some(why),
                    Err(_) => {}
                }
                match next {
                    FixNext::Done(found) => this.say(format!("The box has the tools now. {found}"), cx),
                    FixNext::Check => this.setup_fix_check(cx),
                    _ => {}
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }

    /// Copies the section coop would add, for a file it will not edit.
    pub fn copy_setup_instructions(&mut self, cx: &mut Context<Self>) {
        let Some(text) = self.setup.as_ref().and_then(|s| s.plan.as_ref()?.instructions.as_ref().map(|i| i.text.clone())) else { return };
        cx.write_to_clipboard(ClipboardItem::new_string(text));
        self.say("Copied. Paste it into AGENTS.md where it fits your own text.", cx);
    }

    pub fn setup_review(&mut self, cx: &mut Context<Self>) {
        let Some(s) = self.setup.as_mut() else { return };
        // The review opens on what each group of files is for; a file opens with a press.
        s.reviewing = !s.reviewing;
        // Closed: a move to the list still waiting is dropped.
        s.reveal_files.set(false);
        let opened = s.reviewing;
        cx.notify();
        if opened {
            self.setup_review_open(cx);
        }
    }

    /// Brings the open file list into view on the first frame that lays it out, however late:
    /// in a short window, or above an open console, it opens below the bottom edge.
    fn setup_review_open(&mut self, cx: &mut Context<Self>) {
        if let Some(s) = self.setup.as_ref().filter(|s| s.reviewing) {
            s.reveal_files.set(true);
            cx.notify();
        }
    }

    pub fn setup_show_file(&mut self, path: &str, cx: &mut Context<Self>) {
        if let Some(s) = self.setup.as_mut() {
            s.open_file = Some(path.to_string());
            cx.notify();
        }
    }

    /// Folds or unfolds one group of the setup review's files.
    pub fn setup_toggle_group(&mut self, group: setup::Purpose, cx: &mut Context<Self>) {
        let Some(s) = self.setup.as_mut() else { return };
        let Some(plan) = s.plan.as_ref() else { return };
        toggle_group(plan, &mut s.unfolded, &mut s.open_file, group);
        cx.notify();
    }

    /// Folds or unfolds one group of the tool fix's files.
    pub fn setup_fix_toggle_group(&mut self, group: setup::Purpose, cx: &mut Context<Self>) {
        let Some(fix) = self.setup.as_mut().and_then(|s| s.fix.as_mut()) else { return };
        let Some(plan) = fix.plan.as_ref() else { return };
        if toggle_group(plan, &mut fix.unfolded, &mut fix.open_file, group) {
            fix.rows = Arc::default();
        }
        cx.notify();
    }

    /// Opens one file of the tool fix's change in its viewer.
    pub fn setup_fix_show_file(&mut self, path: &str, cx: &mut Context<Self>) {
        if let Some(fix) = self.setup.as_mut().and_then(|s| s.fix.as_mut()) {
            fix.show(Some(path));
            cx.notify();
        }
    }

    /// Writes the files of the plan on screen. co:op refuses when the folder changed since.
    pub fn setup_apply(&mut self, review: Option<&SetupReview>, cx: &mut Context<Self>) {
        let Some(s) = self.setup.as_mut() else { return };
        if review.is_some() && review != s.review_action().as_ref() {
            return self.say("The setup changed. Review the files and the build again.", cx);
        }
        let Some(plan) = s.plan.as_ref().filter(|p| {
            s.reviewing
                && p.ready
                && p.fork.is_none()
                && s.writes(p)
                && !s.applying
                && !s.planning
                && s.instructions_preview.is_none()
                && s.plan_error.is_none()
                && !s.committing
                && !s.committing_tool_versions
        }) else {
            return;
        };
        let reviewed = review.is_some();
        let build = review.and_then(|r| r.build.clone());
        s.applying = true;
        s.apply_error = None;
        let (dir, digest, choices, opened) = (s.dir.clone(), plan.digest.clone(), s.choices.clone(), s.opened);
        cx.spawn(async move |this, cx| {
            let done = cx.background_executor().spawn(async move { setup::apply(&dir, &digest, &choices, reviewed) }).await;
            let _ = this.update(cx, |this, cx| {
                let Some(s) = this.setup.as_mut().filter(|s| s.opened == opened) else { return };
                s.applying = false;
                match done {
                    Ok(Applied::Done(commit_error)) => {
                        s.reviewing = false;
                        s.commit_error = commit_error;
                        s.reviewed_build = build;
                        s.check = None;
                        s.invalidate_tools();
                        // The repository exists now, so the choice is spent.
                        s.choices.git_init = false;
                        s.choices.pin_tools = false;
                        s.choices.add_instructions = false;
                        s.accepted_instructions = None;
                        this.setup_replan(cx);
                    }
                    Ok(Applied::Stale(plan)) => {
                        let why = "The folder changed since these files were shown, so nothing was written. Look at them again.";
                        s.apply_error = Some(("The files were not written", why.into()));
                        let kept = s.keep_accepted(&plan);
                        s.open_file = None;
                        (s.plan, s.reviewing) = (Some(*plan), true);
                        if !kept {
                            this.setup_replan(cx);
                        }
                    }
                    Ok(Applied::Differs(paths)) => {
                        s.apply_error = Some(("The files were written, with a difference", format!(
                            "The files were written, and {} not what was shown: {}.",
                            if paths.len() == 1 { "one is" } else { "some are" },
                            paths.join(", ")
                        )));
                        this.setup_replan(cx);
                    }
                    Err(why) => s.apply_error = Some(("The files were not written", why)),
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }

    /// Signs in to an agent in the console, where its questions and its code can be read. The
    /// agent whose sign-in is running gets its panel shown again. Another agent's sign-in is
    /// stopped first, so a wrong press costs nothing.
    pub fn setup_connect(&mut self, agent: &str, cx: &mut Context<Self>) {
        let Some(s) = self.setup.as_ref() else { return };
        // A sign-in runs in the box, so it waits for the build of the box's image.
        if s.sign_in_waits() {
            return;
        }
        let dir = s.dir.clone();
        if let Some((running, console)) = s.login.clone() {
            // A tab closed by hand stopped its sign-in, so there is nothing to show again.
            let open = self.consoles.iter().any(|c| Arc::ptr_eq(c, &console));
            if running == agent && open {
                return self.show_console(console, cx);
            }
            self.remove_console(&console);
            if let Some(s) = self.setup.as_mut() {
                s.login = None;
            }
        }
        if let (Some(console), Some(s)) = (self.sign_in_console(agent, &dir, cx), self.setup.as_mut()) {
            s.login = Some((agent.to_string(), console));
        }
    }

    pub fn setup_start_apple(&mut self, cx: &mut Context<Self>) {
        cx.spawn(async move |this, cx| {
            let cli = cx.background_executor().spawn(async { live::selected_runtime() }).await;
            let _ = this.update(cx, |this, cx| {
                let Some(cli) = cli.filter(|s| live::is_apple(s)) else {
                    return this.warn("Apple Container is no longer selected. Check the runtime settings.", cx);
                };
                let home = std::env::var("HOME").unwrap_or_else(|_| "/".into());
                this.console("Start Apple Container", &home, &[cli, "system".into(), "start".into()], false, cx);
            });
        })
        .detach();
    }

    /// Opens the app that runs containers. The page notices by itself once it answers.
    pub fn setup_start_runtime(&mut self, cx: &mut Context<Self>) {
        let Some((name, path)) = setup::runtime_app() else { return };
        match std::process::Command::new("/usr/bin/open").args(["-g", "-a", path]).spawn() {
            Ok(_) => self.say(format!("Starting {name}"), cx),
            Err(err) => self.warn(format!("Could not start {name}: {err}"), cx),
        }
    }

    /// Fetches the rest of a shallow clone's history in the app, listed in the background work
    /// (`ui::fetch_history`). The person asked for it; setup never fetches by itself, and never in
    /// a fork, whose agent writes the .git/config a fetch obeys.
    pub fn setup_fetch_history(&mut self, cx: &mut Context<Self>) {
        let Some(s) = self.setup.as_ref().filter(|s| s.plan.as_ref().is_some_and(Plan::offers_fetch)) else { return };
        if self.history_fetch.as_ref().is_some_and(|op| op.state.lock().is_ok_and(|st| st.exit.is_none())) {
            return;
        }
        let (dir, demo) = (s.dir.clone(), self.mode == Mode::Demo);
        let op = history_op(&s.name, &dir);
        self.history_fetch = Some(op.clone());
        cx.notify();
        cx.spawn(async move |this, cx| {
            let run = op.clone();
            let exit = cx.background_executor().spawn(async move { crate::ui::fetch_history(&run, &dir, demo) }).await;
            let _ = this.update(cx, |this, cx| this.fetched_history(&op, exit, cx));
        })
        .detach();
    }

    /// Says how Fetch the full history ended. After a fetch the page reads the folder again; a
    /// failure shows its output on a press, and one for sign-in leaves Fetch in a terminal on the
    /// Git line.
    fn fetched_history(&mut self, op: &Arc<model::Op>, exit: i32, cx: &mut Context<Self>) {
        self.live.poke.store(true, Ordering::Relaxed);
        if exit == 0 {
            self.say("Fetched the full history.", cx);
            let here = self.setup.as_mut().filter(|s| s.dir == op.target);
            match self.mode {
                // The simulated folder has its history now.
                Mode::Demo => here.and_then(|s| s.plan.as_mut()).into_iter().for_each(|p| p.history_unreadable = false),
                _ if here.is_some() => self.setup_replan(cx),
                _ => {}
            }
            return cx.notify();
        }
        let auth = op.state.lock().is_ok_and(|s| s.push_failure.as_ref().is_some_and(|f| f.reason == model::AUTH_FAILED));
        let says = match auth {
            true => "Git needs a password or a passphrase to fetch the full history. Fetch in a terminal asks for it.",
            false => "co:op could not fetch the full history. The output says why.",
        };
        self.say_failed("Fetch the full history", says, &op.target, "", cx);
        self.offer_output(crate::ui::Work::Op(op.clone()));
    }

    /// Fetch the full history in a console, where Git can ask for a password: offered only after
    /// the fetch in the app failed for sign-in.
    pub fn setup_fetch_history_in_terminal(&mut self, cx: &mut Context<Self>) {
        let Some(s) = self.setup.as_ref().filter(|s| s.plan.as_ref().is_some_and(Plan::offers_fetch)) else { return };
        let dir = s.dir.clone();
        self.console("Fetch the full history", &dir, &["git", "fetch", "--unshallow"].map(String::from), false, cx);
    }

    /// Shows the runtime's line as checking again at once. The page asks coop every few seconds,
    /// and a failed answer puts the line back with coop's reason.
    pub fn setup_recheck(&mut self, cx: &mut Context<Self>) {
        if let Some(s) = self.setup.as_mut() {
            s.check_error = None;
        }
        cx.notify();
    }

    /// Runs the commands coop named as the fix, one after another, each in a tab of the app and
    /// as its own argument list. A step that fails keeps its tab open and runs nothing after it;
    /// when the last one worked the page reads the project again.
    pub fn setup_run_fix(&mut self, steps: Vec<Vec<String>>, cx: &mut Context<Self>) {
        let Some(dir) = self.setup.as_ref().map(|s| s.dir.clone()) else { return };
        if self.mode == Mode::Demo {
            let line = steps.iter().map(|argv| crate::model::shell_line(argv)).collect::<Vec<_>>().join(", then ");
            return self.say(format!("Simulated data. On this Mac it would run  {line}"), cx);
        }
        let mut steps = steps.into_iter();
        let Some(first) = steps.next() else { return };
        let Some(mut console) = self.start_console("Run the fix", &dir, &first, false, cx) else { return };
        self.show_console(console.clone(), cx);
        let mut rest: Vec<Vec<String>> = steps.collect();
        cx.spawn(async move |this, cx| {
            loop {
                cx.background_executor().timer(Duration::from_millis(400)).await;
                let Some(code) = console.text.lock().unwrap_or_else(|e| e.into_inner()).exit else { continue };
                let next = this.update(cx, |this, cx| {
                    // A tab closed by hand stopped the fix.
                    if code != 0 || !this.consoles.iter().any(|c| Arc::ptr_eq(c, &console)) {
                        return None;
                    }
                    if rest.is_empty() {
                        this.say("The fix ran", cx);
                        this.setup_replan(cx);
                        return None;
                    }
                    this.remove_console(&console);
                    let started = this.start_console("Run the fix", &dir, &rest.remove(0), false, cx)?;
                    this.show_console(started.clone(), cx);
                    Some(started)
                });
                match next {
                    Ok(Some(started)) => console = started,
                    _ => return,
                }
            }
        })
        .detach();
    }

    /// Asks macOS to install Apple's command line tools, which include Git.
    pub fn setup_install_git(&mut self, cx: &mut Context<Self>) {
        match std::process::Command::new("/usr/bin/xcode-select").arg("--install").spawn() {
            Ok(_) => self.say("macOS is asking to install its developer tools, which include Git", cx),
            Err(err) => self.warn(format!("Could not ask macOS to install Git: {err}"), cx),
        }
    }

    /// Builds the box image every agent starts from, without opening its output: the Sandbox
    /// line shows how far it is. It runs from the home folder, where `coop build --egress open`
    /// builds co:op's own image and reads nothing of a project.
    pub fn setup_build_base(&mut self, cx: &mut Context<Self>) {
        self.setup_build(false, cx);
    }

    /// Builds the images of filtered networking and checks that the filter works on this Mac.
    /// A sign-in and a first run do the same when it is missing, while the person waits.
    pub fn setup_build_network(&mut self, cx: &mut Context<Self>) {
        self.setup_build(true, cx);
    }

    /// Starts again the part of the sandbox's build that failed.
    pub fn setup_build_again(&mut self, cx: &mut Context<Self>) {
        let network = self.setup.as_ref().is_some_and(|s| s.base_network);
        self.setup_build(network, cx);
    }

    fn setup_build(&mut self, network: bool, cx: &mut Context<Self>) {
        if self.mode == Mode::Demo || self.setup.as_ref().is_none_or(|s| s.base.is_some()) {
            return;
        }
        // The step before this one worked, so its tab has nothing left to say.
        let finished: Vec<Arc<Console>> = self
            .consoles
            .iter()
            .filter(|c| c.label == "Build the client image" && c.text.lock().unwrap_or_else(|e| e.into_inner()).exit == Some(0))
            .cloned()
            .collect();
        for console in &finished {
            self.remove_console(console);
        }
        let home = std::env::var("HOME").unwrap_or_default();
        let words: &[&str] = if network { &["coop", "net", "setup"] } else { &["coop", "build", "--egress", "open"] };
        let argv: Vec<String> = words.iter().map(|w| w.to_string()).collect();
        let started = self.start_console("Build the client image", &home, &argv, false, cx);
        if let Some(console) = &started {
            console.asks_nothing.store(true, Ordering::Relaxed);
        }
        if let Some(s) = self.setup.as_mut() {
            s.base_started = true;
            s.base_network = network;
            s.base_failed = started.is_none();
            (s.base_stopped, s.base_at) = (false, started.is_some().then(std::time::Instant::now));
            s.base_step.set(Default::default());
            s.base = started;
        }
        cx.notify();
    }

    /// Opens the output of the box image's build.
    pub fn setup_show_build(&mut self, cx: &mut Context<Self>) {
        if let Some(console) = self.setup.as_ref().and_then(|s| s.base.clone()).or_else(|| {
            self.consoles.iter().rev().find(|c| c.label == "Build the client image").cloned()
        }) {
            self.show_console(console, cx);
        }
    }

    /// Builds what the first run needs, in the console, so that run starts at once.
    pub fn setup_prepare(&mut self, cx: &mut Context<Self>) {
        self.setup_prepare_with(true, cx);
    }

    /// `show` opens the build's tab, as a press does; a build the page starts by itself runs in the
    /// background work and opens no tab.
    fn setup_prepare_with(&mut self, show: bool, cx: &mut Context<Self>) {
        let Some(s) = self.setup.as_ref() else { return };
        let Some(argv) = s.check.as_ref().map(|c| c.prepare.clone()).filter(|a| !a.is_empty() && s.prepare.is_none()) else { return };
        if self.mode == Mode::Demo {
            return self.say(format!("Simulated data. On this Mac it would run  {}", crate::model::shell_line(&argv)), cx);
        }
        let dir = s.dir.clone();
        let command = match &s.reviewed_build {
            Some(_) if !s.needs_build_approval() => return,
            Some(digest) => vec!["coop".into(), "build".into(), "--setup-digest".into(), digest.clone()],
            None => argv.clone(),
        };
        let started = self.start_console("Prepare the sandbox", &dir, &command, false, cx);
        // The build can change which tools the box has.
        if let Some(s) = self.setup.as_mut() {
            s.reviewed_build = None;
            s.invalidate_tools();
        }
        if let (true, Some(console)) = (show, &started) {
            self.show_console(console.clone(), cx);
        }
        if let Some(s) = self.setup.as_mut() {
            s.prepare_started = true;
            s.prepare_failed = started.is_none();
            (s.prepare_stopped, s.prepare_at) = (false, started.is_some().then(std::time::Instant::now));
            s.prepare = started;
            s.prepare_cmd = argv;
        }
        cx.notify();
    }

    /// The name the Stop of a setup build is armed under.
    pub fn setup_stop_key(image: bool) -> String {
        format!("setup-stop:{}", if image { "image" } else { "project" })
    }

    /// Stops the long build of a setup line: the box image's (`image`) or the project sandbox's,
    /// which a tool fix's rebuild also runs. It ends the command this page started, and what
    /// that command started, never another process. Its tab stays with what it printed.
    pub fn setup_stop_build(&mut self, image: bool, cx: &mut Context<Self>) {
        let key = Self::setup_stop_key(image);
        if !self.delete_waits(&key) {
            return self.arm(key, cx);
        }
        self.delete_armed = None;
        let Some(console) = self.setup.as_mut().and_then(|s| s.stop_build(image)) else { return };
        console.stop();
        self.say(if image { "Stopped the client image build" } else { "Stopped the sandbox build" }, cx);
    }

    /// Opens the output of the project's sandbox build.
    pub fn setup_show_prepare(&mut self, cx: &mut Context<Self>) {
        if let Some(console) = self.setup.as_ref().and_then(|s| s.prepare.clone()) {
            self.show_console(console, cx);
        }
    }

    /// Opens the output of the project's sandbox build, the last one when none runs.
    pub fn setup_show_prepare_output(&mut self, cx: &mut Context<Self>) {
        let Some(s) = &self.setup else { return };
        let last = || self.consoles.iter().rev().find(|c| c.label == "Prepare the sandbox" && c.dir == s.dir);
        if let Some(console) = s.prepare.as_ref().or_else(last).cloned() {
            self.show_console(console, cx);
        }
    }

    /// The project joins the list and opens on its tasks.
    pub fn setup_finish(&mut self, _window: &mut Window, cx: &mut Context<Self>) {
        let Some(s) = self.setup.take() else { return };
        // The builds this page ran are done with: a tab of one that worked closes with the page.
        // One that failed stays, with what it printed.
        let finished: Vec<Arc<Console>> = self
            .consoles
            .iter()
            .filter(|c| c.label == "Build the client image" || (c.label == "Prepare the sandbox" && c.dir == s.dir))
            .filter(|c| c.text.lock().unwrap_or_else(|e| e.into_inner()).exit == Some(0))
            .cloned()
            .collect();
        for console in &finished {
            self.remove_console(console);
        }
        live::add_project(&s.dir);
        self.opened_project = true;
        self.live.poke.store(true, Ordering::Relaxed);
        self.set_scope(Some(s.name.clone()), None, cx);
        self.go(Page::Tasks, cx);
        // What the person typed in New project becomes the first task's draft, in place of the
        // setup task's panel. The setup task is still filed, and stays on the board.
        let idea = s.idea.clone().filter(|idea| !idea.trim().is_empty());
        if let Some(idea) = &idea
            && self.mode != Mode::Demo
        {
            self.open_idea = Some((s.name.clone(), idea.clone(), std::time::Instant::now()));
        }
        // Only a first setup gets a verification task. The user chooses when to run it.
        if s.files_task() {
            if self.mode == Mode::Demo {
                self.say("Simulated: filed the setup task", cx);
            } else if idea.is_some() {
                self.run_quiet(s.dir.clone(), model::setup_task(), "Filed the setup task. It is in Todo.".into(), cx);
            } else {
                // It opens once the queue holds it, with Run as its main action.
                let (name, title) = (s.name.clone(), model::setup_task()[3].clone());
                self.run_then(s.dir.clone(), model::setup_task(), "Filed the setup task.".into(), move |this, _| {
                    this.open_filed = Some((name, title, std::time::Instant::now()))
                }, cx);
            }
        }
    }

    /// Leaves the setup page. Files already written stay; nothing else was changed.
    pub fn setup_close(&mut self, cx: &mut Context<Self>) {
        if self.setup.take().is_some() {
            cx.notify();
        }
    }

    pub fn copy_setup_prompt(&mut self, cx: &mut Context<Self>) {
        let Some(setup) = &self.setup else { return };
        cx.write_to_clipboard(ClipboardItem::new_string(setup::agent_prompt(&setup.dir, &setup.choices)));
        // The link says Copied in place for two seconds, then its label again.
        if let Some(s) = self.setup.as_mut() {
            s.prompt_copied = Some(std::time::Instant::now());
        }
        cx.notify();
        cx.spawn(async move |this, cx| {
            cx.background_executor().timer(PROMPT_COPIED).await;
            let _ = this.update(cx, |_, cx| cx.notify());
        })
        .detach();
    }

    /// Shows the simulated project in this window. The real sources idle while it is shown.
    pub fn enter_demo(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        self.switch_world(Mode::Demo, window, cx);
    }

    /// Returns from the simulated project to this Mac's real state.
    pub fn leave_demo(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        self.switch_world(Mode::Live, window, cx);
    }

    /// Links `coop` on the PATH to the coop this app carries, for use in a terminal.
    pub fn install_command(&mut self, cx: &mut Context<Self>) {
        use crate::shelltool::{self, Installed};
        let Some(own) = live::bundle_dir().map(|d| d.join("coop")).filter(|p| p.is_file()) else {
            self.warn("This build of the app has no coop command to install.", cx);
            return;
        };
        // An app run from its disk image, or one macOS runs from a hidden copy because it was
        // never moved, is at a path that is gone after an eject or a restart.
        if own.starts_with("/Volumes") || own.components().any(|c| c.as_os_str() == "AppTranslocation") {
            self.warn("The app runs from a temporary place. Move it to the Applications folder, open it from there, and try again.", cx);
            return;
        }
        cx.spawn(async move |this, cx| {
            let done = cx
                .background_executor()
                .spawn(async move {
                    let home = std::env::var("HOME").unwrap_or_default();
                    shelltool::install_for_shell(&own, &home)
                })
                .await;
            let _ = this.update(cx, |this, cx| match done {
                Installed::Linked { at, on_path: true } => this.say(format!("The coop command is installed at {}. A new terminal window has it.", tilde(&at)), cx),
                Installed::Linked { at, on_path: false } => this.warn(format!("Installed coop at {}, but a new terminal could not find it.", tilde(&at)), cx),
                Installed::Foreign { at } => this.warn(format!("Another coop is installed at {}, so it was left as it is. Remove it, then try again.", tilde(&at)), cx),
                Installed::Failed { at, why } => this.warn(format!("Could not install the coop command at {}: {why}", tilde(&at)), cx),
            });
        })
        .detach();
    }

    /// Removes the link `install_command` made, and nothing else.
    pub fn remove_command(&mut self, cx: &mut Context<Self>) {
        use crate::shelltool::{self, Removed};
        let home = std::env::var("HOME").unwrap_or_default();
        cx.spawn(async move |this, cx| {
            let done = cx.background_executor().spawn(async move { shelltool::remove(&shelltool::folders(&home)) }).await;
            let _ = this.update(cx, |this, cx| match done {
                Removed::Unlinked { at } => this.say(format!("Removed the coop command from {}.", tilde(&at)), cx),
                Removed::Foreign { at } => {
                    this.warn(format!("The coop at {} was not installed by this app, so it was left as it is.", tilde(&at)), cx)
                }
                Removed::Absent => this.say("This app’s coop command is not installed.", cx),
                Removed::Failed { at, why } => this.warn(format!("Could not remove {}: {why}", tilde(&at)), cx),
            });
        })
        .detach();
    }
}

/// A path as a person writes it, with ~ for their home folder.
pub fn tilde(path: &std::path::Path) -> String {
    let shown = path.display().to_string();
    match std::env::var("HOME") {
        Ok(home) if !home.is_empty() && shown.starts_with(&format!("{home}/")) => format!("~{}", &shown[home.len()..]),
        _ => shown,
    }
}

pub fn folder_name(path: &str) -> String {
    std::path::Path::new(path).file_name().map(|n| n.to_string_lossy().into_owned()).unwrap_or_else(|| path.to_string())
}

/// The New project form: a folder to make inside one the person chose in the system's folder
/// picker, and what they want to build there.
pub struct NewProject {
    pub name: gpui::Entity<crate::input::TextInput>,
    pub idea: gpui::Entity<crate::input::TextInput>,
    /// The folder the project goes in, as the folder picker gave it. Nothing is made before one
    /// is chosen.
    pub parent: Option<String>,
    /// Why the last Create did not make the folder.
    pub error: Option<String>,
    /// What the screenshot stages show for the folder, in place of looking on this Mac.
    pub staged: Option<Found>,
    /// The address to copy the project from: the form is Clone from a URL.
    pub url: Option<gpui::Entity<crate::input::TextInput>>,
    /// The copy running now.
    pub cloning: Option<Cloning>,
    /// Why the last copy did not finish.
    pub failure: Option<live::CloneFailure>,
    _watch: Vec<gpui::Subscription>,
}

/// A clone that runs: Stop sets `stop`, and `progress` holds git's newest progress line.
pub struct Cloning {
    pub stop: Arc<std::sync::atomic::AtomicBool>,
    pub progress: Arc<std::sync::Mutex<String>>,
    pub started: std::time::Instant,
}

/// What is at the path a new project's folder would take.
#[derive(Clone, Copy, Debug, PartialEq)]
pub enum Found {
    /// Nothing: the folder is made.
    Free,
    /// An empty folder: it is used as it is.
    Empty,
    /// A folder with files in it: never written into, offered to open instead.
    Holds,
    /// A file, a link or something else that is not a plain folder.
    Other,
}

impl Found {
    /// What is at `path` now. A link is never followed: it counts as something else.
    pub fn at(path: &std::path::Path) -> Found {
        match std::fs::symlink_metadata(path) {
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => Found::Free,
            Ok(m) if m.is_dir() => match std::fs::read_dir(path).map(|mut d| d.next().is_none()) {
                Ok(true) => Found::Empty,
                _ => Found::Holds,
            },
            _ => Found::Other,
        }
    }

    /// Why Create cannot use the path, or `None` when it can.
    pub fn refusal(self) -> Option<&'static str> {
        match self {
            Found::Free | Found::Empty => None,
            Found::Holds => Some("A folder with this name already exists and has files. Open it instead, or choose another name."),
            Found::Other => Some("Something that is not a folder has this name there. Choose another name."),
        }
    }
}

/// The folder a new project takes: `name` inside `parent`. A name is one folder's name, never a
/// path, and never read as an option by a program it is given to. Err says why it cannot be used.
pub fn new_folder(parent: Option<&str>, name: &str) -> Result<std::path::PathBuf, &'static str> {
    let name = name.trim();
    if name.is_empty() {
        return Err("Type the project’s name.");
    }
    if name.contains(['/', '\\', ':']) {
        return Err("A name cannot contain / or \\ or :.");
    }
    if name == "." || name.contains("..") {
        return Err("A name cannot be . or contain two dots in a row.");
    }
    if name.starts_with('-') {
        return Err("A name cannot start with -.");
    }
    if name.chars().any(char::is_control) {
        return Err("A name cannot contain a line break or a tab.");
    }
    if name.len() > 255 {
        return Err("The name is longer than a folder name can be.");
    }
    let Some(parent) = parent.filter(|p| !p.is_empty()) else { return Err("Choose where the project goes.") };
    Ok(std::path::Path::new(parent).join(name))
}

/// Why a new project's folder was not made, in plain words, with the path it was made at.
pub fn not_made(path: &str, err: &std::io::Error) -> String {
    use std::io::ErrorKind;
    let why = match err.kind() {
        ErrorKind::PermissionDenied => "This Mac does not let co:op write in the folder you chose.".to_string(),
        ErrorKind::AlreadyExists => "Something with this name appeared there meanwhile. Choose another name.".to_string(),
        ErrorKind::NotFound => "The folder you chose is not there any more. Choose it again.".to_string(),
        ErrorKind::ReadOnlyFilesystem => "The disk of the folder you chose is read-only.".to_string(),
        ErrorKind::StorageFull => "The disk is full.".to_string(),
        _ => format!("The system said: {err}."),
    };
    format!("{why} {path}")
}

impl NewProject {
    /// Nothing was typed, no folder chosen and no copy runs: leaving loses nothing.
    pub fn untouched(&self, cx: &gpui::App) -> bool {
        let empty = |f: &gpui::Entity<crate::input::TextInput>| f.read(cx).text().trim().is_empty();
        self.parent.is_none() && self.cloning.is_none() && empty(&self.name) && empty(&self.idea) && self.url.as_ref().is_none_or(empty)
    }

    /// What is wrong with the typed name itself, shown under its field. `None` for an empty name.
    pub fn name_error(&self, cx: &gpui::App) -> Option<&'static str> {
        let name = self.name.read(cx).text();
        if name.trim().is_empty() {
            return None;
        }
        new_folder(Some("/"), &name).err()
    }

    /// The form's folder and what is there, or why Create cannot run.
    pub fn target(&self, cx: &gpui::App) -> Result<(std::path::PathBuf, Found), &'static str> {
        let mut name = self.name.read(cx).text();
        // A copy takes the repository's own name unless another is typed.
        if let Some(url) = &self.url {
            crate::git::clone_url(&url.read(cx).text())?;
            if name.trim().is_empty() {
                name = crate::git::clone_name(&url.read(cx).text());
            }
        }
        let path = new_folder(self.parent.as_deref(), &name)?;
        let found = self.staged.unwrap_or_else(|| Found::at(&path));
        Ok((path, found))
    }

    /// Why Create or Copy cannot run now, or `None` when it can.
    pub fn refusal(&self, cx: &gpui::App) -> Option<&'static str> {
        match self.target(cx) {
            Err(why) => Some(why),
            Ok(_) if self.cloning.is_some() => Some("The clone is running. Stop it, or wait for it to end."),
            // A copy goes into a folder it makes, so it can remove that folder if it stops.
            Ok((_, Found::Empty)) if self.url.is_some() => Some("An empty folder with this name already exists. Open it, or choose another name."),
            Ok((_, found)) => found.refusal(),
        }
    }
}

impl Shell {
    /// Opens the New project form, from the welcome page or the sidebar's add menu.
    pub fn new_project_open(&mut self, cx: &mut Context<Self>) {
        self.open_project_form(false, cx);
    }

    /// Opens Clone from a URL: the New project form with an address to copy from.
    pub fn clone_open(&mut self, cx: &mut Context<Self>) {
        self.open_project_form(true, cx);
    }

    fn open_project_form(&mut self, clone: bool, cx: &mut Context<Self>) {
        self.run_menu = None;
        if let Some(open) = &self.setup {
            return self.say(format!("Finish setting up {} first.", open.name), cx);
        }
        if self.new_project.as_ref().is_some_and(|f| f.cloning.is_some()) {
            return self.say("A clone is running. Stop it first.", cx);
        }
        let hint = if clone { "Optional" } else { "my-app" };
        let name = cx.new(|cx| crate::input::TextInput::new(hint, cx).bare());
        let idea = cx.new(|cx| crate::input::TextInput::new("Optional. It becomes the project’s first task.", cx).area().tall().bare());
        let url = clone.then(|| cx.new(|cx| crate::input::TextInput::new("https://host/team/app.git or git@host:team/app.git", cx).bare()));
        let mut watch = vec![cx.observe(&name, |_, _, cx| cx.notify()), cx.observe(&idea, |_, _, cx| cx.notify())];
        watch.extend(url.iter().map(|url| cx.observe(url, |_, _, cx| cx.notify())));
        // The first field takes the keyboard, so typing right away lands in it.
        self.field_focus = Some(gpui::Focusable::focus_handle(url.as_ref().unwrap_or(&name).read(cx), cx));
        self.new_project = Some(NewProject { name, idea, parent: None, error: None, staged: None, url, cloning: None, failure: None, _watch: watch });
        cx.notify();
    }

    /// Leaves the form. A copy that runs is stopped, and the folder it started removed.
    pub fn new_project_close(&mut self, cx: &mut Context<Self>) {
        if let Some(form) = self.new_project.take() {
            if let Some(c) = &form.cloning {
                c.stop.store(true, Ordering::Relaxed);
            }
            cx.notify();
        }
    }

    /// Copies the repository at the form's address into a folder it makes, then opens the folder
    /// as a project. A failure or Stop removes that folder and says why.
    pub fn new_project_clone(&mut self, cx: &mut Context<Self>) {
        let Some(form) = self.new_project.as_ref() else { return };
        let Some(url) = form.url.as_ref().map(|u| u.read(cx).text().trim().to_string()) else { return };
        if form.refusal(cx).is_some() {
            return;
        }
        let Ok((path, _)) = form.target(cx) else { return };
        let shown = path.to_string_lossy().into_owned();
        if self.mode == Mode::Demo {
            return self.say(format!("Simulated: on this Mac co:op clones the repository into {shown} and opens its setup."), cx);
        }
        let made = match live::Made::folder(&path) {
            Ok(made) => made,
            Err(err) => {
                if let Some(form) = self.new_project.as_mut() {
                    form.error = Some(not_made(&shown, &err));
                }
                return cx.notify();
            }
        };
        let cloning = Cloning { stop: Arc::default(), progress: Arc::default(), started: std::time::Instant::now() };
        let (stop, progress) = (cloning.stop.clone(), cloning.progress.clone());
        if let Some(form) = self.new_project.as_mut() {
            (form.cloning, form.failure, form.error) = (Some(cloning), None, None);
        }
        cx.notify();
        // The progress line and the time it has run redraw while it runs.
        cx.spawn(async move |this, cx| {
            loop {
                cx.background_executor().timer(Duration::from_millis(500)).await;
                let running = this.update(cx, |this, cx| {
                    cx.notify();
                    this.new_project.as_ref().is_some_and(|f| f.cloning.is_some())
                });
                if !matches!(running, Ok(true)) {
                    break;
                }
            }
        })
        .detach();
        cx.spawn(async move |this, cx| {
            let into = path.clone();
            let done = cx.background_executor().spawn(async move { live::clone_repo(&url, &into, made, &progress, &stop) }).await;
            let _ = this.update(cx, |this, cx| {
                match done {
                    Ok(()) => {
                        if this.new_project.as_ref().is_some_and(|f| f.cloning.is_some()) {
                            this.new_project = None;
                        }
                        this.open_folders(vec![shown], cx);
                    }
                    // The form may be gone: the person went to another page while it ran.
                    Err(failure) => match this.new_project.as_mut() {
                        Some(form) => (form.cloning, form.failure) = (None, Some(failure)),
                        None => this.say(format!("{}. {}", failure.title, failure.why), cx),
                    },
                }
                cx.notify();
            });
        })
        .detach();
    }

    /// The name Stop on a running copy is armed under.
    pub const CLONE_STOP: &'static str = "clone-stop";

    /// Stops the copy on a second press: it interrupts work that runs.
    pub fn clone_stop(&mut self, cx: &mut Context<Self>) {
        if !self.delete_waits(Self::CLONE_STOP) {
            self.delete_armed = Some((Self::CLONE_STOP.to_string(), std::time::Instant::now()));
            return cx.notify();
        }
        self.delete_armed = None;
        if let Some(c) = self.new_project.as_ref().and_then(|f| f.cloning.as_ref()) {
            c.stop.store(true, Ordering::Relaxed);
        }
        cx.notify();
    }

    /// Asks the system's folder picker where the project goes. Only a folder chosen there is used.
    pub fn new_project_choose(&mut self, cx: &mut Context<Self>) {
        let asked = cx.prompt_for_paths(gpui::PathPromptOptions {
            files: false,
            directories: true,
            multiple: false,
            prompt: Some("Choose".into()),
        });
        cx.spawn(async move |this, cx| {
            if let Ok(Ok(Some(paths))) = asked.await {
                let _ = this.update(cx, |this, cx| {
                    let Some(form) = this.new_project.as_mut() else { return };
                    if let Some(dir) = paths.into_iter().next().filter(|p| p.is_dir()) {
                        (form.parent, form.error) = (Some(dir.to_string_lossy().into_owned()), None);
                    }
                    cx.notify();
                });
            }
        })
        .detach();
    }

    /// Makes the project's folder, then opens its setup with the repository to create. An empty
    /// folder of that name is used; one that holds files is never written into.
    pub fn new_project_create(&mut self, cx: &mut Context<Self>) {
        let Some(form) = self.new_project.as_ref().filter(|f| f.url.is_none()) else { return };
        if form.refusal(cx).is_some() {
            return;
        }
        let Ok((path, found)) = form.target(cx) else { return };
        let shown = path.to_string_lossy().into_owned();
        if self.mode == Mode::Demo {
            return self.say(format!("Simulated: on this Mac co:op creates {shown}, makes it a Git repository and opens its setup."), cx);
        }
        let idea = form.idea.read(cx).text().trim().to_string();
        if found == Found::Free
            && let Err(err) = std::fs::create_dir(&path)
        {
            if let Some(form) = self.new_project.as_mut() {
                form.error = Some(not_made(&shown, &err));
            }
            return cx.notify();
        }
        self.new_project = None;
        self.open_new_folder(shown, (!idea.is_empty()).then_some(idea), cx);
    }

    /// The folder the form names holds files: it is opened as a project folder is, untouched.
    pub fn new_project_open_existing(&mut self, cx: &mut Context<Self>) {
        let Some(Ok((path, Found::Holds))) = self.new_project.as_ref().map(|f| f.target(cx)) else { return };
        if self.mode == Mode::Demo {
            return self.say(format!("Simulated: on this Mac co:op opens {}.", path.display()), cx);
        }
        self.new_project = None;
        self.open_folders(vec![path.to_string_lossy().into_owned()], cx);
    }

    /// Opens the setup of a folder New project made: its repository is created with the files,
    /// with no second question, and the idea waits for the end of setup.
    fn open_new_folder(&mut self, dir: String, idea: Option<String>, cx: &mut Context<Self>) {
        let choices = Choices { git_init: true, ..Choices::default() };
        self.opening = Some(folder_name(&dir));
        cx.notify();
        cx.spawn(async move |this, cx| {
            let (asked, chosen) = (dir.clone(), choices.clone());
            let plan = cx.background_executor().spawn(async move { setup::plan(&asked, &chosen) }).await;
            let _ = this.update(cx, |this, cx| {
                this.opening = None;
                match plan {
                    Ok(plan) => {
                        this.open_setup(plan, choices, cx);
                        if let Some(s) = this.setup.as_mut().filter(|s| s.dir == dir) {
                            s.idea = idea;
                        }
                    }
                    Err(why) => this.warn(format!("{}: {why}", folder_name(&dir)), cx),
                }
                cx.notify();
            });
        })
        .detach();
    }

    /// After a New project's setup, New task opens with what the person typed, once the project
    /// is listed. A project not listed in a minute is not waited for.
    pub fn open_idea_draft(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        let Some((project, idea, at)) = self.open_idea.clone() else { return };
        if at.elapsed() > Duration::from_secs(60) || self.creating {
            self.open_idea = None;
            return;
        }
        let listed = self.shared().world.lock().unwrap_or_else(|e| e.into_inner()).project(&project).is_some();
        if !listed {
            return;
        }
        self.open_idea = None;
        self.start_task(window, cx);
        self.choose_destination(&project, None, None, cx);
        self.create_inputs[1].update(cx, |i, cx| i.set_text(&idea, cx));
    }
}

/// Where an opened folder goes.
#[derive(Debug, PartialEq)]
enum Opened {
    Ready(String),
    Setup(Box<Plan>),
    Refused(String),
}

/// A folder co:op set up joins the list; any other opens the setup page. A fork never joins the
/// list: its agent writes the .git/config the project's Git buttons would obey, so its setup page
/// names the checkout instead.
fn route_opened(dir: &str, plan: Result<Plan, String>, has_tasks: bool) -> Opened {
    // coop's -forks folder layout, for a plan that could not say which fork it is.
    let in_forks = std::path::Path::new(dir).parent().and_then(|d| d.file_name()).is_some_and(|n| n.to_string_lossy().ends_with("-forks"));
    match plan {
        Ok(plan) if plan.done() && plan.fork.is_none() => Opened::Ready(plan.root),
        Ok(plan) => Opened::Setup(Box::new(plan)),
        // co:op could not work out what setup would change, which it does for a large project.
        // One it set up before needs no setup, so it is added.
        Err(_) if has_tasks && !in_forks => Opened::Ready(dir.to_string()),
        Err(why) => Opened::Refused(why),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_fork_folder_never_joins_the_project_list() {
        let done = Plan { ready: true, initialized: true, root: "/p/atlas".into(), ..Plan::default() };
        assert_eq!(route_opened("/p/atlas", Ok(done.clone()), true), Opened::Ready("/p/atlas".into()));
        let fork = Plan { fork: Some(("api".into(), "/p/atlas".into())), root: "/p/atlas-forks/api".into(), ..done };
        assert_eq!(route_opened("/p/atlas-forks/api", Ok(fork.clone()), true), Opened::Setup(Box::new(fork)));
        assert_eq!(route_opened("/p/atlas", Err("large".into()), true), Opened::Ready("/p/atlas".into()));
        assert_eq!(route_opened("/p/atlas-forks/api", Err("large".into()), true), Opened::Refused("large".into()));
    }

    fn words(line: &str) -> Vec<String> {
        line.split(' ').map(String::from).collect()
    }

    fn setup(prepare: &str, image_built: Option<bool>) -> Setup {
        let mut s = Setup::new(Plan::default(), Choices::default(), 1);
        s.check = Some(Check { prepare: words(prepare), image_built, ..Check::default() });
        s
    }

    #[test]
    fn a_review_never_grants_a_later_build_or_a_different_runtime() {
        let mut s = setup("coop net setup", None);
        let files = s.review_action().unwrap();
        s.plan.as_mut().unwrap().setup_build = Some(("d".repeat(64), "golang 1.27.5".into()));
        let check = s.check.as_mut().unwrap();
        check.runtime = Runtime::Ready;
        check.network = "filtered".into();
        check.runtime_target = "a".repeat(64);
        let build = s.review_action().unwrap();
        assert_ne!(files, build);
        assert_eq!(build.build, Some(format!("{}:{}", "d".repeat(64), "a".repeat(64))));
        s.check.as_mut().unwrap().runtime_target = "b".repeat(64);
        assert_ne!(Some(build), s.review_action());
    }

    #[test]
    fn only_a_successfully_reviewed_build_or_a_previously_approved_one_can_start() {
        let mut s = setup("coop build --egress filtered", Some(false));
        s.plan = Some(Plan { ready: true, initialized: true, stacks: vec!["go".into()], ..Plan::default() });
        assert!(!s.should_prepare() && !s.should_check_tools());
        s.reviewed_build = Some("review".into());
        assert!(!s.should_prepare());
        s.check.as_mut().unwrap().runtime = Runtime::Ready;
        assert!(s.should_prepare());
        s.check.as_mut().unwrap().image_built = None;
        assert!(s.should_prepare());
        s.check.as_mut().unwrap().prepare = words("coop build");
        assert!(!s.should_prepare());
        s.check.as_mut().unwrap().prepare = words("coop build --egress filtered");
        s.planning = true;
        assert!(!s.should_prepare());
        s.planning = false;
        s.prepare_started = true;
        assert!(!s.should_prepare());
        s.prepare_started = false;
        s.reviewed_build = None;
        s.check.as_mut().unwrap().prepare = words("coop build --approved-only");
        assert!(s.should_prepare());
        s.plan.as_mut().unwrap().fork = Some(("fork".into(), "/checkout".into()));
        assert!(!s.should_prepare());
    }

    #[test]
    fn automatic_tool_checks_wait_for_readiness_and_do_not_repeat_failures() {
        let mut s = setup("coop build --egress filtered", Some(false));
        s.plan = Some(Plan { ready: true, initialized: true, stacks: vec!["go".into()], ..Plan::default() });
        assert!(!s.should_check_tools());
        s.check.as_mut().unwrap().image_built = Some(true);
        assert!(!s.should_check_tools());
        s.check.as_mut().unwrap().runtime = Runtime::Ready;
        s.confirming = true;
        assert!(!s.should_check_tools());
        s.confirming = false;
        assert!(s.should_check_tools());
        s.checking_tools = true;
        assert!(!s.should_check_tools());
        s.checking_tools = false;
        s.tools_error = Some("failed".into());
        assert!(!s.should_check_tools());
        s.invalidate_tools();
        assert!(s.should_check_tools());
        s.tool_check = Some(setup::ToolCheck { ok: true, tools: vec![] });
        assert!(!s.should_check_tools());
        s.invalidate_tools();
        s.plan.as_mut().unwrap().initialized = false;
        assert!(!s.should_check_tools());
    }

    #[test]
    fn the_sandbox_is_ready_only_for_the_plan_the_last_check_saw() {
        // A project with no Dockerfile: its images were there, so the line was green.
        let mut s = setup("coop net setup", None);
        s.images_ready = true;
        s.built = Some(words("coop net setup"));
        assert!(s.sandbox_ready());
        let check = s.check.as_mut().unwrap();
        check.network = "filtered".into();
        check.network_ready = Some(false);
        assert!(!s.sandbox_ready(), "a stale success cannot override failed network qualification");
        // A language was pinned during setup: the plan now needs a build that never ran here.
        // The watch says `images_ready` again at each check, and it is false for this plan.
        s.check = Some(Check { prepare: words("coop build --egress filtered"), image_built: Some(false), ..Check::default() });
        s.images_ready = false;
        assert!(!s.sandbox_ready(), "an earlier preparation must not count for a changed plan");
        // The build this page ran for the new plan ended well, and coop confirms it.
        s.built = Some(words("coop build --egress filtered"));
        assert!(!s.sandbox_ready(), "coop's own answer decides for a project with a Dockerfile");
        assert!(s.needs_build_approval());
        s.check.as_mut().unwrap().image_built = Some(true);
        assert!(s.sandbox_ready());
    }

    fn agents_change(after: &str) -> setup::Change {
        setup::Change {
            path: "AGENTS.md".into(),
            changes: true,
            kind: "file".into(),
            before: Some("# mine\n".into()),
            after: Some(format!("# mine\n{after}")),
            ..Default::default()
        }
    }

    /// A set-up project with its own AGENTS.md, and a preview of the change read for its choices.
    fn previewed(after: &str) -> Setup {
        let plan = Plan { ready: true, initialized: true, digest: "kept".into(), ..Plan::default() };
        let mut s = Setup::new(plan.clone(), Choices::default(), 1);
        let mut preview = Proposal::new(Choices { add_instructions: true, ..Choices::default() }, 0);
        preview.read(Plan { changes: vec![agents_change(after)], digest: "with".into(), ..plan });
        s.instructions_preview = Some(preview);
        s
    }

    #[test]
    fn a_preview_chooses_nothing_until_it_is_accepted() {
        let mut s = previewed("<!-- coop -->\n");
        // Open, the preview leaves the plan to write and the choices as they were.
        assert!(!s.choices.add_instructions && s.plan.as_ref().unwrap().changes.is_empty());
        assert!(!s.writes(s.plan.as_ref().unwrap()));
        assert!(!s.instructions_preview.as_ref().unwrap().rows.is_empty(), "the change is shown as diff rows");
        // Cancel is closing it: nothing else moves.
        let mut closed = previewed("<!-- coop -->\n");
        closed.instructions_preview = None;
        assert!(!closed.choices.add_instructions && closed.plan.as_ref().unwrap().digest == "kept");
        // Accept makes the plan it was read from the plan to write, open on AGENTS.md.
        s.accept_instructions().unwrap();
        let plan = s.plan.clone().unwrap();
        assert!(s.choices.add_instructions && plan.digest == "with" && s.instructions_preview.is_none());
        assert!(s.writes(&plan), "a set-up project has the accepted change to write");
        assert_eq!((s.reviewing, s.open_file.as_deref()), (true, Some("AGENTS.md")));
    }

    #[test]
    fn an_incomplete_instructions_diff_is_never_accepted() {
        for before in [true, false] {
            let mut s = previewed("new");
            let preview = s.instructions_preview.as_mut().unwrap();
            let mut plan = preview.plan.take().unwrap();
            let change = &mut plan.changes[0];
            if before {
                change.before = None;
            } else {
                change.after = None;
            }
            preview.read(plan);
            assert!(preview.incomplete());
            assert!(s.accept_instructions().is_err());
            assert_eq!(s.plan.unwrap().digest, "kept");
        }
        assert!(previewed(&"new\n".repeat(4100)).accept_instructions().is_err());
    }

    #[test]
    fn an_append_after_many_short_lines_keeps_the_entire_long_line() {
        let mut c = agents_change("");
        let long = "a".repeat(1085);
        c.before = Some("\n".repeat(60_000));
        c.after = Some(format!("{}{long}\n", c.before.as_ref().unwrap()));
        let rows = change_rows(&c);
        assert!(rows.len() < 10);
        assert_eq!(rows.last().unwrap().text, long);
    }

    #[test]
    fn a_preview_read_for_other_choices_is_not_accepted() {
        let mut s = previewed("<!-- coop -->\n");
        s.choices.services = vec!["postgres".into()];
        assert!(s.accept_instructions().is_err());
        assert!(!s.choices.add_instructions && s.accepted_instructions.is_none() && s.plan.as_ref().unwrap().digest == "kept");
        // Nor one with no change in it.
        let mut empty = previewed("");
        empty.instructions_preview.as_mut().unwrap().plan.as_mut().unwrap().changes.clear();
        assert!(empty.accept_instructions().is_err() && !empty.choices.add_instructions);
    }

    #[test]
    fn a_preview_never_drops_the_answer_of_the_plan_asked_for_before_it() {
        let mut s = Setup::new(Plan { ready: true, initialized: true, ..Plan::default() }, Choices::default(), 1);
        let asked = s.ask_plan();
        s.preview_instructions();
        assert_eq!(s.planned(asked, Ok(Plan { digest: "new".into(), ..Plan::default() })), Some(false));
        assert!(!s.planning, "the page can write again once its plan arrives");
        assert_eq!(s.plan.as_ref().unwrap().digest, "new");
        // An answer to a question a later one replaced is still dropped.
        let old = s.ask_plan();
        let new = s.ask_plan();
        assert_eq!(s.planned(old, Ok(Plan::default())), None);
        assert!(s.planning && s.planned(new, Err("co:op failed".into())) == Some(false) && !s.planning);
    }

    #[test]
    fn a_plan_that_writes_another_change_to_agents_md_takes_the_choice_back() {
        let mut s = previewed("<!-- coop -->\n");
        s.accept_instructions().unwrap();
        let same = Plan { changes: vec![agents_change("<!-- coop -->\n")], ..Plan::default() };
        assert!(s.keep_accepted(&same) && s.choices.add_instructions);
        let other = Plan { changes: vec![agents_change("<!-- edited -->\n")], ..Plan::default() };
        assert!(!s.keep_accepted(&other));
        assert!(!s.choices.add_instructions && s.accepted_instructions.is_none() && s.instructions_note.is_some());
        // A plan without the change, for a file that changed into one co:op will not edit, too.
        let mut s = previewed("<!-- coop -->\n");
        s.accept_instructions().unwrap();
        assert!(!s.keep_accepted(&Plan::default()) && !s.choices.add_instructions);
        // Nothing was accepted: nothing to take back.
        let mut s = previewed("<!-- coop -->\n");
        assert!(s.keep_accepted(&Plan::default()) && s.instructions_note.is_none());
    }

    /// Stop takes the build off its line as stopped, and gives back the console whose command
    /// ends; a tool fix whose rebuild it was offers to build again. Nothing runs: nothing stops.
    #[test]
    fn a_stopped_build_says_so_and_can_start_again() {
        let mut s = Setup::new(Plan::default(), Choices::default(), 1);
        assert!(s.stop_build(true).is_none() && s.stop_build(false).is_none());
        assert!(!s.base_stopped && !s.prepare_stopped && !s.base_failed && !s.prepare_failed);
        s.base = Some(Console::canned("Build the client image", &[]));
        s.base_at = Some(std::time::Instant::now());
        assert!(s.stop_build(true).is_some());
        assert!(s.base.is_none() && s.base_failed && s.base_stopped && s.base_at.is_none());
        let mut fix = ToolFix::new(vec!["Cargo".into()], Choices::default(), 0);
        (fix.stage, fix.waits) = (FixStage::Building, true);
        s.fix = Some(fix);
        s.prepare = Some(Console::canned("Prepare the sandbox", &[]));
        assert!(s.stop_build(false).is_some());
        assert!(s.prepare.is_none() && s.prepare_failed && s.prepare_stopped && !s.sandbox_ready());
        let fix = s.fix.as_ref().unwrap();
        assert!(fix.stage == FixStage::Failed && fix.retry_build && !fix.waits);
        assert_eq!(fix.note.as_ref().map(|(title, _)| *title), Some("The rebuild was stopped"));
    }

    #[test]
    fn a_tool_versions_preview_closes_when_the_file_changes_under_it() {
        let shown = setup::ToolVersions { text: "golang 1.27.5\n".into(), digest: "d1".into() };
        let plan = |tv: Option<setup::ToolVersions>| Plan { uncommitted_tool_versions: tv, ..Plan::default() };
        let mut s = Setup::new(plan(Some(shown.clone())), Choices::default(), 1);
        s.tool_versions_preview = Some(shown.clone());
        assert_eq!(s.tool_versions_rows().len(), 2, "a new file: the hunk and its one added line");
        s.check_tool_versions_preview(&plan(Some(shown.clone())));
        assert!(s.tool_versions_preview.is_some() && s.tool_versions_error.is_none());
        assert_eq!(s.tool_versions_unseen(), None, "a short plain file is shown whole");
        // A file longer than the preview draws, or with a character it cannot show, is not
        // committed from here.
        s.tool_versions_preview = Some(setup::ToolVersions { text: "# x\n".repeat(5000), ..shown.clone() });
        assert!(s.tool_versions_unseen().is_some());
        s.tool_versions_preview = Some(setup::ToolVersions { text: "golang 1.27.5\r\n".into(), ..shown.clone() });
        assert!(s.tool_versions_unseen().is_some());
        s.tool_versions_preview = Some(setup::ToolVersions { text: "go\u{202E}lang 1.27.5\n".into(), ..shown.clone() });
        assert!(s.tool_versions_unseen().is_some());
        s.tool_versions_preview = Some(shown.clone());
        s.check_tool_versions_preview(&plan(Some(setup::ToolVersions { digest: "d2".into(), ..shown.clone() })));
        assert!(s.tool_versions_preview.is_none() && s.tool_versions_error.is_some());
        // Committed elsewhere, or now a link: the plan has nothing to commit, and the preview closes.
        s.tool_versions_preview = Some(shown);
        s.check_tool_versions_preview(&plan(None));
        assert!(s.tool_versions_preview.is_none());
    }

    fn pins(before: &str, after: &str) -> setup::Change {
        let (before, after) = (Some(before.into()), Some(after.into()));
        setup::Change { path: ".tool-versions".into(), changes: true, kind: "file".into(), before, after, ..Default::default() }
    }

    fn tool(name: &str, state: &str, output: &str) -> setup::Tool {
        setup::Tool { name: name.into(), state: state.into(), output: output.into(), ..Default::default() }
    }

    /// A fix of a missing Cargo whose plan was read and is on screen for the yes.
    fn fixing() -> Setup {
        let mut s = Setup::new(Plan { ready: true, initialized: true, ..Plan::default() }, Choices::default(), 1);
        s.fix = Some(ToolFix::new(vec!["Cargo".into()], Choices { pin_tools: true, ..Choices::default() }, 1));
        let changes = vec![pins("golang 1.27.5\n", "golang 1.27.5\nrust 1.90.0\n")];
        let plan = Plan { ready: true, digest: "d1".into(), changes, ..Plan::default() };
        s.fix_planned(Ok(plan));
        s
    }

    #[test]
    fn only_a_fix_the_page_offers_takes_the_footer_s_fill() {
        let missing = setup::Tool { name: "Cargo".into(), state: "missing".into(), pins: vec!["rust 1.90.0".into()], option: "--pin-tools".into(), ..setup::Tool::default() };
        let plan = Plan { ready: true, initialized: true, stacks: vec!["go".into()], ..Plan::default() };
        let mut s = Setup::new(plan, Choices::default(), 1);
        s.check = Some(Check { runtime: Runtime::Ready, ..Check::default() });
        let w = World::default();
        assert!(!s.fix_tools_offered(&w), "no tool check yet");
        s.tool_check = Some(setup::ToolCheck { ok: false, tools: vec![missing] });
        assert!(s.fix_tools_offered(&w));
        s.checking_tools = true;
        assert!(!s.fix_tools_offered(&w), "a check that runs offers nothing yet");
        s.checking_tools = false;
        s.plan.as_mut().unwrap().fork = Some(("api".into(), "/p/atlas".into()));
        assert!(!s.fix_tools_offered(&w), "a fork's fix is disabled, so the footer keeps the fill");
        s.plan.as_mut().unwrap().fork = None;
        s.tool_check = Some(setup::ToolCheck { ok: true, tools: Vec::new() });
        assert!(!s.fix_tools_offered(&w), "nothing to fix");
    }

    fn stage(s: &Setup) -> Option<FixStage> {
        s.fix.as_ref().map(|f| f.stage)
    }

    #[test]
    fn a_new_project_name_is_one_folder_inside_the_chosen_one() {
        let at = |name: &str| new_folder(Some("/Users/me/Projects"), name);
        assert_eq!(at(" recipe-box ").unwrap(), std::path::Path::new("/Users/me/Projects/recipe-box"));
        assert_eq!(at("My App").unwrap(), std::path::Path::new("/Users/me/Projects/My App"));
        for bad in ["", "  ", "a/b", "/etc", "..", "a..b", ".", "-rf", "--help", "a\\b", "a:b", "line\nbreak", "tab\there"] {
            assert!(at(bad).is_err(), "{bad:?} is refused");
        }
        assert_eq!(at(&"x".repeat(256)), Err("The name is longer than a folder name can be."));
        assert_eq!(new_folder(None, "recipe-box"), Err("Choose where the project goes."), "never a place the person did not choose");
        assert_eq!(new_folder(Some(""), "recipe-box"), Err("Choose where the project goes."));
    }

    #[test]
    fn a_new_project_folder_is_made_only_where_nothing_with_files_is() {
        let scratch = std::path::Path::new("/tmp").join(format!("coop-gui-new-project-{}", std::process::id()));
        std::fs::create_dir_all(&scratch).unwrap();
        let free = scratch.join("free");
        assert_eq!(Found::at(&free), Found::Free);
        std::fs::create_dir(scratch.join("empty")).unwrap();
        assert_eq!(Found::at(&scratch.join("empty")), Found::Empty);
        std::fs::create_dir(scratch.join("full")).unwrap();
        std::fs::write(scratch.join("full/readme"), "x").unwrap();
        assert_eq!(Found::at(&scratch.join("full")), Found::Holds);
        std::fs::write(scratch.join("file"), "x").unwrap();
        assert_eq!(Found::at(&scratch.join("file")), Found::Other);
        std::os::unix::fs::symlink(scratch.join("empty"), scratch.join("link")).unwrap();
        assert_eq!(Found::at(&scratch.join("link")), Found::Other, "a link is never followed");
        assert!(Found::Free.refusal().is_none() && Found::Empty.refusal().is_none());
        assert!(Found::Holds.refusal().is_some() && Found::Other.refusal().is_some());
        let made = std::fs::create_dir(scratch.join("full")).unwrap_err();
        assert!(not_made("/p/full", &made).starts_with("Something with this name appeared there"));
        let denied = std::io::Error::from(std::io::ErrorKind::PermissionDenied);
        assert_eq!(not_made("/p/x", &denied), "This Mac does not let co:op write in the folder you chose. /p/x");
        std::fs::remove_dir_all(&scratch).unwrap();
    }

    #[test]
    fn a_group_of_files_folds_and_unfolds_and_folding_closes_its_open_file() {
        use setup::Purpose;
        let file = |path: &str| setup::Change { path: path.into(), kind: "file".into(), after: Some("x\n".into()), ..Default::default() };
        let plan = Plan { ready: true, changes: vec![file("AGENTS.md"), file(".githooks/pre-commit")], ..Plan::default() };
        let (mut unfolded, mut open) = (std::collections::BTreeSet::new(), None);
        assert!(!toggle_group(&plan, &mut unfolded, &mut open, Purpose::Check));
        assert!(unfolded.contains(&Purpose::Check), "a press unfolds a folded group");
        assert!(!toggle_group(&plan, &mut unfolded, &mut open, Purpose::Check));
        assert!(unfolded.is_empty(), "and folds it again");
        open = Some("AGENTS.md".to_string());
        assert!(toggle_group(&plan, &mut unfolded, &mut open, Purpose::Instructions), "the group with the open file shows unfolded");
        assert_eq!(open, None, "folding it closes the file");
        open = Some("AGENTS.md".to_string());
        assert!(!toggle_group(&plan, &mut unfolded, &mut open, Purpose::Check));
        assert_eq!(open.as_deref(), Some("AGENTS.md"), "another group leaves the open file");
    }

    #[test]
    fn a_tool_fix_shows_one_file_at_a_time_in_the_setup_review_s_viewer() {
        let mut fix = ToolFix::new(vec!["Cargo".into()], Choices::default(), 1);
        let docker = setup::Change { path: ".agent/Dockerfile".into(), kind: "file".into(), after: Some("FROM coop-box\n".into()), ..Default::default() };
        fix.plan = Some(Plan { ready: true, changes: vec![pins("a 1\n", "a 1\nb 2\n"), docker], ..Plan::default() });
        fix.show(None);
        assert_eq!(fix.open_file.as_deref(), Some(".tool-versions"), "the first file opens");
        fix.show(Some(".agent/Dockerfile"));
        assert_eq!(fix.open_file.as_deref(), Some(".agent/Dockerfile"));
        assert!(fix.rows.iter().any(|r| r.kind == crate::model::RowKind::Add && r.text == "FROM coop-box"), "with its own lines");
        fix.show(Some("not/in/the/plan"));
        assert_eq!(fix.open_file.as_deref(), Some(".agent/Dockerfile"), "a path the plan does not list changes nothing");
    }

    #[test]
    fn a_tool_fix_shows_the_pins_and_changes_nothing_before_the_yes() {
        let s = fixing();
        let fix = s.fix.as_ref().unwrap();
        assert_eq!(fix.stage, FixStage::Review);
        assert_eq!(fix.open_file.as_deref(), fix.plan.as_ref().and_then(|p| p.files().next()).map(|c| c.path.as_str()), "the first file is open");
        assert!(fix.rows.iter().any(|r| r.kind == crate::model::RowKind::Add), "with its lines");
        // The page's own plan, the one setup writes, is not the fix's.
        assert!(s.plan.as_ref().unwrap().changes.is_empty() && !s.choices.pin_tools);
        // A plan that adds no pin is no fix: it stops with what to do, and offers no yes.
        let mut s = Setup::new(Plan::default(), Choices::default(), 1);
        s.fix = Some(ToolFix::new(vec!["Cargo".into()], Choices::default(), 1));
        let why = ("Agents cannot build with Cargo".to_string(), "Add it to .agent/Dockerfile.".to_string());
        s.fix_planned(Ok(Plan { ready: true, notices: vec![why], ..Plan::default() }));
        let fix = s.fix.as_ref().unwrap();
        assert_eq!(fix.stage, FixStage::Failed);
        assert_eq!(fix.note.as_ref().unwrap().1, "Add it to .agent/Dockerfile.");
        s.fix = Some(ToolFix::new(vec!["Cargo".into()], Choices::default(), 1));
        s.fix_planned(Err("co:op is not installed".into()));
        assert_eq!(stage(&s), Some(FixStage::Failed));
    }

    #[test]
    fn a_tool_fix_shows_a_changed_project_again_instead_of_writing_it() {
        let mut s = fixing();
        s.fix.as_mut().unwrap().stage = FixStage::Applying;
        let now = Plan { ready: true, digest: "d2".into(), changes: vec![pins("", "rust 1.90.0\n")], ..Plan::default() };
        assert!(!s.fix_applied(Ok(Applied::Stale(Box::new(now)))), "nothing is built after a refusal");
        let fix = s.fix.as_ref().unwrap();
        assert_eq!((fix.stage, fix.plan.as_ref().unwrap().digest.as_str()), (FixStage::Review, "d2"));
        assert!(fix.note.is_some(), "it says why the changes are on screen again");
        // Written with a difference, or not at all: no build.
        let mut s = fixing();
        s.fix.as_mut().unwrap().stage = FixStage::Applying;
        assert!(!s.fix_applied(Ok(Applied::Differs(vec![".tool-versions".into()]))) && stage(&s) == Some(FixStage::Failed));
        let mut s = fixing();
        s.fix.as_mut().unwrap().stage = FixStage::Applying;
        assert!(!s.fix_applied(Err("permission denied".into())) && stage(&s) == Some(FixStage::Failed));
        // Before the yes, an answer from coop changes nothing.
        let mut s = fixing();
        assert!(!s.fix_applied(Ok(Applied::Done(None))) && stage(&s) == Some(FixStage::Review));
    }

    #[test]
    fn a_tool_fix_is_done_only_when_the_check_finds_the_tool() {
        let built = || {
            let mut s = fixing();
            s.fix.as_mut().unwrap().stage = FixStage::Applying;
            assert!(s.fix_applied(Ok(Applied::Done(None))));
            assert_eq!(s.fix_built(0), FixNext::Check, "a finished build is followed by a check, never taken as the answer");
            assert_eq!(stage(&s), Some(FixStage::Checking));
            s
        };
        let check = |t: setup::Tool| Ok(setup::ToolCheck { ok: t.state == "found", tools: vec![tool("Go", "found", "go1.27.5"), t] });
        let mut s = built();
        assert_eq!(s.fix_checked(&check(tool("Cargo", "found", "cargo 1.90.0"))), FixNext::Done("Cargo: cargo 1.90.0".into()));
        assert!(s.fix.is_none());
        // Built, and still missing: the fix stops with the tool's own line.
        let mut s = built();
        assert_eq!(s.fix_checked(&check(tool("Cargo", "missing", ""))), FixNext::Nothing);
        assert!(s.fix.as_ref().unwrap().note.as_ref().unwrap().0.contains("still missing"));
        let mut s = built();
        let mut unavailable = tool("Cargo", "unchecked", "");
        unavailable.next = vec!["coop net setup".into()];
        unavailable.reason = "The network filter is not set up.".into();
        assert!(s.fix_checked(&check(unavailable)) == FixNext::Nothing && stage(&s) == Some(FixStage::Failed));
        // The note says why in words, and the command coop named is a button, never text.
        let fix = s.fix.as_ref().unwrap();
        let (title, why) = fix.note.clone().unwrap();
        assert_eq!((title, why.as_str()), ("The tools were not checked after the rebuild", "Cargo: not checked. The network filter is not set up."));
        let argv = |w: &[&str]| w.iter().map(|w| w.to_string()).collect::<Vec<_>>();
        assert_eq!(fix.next, [setup::NextAction::Run(vec![argv(&["coop", "net", "setup"])])]);
        // coop build becomes the page's own Build the sandbox again.
        let mut s = built();
        let mut rebuild = tool("Cargo", "unchecked", "");
        rebuild.next = vec!["coop build".into()];
        assert!(s.fix_checked(&check(rebuild)) == FixNext::Nothing && !s.fix.as_ref().unwrap().note.as_ref().unwrap().1.contains("coop"));
        assert_eq!(s.fix.as_ref().unwrap().next, [setup::NextAction::Build]);
        let mut s = built();
        assert!(s.fix_checked(&Err("the runtime stopped".into())) == FixNext::Nothing && stage(&s) == Some(FixStage::Failed));
        let mut s = built();
        let partial = Ok(setup::ToolCheck { ok: false, tools: vec![tool("Cargo", "found", "cargo 1.90"), tool("Go", "missing", "")] });
        assert_eq!(s.fix_checked(&partial), FixNext::Nothing);
        assert!(s.fix.as_ref().unwrap().note.as_ref().unwrap().1.contains("Go"));
        // A check that does not name the tool did not find it.
        let mut s = built();
        let none = Ok(setup::ToolCheck { ok: true, tools: vec![tool("Go", "found", "go1.27.5")] });
        assert!(s.fix_checked(&none) == FixNext::Nothing && stage(&s) == Some(FixStage::Failed));
        // A check that was running before the fix's own does not count: the fix checks again.
        let mut s = built();
        s.fix.as_mut().unwrap().waits = true;
        assert_eq!(s.fix_checked(&check(tool("Cargo", "found", "cargo 1.90.0"))), FixNext::Check);
        assert_eq!(stage(&s), Some(FixStage::Checking));
        assert!(matches!(s.fix_checked(&check(tool("Cargo", "found", "cargo 1.90.0"))), FixNext::Done(_)));
    }

    #[test]
    fn a_tool_fix_builds_again_after_a_build_it_did_not_start() {
        let mut s = fixing();
        s.fix.as_mut().unwrap().stage = FixStage::Applying;
        assert!(s.fix_applied(Ok(Applied::Done(None))));
        s.fix.as_mut().unwrap().waits = true;
        assert_eq!(s.fix_built(0), FixNext::Build, "an earlier build's end starts the fix's own");
        assert_eq!(stage(&s), Some(FixStage::Building));
        assert_eq!(s.fix_built(0), FixNext::Check);
    }

    #[test]
    fn a_tool_fix_leaves_an_accepted_agents_md_change_to_the_page() {
        let mut s = fixing();
        s.choices = Choices { add_instructions: true, services: vec!["postgres".into()], ..Choices::default() };
        let choices = s.fix_choices();
        assert!(choices.pin_tools && !choices.add_instructions && choices.services == ["postgres"]);
    }

    #[test]
    fn a_failed_tool_fix_build_is_not_checked_and_can_be_built_again() {
        let mut s = fixing();
        s.fix.as_mut().unwrap().stage = FixStage::Applying;
        assert!(s.fix_applied(Ok(Applied::Done(None))));
        assert_eq!(s.fix_built(1), FixNext::Nothing);
        let fix = s.fix.as_ref().unwrap();
        assert!(fix.stage == FixStage::Failed && fix.retry_build);
        // A build that ends while no fix waits for it is not the fix's.
        let mut s = fixing();
        assert!(s.fix_built(0) == FixNext::Nothing && stage(&s) == Some(FixStage::Review));
    }

    #[test]
    fn a_failed_or_unconfirmed_build_is_never_ready() {
        let mut s = setup("coop net setup", None);
        s.images_ready = true;
        s.prepare_failed = true;
        assert!(!s.sandbox_ready());
        s.prepare_failed = false;
        s.confirming = true;
        assert!(!s.sandbox_ready());
        // With no check at all nothing is known.
        s.confirming = false;
        s.check = None;
        assert!(!s.sandbox_ready());
    }
}
