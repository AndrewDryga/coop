//! Draft fork loops live with the desktop drafts. Only the host assigns a task.
use super::*;

#[derive(Clone, PartialEq, serde::Serialize, serde::Deserialize)]
pub(crate) struct ForkPlan {
    pub dir: String,
    pub name: String,
    pub ids: Vec<String>,
    #[serde(default)]
    pub generation: String,
}

pub(super) fn available(t: &Task) -> bool {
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
    if name.is_empty() || reserved(name) || fork_name(name) != name || p.forks.iter().any(|f| f.name == name) {
        return Err("Choose an unused fork name and at least one Todo task.");
    }
    task_flags(p, ids)
}

fn task_flags(p: &Project, ids: &[String]) -> Result<Vec<String>, &'static str> {
    if ids.is_empty() {
        return Err("Choose at least one Todo task.");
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

#[derive(Clone)]
pub(crate) struct ForkEdit {
    project: String,
    plan: ForkPlan,
    rename: bool,
    reason: Option<&'static str>,
}

impl ForkPlan {
    pub(super) fn new(dir: String, name: String, ids: Vec<String>) -> Self {
        Self { dir, name, ids, generation: String::new() }
    }

    pub(crate) fn flags(&self, p: &Project) -> Result<Vec<String>, &'static str> {
        if self.dir != p.path {
            return Err("The project changed. Choose the tasks again.");
        }
        if self.generation.is_empty() {
            let mut flags = group_flags(p, &self.name, &self.ids)?;
            flags.push("--_task-generation=new".into());
            return Ok(flags);
        }
        if !p.forks.iter().any(|f| f.name == self.name && f.task_generation == self.generation && locked(f).is_none()) {
            return Err("This fork changed. Move the planned tasks to another fork.");
        }
        let mut flags = task_flags(p, &self.ids)?;
        flags.push(format!("--_task-generation={}", self.generation));
        Ok(flags)
    }
}

fn locked(f: &Fork) -> Option<&'static str> {
    if f.running {
        Some("This fork is running. Plan a separate fork for these tasks.")
    } else if f.candidate || f.reviewing > 0 {
        Some("Review has started. Its task list is fixed. Plan a separate fork instead.")
    } else if f.task_generation.is_empty() || reserved(&f.name) {
        Some("This fork can’t take more tasks. Plan a separate fork instead.")
    } else {
        None
    }
}

impl ForkEdit {
    fn check(&self, name: &str, p: &Project, plans: &[ForkPlan]) -> Result<(), &'static str> {
        if name.is_empty() || fork_name(name) != name {
            return Err("Use up to 28 lowercase letters, digits or internal hyphens.");
        }
        if reserved(name) {
            return Err("That name is a co:op command. Choose another.");
        }
        if p.forks.iter().any(|f| f.name == name)
            || plans.iter().any(|a| a.dir == p.path && a.name == name && !(self.rename && a == &self.plan))
        {
            return Err("This project already has a fork with that name.");
        }
        if p.path != self.plan.dir || self.rename && !plans.contains(&self.plan) {
            return Err("The plan changed. Open it again.");
        }
        Ok(())
    }
}

impl Shell {
    fn name_fork(&mut self, edit: ForkEdit, window: &mut Window, cx: &mut Context<Self>) {
        self.scroll("board").handle.set_offset(point(px(0.), px(0.)));
        self.run_menu = None;
        self.run_menu_shut = ("", 0.);
        self.toggle_filter_menu("plan-name", window, cx);
        self.menu_filter.update(cx, |i, cx| {
            i.set_placeholder("Fork name");
            i.set_text(&edit.plan.name, cx);
            i.select(0..edit.plan.name.len(), cx);
        });
        self.fork_edit = Some(edit);
    }

