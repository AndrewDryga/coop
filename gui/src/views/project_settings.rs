//! The project settings a person edits in the app: the checks a merge runs, in Review, and the box
//! settings, in Boxes. The app never writes `.agent/project.yaml`: it sends the form on the standard
//! input of `coop __desktop-project`, which changes only the setting's own lines.

use super::loadout::hint;
use std::path::Path;
use std::process::Command;
use std::sync::atomic::Ordering;

use gpui::{Context, Div, Entity, FontWeight, Stateful, div, prelude::*, px};
use serde_json::{Value, json};

use crate::input::TextInput;
use crate::live;
use crate::model::*;
use crate::theme::{self, MONO};
use crate::ui::*;

static OPENED: std::sync::atomic::AtomicU64 = std::sync::atomic::AtomicU64::new(0);

/// Where the form shows.
#[derive(Clone, PartialEq)]
pub enum Place {
    /// The checks of a fork's project, edited in the fork's Checks tab.
    Fork(String),
    /// The checks, in a panel beside Review.
    Checks,
    /// The box settings, in a panel beside Boxes.
    Box,
}

/// A name with its value: a check and its command, or a variable.
struct Pair {
    name: Entity<TextInput>,
    value: Entity<TextInput>,
    /// The two as coop gave them and as the fields first showed them: a field nobody edited sends
    /// back coop's own text, which can hold what one line cannot show.
    was: Option<[(String, String); 2]>,
}

impl Pair {
    fn read(&self, cx: &gpui::App) -> (String, String) {
        let one = |field: &Entity<TextInput>, n: usize| {
            let text = field.read(cx).text();
            match &self.was {
                Some(was) if was[n].1 == text => was[n].0.clone(),
                _ => text.trim().to_string(),
            }
        };
        (one(&self.name, 0), one(&self.value, 1))
    }

    fn blank(&self, cx: &gpui::App) -> bool {
        self.name.read(cx).text().trim().is_empty() && self.value.read(cx).text().trim().is_empty()
    }
}

pub struct ProjectForm {
    pub project: String,
    pub place: Place,
    dir: String,
    /// The file the form was drawn from. Empty until coop has answered.
    digest: String,
    rows: Vec<Pair>,
    memory: Entity<TextInput>,
    cpus: Entity<TextInput>,
    pids: Entity<TextInput>,
    egress: String,
    /// The settings as coop gave them.
    was: Value,
    /// COOP_GATE on this computer replaces the project's checks.
    gate_set: bool,
    /// The box settings the person's own configuration replaces.
    own: Vec<String>,
    busy: bool,
    error: Option<String>,
    opened: u64,
}

const NAMES: [&str; 2] = ["Name", "NAME"];
const VALUES: [&str; 2] = ["Command", "value"];

fn pair(place: &Place, was: Option<(&str, &str)>, cx: &mut Context<Shell>) -> Pair {
    let kind = usize::from(*place == Place::Box);
    let name = cx.new(|cx| TextInput::new(NAMES[kind], cx).bare());
    let value = cx.new(|cx| TextInput::new(VALUES[kind], cx).bare());
    let was = was.map(|(n, v)| {
        name.update(cx, |i, cx| i.set_text(n, cx));
        value.update(cx, |i, cx| i.set_text(v, cx));
        [(n.to_string(), name.read(cx).text()), (v.to_string(), value.read(cx).text())]
    });
    Pair { name, value, was }
}

/// The process limit of a box whose project sets none (COOP_PIDS in coop).
const DEFAULT_PIDS: &str = "4096";

/// The field shows the limit a box has, also when the project file leaves it to coop.
fn pids_shown(limit: &str) -> String {
    if limit.trim().is_empty() { DEFAULT_PIDS.to_string() } else { limit.to_string() }
}

/// coop's own limit left as it was is not written into the project file.
fn pids_sent(typed: &str, was: &str) -> String {
    if was.is_empty() && typed == DEFAULT_PIDS { String::new() } else { typed.to_string() }
}

/// A memory limit as the number of GB the field shows. A limit of another size keeps its own text.
fn memory_shown(limit: &str) -> String {
    let limit = limit.trim();
    match limit.chars().last().map(|c| c.to_ascii_lowercase()) {
        Some('g') => limit[..limit.len() - 1].to_string(),
        Some('m') => match limit[..limit.len() - 1].parse::<u64>() {
            Ok(mb) if mb % 128 == 0 => format!("{}", mb as f64 / 1024.),
            _ => limit.to_string(),
        },
        _ => limit.to_string(),
    }
}

