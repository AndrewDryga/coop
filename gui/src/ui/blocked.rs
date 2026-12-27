//! Use the retained run for diagnosis and the exact checkout for the edit.
//! Approving access stays in the normal host review.
use super::*;
use crate::net_rule::Draft;
use views::activity::RuleTarget;

/// The new rules of a review the person declined: a Decline asks coop to take each one out of the
/// checkout's project file again, so the request stops waiting and agents run as approved before.
pub struct Declined {
    /// The checkout's folder; empty in the simulation, which runs nothing.
    dir: String,
    pub undo: Undo,
}

/// What became of the declined rules.
#[derive(Clone, PartialEq)]
pub enum Undo {
    /// Nothing the app can take out: the request stays as it is.
    Kept,
    Removing,
    /// coop's reason the rule is still in the file.
    Failed(String),
}

/// Asks coop to take the rule out of the checkout's project file: the preview must remove exactly
/// this rule from exactly this checkout, and the save sends that preview's digest.
fn remove_rule(dir: &str, host: &str, yaml: &str, request: &crate::net_rule::Rule) -> Result<(), String> {
    let run = |digest: Option<&str>| -> Result<serde_json::Value, String> {
        let mut args = words("coop net settings");
        match digest {
            Some(value) => args.extend(["--apply".into(), value.into()]),
            None => args.push("--json".into()),
        }
        args.extend(["--remove-rule".into(), host.into(), yaml.into()]);
        serde_json::from_str(&output(dir, &args)?).map_err(|_| "Invalid settings response.".into())
    };
    let doc = run(None)?;
    let root = std::fs::canonicalize(dir).map_err(|_| crate::ui::PROJECT_GONE)?;
    if doc["project"].as_str().and_then(|p| std::fs::canonicalize(p).ok()).as_ref() != Some(&root) {
        return Err("The recorded checkout and the project folder differ.".into());
    }
    let removed: Vec<Option<crate::net_rule::Rule>> =
        doc["removed"].as_array().map(|list| list.iter().map(crate::net_rule::Rule::from_json).collect()).unwrap_or_default();
    let digest = doc["digest"].as_str().unwrap_or_default();
    if removed.is_empty() && digest.is_empty() {
        return Err("The project file no longer holds the rule as it was added.".into());
    }
    // Every entry it removes is this rule: a file can say the same rule twice.
    if digest.is_empty() || removed.is_empty() || removed.iter().any(|r| r.as_ref() != Some(request)) {
        return Err("co:op’s preview does not match the rule that was added.".into());
    }
    run(Some(digest)).map(|_| ())
}

fn output(dir: &str, args: &[String]) -> Result<String, String> {
    let out = run_coop(args, dir).map_err(|e| format!("Could not run coop: {e}"))?;
    if !out.status.success() {
        if let Ok(doc) = serde_json::from_slice::<serde_json::Value>(&out.stdout)
            && doc["causes"].as_array().is_some_and(Vec::is_empty)
        {
            return Err("This attempt is no longer in the run’s history.".into());
        }
        return Err(failure_of(&out.stdout, &out.stderr));
    }
    String::from_utf8(out.stdout).map_err(|_| "Unreadable network response.".into())
}

/// The start of coop's headline when no filtered run was ever recorded on this Mac
/// (`openNetRunEvidence` in internal/cli/net_cmd.go). coop gives that answer no field or exit code
/// of its own (exit 1 and an error JSON with this headline only), so the headline is matched here.
const NO_RECORD_HEADLINE: &str = "no filtered run has been recorded on this host yet";
/// What the panel says then, in the app's words: coop's headline names a terminal command.
pub const NOTHING_RECORDED: &str = "Nothing is recorded for this site yet";

/// Why a coop command failed: `NOTHING_RECORDED` when coop has no record at all, else coop's reason.
fn failure_of(stdout: &[u8], stderr: &[u8]) -> String {
    let headline = serde_json::from_slice::<serde_json::Value>(stdout).ok().and_then(|d| d["error"]["headline"].as_str().map(String::from));
    if headline.is_some_and(|h| h.starts_with(NO_RECORD_HEADLINE)) {
        return NOTHING_RECORDED.into();
    }
    command_failure(stdout, stderr).unwrap_or_else(|| "Could not read network settings.".into())
}

/// The panel's state for a read that failed: nothing recorded yet, or coop's reason.
fn unread(failed: String) -> Blocked {
    if failed == NOTHING_RECORDED {
        return Blocked { unrecorded: true, ..Default::default() };
    }
    Blocked { failed, ..Default::default() }
}

