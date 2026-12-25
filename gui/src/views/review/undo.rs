//! "Undo this change…": a change that landed is reversed by an agent in a fork, as a task the
//! person then reviews and merges like any other work. The app itself never reverts or resets.
use super::*;

/// What undoing the commit `sha` of `project` takes back: the change's subject, every commit of it
/// as (id, subject) newest first, and the task it closed. A commit that closed a task is that
/// task's change, with every commit that carries the task; any other commit is a change of its own.
pub(in crate::views) fn change_of(w: &World, project: &str, sha: &str) -> Option<(String, Vec<(String, String)>, String)> {
    if let Some(c) = w.commit(project, sha) {
        if c.task.is_empty() {
            return Some((c.subject.clone(), vec![(c.sha.clone(), c.subject.clone())], String::new()));
        }
        let mut all: Vec<&Shipped> = w.shipped.iter().chain(&w.history).filter(|o| o.project == project && o.task == c.task).collect();
        all.sort_by_key(|o| std::cmp::Reverse(o.at));
        all.dedup_by(|a, b| a.sha == b.sha);
        let title = w.project(project).and_then(|p| p.find_task(&c.task)).map_or_else(|| c.subject.clone(), |t| t.title.clone());
        return Some((title, all.iter().map(|o| (o.sha.clone(), o.subject.clone())).collect(), c.task.clone()));
    }
    // A commit on the branch that the history does not list yet.
    let p = w.project(project)?;
    let c = p.branch.iter().flat_map(|b| &b.ahead).chain(p.worktree.iter().flat_map(|t| &t.missing)).find(|c| c.sha == sha)?;
    Some((c.subject.clone(), vec![(c.sha.clone(), c.subject.clone())], String::new()))
}

impl Shell {
    /// Opens the commit on Review with its undo card, from anywhere that names it.
    pub fn ask_undo(&mut self, project: &str, sha: &str, cx: &mut Context<Self>) {
        self.open_commit(project, sha, cx);
        let sha = match &self.landing {
            Some(Landing::Commit { project: p, sha }) if p == project => sha.clone(),
            _ => sha.to_owned(),
        };
        self.undo_ask = Some((project.to_owned(), sha));
        cx.notify();
    }

    /// Files the task that reverses the change, then starts it in a fork as Run in a fork does.
    fn undo_change(&mut self, project: &str, sha: &str, cx: &mut Context<Self>) {
        self.undo_ask = None;
        let change = {
            let world = self.shared().world.lock().unwrap_or_else(|e| e.into_inner());
            change_of(&world, project, sha)
        };
        let Some((subject, commits, closed)) = change else {
            return self.warn("That commit is not in the project’s history any more.", cx);
        };
        let argv = undo_task(&subject, &commits, &closed);
        if self.mode == Mode::Demo {
            let mut id = String::new();
            self.demo.update(|w| id = demo::add_task(w, project, &argv));
            return self.run_task(project, &id, true, cx);
        }
        let Some(dir) = self.project_path(project) else {
            return self.warn(crate::ui::PROJECT_GONE, cx);
        };
        let (shared, at, project) = (self.live.clone(), dir.clone(), project.to_string());
        self.say("Adding the task that undoes the change…", cx);
        cx.spawn(async move |this, cx| {
            let argv: Vec<String> = argv.into_iter().chain(["--json".to_string()]).collect();
            let result = cx.background_executor().spawn(async move { run_coop(&argv, &dir).ok() }).await;
            shared.poke.store(true, Ordering::Relaxed);
            let _ = this.update(cx, |this, cx| {
                match result {
                    Some(out) if out.status.success() => {
                        let v = serde_json::from_slice::<serde_json::Value>(&out.stdout).ok();
                        match v.and_then(|v| v.get("id").and_then(|id| id.as_str()).map(String::from)) {
                            Some(id) => this.run_task(&project, &id, true, cx),
                            // Filed, but with no id to start: the task waits in the queue.
                            None => this.say("Added the task that undoes the change to the queue", cx),
                        }
                    }
                    Some(out) => {
                        let said = command_failure(&out.stdout, &out.stderr)
                            .map(|l| plain_line(&l))
                            .unwrap_or_else(|| "co:op did not add the task.".into());
                        let all = format!("{}\n{}", String::from_utf8_lossy(&out.stdout), String::from_utf8_lossy(&out.stderr));
                        this.say_failed("Undo change", said, &at, &all, cx);
                    }
                    None => this.say_failed("Undo change", "Could not run coop.", &at, "", cx),
                }
                cx.notify();
            });
        })
        .detach();
    }
}

/// "Undo this change…" in an opened commit's header.
pub(in crate::views) fn header_button(w: &World, project: &str, sha: &str, cx: &Context<Shell>) -> Option<Stateful<Div>> {
    change_of(w, project, sha)?;
    let (project, sha) = (project.to_owned(), sha.to_owned());
    Some(
        button("commit-undo", "Undo this change…", false)
            .role(gpui::Role::Button)
            .aria_label(crate::controls::action_name(format!("Review undo for {project}, commit {sha}")))
            .flex_none()
            .tipped("An agent prepares a change that reverses this one, for you to review and merge.")
            .on_click(cx.listener(move |shell, _, _, cx| {
                shell.undo_ask = Some((project.clone(), sha.clone()));
                cx.notify();
            })),
    )
}