/// The limit coop gets for what the field holds: a bare number is GB.
fn memory_sent(shown: &str, was: &str) -> String {
    let shown = shown.trim();
    if shown == memory_shown(was) {
        return was.to_string();
    }
    if shown.parse::<f64>().is_ok() { format!("{shown}g") } else { shown.to_string() }
}

/// What is wrong with a number as typed, when something is.
fn number_fault(text: &str, whole: bool) -> Option<&'static str> {
    let text = text.trim();
    match (whole, text.parse::<f64>()) {
        _ if text.is_empty() => None,
        (true, _) if text.parse::<u64>().is_ok_and(|n| n > 0) => None,
        (true, _) => Some("Use a whole number above 0"),
        (false, Ok(n)) if n > 0. && n.is_finite() => None,
        _ => Some("Use a number above 0"),
    }
}

/// What is wrong with a check's name, when something is. coop's parser takes the same names.
fn check_name_fault(name: &str) -> Option<&'static str> {
    let fits = |c: char| c.is_ascii_lowercase() || c.is_ascii_digit() || matches!(c, '.' | '_' | '-');
    match () {
        _ if name.is_empty() => None,
        _ if name.len() > 64 => Some("Use at most 64 characters"),
        _ if name.chars().all(fits) && name.starts_with(|c: char| c.is_ascii_alphanumeric()) => None,
        _ => Some("Use lowercase letters, digits, dots and dashes"),
    }
}

fn variable_name_fault(name: &str) -> Option<&'static str> {
    let fits = name.chars().all(|c| c.is_ascii_alphanumeric() || c == '_') && !name.starts_with(|c: char| c.is_ascii_digit());
    (!name.is_empty() && !fits).then_some("Use letters, digits and underscores")
}

impl ProjectForm {
    fn pairs(&self, cx: &gpui::App) -> Vec<(String, String)> {
        self.rows.iter().filter(|r| !r.blank(cx)).map(|r| r.read(cx)).collect()
    }

    /// The first thing wrong with a row, and whether its name is what is wrong.
    fn fault(&self, at: usize, cx: &gpui::App) -> Option<(bool, &'static str)> {
        let row = self.rows.get(at).filter(|r| !r.blank(cx))?;
        let (name, value) = row.read(cx);
        let twice = || self.rows.iter().enumerate().any(|(i, r)| i < at && !name.is_empty() && r.read(cx).0 == name);
        if self.place == Place::Box {
            return match () {
                _ if name.is_empty() => Some((true, "Name the variable")),
                _ if twice() => Some((true, "This name is already in the list")),
                _ => variable_name_fault(&name).map(|why| (true, why)),
            };
        }
        match () {
            _ if name.is_empty() && self.pairs(cx).len() > 1 => Some((true, "Name each check")),
            _ if twice() => Some((true, "This name is already in the list")),
            _ if value.is_empty() => Some((false, "Add the command it runs")),
            _ => check_name_fault(&name).map(|why| (true, why)),
        }
    }

    fn box_json(&self, cx: &gpui::App) -> Value {
        let text = |field: &Entity<TextInput>| field.read(cx).text().trim().to_string();
        let env: serde_json::Map<String, Value> = self.pairs(cx).into_iter().map(|(n, v)| (n, Value::String(v))).collect();
        json!({
            "memory": memory_sent(&text(&self.memory), self.was["box"]["memory"].as_str().unwrap_or("")),
            "cpus": text(&self.cpus),
            "pids": pids_sent(&text(&self.pids), self.was["box"]["pids"].as_str().unwrap_or("")),
            "egress": self.egress,
            "env": env,
        })
    }

    fn sent(&self, cx: &gpui::App) -> Value {
        if self.place == Place::Box {
            return json!({"digest": self.digest, "box": self.box_json(cx)});
        }
        let checks: Vec<Value> = self.pairs(cx).into_iter().map(|(name, command)| json!({"name": name, "command": command})).collect();
        json!({"digest": self.digest, "checks": checks})
    }

    fn changed(&self, cx: &gpui::App) -> bool {
        let sent = self.sent(cx);
        if self.place != Place::Box {
            return sent["checks"] != self.was["checks"];
        }
        let was = &self.was["box"];
        let env = |v: &Value| v["env"].as_object().cloned().unwrap_or_default();
        ["memory", "cpus", "pids", "egress"].iter().any(|k| sent["box"][k] != was[k]) || env(&sent["box"]) != env(was)
    }