/// The rule coop drafted for this blocked host, when it is one the app may ask coop to add: one of
/// the three single-port rules, for exactly this host, under `box.egress_rules` in the project file.
/// Its host, address or label and its protocol are coop's; only the port is typed.
pub fn blocked_draft(info: &Blocked, host: &str) -> Option<Draft> {
    let fix = info.fix.as_ref().filter(|f| f.file == crate::approve::PROJECT_FILE && f.key == "box.egress_rules")?;
    Draft::parse(&fix.yaml).filter(|d| d.host().eq_ignore_ascii_case(host))
}

/// coop's preview of adding the draft's rule on the typed port to the checkout in `dir`
/// (`coop net settings --json --add-rule <host> <rule>`), or, with the preview's digest, the save
/// of exactly that rule (`--apply <digest>`). A preview that adds anything but the request is
/// refused. With no folder it reads the simulated preview and runs nothing.
fn settings(dir: Option<&str>, draft: &Draft, typed: &str, digest: Option<&str>) -> Result<RuleEdit, String> {
    let (Some(yaml), Some(request)) = (draft.text(typed), draft.request(typed)) else {
        return Err("Type a port from 1 to 65535.".into());
    };
    let doc = match dir {
        None => demo::settings_preview(&draft.host(), &request),
        Some(dir) => {
            let mut args = words("coop net settings");
            match digest {
                Some(value) => args.extend(["--apply".into(), value.into()]),
                None => args.push("--json".into()),
            }
            args.extend(["--add-rule".into(), draft.host(), yaml.clone()]);
            let json = output(dir, &args)?;
            let doc: serde_json::Value = serde_json::from_str(&json).map_err(|_| "Invalid settings response.")?;
            let path = doc["project"].as_str().ok_or("No checkout in the rule preview.")?;
            let root = std::fs::canonicalize(dir).map_err(|_| crate::ui::PROJECT_GONE)?;
            if std::fs::canonicalize(path).ok().as_ref() != Some(&root) {
                return Err("The recorded checkout and the project folder differ.".into());
            }
            doc
        }
    };
    let preview = crate::net_rule::checked_preview(&doc, &request)?;
    Ok(RuleEdit { dir: dir.unwrap_or_default().into(), digest: preview.digest, yaml, added: preview.added, covered_by: preview.covered_by })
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
        return Err("This run no longer matches the selected site.".into());
    }
    // A draft for a host tried on several ports has no port to preview until one is typed.
    if let Some((draft, port)) = blocked_draft(&info, host).and_then(|d| d.port().map(|p| (d, p))) {
        match settings(Some(dir), &draft, &port.to_string(), None) {
            Ok(edit) => info.edit = Some(edit),
            Err(err) => info.edit_error = err,
        }
    }
    Ok(info)
}

/// A host name or an address that `coop net blocked` can be asked about.
fn is_site(host: &str) -> bool {
    !host.is_empty() && host.chars().all(|c| c.is_ascii_alphanumeric() || matches!(c, '.' | '-' | '_' | ':' | '[' | ']'))
}

/// A simulated address its box tried on several ports: opened with no port chosen, coop's draft
/// lists all of them.
pub const DEMO_TRIED_SEVERAL: &str = "203.0.113.7";

/// A simulated host asked about on a Mac where no filtered run was ever recorded: coop's answer
/// is the real one (`coop net blocked docs.example.org --json`, 2026-12-18).
pub const DEMO_NOT_RECORDED: &str = "docs.example.org";
const DEMO_NOT_RECORDED_JSON: &str = r#"{"error":{"headline":"no filtered run has been recorded on this host yet — start one with 'coop shell --egress filtered'","exit_code":1}}"#;

