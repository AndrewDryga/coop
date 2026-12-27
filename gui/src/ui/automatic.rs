//! A fresh, complete group plan from the project conversation. No saved grants.
use super::*;

// Streaming Markdown also renders open fences. Only execute an explicitly
// closed, group-only final block. Don't run a subset of a malformed plan.
fn groups(text: &str) -> Option<(usize, Vec<(String, String)>)> {
    let body = text.trim_end().strip_suffix("\n```")?;
    let (_, lines) = body.rsplit_once("```actions\n")?;
    let blocks = crate::markdown::parse(text, None);
    let part = blocks.len().checked_sub(1)?;
    if blocks[..part].iter().any(|b| matches!(b, crate::markdown::Block::Ask { .. } | crate::markdown::Block::Actions(_))) { return None }
    let crate::markdown::Block::Actions(offers) = blocks.into_iter().last()? else { return None };
    let lines = lines.lines().map(str::trim).filter(|s| !s.is_empty());
    if !lines.eq(offers.iter().map(|(kind, about)| format!("{kind} {about}"))) || offers.iter().any(|(k, _)| k != "group") {
        return None;
    }
    Some((part, offers))
}

impl Shell {
    pub(super) fn start_automatic_forks(&mut self, cx: &mut Context<Self>) {
        if self.mode != Mode::Live { return }
        let pending: Vec<_> = self.project_threads.iter().filter_map(|(project, t)| {
            if project == views::all_projects::KEY || t.state() != crate::acp::State::Waiting || !t.automatic() { return None }
            Some((project.clone(), t.clone(), t.take_fork_reply()?))
        }).collect();
        for (project, t, at) in pending {
            let items = t.items();
            let Some(crate::acp::Item::Agent(text)) = items.get(at) else { continue };
            let Some((part, offers)) = groups(text) else { continue };
            let Some(dir) = self.project_path(&project).filter(|dir| dir == &t.spec.dir) else { continue };
            let Some(target) = self.loop_target(0, &project, cx) else { continue };
            let mut names = HashSet::new();
            let mut picks = HashSet::new();
            let plan: Result<Vec<_>, _> = {
                let world = self.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                let Some(p) = world.project(&project).filter(|p| p.path == dir) else { continue };
                offers.into_iter().enumerate().map(|(i, (kind, about))| {
                    let key = (t.key(), at, part * 1000 + i);
                    let mut words = about.split_whitespace();
                    let name = words.next().unwrap_or_default().to_string();
                    let ids: Vec<_> = words.map(String::from).collect();
                    if ids.iter().any(|id| p.find_task(id).is_some_and(|task| task.waits.is_some())) {
                        return Err("Choose Todo tasks that are ready to run.");
                    }
                    let flags = views::tasks::group_flags(p, &name, &ids)?;
                    if self.offers_taken.contains_key(&key) || t.outcome(at, key.2, &kind, &about).is_some()
                        || !names.insert(name.clone()) || ids.iter().any(|id| !picks.insert(task_target(id).1.to_string())) {
                        return Err("Choose a distinct fork and tasks for each group.");
                    }
                    let mut argv = vec!["coop".into(), "fork".into(), name.clone(), target.clone(), "--auto-merge".into()];
                    argv.extend(flags);
                    Ok((name, key, (kind, about), argv))
                }).collect()
            };
            match plan {
                Err(why) => self.warn(why, cx),
                Ok(plan) => for (name, key, offer, argv) in plan {
                    self.offers_taken.insert(key, offer);
                    let label = format!("Fork loop · {name} · {project}");
                    if self.launch_console(&label, &dir, &argv, ConsoleRun::Command(Some(key)), cx).is_none() { break }
                },
            }
        }
    }
}

#[test]
fn only_complete_final_group_plans_run() {
    let plan = "```actions\ngroup first one\ngroup second two three\n```";
    assert_eq!(groups(plan).unwrap().1.len(), 2);
    for text in [format!("{plan}\n{plan}"), plan[..plan.len()-1].to_string(), format!("{plan}\nextra"), plan.replace("group first one", "merge first"),
        plan.replace("group second two three", "group second"), plan.replace("first one", "-d one")] {
        assert!(groups(&text).is_none(), "{text}");
    }
}