    /// Why a press on Save would do nothing now.
    fn why_not(&self, cx: &gpui::App) -> Option<&'static str> {
        if self.digest.is_empty() {
            return Some("Still reading the project’s settings");
        }
        let numbers = [(&self.memory, false), (&self.cpus, false), (&self.pids, true)];
        let bad_number = self.place == Place::Box
            && numbers.iter().any(|(field, whole)| {
                let text = field.read(cx).text();
                number_fault(&text, *whole).is_some() && !self.untouched(field, cx)
            });
        match () {
            _ if bad_number => Some("A number cannot be used as typed"),
            _ if (0..self.rows.len()).any(|i| self.fault(i, cx).is_some()) => Some("A row needs a fix first"),
            _ if !self.changed(cx) => Some("Nothing has changed"),
            _ => None,
        }
    }

    /// A field that still holds what coop gave, such as a limit in another unit, has no fault.
    fn untouched(&self, field: &Entity<TextInput>, cx: &gpui::App) -> bool {
        let was = |key: &str| self.was["box"][key].as_str().unwrap_or("").to_string();
        let shown = field.read(cx).text();
        if *field == self.memory { shown == memory_shown(&was("memory")) } else if *field == self.cpus { shown == was("cpus") } else { shown == pids_shown(&was("pids")) }
    }

    pub fn panel(&self) -> bool {
        !matches!(self.place, Place::Fork(_))
    }

    fn page(&self) -> Page {
        if self.place == Place::Box { Page::Boxes } else { Page::Review }
    }
}

enum Saved {
    Done,
    Changed,
    Refused(String),
}

/// Runs `coop __desktop-project <what>` in the project's folder, the form on its standard input.
fn coop(program: &Path, dir: &str, what: &str, form: Option<&Value>) -> Option<Value> {
    let args = ["__desktop-project", what];
    let mut command = Command::new(program);
    command.args(args).current_dir(dir);
    let form = form.map(Value::to_string);
    let out = live::pressed(command, &args, form.as_ref().map(|f| f.as_bytes())).ok()?;
    serde_json::from_slice(&out.stdout).ok()
}

fn save(program: &Path, dir: &str, what: &str, form: &Value) -> Saved {
    let answer = coop(program, dir, what, Some(form)).unwrap_or_default();
    match (answer["saved"].as_bool(), answer["changed"].as_bool(), answer["error"].as_str()) {
        (Some(true), ..) => Saved::Done,
        (_, Some(true), _) => Saved::Changed,
        // coop's sentence can quote the project file, which an agent can write: bounded, plain text.
        (_, _, Some(why)) if !why.is_empty() => Saved::Refused(why.chars().take(300).collect()),
        _ => Saved::Refused("co:op could not save the settings. Nothing was written.".into()),
    }
}

/// The memory of this computer in GB, and its cores.
fn this_computer() -> (Option<u64>, Option<usize>) {
    #[cfg(target_os = "macos")]
    let memory = {
        let mut bytes = 0_u64;
        let mut size = std::mem::size_of_val(&bytes);
        // SAFETY: the output buffer and its length remain valid during the read-only query.
        let status = unsafe { libc::sysctlbyname(c"hw.memsize".as_ptr(), (&mut bytes as *mut u64).cast(), &mut size, std::ptr::null_mut(), 0) };
        (status == 0 && size == 8).then_some(bytes >> 30)
    };
    #[cfg(not(target_os = "macos"))]
    let memory = None;
    (memory, std::thread::available_parallelism().ok().map(usize::from))
}

fn field_label(text: &'static str) -> Div {
    div().type_sm().font_weight(FontWeight::MEDIUM).text_color(theme::muted()).child(text)
}

pub(super) fn frame(field: &Entity<TextInput>, bad: bool) -> Div {
    let rest = if bad { theme::danger() } else { theme::ring() };
    crate::input::framed(div().h(px(30.)).px(px(theme::SPACE_8)).flex().items_center().rounded(px(theme::RADIUS_8)).bg(theme::bg()).border_1(), field, rest)
}