/// What the simulated data says about a blocked host: the TLS rule for a name, the TCP rule for a
/// public address, and coop's reason for a private one, which gets no rule.
fn demo_blocked(host: &str, port: Option<u16>) -> Blocked {
    if host == DEMO_NOT_RECORDED {
        return unread(failure_of(DEMO_NOT_RECORDED_JSON.as_bytes(), b""));
    }
    let address = host.parse::<std::net::Ipv4Addr>().ok();
    let causes = vec![(0, "This run had no approved rule for this site.".into())];
    if address.is_some_and(|a| a.is_private() || a.is_link_local() || a.is_loopback() || (a.octets()[0] == 100 && (64..128).contains(&a.octets()[1]))) {
        let no_fix = "co:op offers rules for public addresses only.".into();
        return Blocked { host: host.into(), causes, how: "TCP".into(), port: port.or(Some(22)), no_fix, ..Default::default() };
    }
    let yaml = match address {
        // text: YAML the rule file holds
        Some(_) if host == DEMO_TRIED_SEVERAL && port.is_none() => format!("  - to: {{cidr: \"{host}/32\"}}\n    protocol: tcp\n    ports: [22, 80, 5432]\n"),
        // text: YAML the rule file holds
        Some(_) => format!("  - to: {{cidr: \"{host}/32\"}}\n    protocol: tcp\n    ports: [{}]\n", port.unwrap_or(5432)),
        // text: YAML the rule file holds
        None => format!("  - to: {{domain: \"{host}\"}}\n    protocol: tls\n    ports: [{}]\n", port.unwrap_or(443)),
    };
    let fix = BlockedFix { file: ".agent/project.yaml".into(), key: "box.egress_rules".into(), yaml, likely: address.is_none() && port.is_none() };
    let mut info = Blocked {
        host: host.to_string(),
        causes,
        how: if address.is_some() { "TCP" } else if port.is_some() { "TLS" } else { "DNS lookup" }.into(),
        port: if address.is_some() && host != DEMO_TRIED_SEVERAL { port.or(Some(5432)) } else { port },
        fix: Some(fix),
        ..Default::default()
    };
    if let Some((draft, port)) = blocked_draft(&info, host).and_then(|d| d.port().map(|p| (d, p))) {
        match settings(None, &draft, &port.to_string(), None) {
            Ok(edit) => info.edit = Some(edit),
            Err(err) => info.edit_error = err,
        }
    }
    info
}