    pub(crate) fn save_fork_name(&mut self, cx: &mut Context<Self>) {
        let Some(edit) = self.fork_edit.as_ref().filter(|_| self.run_menu == Some("plan-name")) else { return };
        let name = self.menu_filter.read(cx).text().trim().to_string();
        let shared = self.shared().clone();
        let world = shared.world.lock().unwrap_or_else(|e| e.into_inner());
        let Some(p) = world.project(&edit.project) else { return };
        if edit.check(&name, p, &self.fork_plans).is_err() {
            return;
        }
        if !edit.rename && !edit.plan.ids.is_empty() && task_flags(p, &edit.plan.ids).is_err() {
            drop(world);
            self.shut_run_menu(cx);
            return self.warn("The tasks changed. Choose unassigned Todo tasks again.", cx);
        }
        drop(world);
        let edit = self.fork_edit.take().unwrap();
        self.shut_run_menu(cx);
        if edit.rename {
            if let Some(plan) = self.fork_plans.iter_mut().find(|a| **a == edit.plan) {
                plan.name = name;
            }
        } else {
            self.stage(ForkPlan { name, ..edit.plan }, cx);
        }
    }

    fn stage(&mut self, mut target: ForkPlan, cx: &mut Context<Self>) {
        for plan in self.fork_plans.iter_mut().filter(|a| a.dir == target.dir) {
            plan.ids.retain(|id| !target.ids.contains(id));
        }
        if !target.name.is_empty() {
            if let Some(plan) = self.fork_plans.iter_mut().find(|a| a.dir == target.dir && a.name == target.name) {
                plan.ids.append(&mut target.ids);
            } else {
                self.fork_plans.push(target);
            }
        }
        self.fork_plans.retain(|a| a.generation.is_empty() || !a.ids.is_empty());
        self.clear_picked(cx);
        cx.notify();
    }

    // None opens the name field. An empty destination returns a planned task to Unassigned.
    pub(crate) fn plan_tasks(
        &mut self,
        project: &str,
        to: Option<&str>,
        dragged: Option<&str>,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let mut picks = self.picked.clone();
        if let Some(id) = dragged
            && !picks.iter().any(|(p, t)| p == project && t == id)
        {
            picks = vec![(project.into(), id.into())];
        }
        let shared = self.shared().clone();
        let world = shared.world.lock().unwrap_or_else(|e| e.into_inner());
        let Some(p) = world.project(project) else { return };
        let mut plan = ForkPlan::new(p.path.clone(), to.unwrap_or_default().into(), vec![]);
        for (owner, id) in &picks {
            let Some(t) = p.find_task(id).filter(|t| owner == project && available(t)) else {
                drop(world);
                return self.warn("Choose unassigned Todo tasks from one project.", cx);
            };
            plan.ids.push(key(t));
        }
        let draft = |name: &str| self.fork_plans.iter().find(|a| a.dir == p.path && a.name == name);
        let live = |name: &str| p.forks.iter().find(|f| f.name == name);
        let fork = live(&plan.name);
        let reason = fork.and_then(locked);
        if to.is_none() || reason.is_some() {
            if let Some(id) = plan.ids.first() {
                let base = fork_name_from_task(task_target(id).1);
                plan.name = base.clone();
                let mut n = 1;
                while reserved(&plan.name) || live(&plan.name).is_some() || draft(&plan.name).is_some() {
                    n += 1;
                    plan.name = format!("{:.20}-{n}", base);
                }
            }
            drop(world);
            self.name_fork(ForkEdit { project: project.into(), plan, rename: false, reason }, window, cx);
            return;
        }
        if let Some(f) = fork {
            plan.generation = f.task_generation.clone();
        }
        if !plan.name.is_empty() && draft(&plan.name).map_or(fork.is_none(), |a| a.generation != plan.generation) {
            drop(world);
            return self.warn("This fork changed. Choose a different fork.", cx);
        }
        drop(world);
        self.stage(plan, cx);
    }
}

pub(super) struct Lane<'a> {
    pub(super) project: Option<&'a Project>,
    name: &'a str,
    draft: Option<&'a ForkPlan>,
    live: Option<&'a Fork>,
    tasks: Vec<At>,
    staged: usize,
}

