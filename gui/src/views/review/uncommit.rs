//! Only the actual tip gets an undo action, even under a filtered list.
use super::*;

#[derive(Clone, PartialEq)]
struct Tip {
    project: String,
    path: String,
    branch: String,
    upstream: String,
    sha: String,
    subject: String,
}

impl Tip {
    fn for_commit(p: &Project, sha: &str) -> Option<Self> {
        let b = unpushed(p)?;
        let tip = b.ahead.first()?;
        if tip.sha != sha || p.background_loop == Some(true) {
            return None;
        }
        Some(Self {
            project: p.name.clone(),
            path: p.path.clone(),
            branch: b.name.clone(),
            upstream: b.upstream.clone(),
            sha: sha.to_owned(),
            subject: tip.subject.clone(),
        })
    }

    fn apply(self, shell: &mut Shell, cx: &mut Context<Shell>) {
        if shell.op_running() || shell.pulling.contains(&self.project) {
            return;
        }
        let current = {
            let world = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
            world.project(&self.project).and_then(|p| Self::for_commit(p, &self.sha))
        };
        if current.as_ref() != Some(&self) {
            return shell.warn("The branch changed. Review the latest commit again.", cx);
        }
        if shell.mode == Mode::Demo {
            shell.demo.update(|world| demo::uncommit(world, &self.project, &self.sha));
            return self.done(shell, cx);
        }
        shell.checkout_writing = true;
        shell.say("Uncommitting…", cx);
        cx.spawn(async move |this, cx| {
            let (tip, result) = cx
                .background_executor()
                .spawn(async move {
                    let result = crate::git::checkout::uncommit(&self.path, &self.branch, &self.upstream, &self.sha)
                        .map(|parent| live::uncommitted(&self.path, &self.branch, &self.sha, &parent));
                    live::reread(&self.path);
                    (self, result)
                })
                .await;
            let _ = this.update(cx, |shell, cx| {
                shell.checkout_writing = false;
                if shell.checkout.is_some() {
                    shell.checkout_watch = None;
                }
                if shell.mode == Mode::Live {
                    match result {
                        Ok(()) => tip.done(shell, cx),
                        Err(e) => shell.warn(e.to_string(), cx),
                    }
                }
                cx.notify();
            });
        })
        .detach();
    }

    fn done(&self, shell: &mut Shell, cx: &mut Context<Shell>) {
        if shell.page == Page::Review
            && matches!(&shell.landing, Some(Landing::Commit { project, sha }) if *project == self.project && *sha == self.sha)
        {
            shell.open_branch(&self.project, cx);
        }
        shell.say(format!("Uncommitted “{}”. Its changes are in Uncommitted changes.", self.subject), cx);
    }
}

/// The one name of this action, in the branch menu, the commit header and the row button.
const LABEL: &str = "Undo last commit";
const TIP: &str = "Takes the commit back and keeps its changes as uncommitted edits.";

/// The project's newest commit when it can be taken back now, or why it cannot: the one rule for
/// the branch row's button, the branch menu's row and the commit's header.
fn ready(shell: &Shell, p: &Project) -> Result<Tip, &'static str> {
    undoable(shell.op_running(), shell.pulling.contains(&p.name), p)
}

/// `ready` for a command running anywhere (`busy`) or an update from the remote here (`pulling`).
fn undoable(busy: bool, pulling: bool, p: &Project) -> Result<Tip, &'static str> {
    if busy {
        return Err("Another command is running. Wait for it to finish.");
    }
    if pulling {
        return Err("An update from the remote is running here. Wait for it to finish.");
    }
    let Some(b) = p.branch.as_ref().filter(|b| !b.ahead.is_empty()) else { return Err("No local commits to undo.") };
    if b.upstream.is_empty() {
        return Err("This branch is not on the remote yet, so co:op cannot tell which commits are only on this Mac.");
    }
    if p.background_loop == Some(true) {
        return Err("A loop is running in this project. Undo the last commit once it has finished.");
    }
    Tip::for_commit(p, &b.ahead[0].sha).ok_or("No local commits to undo.")
}

/// "Undo last commit" in the branch's action menu: listed always, and disabled with the reason
/// when the newest commit cannot be taken back now.
pub(super) fn menu_entry(shell: &Shell, p: &Project, cx: &Context<Shell>) -> Stateful<Div> {
    match ready(shell, p) {
        Err(why) => disabled_menu_row("branch-uncommit", LABEL, why),
        Ok(target) => menu_row("branch-uncommit", None, LABEL.into(), None, false).tipped(TIP).on_click(cx.listener(
            move |shell, _, _, cx| {
                shell.run_menu = None;
                target.clone().apply(shell, cx);
            },
        )),
    }
}