/// The variables box.secrets sets, locked: the name and the stand-in value agents see.
fn secret_rows(form: &ProjectForm) -> Vec<Div> {
    let text = |v: &Value| crate::model::plain_line(v.as_str().unwrap_or(""));
    let all = form.was["secrets"].as_array().map(Vec::as_slice).unwrap_or_default();
    let cell = || div().h(px(30.)).px(px(theme::SPACE_8)).flex().flex_1().min_w_0().items_center().rounded(px(theme::RADIUS_8)).border_1().border_color(theme::rule());
    all.iter()
        .enumerate()
        .map(|(i, s)| {
            let (name, value) = (text(&s["name"]), text(&s["value"]));
            let shown = if value.is_empty() { "No value saved yet".to_string() } else { value };
            div()
                .flex()
                .items_center()
                .gap(px(theme::SPACE_8))
                .child(cell().child(div().min_w_0().type_base().text_color(theme::muted()).clipped(name)))
                .child(cell().child(crate::pieces::mono(shown).min_w_0().truncate().text_color(theme::muted())))
                .child(
                    div()
                        .id(("project-secret", i))
                        .w(px(24.))
                        .flex_none()
                        .flex()
                        .justify_center()
                        .child(icon(Glyph::SignIn, theme::ICON_SM, theme::muted()))
                        .tipped("A secret. Agents see this stand-in, and co:op puts in the real value outside the box."),
                )
        })
        .collect()
}

/// The name and value rows. The last row is empty: typing in it adds the next one.
fn pair_rows(form: &ProjectForm, cx: &Context<Shell>) -> Div {
    let open = !form.busy && !form.digest.is_empty();
    let rows: Vec<Div> = form
        .rows
        .iter()
        .enumerate()
        .map(|(i, row)| {
            let fault = form.fault(i, cx);
            let (bad_name, bad_value) = (fault.is_some_and(|f| f.0), fault.is_some_and(|f| !f.0));
            let last = i + 1 == form.rows.len() && row.blank(cx);
            div()
                .flex()
                .flex_col()
                .gap(px(theme::SPACE_4))
                .child(
                    div()
                        .flex()
                        .items_center()
                        .gap(px(theme::SPACE_8))
                        .child(frame(&row.name, bad_name).map(|d| if form.place == Place::Box { d.flex_1().min_w_0() } else { d.w(px(130.)).flex_none() }).child(div().flex_1().min_w_0().child(row.name.clone())))
                        .child(
                            frame(&row.value, bad_value).flex_1().min_w_0().child(div().flex_1().min_w_0().font_family(MONO).type_sm().child(row.value.clone())),
                        )
                        .child(div().w(px(24.)).flex_none().flex().justify_center().when(open && !last, |d| {
                            d.child(
                                crate::controls::small_icon_button(("project-row-remove", i))
                                    .tipped("Takes this row out")
                                    .child(icon(Glyph::Close, theme::ICON_SM, theme::muted()))
                                    .on_click(cx.listener(move |this, _, _, cx| {
                                        if let Some(form) = this.project_form.as_mut().filter(|f| !f.busy && i < f.rows.len()) {
                                            form.rows.remove(i);
                                            cx.notify();
                                        }
                                    })),
                            )
                        })),
                )
                .children(fault.map(|(_, why)| div().type_sm().text_color(theme::danger()).child(why)))
        })
        .collect();
    let secrets = if form.place == Place::Box { secret_rows(form) } else { Vec::new() };
    div().flex().flex_col().gap(px(theme::SPACE_8)).children(secrets).children(rows)
}

fn cancel_button(size: ButtonSize, cx: &Context<Shell>) -> Stateful<Div> {
    size.button("project-form-cancel", "Cancel", false).on_click(cx.listener(|this, _, _, cx| this.close_project_form(cx)))
}

fn save_button(form: &ProjectForm, size: ButtonSize, cx: &Context<Shell>) -> Stateful<Div> {
    if form.busy {
        return size.busy("project-form-save", "Saving…");
    }
    match form.why_not(cx) {
        Some(why) => size.idle("project-form-save", "Save", why),
        None => size.button("project-form-save", "Save", true).on_click(cx.listener(|this, _, _, cx| this.save_project_form(cx))),
    }
}

/// What stands in the way of the form: coop's refusal, or a setting of the person's own.
fn form_notices(form: &ProjectForm) -> Vec<Div> {
    let mut notices = Vec::new();
    if let Some(error) = &form.error {
        notices.push(notice(Tone::Warn, "Not saved", error.clone()));
    }
    if form.gate_set && form.place != Place::Box {
        notices.push(notice(Tone::Warn, "Your own setting replaces these", "COOP_GATE is set on this Mac, so a merge runs that command."));
    }
    notices
}