pub(super) fn lanes<'a>(plans: &'a [ForkPlan], projects: &[&'a Project], shown: &[At]) -> Vec<Lane<'a>> {
    let mut lanes = vec![Lane { project: None, name: "", draft: None, live: None, tasks: vec![], staged: 0 }];
    // A drop into an existing fork must leave that column under the pointer.
    let mut forks = HashMap::new();
    for plan in plans.iter().rev() {
        let Some(&p) = projects.iter().find(|p| p.path == plan.dir) else { continue };
        if !p.forks.iter().any(|f| f.name == plan.name) {
            lanes.push(Lane { project: Some(p), name: &plan.name, draft: Some(plan), live: None, tasks: vec![], staged: 0 });
        }
    }
    for &p in projects {
        for fork in &p.forks {
            let draft = plans.iter().find(|a| a.dir == p.path && a.name == fork.name);
            forks.insert((p.path.as_str(), fork.name.as_str()), lanes.len());
            lanes.push(Lane { project: Some(p), name: &fork.name, draft, live: Some(fork), tasks: vec![], staged: 0 });
        }
    }
    let mut assigned = HashMap::new();
    for (i, lane) in lanes.iter().enumerate() {
        if let Some(plan) = lane.draft {
            for (order, id) in plan.ids.iter().enumerate() {
                assigned.insert((plan.dir.as_str(), id.as_str()), (i, order));
            }
        }
    }
    for &at in shown.iter().filter(|a| !a.backlog) {
        let (p, t) = at.of(projects);
        if let Some(&i) = t.fork.as_deref().and_then(|name| forks.get(&(p.path.as_str(), name))) {
            lanes[i].tasks.push(at);
        } else if available(t) {
            let i = if assigned.is_empty() { 0 } else { assigned.get(&(p.path.as_str(), key(t).as_str())).map_or(0, |(i, _)| *i) };
            lanes[i].staged += 1;
            lanes[i].tasks.push(at);
        }
    }
    for lane in lanes.iter_mut().filter(|l| l.draft.is_some()) {
        lane.tasks.sort_by_cached_key(|at| {
            let (p, t) = at.of(projects);
            assigned.get(&(p.path.as_str(), key(t).as_str())).map(|a| a.1)
        });
    }
    lanes
}

impl Lane<'_> {
    pub(super) fn column(&self) -> Column<'_> {
        Column {
            key: format!("fork-{}/{}", self.project.map_or("", |p| p.path.as_str()), self.name),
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
            empty: if self.live.and_then(locked).is_some() {
                "No assigned tasks"
            } else if self.project.is_some() {
                "Drop Todo tasks here"
            } else {
                "No unassigned tasks"
            },
        }
    }

    pub(super) fn drop_zone(&self, el: Div, cx: &mut Context<Shell>) -> Div {
        let project = self.project.map(|p| p.name.clone());
        let name = self.name.to_string();
        let locked = self.live.and_then(locked).is_some();
        let owner = project.clone();
        // A rejected can_drop consumes the drag before on_drop can explain the refusal.
        el.drag_over::<DragTask>(move |s, d, _, _| {
            s.bg(theme::wash_drop()).border_color(if locked || owner.as_ref().is_some_and(|p| p != &d.project) {
                theme::attention()
            } else {
                theme::cyan()
            })
        })
        .on_drop(cx.listener(move |this, d: &DragTask, window, cx| {
            if let Some(owner) = &project
                && owner != &d.project
            {
                return this.warn(format!("This fork belongs to {owner}. Choose a fork in {}.", d.project), cx);
            }
            this.plan_tasks(&d.project, Some(&name), Some(&d.id), window, cx);
        }))
    }

    pub(super) fn controls(&self, shell: &Shell, projects: &[&Project], i: usize, cx: &mut Context<Shell>) -> Div {
        let row = div().flex().flex_none().items_center().gap(px(theme::SPACE_4));
        let picked = shell.picked.first().map(|(project, _)| project.clone());
        let row = row.when_some(picked.clone().filter(|_| self.live.and_then(locked).is_none()), |d, picked| {
            let project = self.project.map(|p| p.name.clone()).unwrap_or(picked);
            let name = self.name.to_string();
            d.child(
                IconSize::INLINE
                    .button(("plan-add", i), Glyph::Add, "Move the selected tasks here")
                    .on_click(cx.listener(move |this, _, window, cx| this.plan_tasks(&project, Some(&name), None, window, cx))),
            )
        });
        let Some(p) = self.project else {
            return row.relative().child(new_fork(shell, projects, picked, cx));
        };
        let (project, name) = (p.name.clone(), self.name.to_string());
        let face = if let Some(plan) = self.draft {
            let stale = match self.live {
                Some(f) => plan.generation.is_empty() || plan.generation != f.task_generation,
                None => !plan.generation.is_empty(),
            };
            if stale || self.live.and_then(locked).is_some() {
                ButtonSize::SMALL.idle(("plan-start", i), "Start", "The fork changed. Move the planned tasks or discard the plan.")
            } else if plan.ids.len() != self.staged {
                ButtonSize::SMALL.idle(("plan-start", i), "Start", "Some tasks changed or are hidden. Clear filters or discard this plan.")
            } else if plan.ids.is_empty() {
                ButtonSize::SMALL.idle(("plan-start", i), "Start", "Drag a Todo task here first.")
            } else {
                let plan = plan.clone();
                let hint = if self.live.is_some() {
                    "Continue with the saved agent. Paused work resumes first.".into()
                } else {
                    let who = shell.loop_spec(3, &plan.dir).unwrap_or_else(|| "The saved agent".into());
                    format!("{who} runs these tasks in order in a new fork. Review the result before merging.")
                };
                let button = ButtonSize::SMALL
                    .icon(icon(Glyph::Start, theme::ICON_SM, theme::body()))
                    .button(("plan-start", i), "Start", false)
                    .tipped(hint);
                crate::controls::guarded_offer(button, format!("plan-{}-{}", plan.dir, name), cx).on_click(cx.listener(
                    move |this, _, _, cx| {
                        this.run_group(&project, &plan, None, cx);
                    },
                ))
            }
        } else {
            let f = self.live.unwrap();
            let label = if f.running {
                "Running"
            } else if locked(f).is_none() {
                "Idle"
            } else {
                "Review"
            };
            ButtonSize::SMALL
                .button(("fork-open", i), label, false)
                .tipped(locked(f).unwrap_or("Open in Review, or drop Todo tasks here and press Start."))
                .on_click(cx.listener(move |this, _, _, cx| this.open_fork(&project, &name, cx)))
        };
        row.child(self.actions(face, shell, p, i, cx))
    }

    fn actions(&self, face: gpui::Stateful<Div>, shell: &Shell, p: &Project, i: usize, cx: &mut Context<Shell>) -> Div {
        let live = self.draft.is_none();
        let key = (p.path.clone(), self.name.to_string(), live);
        let open = shell.run_menu == Some("fork-actions") && shell.fork_actions.as_ref() == Some(&key);
        let arrow = ButtonSize::SMALL
            .arrow(("fork-more", i), false, open)
            .when(!open, |d| d.tipped(format!("More actions for {}", self.name)))
            .on_click(cx.listener(move |this, _, _, cx| {
                if this.fork_actions.as_ref() != Some(&key) {
                    this.run_menu = None;
                    this.run_menu_shut = ("", 0.);
                    this.fork_actions = Some(key.clone());
                }
                this.toggle_run_menu("fork-actions", "", cx);
            }));
        split_button(face, crate::controls::probe(arrow, || format!("fork actions {i}"))).when(open, |d| {
            let (project, dir, name) = (p.name.clone(), p.path.clone(), self.name.to_string());
            let (label, hint) = if live {
                ("Discard fork…", "Review what will be lost before confirming.")
            } else {
                ("Discard plan", "Remove this plan. Its tasks stay in Todo.")
            };
            let item = menu_row("fork-remove", None, label.into(), None, false).text_color(theme::danger()).tipped(hint).on_click(
                cx.listener(move |this, _, _, cx| {
                    this.shut_run_menu(cx);
                    if live {
                        // Review reads the current fork and asks before deleting anything.
                        this.open_fork_review(&project, &name, true, cx);
                    } else {
                        this.fork_plans.retain(|a| a.dir != dir || a.name != name);
                    }
                    cx.notify();
                }),
            );
            let menu = menu_card("menu-fork-actions", theme::MENU_PICKER, cx)
                .top(relative(1.))
                .right_0()
                .below_gap(theme::SPACE_6)
                .when_some(self.draft.filter(|a| a.generation.is_empty()), |d, plan| {
                    let edit = ForkEdit { project: p.name.clone(), plan: plan.clone(), rename: true, reason: None };
                    d.child(
                        crate::controls::probe(menu_row("fork-rename", None, "Rename…".into(), None, false), || "rename fork")
                            .on_click(cx.listener(move |this, _, window, cx| this.name_fork(edit.clone(), window, cx))),
                    )
                })
                .when(self.live.is_some() && !live, |d| {
                    let (project, name) = (p.name.clone(), self.name.to_string());
                    d.child(menu_row("fork-review", None, "Review fork".into(), None, false).on_click(cx.listener(
                        move |this, _, _, cx| {
                            this.shut_run_menu(cx);
                            this.open_fork(&project, &name, cx);
                        },
                    )))
                })
                .child(item);
            d.child(gpui::deferred(menu).with_priority(1))
        })
    }
}

