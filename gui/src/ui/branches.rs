//! The branch menu of a project on Review: list the local branches, switch, create and delete.
//! Every command is one of `git::branch_op`'s three, with a name `git::branch_name_ok` takes.
use super::*;
use crate::git::BranchOp;

/// A delete that waits for its second press: the branch has commits no other local branch holds.
#[derive(Clone, PartialEq)]
pub struct DeleteAsk {
    pub project: String,
    pub branch: String,
    pub commits: usize,
}

/// The simulation's other branches of a project; its current one is the world's.
const DEMO_BRANCHES: [&str; 2] = ["release/2.4", "spike-cache"];
/// The simulated branch whose commits are on no other branch.
pub const DEMO_UNMERGED: &str = "spike-cache";

/// Why a typed branch name cannot be created, for the field's button.
pub fn new_branch_refusal(name: &str, existing: &[String]) -> Option<&'static str> {
    if name.is_empty() {
        Some("Type a name for the branch")
    } else if !crate::git::branch_name_ok(name) {
        Some("Git does not take this name: use letters, digits, - _ . and /")
    } else if existing.iter().any(|b| b == name) {
        Some("A branch with this name exists")
    } else {
        None
    }
}

/// What a branch command that worked says.
fn done_words(op: &BranchOp) -> String {
    match op {
        BranchOp::Switch(name) => format!("Switched to {name}"),
        BranchOp::Create(name) => format!("Created {name} and switched to it"),
        BranchOp::Delete(name) | BranchOp::Destroy(name) => format!("Deleted the branch {name}"),
    }
}

/// What a branch command that failed says: what was tried and git's reason in one sentence.
pub fn failed_words(op: &BranchOp, output: &str) -> String {
    let tried = match op {
        BranchOp::Switch(name) => format!("Could not switch to {name}"),
        BranchOp::Create(name) => format!("Could not create {name}"),
        BranchOp::Delete(name) | BranchOp::Destroy(name) => format!("Could not delete {name}"),
    };
    format!("{tried}: {}.", crate::model::branch_failure(output).trim_end_matches('.'))
}

/// Runs one branch command in `dir`, and all git printed when it failed. Blocking.
fn run_op(dir: &str, op: &BranchOp) -> Result<(), String> {
    let mut run = crate::git::branch_op(dir, op).map_err(|e| e.to_string())?;
    // git's messages are read for the reason, so they are in English.
    run.command.env("LC_ALL", "C");
    let out = run.output().map_err(|e| format!("could not run git: {e}"))?;
    let all = format!("{}\n{}", String::from_utf8_lossy(&out.stdout), String::from_utf8_lossy(&out.stderr));
    if !out.status.success() {
        return Err(all);
    }
    match op {
        BranchOp::Delete(name) | BranchOp::Destroy(name) => crate::git::forget_reflog(dir, name),
        // HEAD is carried back only if nothing else moved it meanwhile: say so when it was not.
        BranchOp::Switch(name) | BranchOp::Create(name) => {
            let on = crate::git::read(dir, &["symbolic-ref", "--short", "HEAD"]).unwrap_or_default();
            if on.trim() != name {
                return Err(crate::git::HEAD_MOVED.to_string());
            }
        }
    }
    Ok(())
}

impl Shell {
    /// Opens or closes a project's branch menu, and reads its branches as it opens.
    pub fn toggle_branch_menu(&mut self, project: &str, cx: &mut Context<Self>) {
        self.toggle_run_menu("branches", "", cx);
        self.branch_delete = None;
        if self.run_menu == Some("branches") {
            self.branch_new.update(cx, |field, cx| field.set_text("", cx));
            self.read_branches(project, cx);
        }
        cx.notify();
    }

