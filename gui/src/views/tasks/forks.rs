//! Draft fork loops live with the desktop drafts. Only the host assigns a task.
use super::*;

#[derive(Clone, serde::Serialize, serde::Deserialize)]
pub(crate) struct ForkPlan {
    pub dir: String,
    pub name: String,
    pub ids: Vec<String>,
}

fn available(t: &Task) -> bool {
    t.state == TaskState::Todo && !t.more.backlog && t.worker.is_none() && t.fork.is_none()
}

// A task's display key can lose its qualification when a duplicate is removed.
fn key(t: &Task) -> String {
    if t.more.queue.is_empty() { t.id.clone() } else { format!("{}/{}", t.more.queue, task_target(&t.id).1) }
}

// These names dispatch to subcommands before the CLI considers a fork.
fn reserved(name: &str) -> bool {
    matches!(name, "ls" | "review" | "merge" | "rm" | "open" | "path" | "logs" | "stop" | "rework" | "acp")
}

pub(crate) fn group_flags(p: &Project, name: &str, ids: &[String]) -> Result<Vec<String>, &'static str> {
    if ids.is_empty() || name.is_empty() || reserved(name) || fork_name(name) != name || p.forks.iter().any(|f| f.name == name) {
        return Err("Choose an unused fork name and at least one Todo task.");
    }
    let mut picks = Vec::new();
    for id in ids {
        let mut matches = p.tasks.iter().filter(|t| match task_target(id) {
            (None, bare) => task_target(&t.id).1 == bare,
            (Some(_), _) => key(t) == *id,
        });
        let Some(t) = matches.next().filter(|t| available(t)) else {
            return Err("The tasks changed. Choose unassigned Todo tasks.");
        };
        let pick = (p.name.clone(), t.id.clone());
        if matches.next().is_some() || picks.contains(&pick) {
            return Err("Choose each task once and specify its queue.");
        }
        picks.push(pick);
    }
    p.pick_flags(&picks)
}

impl Shell {
    pub(crate) fn plan_tasks(&mut self, project: &str, to: Option<&str>, dragged: Option<&str>, cx: &mut Context<Self>) {
        let mut picks = self.picked.clone();
        if let Some(id) = dragged
            && !picks.iter().any(|(p, t)| p == project && t == id)
        {
            picks = vec![(project.into(), id.into())];
        }
        let shared = self.shared().clone();
        let world = shared.world.lock().unwrap_or_else(|e| e.into_inner());
        let Some(p) = world.project(project) else { return };
        let mut keys = Vec::new();
        for (owner, id) in &picks {
            let Some(t) = p.find_task(id).filter(|t| owner == project && available(t)) else {
                drop(world);
                return self.warn("Choose unassigned Todo tasks from one project.", cx);
            };
            keys.push(key(t));
        }
        let dir = &p.path;
        let active = |name: &str| p.forks.iter().any(|f| f.name == name);
        // None creates a draft. The empty name is the Unassigned column.
        let name = match to {
            None => {
                let base = keys
                    .first()
                    .map(|id| fork_name_from_task(task_target(id).1))
                    .filter(|n| !n.is_empty())
                    .unwrap_or_else(|| "fork".into());
                let mut name = base.clone();
                let mut n = 1;
                while reserved(&name) || active(&name) || self.fork_plans.iter().any(|a| a.dir == *dir && a.name == name) {
                    n += 1;
                    name = format!("{:.20}-{n}", base);
                }
                self.fork_plans.push(ForkPlan { dir: dir.clone(), name: name.clone(), ids: Vec::new() });
                name
            }
            Some(name) if !name.is_empty() && (active(name) || !self.fork_plans.iter().any(|a| a.dir == *dir && a.name == name)) => return,
            Some(name) => name.into(),
        };
        for plan in self.fork_plans.iter_mut().filter(|a| a.dir == *dir) {
            plan.ids.retain(|id| !keys.contains(id));
            if plan.name == name {
                plan.ids.extend(keys.iter().cloned());
            }
        }
        drop(world);
        self.clear_picked(cx);
        cx.notify();
    }
}

pub(super) struct Lane<'a> {
    name: &'a str,
    draft: Option<&'a ForkPlan>,
    live: Option<&'a Fork>,
    tasks: Vec<At>,
}

pub(super) fn lanes<'a>(shell: &'a Shell, p: &'a Project, shown: &[At]) -> Vec<Lane<'a>> {
    let mut lanes = vec![Lane { name: "", draft: None, live: None, tasks: vec![] }];
    let mut assigned = HashMap::new();
    for plan in shell.fork_plans.iter().filter(|a| a.dir == p.path) {
        for (order, id) in plan.ids.iter().enumerate() {
            assigned.insert(id, (lanes.len(), order));
        }
        lanes.push(Lane { name: &plan.name, draft: Some(plan), live: None, tasks: vec![] });
    }
    let mut forks = HashMap::new();
    for fork in &p.forks {
        forks.insert(fork.name.as_str(), lanes.len());
        lanes.push(Lane { name: &fork.name, draft: None, live: Some(fork), tasks: vec![] });
    }
    for at in shown {
        if at.backlog {
            continue;
        }
        let t = &p.tasks[at.task as usize];
        if let Some(&i) = t.fork.as_deref().and_then(|name| forks.get(name)) {
            lanes[i].tasks.push(*at);
        } else if available(t) {
            let lane = assigned.get(&key(t)).map_or(0, |(i, _)| *i);
            lanes[lane].tasks.push(*at);
        }
    }
    for lane in lanes.iter_mut().filter(|l| l.draft.is_some()) {
        lane.tasks.sort_by_cached_key(|at| assigned[&key(&p.tasks[at.task as usize])].1);
    }
    lanes
}