fn new_fork(shell: &Shell, projects: &[&Project], picked: Option<String>, cx: &mut Context<Shell>) -> Div {
    let project = picked.or_else(|| match projects {
        [p] => Some(p.name.clone()),
        _ => None,
    });
    let button = crate::controls::probe(ButtonSize::SMALL.button("plan-new", "New fork", false), || "new fork")
        .when(!matches!(shell.run_menu, Some("plan-name" | "plan-project")), |d| {
            d.tipped("Name a fork and add Todo tasks. Only Start launches the loop.")
        })
        .drag_over::<DragTask>(|s, _, _, _| s.bg(theme::wash_drop()).border_color(theme::cyan()))
        .on_drop(cx.listener(|this, d: &DragTask, window, cx| this.plan_tasks(&d.project, None, Some(&d.id), window, cx)))
        .on_click(cx.listener(move |this, _, window, cx| {
            if let Some(p) = &project {
                this.plan_tasks(p, None, None, window, cx);
            } else {
                this.toggle_filter_menu("plan-project", window, cx);
            }
        }));
    let base = div().relative().flex().child(button);
    let menu = match shell.run_menu {
        Some("plan-project") => {
            let found = matching(projects.iter().map(|p| p.name.as_str()), &shell.menu_filter.read(cx).text());
            menu_card("menu-plan-project", theme::MENU_LIST, cx)
                .child(menu_head("Choose a project"))
                .child(search_field("menu-filter-clear", &shell.menu_filter, cx).mb(px(theme::SPACE_4)))
                .when(found.is_empty(), |d| d.child(menu_head("No project matches")))
                .child(menu_rows("plan-project-rows").children(found.into_iter().map(|i| {
                    let name = projects[i].name.clone();
                    crate::controls::probe(menu_row(("plan-project", i), None, name.clone(), None, false), || format!("plan in {name}"))
                        .on_click(cx.listener(move |this, _, window, cx| {
                            this.plan_tasks(&name, None, None, window, cx);
                        }))
                })))
        }
        Some("plan-name") => {
            let Some(edit) = &shell.fork_edit else { return base };
            let Some(p) = projects.iter().find(|p| p.path == edit.plan.dir) else { return base };
            let raw = shell.menu_filter.read(cx).text();
            let error = edit.check(raw.trim(), p, &shell.fork_plans).err();
            let label = if edit.rename { "Rename" } else { "Create" };
            let submit = if let Some(why) = error {
                ButtonSize::SMALL.idle("plan-save", label, why)
            } else {
                ButtonSize::SMALL.button("plan-save", label, true).on_click(cx.listener(|this, _, _, cx| this.save_fork_name(cx)))
            };
            let title = if edit.rename { "Rename fork" } else { "New fork" };
            menu_card("menu-plan-name", 268., cx).child(menu_head(format!("{title} · {}", edit.project))).child(
                div()
                    .flex()
                    .flex_col()
                    .p(px(theme::SPACE_6))
                    .gap(px(theme::SPACE_8))
                    .when_some(edit.reason, |d, why| d.child(div().type_sm().text_color(theme::attention()).child(why)))
                    .child(crate::controls::text_field(&shell.menu_filter))
                    .when_some(error.filter(|_| !raw.is_empty()), |d, why| {
                        d.child(div().type_sm().text_color(theme::attention()).child(why))
                    })
                    .child(
                        div()
                            .flex()
                            .justify_end()
                            .gap(px(theme::SPACE_6))
                            .child(
                                ButtonSize::SMALL
                                    .button("plan-cancel", "Cancel", false)
                                    .on_click(cx.listener(|this, _, _, cx| this.shut_run_menu(cx))),
                            )
                            .child(submit),
                    ),
            )
        }
        _ => return base,
    };
    base.child(gpui::deferred(menu.top(relative(1.)).right_0().below_gap(theme::SPACE_6)).with_priority(1))
}
