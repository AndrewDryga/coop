//! Use the retained run for diagnosis and the exact checkout for the edit.
//! Approving access stays in the normal host review.
use super::*;
use views::activity::RuleTarget;

fn output(dir: &str, args: &[String]) -> Result<String, String> {
    let out = run_coop(args, dir).map_err(|e| format!("Could not run coop: {e}"))?;
    if !out.status.success() {
        if let Ok(doc) = serde_json::from_slice::<serde_json::Value>(&out.stdout)
            && doc["causes"].as_array().is_some_and(Vec::is_empty)
        {
            return Err("This attempt is no longer in the run’s history.".into());
        }
        return Err(command_failure(&out.stdout, &out.stderr).unwrap_or_else(|| "Could not read network settings.".into()));
    }
    String::from_utf8(out.stdout).map_err(|_| "Unreadable network response.".into())
}

fn settings(dir: &str, host: &str, yaml: &str, digest: Option<&str>) -> Result<RuleEdit, String> {
    let mut args = words("coop net settings");
    match digest {
        Some(value) => args.extend(["--apply".into(), value.into()]),
        None => args.push("--json".into()),
    }
    args.extend(["--add-rule".into(), host.into(), yaml.into()]);
    let json = output(dir, &args)?;
    let doc: serde_json::Value = serde_json::from_str(&json).map_err(|_| "Invalid settings response.")?;
    let path = doc["project"].as_str().ok_or("No checkout in the rule preview.")?;
    let root = std::fs::canonicalize(dir).map_err(|_| "Checkout unavailable.")?;
    if std::fs::canonicalize(path).ok().as_ref() != Some(&root) {
        return Err("The recorded checkout and the project folder differ.".into());
    }
    Ok(RuleEdit { dir: dir.into(), digest: doc["digest"].as_str().unwrap_or_default().into() })
}

fn diagnose(dir: &str, host: &str, target: Option<&RuleTarget>) -> Result<Blocked, String> {
    let mut args = words("coop net blocked");
    let port = target.map_or(0, |t| t.port);
    args.push(if port > 0 { format!("{host}:{port}") } else { host.into() });
    if let Some(t) = target {
        args.extend(["--run".into(), t.record.clone()]);
    }
    args.push("--json".into());
    let mut info = parse_blocked_json(&output(dir, &args)?);
    if !info.host.eq_ignore_ascii_case(host) || target.is_some_and(|t| info.run_id != t.record) {
        return Err("This run no longer matches the selected destination.".into());
    }
    if let Some(fix) = &info.fix
        && fix.file == crate::approve::PROJECT_FILE
        && fix.key == "box.egress_rules"
    {
        match settings(dir, host, &fix.yaml, None) {
            Ok(edit) => info.edit = Some(edit),
            Err(err) => info.edit_error = err,
        }
    }
    Ok(info)
}

impl Shell {
    /// Opens why a box was refused a host beside the Network page: `coop net blocked <host> --json`.
    /// `fork` names the fork whose box was refused: its folder has its own project file and its
    /// own approval, so the record is read there and the rule goes there.
    pub fn open_blocked(&mut self, project: &str, host: &str, fork: Option<&str>, cx: &mut Context<Self>) {
        self.inspect_blocked(project, host, fork, None, cx);
    }

    pub fn open_blocked_target(&mut self, host: &str, target: &RuleTarget, cx: &mut Context<Self>) {
        self.inspect_blocked(&target.project, host, target.fork.as_deref(), Some(target.clone()), cx);
    }