impl Lane<'_> {
    pub(super) fn column(&self) -> Column<'_> {
        Column {
            key: format!("fork-{}-{}", self.live.is_some(), self.name),
            title: if self.name.is_empty() { "Unassigned".into() } else { self.name.into() },
            color: if self.live.is_some_and(|f| f.running) {
                theme::working()
            } else if self.draft.is_some() {
                theme::cyan()
            } else {
                theme::muted()
            },
            count: self.tasks.len(),
            tasks: &self.tasks,
            empty: if self.live.is_some() {
                "No assigned tasks"
            } else if self.draft.is_some() {
                "Drop Todo tasks here"
            } else {
                "No unassigned tasks"
            },
        }
    }

    pub(super) fn drop_zone(&self, el: Div, p: &Project, cx: &mut Context<Shell>) -> Div {
        if self.live.is_some() {
            return el;
        }
        let (project, name) = (p.name.clone(), self.name.to_string());
        el.can_drop(move |d, _, _| d.downcast_ref::<DragTask>().is_some_and(|d| !d.backlog && d.project == project))
            .drag_over::<DragTask>(|s, _, _, _| s.bg(theme::wash_drop()).border_color(theme::cyan()))
            .on_drop(cx.listener(move |this, d: &DragTask, _, cx| this.plan_tasks(&d.project, Some(&name), Some(&d.id), cx)))
    }

    pub(super) fn controls(&self, shell: &Shell, p: &Project, i: usize, cx: &mut Context<Shell>) -> Div {
        let (project, name) = (p.name.clone(), self.name.to_string());
        let row = div().flex().flex_none().items_center().gap(px(theme::SPACE_4));
        if let Some(f) = self.live {
            let face = ButtonSize::SMALL
                .button(("fork-open", i), if f.running { "Running" } else { "Review" }, false)
                .tipped("Open this fork in Review")
                .on_click(cx.listener(move |this, _, _, cx| this.open_fork(&project, &name, cx)));
            return row.child(self.actions(face, shell, p, i, cx));
        }
        let row = row.when(!shell.picked.is_empty(), |d| {
            let (project, name) = (project.clone(), name.clone());
            d.child(
                IconSize::INLINE
                    .button(("plan-add", i), Glyph::Add, "Move the selected tasks here")
                    .on_click(cx.listener(move |this, _, _, cx| this.plan_tasks(&project, Some(&name), None, cx))),
            )
        });
        let Some(plan) = self.draft else {
            return row.child(
                ButtonSize::SMALL
                    .button("plan-new", "New fork", false)
                    .tipped("Plan a fork with the selected tasks. Only Start launches its loop. Other loops can still claim planned tasks.")
                    .on_click(cx.listener(move |this, _, _, cx| this.plan_tasks(&project, None, None, cx))),
            );
        };
        let dir = p.path.clone();
        let start = if plan.ids.len() != self.tasks.len() {
            ButtonSize::SMALL.idle(("plan-start", i), "Start", "Some tasks changed or are hidden. Clear filters or discard this plan.")
        } else if plan.ids.is_empty() {
            ButtonSize::SMALL.idle(("plan-start", i), "Start", "Drag a Todo task here first.")
        } else {
            let ids = plan.ids.clone();
            let who = shell.loop_spec(3, &dir).unwrap_or_else(|| "The saved agent".into());
            let button = ButtonSize::SMALL.icon(icon(Glyph::Start, theme::ICON_SM, theme::body()))
                .button(("plan-start", i), "Start", false)
                .tipped(format!("{who} runs these tasks in order in a new fork. Review the result before merging."));
            crate::controls::guarded_offer(button, format!("plan-{}-{}", dir, name), cx).on_click(cx.listener(move |this, _, _, cx| {
                this.run_group(&project, &name, &ids, None, cx);
            }))
        };
        row.child(self.actions(start, shell, p, i, cx))
    }

    fn actions(&self, face: gpui::Stateful<Div>, shell: &Shell, p: &Project, i: usize, cx: &mut Context<Shell>) -> Div {
        let live = self.live.is_some();
        let key = (p.path.clone(), self.name.to_string(), live);
        let open = shell.run_menu == Some("fork-actions") && shell.fork_actions.as_ref() == Some(&key);
        let arrow = ButtonSize::SMALL.arrow(("fork-more", i), false, open)
            .when(!open, |d| d.tipped(format!("More actions for {}", self.name)))
            .on_click(cx.listener(move |this, _, _, cx| {
                if this.fork_actions.as_ref() != Some(&key) {
                    this.run_menu = None;
                    this.run_menu_shut = ("", 0.);
                    this.fork_actions = Some(key.clone());
                }
                this.toggle_run_menu("fork-actions", "", cx);
            }));
        split_button(face, arrow).when(open, |d| {
            let (project, dir, name) = (p.name.clone(), p.path.clone(), self.name.to_string());
            let (label, hint) = if live {
                ("Discard fork…", "Review what will be lost before confirming.")
            } else {
                ("Discard plan", "Remove this plan. Its tasks stay in Todo.")
            };
            let item = menu_row("fork-remove", None, label.into(), None, false)
                .text_color(theme::danger()).tipped(hint)
                .on_click(cx.listener(move |this, _, _, cx| {
                    this.shut_run_menu(cx);
                    if live {
                        // Review reads the current fork and asks before deleting anything.
                        this.open_fork_review(&project, &name, true, cx);
                    } else {
                        this.fork_plans.retain(|a| a.dir != dir || a.name != name);
                    }
                    cx.notify();
                }));
            let menu = menu_card("menu-fork-actions", theme::MENU_PICKER, cx).top(relative(1.)).right_0().below_gap(theme::SPACE_6).child(item);
            d.child(gpui::deferred(menu).with_priority(1))
        })
    }
}