/// "Undo last commit" in an opened commit's header, when it is the branch's newest commit.
pub(super) fn header_button(shell: &Shell, p: &Project, sha: &str, cx: &Context<Shell>) -> Option<Stateful<Div>> {
    let target = ready(shell, p).ok().filter(|t| t.sha == sha)?;
    Some(
        button("commit-uncommit", LABEL, false)
            .role(gpui::Role::Button)
            .aria_label(crate::controls::action_name(format!("{LABEL} in {}, commit {sha}. {TIP}", target.project)))
            .flex_none()
            .tipped(TIP)
            .on_click(cx.listener(move |shell, _, _, cx| target.clone().apply(shell, cx))),
    )
}

/// The group a branch's row in the list carries, so its undo button shows under the pointer.
pub(super) const BRANCH_ROW: &str = "branch-row";

/// The undo button at the end of a branch's row in the list, before its fold arrow. Its place is
/// always kept, so nothing moves when it shows: under the pointer, or while the row or the
/// button has the focus. Not drawn while the newest commit cannot be taken back; the branch
/// menu's row says why then.
pub(super) fn row_button(shell: &Shell, p: &Project, cx: &Context<Shell>) -> Div {
    let slot = div().flex_none().size(px(theme::HEIGHT_SMALL));
    let Ok(target) = ready(shell, p) else { return slot };
    let undo = IconSize::SMALL
        .button(SharedString::from(format!("branch-uncommit-{}", p.name)), Glyph::Undo, "Undo last commit. Its changes are kept.")
        // Drawn clear instead of hidden, so Tab can stop on it and show it.
        .on_click(cx.listener(move |shell, _, _, cx| {
            cx.stop_propagation();
            target.clone().apply(shell, cx);
        }));
    slot.child(crate::controls::probe(undo, || format!("review undo {}", p.name)))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn uncommit_follows_the_real_tip_even_when_only_an_older_commit_matches() {
        let ahead = ["new", "old"].map(|sha| Ahead { sha: sha.into(), subject: sha.into(), signed: true, at: SystemTime::UNIX_EPOCH });
        let mut p = Project {
            name: "app".into(),
            branch: Some(Branch { name: "main".into(), upstream: "origin/main".into(), ahead: ahead.into(), ..Default::default() }),
            ..Default::default()
        };
        assert_eq!(branch_found(&p, p.branch.as_ref().unwrap(), "old"), Some(Some(vec![1])));
        assert!(Tip::for_commit(&p, "old").is_none());
        assert!(Tip::for_commit(&p, "new").is_some());
        p.background_loop = Some(true);
        assert!(Tip::for_commit(&p, "new").is_none());
        p.background_loop = None;
        p.branch.as_mut().unwrap().upstream.clear();
        assert!(Tip::for_commit(&p, "new").is_none());
    }

    #[test]
    fn undoing_the_last_commit_says_why_it_cannot_run() {
        let ahead = vec![Ahead { sha: "new".into(), subject: "new".into(), signed: true, at: SystemTime::UNIX_EPOCH }];
        let mut p = Project {
            name: "app".into(),
            branch: Some(Branch { name: "main".into(), upstream: "origin/main".into(), ahead, ..Default::default() }),
            ..Default::default()
        };
        assert_eq!(undoable(false, false, &p).map(|t| t.sha), Ok("new".to_string()));
        assert_eq!(undoable(true, false, &p).err(), Some("Another command is running. Wait for it to finish."));
        assert_eq!(undoable(false, true, &p).err(), Some("An update from the remote is running here. Wait for it to finish."));
        p.background_loop = Some(true);
        assert!(undoable(false, false, &p).err().unwrap().starts_with("A loop is running"));
        p.background_loop = None;
        p.branch.as_mut().unwrap().upstream.clear();
        assert!(undoable(false, false, &p).err().unwrap().starts_with("This branch is not on the remote yet"));
        p.branch.as_mut().unwrap().ahead.clear();
        assert_eq!(undoable(false, false, &p).err(), Some("No local commits to undo."));
        p.branch = None;
        assert_eq!(undoable(false, false, &p).err(), Some("No local commits to undo."));
    }
}