/// The open editor of a fork's project checks: its two buttons, and the rows under them.
pub fn fork_editor(shell: &Shell, project: &str, fork: &str, cx: &Context<Shell>) -> Option<(Div, Div)> {
    let form = shell.project_form.as_ref().filter(|f| f.project == project && f.place == Place::Fork(fork.to_string()))?;
    let size = ButtonSize::REGULAR;
    let buttons = div()
        .flex()
        .flex_none()
        .items_center()
        .gap(px(theme::SPACE_8))
        .child(cancel_button(size, cx).h(px(26.)))
        .child(save_button(form, size, cx).h(px(26.)));
    Some((buttons, div().flex().flex_col().gap(px(theme::SPACE_12)).children(form_notices(form)).child(pair_rows(form, cx))))
}

/// The side panel: a project's checks beside Review, or its box settings beside Boxes.
pub fn panel(shell: &Shell, w: &World, cx: &mut Context<Shell>) -> Option<Div> {
    let form = shell.project_form.as_ref().filter(|_| shell.project_panel_here())?;
    let is_box = form.place == Place::Box;
    let close = icon_button("project-form-close", Glyph::Close, "Closes the form. Nothing is saved.")
        .on_click(cx.listener(|this, _, _, cx| this.close_project_form(cx)));
    let mut body = div()
        .id("project-form-body")
        .flex_1()
        .min_h_0()
        .overflow_y_scroll()
        .p(px(theme::SPACE_20))
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_20))
        .children(form_notices(form));
    if form.digest.is_empty() {
        body = body.child(hint("Reading the project’s settings…"));
    } else if is_box {
        body = box_fields(form, body, cx);
    } else {
        body = body.child(div().flex().flex_col().gap(px(theme::SPACE_12)).child(hint("Every fork runs these before it merges.")).child(pair_rows(form, cx)));
    }
    let project = form.project.clone();
    let left = if is_box {
        let runs = w.boxes.iter().any(|b| !b.internal && !b.is_service() && b.group == project);
        div().when(runs, |d| d.child(hint("A running box changes when it restarts."))).into_any_element()
    } else {
        ask_button("project-form-ask", shell, &project, ButtonSize::LARGE, cx).into_any_element()
    };
    let foot = div()
        .flex_none()
        .min_h(px(60.))
        .px(px(theme::SPACE_20))
        .py(px(theme::SPACE_12))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        .border_t_1()
        .border_color(theme::rule())
        .child(left)
        .child(div().flex_1())
        .child(cancel_button(ButtonSize::LARGE, cx))
        .child(save_button(form, ButtonSize::LARGE, cx));
    let title = if is_box { "Box settings" } else { "Project checks" };
    Some(
        div()
            .w(px(crate::controls::PANEL_WIDTH))
            .h_full()
            .flex()
            .flex_col()
            .bg(theme::rail())
            .border_l_1()
            .border_color(theme::rule())
            .occlude()
            .child(crate::controls::side_panel_head(None, Some(div().child(project)), title, close))
            .child(body.scrolled(&shell.scroll("project-form-body")))
            .child(foot),
    )
}

/// Has an agent find the project's checks and set them up, through a task in its queue.
pub fn ask_button(id: &'static str, shell: &Shell, project: &str, size: ButtonSize, cx: &Context<Shell>) -> Stateful<Div> {
    if shell.checks_asked.contains(project) {
        return size.idle(id, "Task added", "A task to set up the checks is in this project’s queue.");
    }
    let name = project.to_string();
    size.button(id, "Have an agent set them up", false)
        .tipped("Adds a task to this project’s queue. The agent finds the project’s checks and sets them up.")
        .on_click(cx.listener(move |this, _, _, cx| {
            cx.stop_propagation();
            this.ask_for_checks(&name, cx);
        }))
}