    /// Beside Blocked activity the panel opens over the list, which keeps its filter. Elsewhere it
    /// opens beside the Network map, which changes the sidebar selection only when another
    /// project was selected: All projects stays as it was.
    fn inspect_blocked(&mut self, project: &str, host: &str, fork: Option<&str>, target: Option<RuleTarget>, cx: &mut Context<Self>) {
        if self.showing_activity() {
            if self.record.take().is_some() {
                live::pin_record(None);
            }
            self.approval = None;
            self.approval_fork = None;
            self.approve = None;
        } else if self.scope.project.as_ref().is_some_and(|p| p != project) {
            self.set_scope(Some(project.to_string()), None, cx);
        } else {
            self.clear_network_panel();
        }
        self.run_menu = None;
        self.blocked_revision += 1;
        let revision = self.blocked_revision;
        self.blocked_saving = false;
        self.blocked_file = false;
        self.page = Page::Network;
        let key = (project.to_string(), host.to_string());
        self.blocked = Some(key.clone());
        self.blocked_fork = fork.map(String::from);
        self.blocked_info = None;
        cx.notify();
        if self.mode == Mode::Demo {
            let port = target.as_ref().map(|t| t.port).filter(|port| *port != 0);
            let tls_port = port.unwrap_or(443);
            let fix = BlockedFix {
                file: ".agent/project.yaml".into(),
                key: "box.egress_rules".into(),
                yaml: format!("  - to: {{domain: \"{host}\"}}\n    protocol: tls\n    ports: [{tls_port}]\n"),
                likely: port.is_none(),
            };
            let info = Blocked {
                host: host.to_string(),
                causes: vec![(0, "This run had no approved rule for this destination.".into())],
                how: if port.is_some() { "TLS" } else { "DNS lookup" }.into(),
                port,
                fix: Some(fix),
                edit: Some(RuleEdit { dir: String::new(), digest: "demo".into() }),
                ..Default::default()
            };
            self.blocked_info = Some((key.0, key.1, Arc::new(info)));
            return;
        }
        let Some(dir) = self.blocked_dir().filter(|dir| target.as_ref().is_none_or(|t| t.path == *dir)) else {
            let gone = Blocked {
                failed: "The original checkout is unavailable. Its attempts are still in Blocked activity.".into(),
                ..Blocked::default()
            };
            self.blocked_info = Some((key.0, key.1, Arc::new(gone)));
            return;
        };
        cx.spawn(async move |this, cx| {
            let host = key.1.clone();
            let info = cx
                .background_executor()
                .spawn(
                    async move { diagnose(&dir, &host, target.as_ref()).unwrap_or_else(|failed| Blocked { failed, ..Default::default() }) },
                )
                .await;
            let _ = this.update(cx, |this, cx| {
                if this.blocked_revision != revision || this.blocked.as_ref() != Some(&key) {
                    return;
                }
                this.blocked_info = Some((key.0, key.1, Arc::new(info)));
                cx.notify();
            });
        })
        .detach();
    }

    pub fn add_blocked_rule(&mut self, cx: &mut Context<Self>) {
        let Some((project, host, info)) = self.blocked_info.clone() else { return };
        let (Some(edit), Some(fix)) = (info.edit.clone(), info.fix.as_ref()) else { return };
        if self.blocked_saving || self.blocked.as_ref() != Some(&(project.clone(), host.clone())) {
            return;
        }
        if self.mode == Mode::Demo || edit.digest.is_empty() {
            return self.review_blocked_rule(&project, &edit.dir, cx);
        }
        if self.blocked_dir().as_ref() != Some(&edit.dir) {
            return self.warn("Checkout changed. Open the destination again.", cx);
        }
        self.blocked_saving = true;
        let revision = self.blocked_revision;
        let yaml = fix.yaml.clone();
        cx.notify();
        cx.spawn(async move |this, cx| {
            let result = cx.background_executor().spawn(async move { settings(&edit.dir, &host, &yaml, Some(&edit.digest)) }).await;
            let _ = this.update(cx, |this, cx| {
                if this.blocked_revision != revision || this.blocked.is_none() {
                    return;
                }
                this.blocked_saving = false;
                match result {
                    Ok(saved) => this.review_blocked_rule(&project, &saved.dir, cx),
                    Err(err) => {
                        if let Some((_, _, info)) = &mut this.blocked_info {
                            let b = Arc::make_mut(info);
                            b.edit = None;
                            b.edit_error = err;
                        }
                        cx.notify();
                    }
                }
            });
        })
        .detach();
    }

    fn review_blocked_rule(&mut self, project: &str, dir: &str, cx: &mut Context<Self>) {
        if self.mode == Mode::Live && self.blocked_dir().as_deref() != Some(dir) {
            return self.warn("Checkout changed. Open the destination again.", cx);
        }
        let fork = self.blocked_fork.clone();
        self.close_blocked(cx);
        if let Some(fork) = fork {
            self.open_fork_approval(project, &fork, dir, cx);
        } else {
            self.open_approval(project, cx);
        }
    }

    /// The folder of the checkout the open blocked host was asked from: the fork's, or the project's.
    pub fn blocked_dir(&self) -> Option<String> {
        let (project, _) = self.blocked.as_ref()?;
        let dir = match &self.blocked_fork {
            Some(fork) => {
                let world = self.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                world.project(project).and_then(|p| p.forks.iter().find(|f| f.name == *fork)).map(|f| f.path.clone())
            }
            None => self.project_path(project),
        };
        dir.filter(|d| !d.is_empty())
    }

    /// Opens the project file of that checkout, where the rule goes.
    pub fn open_blocked_file(&mut self, file: &str, cx: &mut Context<Self>) {
        match self.blocked_dir() {
            Some(dir) => self.open_file(&dir, file, 1, cx),
            None if self.mode == Mode::Demo => self.open_file("", file, 1, cx),
            None => self.warn("That folder is not here any more.", cx),
        }
    }

    pub fn close_blocked(&mut self, cx: &mut Context<Self>) {
        self.blocked_info = None;
        self.blocked = None;
        self.blocked_fork = None;
        cx.notify();
    }
}