    fn read_branches(&mut self, project: &str, cx: &mut Context<Self>) {
        if self.mode == Mode::Demo {
            let current = {
                let world = self.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                world.project(project).and_then(|p| p.branch.as_ref()).map(|b| b.name.clone()).unwrap_or_default()
            };
            let list = self.demo_branches.entry(project.to_string()).or_insert_with(|| DEMO_BRANCHES.iter().map(|b| b.to_string()).collect());
            if !current.is_empty() && !list.contains(&current) {
                list.insert(0, current);
            }
            self.branch_list = Some((project.to_string(), list.clone()));
            return;
        }
        if self.branch_list.as_ref().is_some_and(|(p, _)| p != project) {
            self.branch_list = None;
        }
        let Some(dir) = self.project_path(project) else { return };
        let project = project.to_string();
        cx.spawn(async move |this, cx| {
            let list = cx.background_executor().spawn(async move { crate::git::branches(&dir) }).await;
            let _ = this.update(cx, |this, cx| {
                if let Some(list) = list {
                    this.branch_list = Some((project, list));
                    cx.notify();
                }
            });
        })
        .detach();
    }

    /// Why a branch command waits, if it does. A switch or a new branch moves the checkout's files,
    /// so it also waits for a loop there and for an answer an agent is writing there.
    pub fn branch_hold(&self, _w: &World, p: &Project, moves_files: bool) -> Option<&'static str> {
        if self.branch_busy.is_some() {
            Some("A branch command is running. Wait for it to finish.")
        } else if self.pulling.contains(&p.name) {
            Some("An update from the remote is running. Wait for it to finish.")
        } else if self.op_running() {
            Some("Another command is running. Wait for it to finish.")
        } else if moves_files && p.background_loop == Some(true) {
            Some("A loop is running in this project. Stop it first.")
        } else if moves_files
            && (self.project_threads.get(&p.name).is_some_and(|t| t.busy())
                || self.threads.iter().any(|((project, _), t)| *project == p.name && t.busy()))
        {
            // An open conversation is no reason to wait: only an answer being written now is. Git
            // itself refuses a switch that would overwrite a changed file.
            Some("An agent is writing an answer in this project. Wait for it to finish.")
        } else {
            None
        }
    }

    /// Delete from the menu: a branch whose commits are on no other local branch asks first.
    pub fn ask_delete_branch(&mut self, project: &str, branch: &str, cx: &mut Context<Self>) {
        let commits = match self.mode {
            Mode::Demo => Some(if branch == DEMO_UNMERGED { 2 } else { 0 }),
            Mode::Live => self.project_path(project).and_then(|dir| crate::git::only_on(&dir, branch)),
        };
        match commits {
            Some(0) => self.run_branch(project, BranchOp::Delete(branch.to_string()), cx),
            // Git could not count them: ask, as for a branch that has some.
            n => {
                self.branch_delete = Some(DeleteAsk { project: project.to_string(), branch: branch.to_string(), commits: n.unwrap_or(0) });
                cx.notify();
            }
        }
    }

    /// Runs one branch command in the project's checkout and says how it ended.
    pub fn run_branch(&mut self, project: &str, op: BranchOp, cx: &mut Context<Self>) {
        // A delete leaves the menu open: a person tidying branches removes several in a row.
        let deletes = matches!(op, BranchOp::Delete(_) | BranchOp::Destroy(_));
        if !deletes {
            self.run_menu = None;
        }
        self.branch_delete = None;
        let hold = {
            let world = self.shared().world.lock().unwrap_or_else(|e| e.into_inner());
            let Some(p) = world.project(project).filter(|p| p.worktree_of.is_empty()) else { return };
            let current = p.branch.as_ref().map(|b| b.name.as_str()).unwrap_or_default();
            if op.name() == current && !matches!(op, BranchOp::Create(_)) {
                return;
            }
            self.branch_hold(&world, p, !matches!(op, BranchOp::Delete(_) | BranchOp::Destroy(_)))
        };
        if let Some(why) = hold {
            return self.warn(why, cx);
        }
        if !crate::git::branch_name_ok(op.name()) {
            return self.warn(crate::git::ODD_NAME, cx);
        }
        if self.mode == Mode::Demo {
            return self.simulate_branch(project, op, cx);
        }
        let Some(dir) = self.project_path(project) else { return self.warn(crate::ui::PROJECT_GONE, cx) };
        self.branch_busy = Some(project.to_string());
        let began = std::time::Instant::now();
        cx.notify();
        let shared = self.live.clone();
        let project = project.to_string();
        cx.spawn(async move |this, cx| {
            let (at, ran) = (dir.clone(), op.clone());
            let result = cx
                .background_executor()
                .spawn(async move { run_op(&at, &ran) })
                .await;
            shared.poke.store(true, Ordering::Relaxed);
            let _ = this.update(cx, |this, cx| {
                this.branch_busy = None;
                if deletes && this.run_menu == Some("branches") {
                    // The open menu loses the row at once, then reads the branches again.
                    if let (Ok(()), Some((_, list))) = (&result, this.branch_list.as_mut()) {
                        list.retain(|b| b != op.name());
                    }
                    this.read_branches(&project, cx);
                } else {
                    this.branch_list = None;
                }
                match result {
                    Ok(()) => {
                        // The conflict note was about the branch the checkout has left.
                        if !matches!(op, BranchOp::Delete(_) | BranchOp::Destroy(_)) {
                            this.branch_conflicts.remove(&project);
                        }
                        crate::diagnostics::note(&dir, op.command(), began.elapsed().as_secs_f64(), "Finished");
                        this.say(done_words(&op), cx)
                    }
                    Err(all) => this.say_failed(op.command(), failed_words(&op, &all), &dir, &all, cx),
                }
            });
        })
        .detach();
    }

    fn simulate_branch(&mut self, project: &str, op: BranchOp, cx: &mut Context<Self>) {
        let list = self.demo_branches.entry(project.to_string()).or_default();
        match &op {
            BranchOp::Create(name) if list.contains(name) => return self.warn(failed_words(&op, "fatal: a branch named 'x' already exists"), cx),
            BranchOp::Create(name) => list.push(name.clone()),
            BranchOp::Delete(name) | BranchOp::Destroy(name) => list.retain(|b| b != name),
            BranchOp::Switch(_) => {}
        }
        if !matches!(op, BranchOp::Delete(_) | BranchOp::Destroy(_)) {
            let name = op.name().to_string();
            let project = project.to_string();
            self.demo.update(|w| {
                if let Some(b) = w.projects.iter_mut().find(|p| p.name == project).and_then(|p| p.branch.as_mut()) {
                    b.name = name;
                }
            });
        }
        if matches!(op, BranchOp::Delete(_) | BranchOp::Destroy(_)) && self.run_menu == Some("branches") {
            self.branch_list = Some((project.to_string(), list.clone()));
        } else {
            self.branch_list = None;
        }
        self.say(format!("Simulated: {}", done_words(&op)), cx);
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    /// A switch that waits for ever, here for a person's own ignore file that is a pipe no one
    /// writes, ends with the reason, and the checkout stays on its branch with nothing locked.
    #[test]
    fn a_branch_command_that_hangs_is_stopped_and_says_so() {
        let dir = std::env::temp_dir().join(format!("coop gui switch é {}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let git = |args: &[&str]| {
            let out = std::process::Command::new("git")
                .args(["-c", "user.name=T", "-c", "user.email=t@example.com"])
                .args(args)
                .current_dir(&dir)
                .env("GIT_CONFIG_GLOBAL", "/dev/null")
                .output()
                .unwrap();
            assert!(out.status.success(), "{args:?}: {}", String::from_utf8_lossy(&out.stderr));
            String::from_utf8(out.stdout).unwrap().trim().to_string()
        };
        git(&["init", "-q", "-b", "main"]);
        std::fs::write(dir.join("a.txt"), "one\n").unwrap();
        git(&["add", "."]);
        git(&["commit", "-q", "-m", "First"]);
        git(&["switch", "-q", "-c", "topic"]);
        std::fs::write(dir.join("b.txt"), "two\n").unwrap();
        git(&["add", "."]);
        git(&["commit", "-q", "-m", "Second"]);
        git(&["switch", "-q", "main"]);
        let pipe = dir.join(".git/ignore pipe");
        let name = std::ffi::CString::new(pipe.to_string_lossy().as_bytes()).unwrap();
        // SAFETY: mkfifo reads the path it is given and nothing else.
        assert_eq!(unsafe { libc::mkfifo(name.as_ptr(), 0o600) }, 0);
        crate::git::tests::person_over_ssh("hung-switch", &format!("[core]\n\texcludesFile = \"{}\"\n", pipe.display()));
        let asked = std::time::Instant::now();
        let op = BranchOp::Switch("topic".into());
        let why = failed_words(&op, &run_op(&dir.to_string_lossy(), &op).unwrap_err());
        assert!(asked.elapsed().as_secs() < 25, "the menu waited for a git that hung");
        assert!(why.starts_with("Could not switch to topic: Git did not finish in "), "{why}");
        assert_eq!(git(&["symbolic-ref", "--short", "HEAD"]), "main");
        assert!(!dir.join(".git/index.lock").exists());
        git(&["switch", "-q", "topic"]);
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn a_new_branch_name_is_checked_before_git_sees_it() {
        let existing = vec!["main".to_string(), "release/2.4".to_string()];
        assert_eq!(new_branch_refusal("", &existing), Some("Type a name for the branch"));
        assert_eq!(new_branch_refusal("main", &existing), Some("A branch with this name exists"));
        for odd in ["-D", "--force", "a b", "a..b", "x.lock", "a:b", "feature/", ".hidden", "a\u{202e}b"] {
            assert!(new_branch_refusal(odd, &existing).is_some_and(|why| why.starts_with("Git does not take")), "{odd}");
        }
        assert_eq!(new_branch_refusal("feature/quota-2", &existing), None);
    }

    #[test]
    fn a_failed_branch_command_says_what_and_why_in_one_sentence() {
        let switch = BranchOp::Switch("release/2.4".into());
        let overwrite = "error: Your local changes to the following files would be overwritten by checkout:\n\tsrc/a.rs\nPlease commit your changes or stash them before you switch branches.\nAborting\n";
        assert_eq!(failed_words(&switch, overwrite), "Could not switch to release/2.4: your uncommitted changes to src/a.rs would be overwritten. Commit or discard them first.");
        let untracked = "error: The following untracked working tree files would be overwritten by checkout:\n\tnew.rs\n\tother.rs\nPlease move or remove them before you switch branches.\nAborting\n";
        assert_eq!(failed_words(&switch, untracked), "Could not switch to release/2.4: the files new.rs and 1 more that Git does not track would be overwritten. Move or remove them first.");
        let delete = BranchOp::Delete("spike".into());
        let unmerged = "error: The branch 'spike' is not fully merged.\nIf you are sure you want to delete it, run 'git branch -D spike'.\n";
        assert_eq!(failed_words(&delete, unmerged), "Could not delete spike: it has commits that are on no other branch and not on its remote. co:op never forces a delete.");
        assert_eq!(failed_words(&delete, crate::git::BRANCH_IN_WORKTREE), "Could not delete spike: the branch is checked out in another worktree.");
        let create = BranchOp::Create("main".into());
        assert_eq!(failed_words(&create, "fatal: a branch named 'main' already exists\n"), "Could not create main: a branch with that name exists.");
        assert_eq!(failed_words(&switch, "fatal: invalid reference: release/2.4\n"), "Could not switch to release/2.4: the branch is no longer there.");
    }
}