fn box_fields(form: &ProjectForm, body: Stateful<Div>, cx: &mut Context<Shell>) -> Stateful<Div> {
    let (memory, cores) = this_computer();
    let own = |key: &str| form.own.iter().any(|k| k == key);
    let number = |field: &Entity<TextInput>, unit: &'static str, whole: bool, key: &'static str, picks: &[&'static str], about: Option<String>, cx: &mut Context<Shell>| {
        let text = field.read(cx).text();
        let fault = number_fault(&text, whole).filter(|_| !form.untouched(field, cx));
        let mut row = div().flex().items_center().gap(px(theme::SPACE_8)).child(
            frame(field, fault.is_some())
                .w(px(84.))
                .flex_none()
                .gap(px(theme::SPACE_4))
                .child(div().flex_1().min_w_0().child(field.clone()))
                .when(!unit.is_empty(), |d| d.child(div().flex_none().type_sm().text_color(theme::muted()).child(unit))),
        );
        for (n, pick) in picks.iter().copied().enumerate() {
            let (value, target) = (if pick == "No limit" { "" } else { pick }, field.clone());
            let on = text.trim() == value;
            row = row.child(
                ButtonSize::REGULAR
                    .button(gpui::ElementId::from((key, n)), pick, false)
                    .h(px(30.))
                    .when(on, |d| d.bg(theme::raised()).border_color(theme::border_selected()))
                    .on_click(cx.listener(move |this, _, _, cx| {
                        if this.project_form.as_ref().is_some_and(|f| !f.busy) {
                            target.update(cx, |i, cx| i.set_text(value, cx));
                            cx.notify();
                        }
                    })),
            );
        }
        let under = match (fault, own(key)) {
            (Some(why), _) => Some(div().type_sm().text_color(theme::danger()).child(why)),
            (_, true) => Some(hint("Your own setting on this Mac replaces this one.")),
            _ => about.map(hint),
        };
        div().flex().flex_col().gap(px(theme::SPACE_6)).child(field_label(match key {
            "memory" => "Memory",
            "cpus" => "CPU cores",
            _ => "Most processes at once",
        })).child(row).children(under)
    };
    body.child(number(&form.memory, "GB", false, "memory", &["4", "8", "16", "32", "No limit"], memory.map(|gb| format!("This Mac has {gb}\u{a0}GB.")), cx))
        .child(number(&form.cpus, "cores", false, "cpus", &["2", "4", "8", "No limit"], cores.map(|n| format!("This Mac has {n}.")), cx))
        .child(number(&form.pids, "", true, "pids", &[], None, cx))
        .child(
            div()
                .flex()
                .flex_col()
                .gap(px(theme::SPACE_6))
                .child(field_label("Environment variables"))
                .child(pair_rows(form, cx))
                .child(hint("Agents can read these. Add tokens in Loadout, under Secrets.")),
        )
}

impl Shell {
    /// The settings panel is open beside this page.
    pub fn project_panel_here(&self) -> bool {
        self.project_form.as_ref().is_some_and(|f| f.panel() && f.page() == self.page)
    }

    /// The form shows on this page, in its panel or in the fork's Checks tab.
    pub fn project_form_here(&self) -> bool {
        self.project_form.as_ref().is_some_and(|f| f.page() == self.page)
    }

    /// Opens the form and reads the project's settings from coop.
    pub fn open_settings_form(&mut self, project: &str, place: Place, cx: &mut Context<Self>) {
        let demo = self.mode == Mode::Demo;
        let Some(dir) = self.project_path(project).or_else(|| demo.then(String::new)) else {
            return self.warn(PROJECT_GONE, cx);
        };
        if place == Place::Box && let Some(session) = self.start_review.take() {
            session.cancel();
        }
        let field = |cx: &mut Context<Self>| cx.new(|cx| TextInput::new("", cx).bare());
        let opened = OPENED.fetch_add(1, Ordering::Relaxed);
        self.project_form = Some(ProjectForm {
            project: project.to_string(),
            place,
            dir: dir.clone(),
            digest: String::new(),
            rows: Vec::new(),
            memory: field(cx),
            cpus: field(cx),
            pids: field(cx),
            egress: String::new(),
            was: Value::Null,
            gate_set: false,
            own: Vec::new(),
            busy: false,
            error: None,
            opened,
        });
        cx.notify();
        if demo {
            let checks: Vec<Value> = {
                let w = self.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                w.project(project).map(|p| p.checks.iter().map(|c| json!({"name": c.name, "command": c.command})).collect()).unwrap_or_default()
            };
            return self.fill_project_form(
                json!({"digest": "demo", "checks": checks, "secrets": [{"name": "GH_TOKEN", "value": "coop_decoy_GH_TOKEN_5b1f0c7e9a2d4486b3f1e07c"}, {"name": "SENTRY_AUTH_TOKEN", "value": ""}], "box": {"memory": "12g", "cpus": "6", "pids": "", "egress": "filtered", "env": {"LOG_LEVEL": "debug", "DATABASE_URL": "postgres://db:5432/atlas_test"}}}),
                None,
                cx,
            );
        }
        self.read_project_form(dir, opened, None, cx);
    }

