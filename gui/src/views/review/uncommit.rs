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

const TIP: &str = "Undo the last commit and keep its changes.";

/// The project's newest commit, when it can be taken back now: none while a command runs.
fn ready(shell: &Shell, p: &Project) -> Option<Tip> {
    if shell.op_running() || shell.pulling.contains(&p.name) {
        return None;
    }
    Tip::for_commit(p, &unpushed(p)?.ahead.first()?.sha)
}

/// "Uncommit" in the branch's action menu, for its newest commit.
pub(super) fn menu_entry(shell: &Shell, p: &Project, cx: &Context<Shell>) -> Option<Stateful<Div>> {
    let target = ready(shell, p)?;
    Some(menu_row("branch-uncommit", None, "Uncommit".into(), None, false).tooltip(tip(TIP)).on_click(cx.listener(
        move |shell, _, _, cx| {
            shell.run_menu = None;
            target.clone().apply(shell, cx);
        },
    )))
}

/// "Uncommit" in an opened commit's header, when it is the branch's newest commit.
pub(super) fn header_button(shell: &Shell, p: &Project, sha: &str, cx: &Context<Shell>) -> Option<Stateful<Div>> {
    let target = ready(shell, p).filter(|t| t.sha == sha)?;
    Some(button("commit-uncommit", "Uncommit", false).flex_none().tooltip(tip(TIP)).on_click(cx.listener(
        move |shell, _, _, cx| target.clone().apply(shell, cx),
    )))
}

pub(super) fn time(shell: &Shell, p: &Project, c: &Ahead, compact: bool, cx: &Context<Shell>) -> Div {
    let size = px(if compact { 11.5 } else { 12. });
    let timed = || div().flex_none().child(ago(SharedString::from(format!("unpushed-at-{}", c.sha)), c.at).text_size(size).text_color(theme::muted()));
    let Some(target) = Tip::for_commit(p, &c.sha) else { return timed() };
    if shell.op_running() || shell.pulling.contains(&p.name) {
        return timed();
    }
    // Here the pointer on the time shows the undo button over it, whose tooltip says what it does.
    let time = num(fmt_ago(c.at)).flex_none().text_size(size).text_color(theme::muted());
    // Keep the timestamp's width on hover so the subject never jumps.
    div()
        .relative()
        .flex_none()
        .flex()
        .items_center()
        .h(px(22.))
        .min_w(px(22.))
        .child(time.group_hover("commit-row", |s| s.invisible()))
        .child(
            small_icon_button(SharedString::from(format!("uncommit-{compact}-{}", p.name)))
                .absolute()
                .right_0()
                .opacity(0.)
                .group_hover("commit-row", |s| s.opacity(1.))
                .child(icon("undo", 15., theme::body()))
                .tooltip(tip(TIP))
                .on_click(cx.listener(move |shell, _, _, cx| {
                    cx.stop_propagation();
                    target.clone().apply(shell, cx);
                })),
        )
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
}