/// The card the button opens: what undoing does, and the button that does it. The newest commit
/// that is not pushed is taken back with Uncommit instead.
pub(in crate::views) fn card(shell: &Shell, w: &World, project: &str, sha: &str, cx: &Context<Shell>) -> Option<Div> {
    if shell.undo_ask.as_ref().is_none_or(|(p, s)| p != project || s != sha) {
        return None;
    }
    let (_, commits, _) = change_of(w, project, sha)?;
    let p = w.project(project)?;
    let uncommit = (commits.len() == 1).then(|| uncommit::header_button(shell, p, sha, cx)).flatten();
    let (question, said) = match (&uncommit, commits.len()) {
        (Some(_), _) => (
            "Uncommit this change?".to_string(),
            "It is the newest commit and it is not pushed. Uncommit takes it back and keeps its changes as uncommitted edits.".to_string(),
        ),
        (None, 1) => (
            "Undo this change?".to_string(),
            "An agent prepares a change that reverses this one, for you to review and merge.".to_string(),
        ),
        (None, n) => (
            format!("Undo this change and its {n} commits?"),
            "An agent prepares a change that reverses this one, for you to review and merge.".to_string(),
        ),
    };
    let held = if shell.op_running() { Some("Another command is running. Wait for it to finish.") } else { None };
    let go = match (uncommit, held) {
        (Some(button), _) => button,
        (None, Some(why)) => idle_button("undo-go", "Prepare the undo", why).role(gpui::Role::Label).aria_value(format!("Prepare the undo unavailable. {why}")),
        (None, None) => {
            let (project, sha) = (project.to_owned(), sha.to_owned());
            button("undo-go", "Prepare the undo", true)
                .role(gpui::Role::Button)
                .aria_label(crate::controls::action_name(format!("Prepare the undo in a fork of {project} for commit {sha}")))
                .flex_none()
                .tipped("Adds a task that reverses the change and starts it in a fork.")
                .on_click(cx.listener(move |shell, _, _, cx| shell.undo_change(&project, &sha, cx)))
        }
    };
    Some(
        div()
            .p(px(theme::SPACE_12))
            .flex()
            .items_center()
            .gap(px(theme::SPACE_12))
            .rounded(px(theme::RADIUS_10))
            .bg(theme::raised())
            .border_1()
            .border_color(theme::ring())
            .child(
                div()
                    .flex_1()
                    .min_w_0()
                    .flex()
                    .flex_col()
                    .gap(px(theme::SPACE_2))
                    .id("undo-question")
                    .role(gpui::Role::Label)
                    .aria_value(crate::controls::action_name(format!("{project}, commit {sha}. {question} {said}")))
                    .child(div().type_base().font_weight(FontWeight::SEMIBOLD).text_color(theme::text()).child(question))
                    .child(div().type_base().text_color(theme::body()).child(said)),
            )
            .child(button("undo-cancel", "Cancel", false).role(gpui::Role::Button).aria_label("Cancel undo").flex_none().on_click(cx.listener(|shell, _, _, cx| {
                shell.undo_ask = None;
                cx.notify();
            })))
            .child(go),
    )
}

#[cfg(test)]
mod tests {
    use super::*;

    fn shipped(sha: &str, task: &str, secs: u64) -> Shipped {
        let at = SystemTime::UNIX_EPOCH + std::time::Duration::from_secs(secs);
        Shipped {
            also: Vec::new(),
            sha: sha.into(),
            project: "app".into(),
            at,
            subject: format!("Subject {sha}"),
            task: task.into(),
            files: 1,
            added: 1,
            removed: 0,
            authored: at,
            author: String::new(),
            coauthors: Vec::new(),
            top: Vec::new(),
            release: None,
            landed: None,
            fork: None,
        }
    }

    #[test]
    fn a_change_is_every_commit_of_its_task_newest_first() {
        let mut w = World::default();
        w.projects.push(Project { name: "app".into(), ..Default::default() });
        w.shipped = vec![shipped("c1", "t1", 10), shipped("c3", "t1", 30), shipped("solo", "", 20)];
        w.history = vec![shipped("c2", "t1", 20), shipped("c3", "t1", 30)];
        let (subject, commits, closed) = change_of(&w, "app", "c1").unwrap();
        // The task is not listed, so the commit's own subject names the change.
        assert_eq!((subject.as_str(), closed.as_str()), ("Subject c1", "t1"));
        assert_eq!(commits.iter().map(|c| c.0.as_str()).collect::<Vec<_>>(), ["c3", "c2", "c1"]);
        let (_, alone, closed) = change_of(&w, "app", "solo").unwrap();
        assert_eq!((alone.len(), closed.as_str()), (1, ""));
        assert!(change_of(&w, "app", "missing").is_none());
        assert!(change_of(&w, "other", "c1").is_none());
    }
}