    fn read_project_form(&mut self, dir: String, opened: u64, error: Option<String>, cx: &mut Context<Self>) {
        let program = live::find("coop");
        cx.spawn(async move |this, cx| {
            let now = cx.background_executor().spawn(async move { coop(&program, &dir, "show", None) }).await;
            let _ = this.update(cx, |this, cx| {
                if this.project_form.as_ref().is_none_or(|f| f.opened != opened) {
                    return;
                }
                match now {
                    Some(now) if now["error"].is_null() => this.fill_project_form(now, error, cx),
                    now => {
                        let project = this.project_form.take().map(|f| f.project).unwrap_or_default();
                        let why = now.as_ref().and_then(|now| now["error"].as_str()).map(|why| format!(". {why}")).unwrap_or_default();
                        this.warn(format!("co:op could not read the settings of {project}{why}"), cx);
                    }
                }
            });
        })
        .detach();
    }

    fn fill_project_form(&mut self, now: Value, error: Option<String>, cx: &mut Context<Self>) {
        let Some(mut form) = self.project_form.take() else { return };
        let text = |v: &Value| v.as_str().unwrap_or("").to_string();
        form.digest = text(&now["digest"]);
        form.gate_set = now["gate_set"].as_bool().unwrap_or(false);
        form.own = now["own"].as_array().map(|own| own.iter().map(text).collect()).unwrap_or_default();
        let rows: Vec<(String, String)> = if form.place == Place::Box {
            now["box"]["env"].as_object().map(|env| env.iter().map(|(n, v)| (n.clone(), text(v))).collect()).unwrap_or_default()
        } else {
            now["checks"].as_array().map(|all| all.iter().map(|c| (text(&c["name"]), text(&c["command"]))).collect()).unwrap_or_default()
        };
        form.rows = rows.iter().map(|(n, v)| pair(&form.place, Some((n, v)), cx)).collect();
        let limits = &now["box"];
        form.memory.update(cx, |i, cx| i.set_text(&memory_shown(&text(&limits["memory"])), cx));
        form.cpus.update(cx, |i, cx| i.set_text(&text(&limits["cpus"]), cx));
        form.pids.update(cx, |i, cx| i.set_text(&pids_shown(&text(&limits["pids"])), cx));
        form.egress = text(&limits["egress"]);
        form.was = now;
        form.error = error;
        form.busy = false;
        self.project_form = Some(form);
        cx.notify();
    }

    /// Keeps one empty row at the end, never taking one the person is typing in.
    pub fn project_rows_follow(&mut self, cx: &mut Context<Self>) {
        let Some(form) = self.project_form.as_ref().filter(|f| !f.busy && !f.digest.is_empty()) else { return };
        if form.rows.last().is_none_or(|r| !r.blank(cx)) {
            let place = form.place.clone();
            let row = pair(&place, None, cx);
            if let Some(form) = self.project_form.as_mut() {
                form.rows.push(row);
            }
        }
    }

    pub fn close_project_form(&mut self, cx: &mut Context<Self>) {
        self.project_form = None;
        cx.notify();
    }

    pub fn save_project_form(&mut self, cx: &mut Context<Self>) {
        let demo = self.mode == Mode::Demo;
        let Some(form) = self.project_form.as_mut().filter(|f| !f.busy) else { return };
        if form.why_not(cx).is_some() {
            return;
        }
        let sent = form.sent(cx);
        form.busy = true;
        form.error = None;
        let (project, dir, opened, is_box) = (form.project.clone(), form.dir.clone(), form.opened, form.place == Place::Box);
        cx.notify();
        if demo {
            return self.project_form_saved(&project, &sent, is_box, opened, cx);
        }
        let program = live::find("coop");
        cx.spawn(async move |this, cx| {
            let form = sent.clone();
            let folder = dir.clone();
            let saved = cx.background_executor().spawn(async move { save(&program, &folder, if is_box { "box" } else { "checks" }, &form) }).await;
            let _ = this.update(cx, |this, cx| match saved {
                Saved::Done => this.project_form_saved(&project, &sent, is_box, opened, cx),
                Saved::Changed => {
                    this.read_project_form(dir, opened, Some("The project file changed while you typed. This is the file as it is now.".into()), cx);
                }
                Saved::Refused(why) => {
                    if let Some(form) = this.project_form.as_mut().filter(|f| f.opened == opened) {
                        form.busy = false;
                        form.error = Some(why);
                    }
                    cx.notify();
                }
            });
        })
        .detach();
    }