impl Shell {
    /// Keep the selection stable while new events arrive. Only ordinary site
    /// refusals have a rule to review, never a sign-in broker's decision.
    pub fn open_connection(&mut self, event: &NetEvent, count: usize, target: Option<&RuleTarget>, cx: &mut Context<Self>) {
        if let Some(target) = target {
            self.open_blocked_target(&event.host, target, cx);
        } else {
            if !self.showing_activity() {
                self.clear_network_panel();
            }
            self.blocked_revision += 1;
            self.blocked = Some((event.project.clone(), event.host.clone()));
            self.blocked_info = None;
            self.blocked_fork = None;
        }
        self.connection = Some(views::network::SelectedConnection { event: event.clone(), count, review: target.is_some() });
        cx.notify();
    }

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
        // coop is asked about a site name or an address only: a label such as "Unknown site",
        // shown for a try coop could not read, is neither.
        if !is_site(host) {
            return;
        }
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
        self.blocked_all = false;
        self.blocked_try = None;
        // The panel lists every recorded try, also when Blocked activity was never opened.
        self.read_activity(false, cx);
        self.page = Page::Network;
        let key = (project.to_string(), host.to_string());
        self.connection = None;
        self.blocked = Some(key.clone());
        self.blocked_fork = fork.map(String::from);
        self.blocked_info = None;
        cx.notify();
        self.blocked_checking = false;
        self.blocked_asked.clear();
        self.blocked_port.update(cx, |field, cx| field.set_text("", cx));
        if self.mode == Mode::Demo {
            let port = target.as_ref().map(|t| t.port).filter(|port| *port != 0);
            self.show_blocked(key, demo_blocked(host, port), cx);
            return;
        }
        let Some(dir) = self.blocked_dir().filter(|dir| target.as_ref().is_none_or(|t| t.path == *dir)) else {
            let gone = Blocked {
                failed: "The original checkout is unavailable. Its tries are still in Blocked activity.".into(),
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
                    async move { diagnose(&dir, &host, target.as_ref()).unwrap_or_else(unread) },
                )
                .await;
            let _ = this.update(cx, |this, cx| {
                if this.blocked_revision != revision || this.blocked.as_ref() != Some(&key) {
                    return;
                }
                this.show_blocked(key, info, cx);
            });
        })
        .detach();
    }

    /// Shows what coop said about the open blocked host, with the port field filled from coop's
    /// draft. The draft's text is what was previewed, so the field's first report runs nothing.
    fn show_blocked(&mut self, (project, host): (String, String), info: Blocked, cx: &mut Context<Self>) {
        let draft = blocked_draft(&info, &host);
        let port = draft.as_ref().and_then(Draft::port).map(|p| p.to_string()).unwrap_or_default();
        self.blocked_asked = draft.and_then(|d| d.text(&port)).unwrap_or_default();
        self.blocked_checking = false;
        self.blocked_port.update(cx, |field, cx| field.set_text(&port, cx));
        self.blocked_info = Some((project, host, Arc::new(info)));
        cx.notify();
    }

    /// The port field changed: the shown preview no longer fits it, so coop previews the rule for
    /// the new port, a moment after the last key. Allow waits until coop has answered.
    pub fn blocked_port_typed(&mut self, cx: &mut Context<Self>) {
        let Some((_, host, info)) = self.blocked_info.clone() else { return };
        let Some(draft) = blocked_draft(&info, &host) else { return };
        let typed = self.blocked_port.read(cx).text();
        let yaml = draft.text(&typed).unwrap_or_default();
        if yaml == self.blocked_asked || self.blocked_saving {
            return;
        }
        self.blocked_asked = yaml.clone();
        self.blocked_revision += 1;
        let revision = self.blocked_revision;
        if let Some((_, _, info)) = &mut self.blocked_info {
            let b = Arc::make_mut(info);
            b.edit = None;
            b.edit_error.clear();
        }
        self.blocked_checking = !yaml.is_empty();
        cx.notify();
        if yaml.is_empty() {
            return;
        }
        let dir = match self.mode {
            Mode::Demo => None,
            Mode::Live => match self.blocked_dir() {
                Some(dir) => Some(dir),
                None => return self.blocked_refused(revision, "The original checkout is unavailable.".into(), cx),
            },
        };
        if dir.is_none() {
            let result = settings(None, &draft, &typed, None);
            return self.blocked_previewed(revision, result, cx);
        }
        cx.spawn(async move |this, cx| {
            cx.background_executor().timer(Duration::from_millis(300)).await;
            if this.update(cx, |this, _| this.blocked_revision != revision).unwrap_or(true) {
                return;
            }
            let result = cx.background_executor().spawn(async move { settings(dir.as_deref(), &draft, &typed, None) }).await;
            let _ = this.update(cx, |this, cx| this.blocked_previewed(revision, result, cx));
        })
        .detach();
    }

    fn blocked_previewed(&mut self, revision: u64, result: Result<RuleEdit, String>, cx: &mut Context<Self>) {
        match result {
            Ok(edit) if self.blocked_revision == revision => {
                self.blocked_checking = false;
                if let Some((_, _, info)) = &mut self.blocked_info {
                    Arc::make_mut(info).edit = Some(edit);
                }
                cx.notify();
            }
            Ok(_) => {}
            Err(err) => self.blocked_refused(revision, err, cx),
        }
    }

    fn blocked_refused(&mut self, revision: u64, err: String, cx: &mut Context<Self>) {
        if self.blocked_revision != revision {
            return;
        }
        self.blocked_checking = false;
        if let Some((_, _, info)) = &mut self.blocked_info {
            let b = Arc::make_mut(info);
            b.edit = None;
            b.edit_error = err;
        }
        cx.notify();
    }

    /// Allow: saves exactly the rule coop previewed for the port in the field, by the preview's
    /// digest, then opens coop's approval. It approves nothing.
    pub fn add_blocked_rule(&mut self, cx: &mut Context<Self>) {
        let Some((project, host, info)) = self.blocked_info.clone() else { return };
        let (Some(edit), Some(draft)) = (info.edit.clone(), blocked_draft(&info, &host)) else { return };
        if self.blocked_saving || self.blocked_checking || self.blocked.as_ref() != Some(&(project.clone(), host.clone())) {
            return;
        }
        // The field changed since coop previewed: wait for the new preview.
        let typed = self.blocked_port.read(cx).text();
        if draft.text(&typed).as_deref() != Some(edit.yaml.as_str()) {
            return;
        }
        let added = draft.request(&typed).filter(|_| edit.added.is_some() && !edit.digest.is_empty());
        if self.mode == Mode::Demo || edit.digest.is_empty() {
            // The simulated project file gains the rule before its review is read.
            if let Some(request) = added.as_ref().filter(|_| self.mode == Mode::Demo && self.blocked_fork.is_none()) {
                self.demo.update(|w| demo::pending_rule(w, &project, request, true));
            }
            self.review_blocked_rule(&project, &edit.dir, cx);
            return;
        }
        if self.blocked_dir().as_ref() != Some(&edit.dir) {
            return self.warn("Checkout changed. Open the site again.", cx);
        }
        self.blocked_saving = true;
        let revision = self.blocked_revision;
        cx.notify();
        cx.spawn(async move |this, cx| {
            let result =
                cx.background_executor().spawn(async move { settings(Some(&edit.dir), &draft, &typed, Some(&edit.digest)) }).await;
            let _ = this.update(cx, |this, cx| {
                if this.blocked_revision != revision || this.blocked.is_none() {
                    return;
                }
                this.blocked_saving = false;
                match result {
                    Ok(saved) => this.review_blocked_rule(&project, &saved.dir, cx),
                    Err(err) => this.blocked_refused(revision, err, cx),
                }
            });
        })
        .detach();
    }

    /// The port field of a project service coop offers a rule for with no known port.
    pub fn service_port(&self, label: &str, cx: &mut Context<Self>) -> gpui::Entity<crate::input::TextInput> {
        self.service_ports
            .borrow_mut()
            .entry(label.to_string())
            .or_insert_with(|| {
                let field = cx.new(|cx| crate::input::TextInput::new("Port", cx).bare());
                // Add this rule follows what is typed.
                cx.observe(&field, |_, _, cx| cx.notify()).detach();
                field
            })
            .clone()
    }

    /// Add this rule, beside a service coop names with no port: previews the service's rule on the
    /// typed port in the reviewed checkout, saves exactly that preview by its digest, then reads
    /// coop's approval review again, which lists the rule waiting. It approves nothing.
    pub fn add_service_rule(&mut self, label: &str, cx: &mut Context<Self>) {
        let Some(project) = self.approval.clone() else { return };
        // Only a label coop's review names now, never one from elsewhere.
        let offered = self.approve.as_ref().is_some_and(|s| s.project == project && s.review().port_services.iter().any(|l| l == label));
        let Some(draft) = Draft::service(label).filter(|_| offered && self.service_adding.is_none()) else { return };
        let typed = self.service_port(label, cx).read(cx).text();
        if draft.text(&typed).is_none() {
            return;
        }
        let dir = match self.mode {
            Mode::Demo => None,
            Mode::Live => match self.approval_dir(&project) {
                Some(dir) => Some(dir),
                None => return,
            },
        };
        self.service_refused = None;
        self.service_adding = Some(label.to_string());
        cx.notify();
        let label = label.to_string();
        cx.spawn(async move |this, cx| {
            let result = cx
                .background_executor()
                .spawn(async move {
                    let preview = settings(dir.as_deref(), &draft, &typed, None)?;
                    match dir {
                        // An existing rule covers it: the review lists that rule.
                        Some(dir) if !preview.digest.is_empty() => settings(Some(&dir), &draft, &typed, Some(&preview.digest)).map(|_| ()),
                        _ => Ok(()),
                    }
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                this.service_adding = None;
                if this.approval.as_deref() != Some(project.as_str()) {
                    return cx.notify();
                }
                match result {
                    Ok(()) => {
                        this.service_ports.borrow_mut().remove(&label);
                        this.review_approval(cx);
                    }
                    Err(err) => {
                        this.service_refused = Some((label, err));
                        cx.notify();
                    }
                }
            });
        })
        .detach();
    }

    fn review_blocked_rule(&mut self, project: &str, dir: &str, cx: &mut Context<Self>) {
        if self.mode == Mode::Live && self.blocked_dir().as_deref() != Some(dir) {
            return self.warn("Checkout changed. Open the site again.", cx);
        }
        let fork = self.blocked_fork.clone();
        self.close_blocked(cx);
        // A review read before the rule was saved does not list it: read a new one.
        self.approve = None;
        if let Some(fork) = fork {
            self.open_fork_approval(project, &fork, dir, cx);
        } else {
            self.open_approval(project, cx);
        }
    }

    /// After a Decline: asks coop to take every new rule of the declined review out of the project
    /// file, once. When none is left the panel reads the settings again, with nothing waiting. A
    /// rule coop's command cannot remove stays, and the panel says so.
    pub(crate) fn undo_declined_rules(&mut self, session: &crate::approve::Session, cx: &mut Context<Self>) {
        if self.declined.is_some() {
            return;
        }
        let Some(project) = self.approval.clone() else { return };
        let fork = self.approval_fork.as_ref().map(|(name, _)| name.clone());
        let doc = session.doc().unwrap_or_default();
        let list = |key: &str| doc[key]["rules"].as_array().cloned().unwrap_or_default();
        let (was, now) = (list("approved"), list("approve"));
        let new: Vec<_> = now.iter().filter(|r| !was.contains(r)).collect();
        let rules: Vec<_> = new
            .iter()
            .filter_map(|r| crate::net_rule::Rule::from_json(r))
            .filter_map(|rule| rule.removal().map(|(host, yaml)| (host, yaml, rule)))
            .collect();
        let left = new.len() - rules.len();
        // A secret the request adds goes out of the project file too. One whose lines or optional
        // mark changed stays: only its owner can say which lines were meant.
        let names = |key: &str| doc[key]["secrets"].as_object().map(|s| s.keys().cloned().collect::<Vec<_>>()).unwrap_or_default();
        let approved = names("approved");
        let added: Vec<String> = if self.mode == Mode::Demo { Vec::new() } else { names("approve").into_iter().filter(|name| !approved.contains(name)).collect() };
        let dir = if self.mode == Mode::Demo { Some(String::new()) } else { self.approval_dir(&project) };
        let Some(dir) = dir.filter(|_| !rules.is_empty() || !added.is_empty()) else {
            self.declined = Some(Declined { dir: String::new(), undo: Undo::Kept });
            return cx.notify();
        };
        let stays = move || match left {
            0 => Ok(()),
            1 => Err("1 new rule has a form co:op cannot remove here. Take it out of .agent/project.yaml.".to_string()),
            n => Err(format!("{n} new rules have a form co:op cannot remove here. Take them out of .agent/project.yaml.")),
        };
        if dir.is_empty() {
            if fork.is_none() {
                self.demo.update(|w| rules.iter().for_each(|(_, _, request)| demo::pending_rule(w, &project, request, false)));
            }
            return self.declined_rules_gone(stays(), dir, cx);
        }
        self.declined = Some(Declined { dir: dir.clone(), undo: Undo::Removing });
        cx.notify();
        cx.spawn(async move |this, cx| {
            let (at, each) = (dir.clone(), rules.clone());
            let result = cx
                .background_executor()
                .spawn(async move {
                    each.iter().try_for_each(|(host, yaml, request)| remove_rule(&at, host, yaml, request))?;
                    let program = crate::live::find("coop");
                    added.iter().try_for_each(|name| crate::views::secrets::unlist_in_project(&program, &at, name))
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                // The same declined review is still the one open.
                if !this.declined.as_ref().is_some_and(|d| d.dir == dir && d.undo == Undo::Removing) {
                    return;
                }
                // The project's waiting approval goes with the rules.
                this.live.poke.store(true, Ordering::Relaxed);
                this.declined_rules_gone(result.and_then(|()| stays()), dir, cx);
            });
        })
        .detach();
    }

    fn declined_rules_gone(&mut self, result: Result<(), String>, dir: String, cx: &mut Context<Self>) {
        match result {
            // Nothing waits any more: the panel shows the network settings as they are.
            Ok(()) => self.review_approval(cx),
            Err(why) => {
                self.declined = Some(Declined { dir, undo: Undo::Failed(why) });
                cx.notify();
            }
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
        self.connection = None;
        self.blocked_fork = None;
        cx.notify();
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    /// `coop net blocked <host> --json` on a Mac with no filtered run recorded (check A7 of the
    /// 2026-12-18 live run, exit 1): the panel says nothing is recorded, in the app's words, and
    /// keeps no command. Any other failure still shows coop's reason.
    #[test]
    fn no_recorded_run_is_an_empty_record_not_a_failure() {
        let said = r#"{"error":{"headline":"no filtered run has been recorded on this host yet — start one with 'coop shell --egress filtered'","exit_code":1}}"#.as_bytes();
        let stderr = "✗ no filtered run has been recorded on this host yet — start one with 'coop shell --egress filtered'\n".as_bytes();
        let info = unread(failure_of(said, stderr));
        assert!(info.unrecorded);
        assert!(info.failed.is_empty() && info.causes.is_empty() && info.fix.is_none());
        assert!(!NOTHING_RECORDED.contains("coop"));
        let other = br#"{"error":{"headline":"No run named \"r9\"","exit_code":1}}"#;
        let info = unread(failure_of(other, b""));
        assert!(!info.unrecorded);
        assert_eq!(info.failed, "No run named \"r9\"");
        // The headline alone in stderr, with no JSON, is not taken as the answer.
        let info = unread(failure_of(b"", stderr));
        assert!(!info.unrecorded && !info.failed.is_empty());
    }
}