    fn project_form_saved(&mut self, project: &str, sent: &Value, is_box: bool, opened: u64, cx: &mut Context<Self>) {
        if self.project_form.as_ref().is_some_and(|f| f.opened == opened) {
            self.project_form = None;
        }
        if !is_box {
            // The new list shows at once; coop's next status says the same.
            let checks: Vec<Check> = sent["checks"].as_array().map(|all| all.iter().map(Check::from_json).collect()).unwrap_or_default();
            self.shared().update(|w| {
                if let Some(p) = w.projects.iter_mut().find(|p| p.name == project) {
                    p.checks = checks;
                }
            });
        }
        self.shared().poke.store(true, Ordering::Relaxed);
        self.say(format!("Saved {project}’s {}", if is_box { "box settings" } else { "checks" }), cx);
        cx.notify();
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_save_that_hangs_ends_with_a_reason() {
        use std::os::unix::fs::PermissionsExt;
        let dir = std::env::temp_dir().join(format!("coop gui save é {}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let program = dir.join("coop");
        std::fs::write(&program, "#!/bin/sh\nsleep 30\n").unwrap();
        std::fs::set_permissions(&program, std::fs::Permissions::from_mode(0o755)).unwrap();
        let asked = std::time::Instant::now();
        let saved = save(&program, &dir.to_string_lossy(), "save", &json!({"digest": "x"}));
        assert!(matches!(&saved, Saved::Refused(why) if why.contains("did not finish")) && asked.elapsed().as_secs() < 20);
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn the_process_limit_shows_coops_own_and_does_not_save_it() {
        assert_eq!((pids_shown("").as_str(), pids_shown("9000").as_str()), ("4096", "9000"));
        assert_eq!((pids_sent("4096", ""), pids_sent("4096", "9000"), pids_sent("100", "")), (String::new(), "4096".into(), "100".into()));
    }

    /// A button that cannot be pressed is `ButtonSize::idle`: `disabled` around a drawn button
    /// keeps its fill under the faint text, which nobody can read.
    #[test]
    fn no_drawn_button_is_wrapped_as_disabled() {
        fn walk(dir: &std::path::Path, found: &mut Vec<String>) {
            for entry in std::fs::read_dir(dir).unwrap().flatten() {
                let path = entry.path();
                if path.is_dir() {
                    walk(&path, found);
                } else if path.extension().is_some_and(|e| e == "rs") {
                    let source = std::fs::read_to_string(&path).unwrap();
                    let wrap = ["disabled", "("].concat();
                    for (at, _) in source.match_indices(&wrap) {
                        // Another function whose name ends so, such as `text_disabled()`.
                        if source[..at].ends_with('_') {
                            continue;
                        }
                        let line = source[at..].lines().next().unwrap_or_default();
                        let first: String = source[at + wrap.len()..].trim_start().chars().take(80).collect();
                        let first = first.split(',').next().unwrap_or_default();
                        if first.contains(".button(") || first.starts_with("button(") {
                            found.push(format!("{}: {line}", path.display()));
                        }
                    }
                }
            }
        }
        let mut found = Vec::new();
        walk(&std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("src"), &mut found);
        assert!(found.is_empty(), "{found:#?}");
    }

    #[test]
    fn a_memory_limit_keeps_its_own_text_until_it_is_edited() {
        for (limit, shown) in [("12g", "12"), ("512m", "0.5"), ("700m", "700m"), ("", ""), ("8589934592", "8589934592")] {
            assert_eq!(memory_shown(limit), shown);
            assert_eq!(memory_sent(shown, limit), limit);
        }
        assert_eq!(memory_sent("6", "12g"), "6g");
        assert_eq!(memory_sent("1.5", ""), "1.5g");
        assert_eq!(memory_sent("", "12g"), "");
    }

    #[test]
    fn faults_name_what_coop_would_refuse() {
        assert!(check_name_fault("unit-tests").is_none());
        assert!(check_name_fault("Unit tests").is_some());
        assert!(check_name_fault("-x").is_some());
        assert!(variable_name_fault("LOG_LEVEL").is_none());
        assert!(variable_name_fault("1X").is_some());
        assert!(number_fault("0.5", false).is_none());
        assert!(number_fault("0", false).is_some());
        assert!(number_fault("0.5", true).is_some());
        assert!(number_fault("lots", false).is_some());
    }
}
