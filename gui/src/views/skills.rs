//! The skills of the Loadout page: the table, the panel that edits one, and the import from an
//! address. coop reads, fetches and writes every skill; its text is only shown here.

use std::path::PathBuf;

use gpui::{Context, Div, Entity, FontWeight, SharedString, Stateful, div, prelude::*, px};
use serde_json::{Value, json};

use super::loadout::{
    Kind, LAST, PROJECTS, PROJECTS_BESIDE, add_button, beside_title, blank_button, blank_page, body_frame, cell, column, field, foot, good, hint, input, named_label, none_yet, opening, part, plural, project_tags, row_frame, sharing_part, table_frame,
};
use super::network::review_frame;
use super::secrets::{fault_line, label};
use crate::input::TextInput;
use crate::live;
use crate::loadout::{self, Body, Loadout, ProjectLoadout, Saved, Skill, SkillFile, SkillText};
use crate::model::*;
use crate::theme;
use crate::ui::*;

const NAME: f32 = 180.;
const FROM: f32 = 250.;

/// A text shown to read: SKILL.md, or one more file by its path.
struct Shown {
    file: Option<String>,
    field: Entity<TextInput>,
}

/// What a look for a newer version found.
enum Newer {
    No,
    Asking,
    Same,
    Found { commit: String, skill: Box<SkillText>, shown: Shown },
    Failed(String),
}

pub struct SkillForm {
    /// The skill as coop listed it. None for a new one.
    was: Option<Skill>,
    /// The folder of the project whose own skill this is, or none.
    folder: String,
    digest: String,
    name: Entity<TextInput>,
    when: Entity<TextInput>,
    body: Entity<TextInput>,
    /// The skill as coop read it, and why it could not.
    text: Option<SkillText>,
    lost: Option<String>,
    reading: bool,
    shown: Option<Shown>,
    add: Vec<PathBuf>,
    remove: Vec<String>,
    pub all: bool,
    pub projects: Vec<String>,
    busy: bool,
    error: Option<String>,
    pub armed: bool,
    newer: Newer,
    /// The instructions show as they are typed, not as they read.
    raw: bool,
    /// The projects for a copy of a project's own skill are being chosen.
    sharing: bool,
    opened: u64,
}

pub struct ImportForm {
    digest: String,
    address: Entity<TextInput>,
    finding: bool,
    /// The address looked at, the commit it was at and what is there.
    found: Option<(String, String, Vec<SkillText>)>,
    picked: Vec<usize>,
    open: Option<(usize, Shown)>,
    pub all: bool,
    pub projects: Vec<String>,
    busy: bool,
    error: Option<String>,
    opened: u64,
}

// ---- the tile and the table ----

fn on_for(skill: &Skill, project: &ProjectLoadout) -> bool {
    skill.all || skill.projects.contains(&project.name)
}

fn here<'a>(w: &'a World, only: Option<&'a ProjectLoadout>) -> impl Iterator<Item = &'a Skill> {
    w.loadout.skills.iter().filter(move |s| only.is_none_or(|p| on_for(s, p)))
}

pub fn count(w: &World, only: Option<&ProjectLoadout>) -> usize {
    here(w, only).count()
}

fn from(w: &World, skill: &Skill) -> String {
    match skill.projects.first() {
        Some(project) if skill.own => format!("{}’s repository", named_label(w, project)),
        _ if skill.from.is_empty() => "This Mac".into(),
        _ => skill.from.clone(),
    }
}

/// Where the skills come from, in the tile's one line.
pub fn sources(w: &World, only: Option<&ProjectLoadout>) -> String {
    let mut places: Vec<(String, u64)> = Vec::new();
    for skill in here(w, only) {
        let place = from(w, skill);
        match places.iter_mut().find(|(p, _)| *p == place) {
            Some((_, n)) => *n += 1,
            None => places.push((place, 1)),
        }
    }
    places.sort_by_key(|(_, n)| std::cmp::Reverse(*n));
    let Some((place, n)) = places.first() else { return "None yet".to_string() };
    let most = format!("{n} from {}", if place == "This Mac" { "this Mac" } else { place });
    match places.len() - 1 {
        0 => most,
        1 => format!("{most} · 1 more place"),
        more => format!("{most} · {more} more places"),
    }
}

fn short(commit: &str) -> String {
    commit.chars().take(7).collect()
}

fn commit_tag(commit: &str) -> Div {
    tag_sized(PillSize::Regular).flex_none().child(mono(short(commit)))
}

pub fn table(shell: &Shell, w: &World, beside: bool, cx: &mut Context<Shell>) -> Div {
    let l = &w.loadout;
    let project = super::loadout::scoped(shell, w);
    let one = shell.scope.project.is_some();
    let users = |s: &Skill| -> Vec<String> { if s.all { vec!["All projects".to_string()] } else { s.projects.iter().map(|p| named_label(w, p)).collect() } };
    // Another project's own skills are no business of the selected one.
    let mut skills: Vec<&Skill> = l.skills.iter().filter(|s| !one || !s.own || project.is_some_and(|p| on_for(s, p))).collect();
    skills.sort_by_key(|s| (project.is_some_and(|p| !on_for(s, p)), s.name.to_lowercase()));
    let total = skills.len();
    let open_now = shell.loadout.skill.as_ref().and_then(|f| f.was.as_ref());
    let rows: Vec<gpui::AnyElement> = skills
        .into_iter()
        .enumerate()
        .map(|(i, s)| {
            let on = project.is_some_and(|p| on_for(s, p));
            let names = users(s);
            let others: Vec<String> = match project {
                Some(p) if !s.all => s.projects.iter().filter(|n| **n != p.name).map(|n| named_label(w, n)).collect(),
                _ => names.clone(),
            };
            let used_by = match (one, others.is_empty()) {
                (true, true) if on => div(),
                (true, true) | (false, true) => div().child("No project"),
                (true, false) => div().truncate().child(others.join(", ")),
                (false, false) => project_tags(&others, !beside),
            };
            let toggle = project.map(|p| {
                let moving = shell.loadout.switching.as_ref();
                let shown = moving.filter(|(kind, name, _)| *kind == Kind::Skills && *name == s.name && !s.own).map_or(on, |(_, _, to)| *to);
                let why: Option<SharedString> = match () {
                    _ if s.own => Some("It is in this project’s repository, so its agents always have it".into()),
                    _ if moving.is_some() => Some("Saving".into()),
                    _ if open_now == Some(s) => Some("Its settings are open beside the list".into()),
                    _ if s.all => Some("Every project gets it. Open it to choose the projects".into()),
                    _ => None,
                };
                let (name, at) = (s.name.clone(), p.name.clone());
                let says = if on { "Agents here stop getting it at their next start" } else { "Agents here get it at their next start" };
                crate::controls::switch(("skill-switch", i), shown, why.clone()).when(why.is_none(), |d| {
                    d.tipped(says).on_click(cx.listener(move |this, _, _, cx| {
                        cx.stop_propagation();
                        this.switch_skill(&name, &at, !on, cx);
                    }))
                })
            });
            let (open, of) = (s.name.clone(), s.own.then(|| s.projects.first().cloned().unwrap_or_default()));
            row_frame(crate::controls::action(("skill-row", i)))
                .when(open_now == Some(s), |d| d.bg(theme::wash_selected()))
                .hover(|d| d.bg(theme::wash_hover()))
                .on_click(cx.listener(move |this, _, _, cx| {
                    let l = this.loadout_now();
                    let folder = of.as_ref().map(|name| l.projects.iter().find(|p| p.name == *name).map_or(name.clone(), |p| p.folder.clone()));
                    this.open_skill(Some((&open, folder.as_deref())), cx)
                }))
                .child(div().min_w_0().map(|d| if beside { d.flex_1() } else { d.flex_none().w(px(NAME)) }).type_md().font_weight(FontWeight::MEDIUM).text_color(theme::text()).truncate().child(s.name.clone()))
                .when(!beside, |d| {
                    d.child(div().flex_1().min_w_0().type_base().text_color(theme::muted()).truncate().child(s.when.clone())).child(
                        div()
                            .flex_none()
                            .w(px(FROM))
                            .flex()
                            .items_center()
                            .gap(px(theme::SPACE_8))
                            .child(div().min_w_0().type_base().text_color(theme::muted()).truncate().child(from(w, s)))
                            .when(!s.commit.is_empty(), |d| d.child(commit_tag(&s.commit))),
                    )
                })
                .child(cell(if beside { PROJECTS_BESIDE } else { PROJECTS }).child(used_by))
                .when(one, |d| d.child(div().flex_none().w(px(LAST)).flex().justify_end().children(toggle)))
                .into_any_element()
        })
        .collect();
    let mut columns = vec![column("Name", (!beside).then_some(NAME))];
    if !beside {
        columns.extend([column("When agents use it", None), column("From", Some(FROM))]);
    }
    columns.push(column(if one { "Also in" } else { "Projects" }, Some(if beside { PROJECTS_BESIDE } else { PROJECTS })));
    if one {
        columns.push(column("On", Some(LAST)).justify_end());
    }
    let none = match () {
        _ if !l.loaded => empty("Reading your skills", ""),
        _ => empty("No skills yet", ""),
    };
    let import = ButtonSize::SMALL
        .icon(icon(Glyph::Fetch, theme::ICON_SM, theme::text()))
        .button("skill-import", "Import from URL", false)
        .tipped("Finds the skills at a GitHub address and lets you read them first")
        .on_click(cx.listener(|this, _, _, cx| this.open_import(cx)));
    let add = add_button("skill-add", "Writes a new skill and chooses the projects that get it").on_click(cx.listener(|this, _, _, cx| this.open_skill(None, cx)));
    if total == 0 && l.loaded && l.skills_error.is_empty() {
        let says = "A skill is a page of instructions an agent opens when a task needs it, such as how you cut a release. Write one here, or import it from GitHub.";
        let add = blank_button("skill-add", "Add a skill", true).on_click(cx.listener(|this, _, _, cx| this.open_skill(None, cx)));
        let import = blank_button("skill-import", "Import from URL", false).on_click(cx.listener(|this, _, _, cx| this.open_import(cx)));
        return blank_page(none_yet(shell, "skills"), says, [add, import]);
    }
    table_frame(Kind::Skills, total, div().flex().gap(px(theme::SPACE_8)).child(import).child(add), columns, rows, none)
}

// ---- the panels ----

/// What is wrong with a skill's name as typed. coop decides; this only says the usual reasons early.
fn name_fault(name: &str, taken: bool) -> Option<&'static str> {
    let name = name.trim();
    match () {
        _ if name.is_empty() => None,
        _ if taken => Some("You already have a skill by this name"),
        _ if name.len() > 64 => Some("Use at most 64 characters"),
        _ if !name.chars().all(|c| c.is_ascii_alphanumeric() || matches!(c, '-' | '_')) || name.starts_with(['-', '_']) => Some("Use letters, digits, dashes and underscores"),
        _ => None,
    }
}

fn taken(l: &Loadout, name: &str) -> bool {
    l.skills.iter().any(|s| !s.own && s.name.eq_ignore_ascii_case(name.trim()))
}

fn reader(text: &str, cx: &mut Context<Shell>) -> Entity<TextInput> {
    let field = cx.new(|cx| TextInput::new("", cx).reader());
    field.update(cx, |i, cx| i.set_text(text, cx));
    field
}

/// A text to read, in a frame of its own that scrolls.
fn reading(shell: &Shell, id: &'static str, shown: &Shown) -> Stateful<Div> {
    div()
        .id(id)
        .max_h(px(300.))
        .overflow_y_scroll()
        .p(px(theme::SPACE_12))
        .rounded(px(theme::RADIUS_8))
        .bg(theme::inset())
        .border_1()
        .border_color(theme::rule())
        .child(shown.field.clone())
        .scrolled(&shell.scroll(id))
}

fn hidden_note() -> Div {
    notice(Tone::Warn, "This text has characters you cannot see", "An agent still reads them. Import it only if you trust where it comes from.")
}

/// The chips of a skill's files to read: SKILL.md first, then the others. A script is yellow.
fn read_chips(id: &'static str, skill: &SkillText, shown: &Shown, main: bool, cx: &mut Context<Shell>, pick: fn(&mut Shell, Option<String>, &mut Context<Shell>)) -> Div {
    let first = SkillFile { path: "SKILL.md".into(), text: Some(String::new()), ..Default::default() };
    let all: Vec<(Option<String>, SkillFile)> = main.then_some((None, first)).into_iter().chain(skill.files.iter().map(|f| (Some(f.path.clone()), f.clone()))).collect();
    let chips = all.into_iter().enumerate().map(|(i, (file, f))| {
        let on = shown.file == file;
        let tint = if f.script { theme::attention() } else { theme::body() };
        let chip = tag_sized(PillSize::Regular)
            .gap(px(theme::SPACE_4))
            .text_color(tint)
            .when(f.script, |d| d.bg(theme::tint_chip(theme::attention())))
            .border_1()
            .border_color(if on { theme::border_selected() } else { gpui::transparent_black() })
            .child(icon(if f.script { Glyph::Console } else { Glyph::File }, theme::ICON_XS, tint))
            .child(div().max_w(px(220.)).truncate().child(f.path.clone()));
        let says = match (f.text.is_some(), f.script) {
            (false, _) => "Not text, so co:op cannot show it",
            (_, true) => "Shows this script. An agent can run it in the box",
            _ => "Shows this file",
        };
        match f.text.is_some() {
            true => crate::controls::action((id, i)).child(chip).tipped(says).on_click(cx.listener(move |this, _, _, cx| pick(this, file.clone(), cx))),
            false => div().id((id, i)).child(chip).tipped(says),
        }
    });
    div().flex().flex_wrap().gap(px(theme::SPACE_6)).children(chips)
}

fn text_of(skill: &SkillText, file: Option<&str>) -> String {
    match file {
        None => skill.text.clone(),
        Some(path) => skill.files.iter().find(|f| f.path == path).and_then(|f| f.text.clone()).unwrap_or_default(),
    }
}

fn hides(skill: &SkillText) -> bool {
    skill.hidden || skill.files.iter().any(|f| f.hidden)
}

impl SkillForm {
    fn own(&self) -> bool {
        !self.folder.is_empty()
    }

    /// The field a dictation slot writes to: when to use it, or the instructions.
    pub fn dictates(&self, body: bool) -> Option<(Entity<TextInput>, String)> {
        let ready = !self.reading && self.lost.is_none();
        ready.then(|| if body { (self.body.clone(), "skill-body".to_string()) } else { (self.when.clone(), "skill-when".to_string()) })
    }

    fn texts_changed(&self, cx: &gpui::App) -> bool {
        self.text.as_ref().is_none_or(|t| self.when.read(cx).text() != t.when || self.body.read(cx).text() != t.body)
    }

    fn why_not(&self, l: &Loadout, cx: &gpui::App) -> Option<&'static str> {
        let name = self.name.read(cx).text();
        let same = self.was.as_ref().is_some_and(|was| (was.own || was.all == self.all && was.projects == self.projects) && self.add.is_empty() && self.remove.is_empty() && !self.texts_changed(cx));
        match () {
            _ if self.reading => Some("Reading the skill"),
            _ if self.lost.is_some() => Some("The skill could not be read"),
            _ if name.trim().is_empty() => Some("Give the skill a name"),
            _ if self.was.is_none() && name_fault(&name, taken(l, &name)).is_some() => Some("Fix the name first"),
            _ if self.when.read(cx).text().trim().is_empty() => Some("Say when to use it"),
            _ if self.body.read(cx).text().trim().is_empty() => Some("Write the instructions"),
            _ if same => Some("Nothing has changed"),
            _ => None,
        }
    }

    /// Why a copy of a project's own skill cannot be shared now.
    fn share_why_not(&self, l: &Loadout, cx: &gpui::App) -> Option<&'static str> {
        match () {
            _ if self.reading => Some("Reading the skill"),
            _ if self.text.as_ref().is_none_or(|t| !t.error.is_empty()) => Some("The skill could not be read"),
            _ if self.texts_changed(cx) => Some("Save your changes first"),
            _ if taken(l, &self.name.read(cx).text()) => Some("You already share a skill by this name"),
            _ if self.sharing && !self.all && self.projects.is_empty() => Some("Choose who else gets it"),
            _ => None,
        }
    }

    fn json(&self, cx: &gpui::App) -> Value {
        // Untouched texts are left out, so the skill's file stays as it was written.
        let texts = self.texts_changed(cx);
        json!({
            "digest": self.digest,
            "new": self.was.is_none(),
            "name": self.name.read(cx).text().trim(),
            "when": texts.then(|| self.when.read(cx).text()),
            "body": if texts { self.body.read(cx).text() } else { String::new() },
            "add": self.add,
            "remove": self.remove,
            "all": self.all,
            "projects": if self.all { Vec::new() } else { self.projects.clone() },
        })
    }
}

fn file_name(path: &std::path::Path) -> String {
    path.file_name().map(|n| n.to_string_lossy().into_owned()).unwrap_or_default()
}

/// The files beside SKILL.md, each with its ×, and the button that adds more.
fn file_chips(form: &SkillForm, open: bool, cx: &mut Context<Shell>) -> Div {
    let kept: Vec<(String, bool, bool)> = form.text.iter().flat_map(|t| &t.files).filter(|f| !form.remove.contains(&f.path)).map(|f| (f.path.clone(), f.script, false)).collect();
    let new = form.add.iter().map(|p| (file_name(p), false, true));
    let chips: Vec<Div> = kept
        .into_iter()
        .filter(|(path, ..)| !form.add.iter().any(|p| file_name(p) == *path))
        .chain(new)
        .enumerate()
        .map(|(i, (path, script, added))| {
            let chip = tag_sized(PillSize::Regular)
                .gap(px(theme::SPACE_4))
                .child(icon(if script { Glyph::Console } else { Glyph::File }, theme::ICON_XS, theme::body()))
                .child(div().max_w(px(220.)).truncate().child(path.clone()));
            chip.when(open, |d| {
                d.pr(px(theme::SPACE_2)).child(crate::controls::remove_x(("skill-file-drop", i)).tipped("Takes this file out of the skill when you save").on_click(cx.listener(move |this, _, _, cx| {
                    if let Some(form) = this.loadout.skill.as_mut() {
                        match added {
                            true => form.add.retain(|p| file_name(p) != path),
                            false => form.remove.push(path.clone()),
                        }
                    }
                    cx.notify();
                })))
            })
        })
        .collect();
    let add = open.then(|| super::tasks::add_chip("skill-file-add", "Add file", false).on_click(cx.listener(|this, _, _, cx| this.choose_skill_files(cx))));
    div().flex().flex_wrap().items_center().gap(px(theme::SPACE_6)).children(chips).children(add)
}

pub fn panel(shell: &Shell, w: &World, window: &gpui::Window, cx: &mut Context<Shell>) -> Option<Div> {
    // The instructions take what the other fields leave of the panel, read or edited.
    let room = px((f32::from(window.viewport_size().height) - 545.).max(240.));
    let form = shell.loadout.skill.as_ref()?;
    let l = &w.loadout;
    let close = icon_button("close-loadout", Glyph::Close, "Closes the form. Nothing is saved.").on_click(cx.listener(|this, _, _, cx| this.close_loadout(cx)));
    let ready = !form.reading && form.lost.is_none();
    let open = !form.busy && ready;
    let own = form.own();
    let name = form.name.read(cx).text();
    let name_says = form.was.is_none().then(|| name_fault(&name, taken(l, &name))).flatten();
    let origin = form.was.as_ref().map(|was| {
        let imported = !was.from.is_empty();
        let place = match imported && !was.link.is_empty() {
            true => {
                let link = was.link.clone();
                crate::controls::link("skill-from")
                    .min_w_0()
                    .child(div().min_w_0().truncate().child(was.from.clone()))
                    .child(icon(Glyph::OpenOutside, theme::ICON_XS, theme::cyan()))
                    .tipped("Opens this version in your browser")
                    .on_click(cx.listener(move |_, _, _, cx| {
                        if link.starts_with("https://") {
                            cx.open_url(&link)
                        }
                    }))
                    .into_any_element()
            }
            false => div().min_w_0().type_base().text_color(theme::muted()).truncate().child(from(w, was)).into_any_element(),
        };
        let check = match form.newer {
            Newer::Asking => ButtonSize::SMALL.busy("skill-check", "Checking…"),
            _ if !open => ButtonSize::SMALL.idle("skill-check", "Check for update", "Reading the skill"),
            _ => ButtonSize::SMALL.button("skill-check", "Check for update", false).tipped("Looks at the address for a newer version. Nothing changes until you have read it.").on_click(cx.listener(|this, _, _, cx| this.check_skill(cx))),
        };
        div()
            .flex()
            .items_center()
            .gap(px(theme::SPACE_8))
            .child(place)
            .when(!was.commit.is_empty(), |d| d.child(commit_tag(&was.commit)))
            .child(div().flex_1())
            .when(imported, |d| d.child(check))
    });
    let newer = match &form.newer {
        Newer::Same => Some(good("This is the newest version")),
        Newer::Failed(why) => Some(notice(Tone::Warn, "Could not check for an update", why.clone())),
        Newer::Found { commit, skill, shown } => {
            let edited = form.text.as_ref().is_some_and(|t| t.edited);
            let update = match form.busy {
                true => ButtonSize::SMALL.busy("skill-update", "Updating…"),
                false if !skill.error.is_empty() => ButtonSize::SMALL.idle("skill-update", "Update", "co:op cannot take this version"),
                false => ButtonSize::SMALL.button("skill-update", "Update", true).tipped("Replaces the skill with this version").on_click(cx.listener(|this, _, _, cx| this.update_skill(cx))),
            };
            Some(
                div()
                    .p(px(theme::SPACE_12))
                    .flex()
                    .flex_col()
                    .gap(px(theme::SPACE_8))
                    .rounded(px(theme::RADIUS_8))
                    .border_1()
                    .border_color(theme::rule())
                    .child(div().flex().items_center().gap(px(theme::SPACE_8)).child(label("A newer version")).child(commit_tag(commit)).child(div().flex_1()).child(update))
                    .child(reading(shell, "skill-newer", shown))
                    .child(read_chips("skill-newer-file", skill, shown, true, cx, Shell::show_newer))
                    .when(hides(skill), |d| d.child(hidden_note()))
                    .when(!skill.error.is_empty(), |d| d.child(notice(Tone::Warn, "This version cannot be used", skill.error.clone())))
                    .child(hint(if edited { "Read it first. It replaces the text you changed here." } else { "Read it first: agents follow this text." })),
            )
        }
        Newer::No | Newer::Asking => None,
    };
    let body = body_frame(shell, "skill-body")
        .children(origin)
        .children(newer)
        .when(form.was.is_none(), |d| d.child(part("Name", field(&form.name, name_says.is_some())).children(name_says.map(fault_line))));
    let body = match &form.lost {
        // A project's own file that co:op cannot make sense of still shows as it is.
        Some(why) => body.child(notice(Tone::Warn, "This skill could not be read", why.clone())).when_some(form.shown.as_ref().filter(|_| own), |d, shown| {
            d.child(part("SKILL.md", reading(shell, "skill-own-text", shown)))
        }),
        _ if form.reading && form.text.is_none() => body.child(hint("Reading…")),
        _ => {
            let view = segmented_small([
                segment("skill-view-page", "Preview", !form.raw).on_click(cx.listener(|this, _, _, cx| this.show_skill_raw(false, cx))),
                segment("skill-view-raw", "Edit", form.raw).on_click(cx.listener(|this, _, _, cx| this.show_skill_raw(true, cx))),
            ]);
            let instructions = match form.raw {
                true => {
                    form.body.update(cx, |field, cx| field.set_room(room, cx));
                    crate::voice::inside(form.body.clone(), crate::voice::tools(shell, 14, cx))
                }
                false => {
                    let text = form.body.read(cx).text();
                    let page = match text.trim().is_empty() {
                        true => hint("Nothing written yet"),
                        false => super::document::page(shell, super::document::SKILL, &text, "", cx),
                    };
                    div().child(
                        div()
                            .id("skill-page")
                            .h(room)
                            .overflow_y_scroll()
                            .p(px(theme::SPACE_16))
                            .rounded(px(theme::RADIUS_8))
                            .bg(theme::inset())
                            .border_1()
                            .border_color(theme::rule())
                            .child(page)
                            .scrolled(&shell.scroll("skill-page")),
                    )
                }
            };
            let files = match own {
                false => Some(part("Files", file_chips(form, open, cx))),
                true => form.text.as_ref().filter(|t| !t.files.is_empty()).map(|text| {
                    let none = Shown { file: None, field: form.body.clone() };
                    let shown = form.shown.as_ref().filter(|s| s.file.is_some());
                    part("Files", read_chips("skill-own-file", text, shown.unwrap_or(&none), false, cx, Shell::show_own)).children(shown.map(|shown| reading(shell, "skill-own-text", shown)))
                }),
            };
            body.child(part("When to use it", crate::voice::inside(form.when.clone(), crate::voice::tools(shell, 13, cx))))
                .child(beside_title("Instructions", view).child(instructions))
                .children(files)
        }
    };
    let body = body
        .map(|d| match own {
            true => d.child(share_copy(shell, w, form, open, cx)),
            false => {
                // One copy serves them all, so an edit here is an edit everywhere.
                let many = form.was.is_some() && (form.all || form.projects.len() > 1);
                d.child(sharing_part(shell, w, (form.all, &form.projects), "", open, cx).when(many, |d| d.child(hint("They share one copy: what you change here changes for all of them."))))
            }
        })
        .when_some(form.error.clone(), |d, error| d.child(notice(Tone::Warn, "Not saved", error)));
    let delete = form.was.as_ref().filter(|_| !own).map(|_| (form.armed, "Takes this skill off this Mac. Agents stop getting it at their next start.".to_string()));
    let state = if form.was.is_none() { ("New", theme::muted()) } else { ("Ready", theme::success()) };
    let title = form.was.as_ref().map_or("Add a skill".to_string(), |was| was.name.clone());
    let foot = foot(delete, ("Save".to_string(), "Saving…"), form.busy, form.why_not(l, cx).map(Into::into), cx);
    Some(review_frame(state, "Skill".to_string(), None, close, title, body, Some(foot)))
}

/// A project's own skill given to other projects: one button, then who gets the copy.
fn share_copy(shell: &Shell, w: &World, form: &SkillForm, open: bool, cx: &mut Context<Shell>) -> Div {
    let why = form.share_why_not(&w.loadout, cx);
    if !form.sharing {
        let button = match why {
            Some(why) => ButtonSize::REGULAR.idle("skill-share", "Share with other projects", why),
            None => ButtonSize::REGULAR
                .button("skill-share", "Share with other projects", false)
                .tipped("Copies this skill to this Mac and lets you choose who gets the copy")
                .on_click(cx.listener(|this, _, _, cx| this.set_sharing(true, cx))),
        };
        return div().flex().child(button);
    }
    let but = form.was.as_ref().and_then(|was| was.projects.first()).cloned().unwrap_or_default();
    let share = match (form.busy, why) {
        (true, _) => ButtonSize::REGULAR.busy("skill-share-go", "Sharing…"),
        (_, Some(why)) => ButtonSize::REGULAR.idle("skill-share-go", "Share", why),
        _ => ButtonSize::REGULAR.button("skill-share-go", "Share", false).on_click(cx.listener(|this, _, _, cx| this.share_skill(cx))),
    };
    sharing_part(shell, w, (form.all, &form.projects), &but, open, cx).child(
        div().pt(px(theme::SPACE_4)).flex().gap(px(theme::SPACE_8)).child(share).child(
            ButtonSize::REGULAR.ghost("skill-share-cancel", "Cancel", false).on_click(cx.listener(|this, _, _, cx| this.set_sharing(false, cx))),
        ),
    )
}

/// Why a found skill cannot be ticked.
fn cannot(l: &Loadout, skill: &SkillText) -> Option<String> {
    match () {
        _ if !skill.error.is_empty() => Some(skill.error.clone()),
        _ if skill.name.is_empty() => Some("Its folder’s name cannot be a skill’s name".into()),
        _ if taken(l, &skill.name) => Some("You already have a skill by this name".into()),
        _ => None,
    }
}

fn web_address(address: &str) -> bool {
    let rest = address.trim().strip_prefix("https://").unwrap_or("");
    rest.contains('.') && !rest.starts_with(['/', '.'])
}

pub fn import_panel(shell: &Shell, w: &World, cx: &mut Context<Shell>) -> Option<Div> {
    let form = shell.loadout.import.as_ref()?;
    let l = &w.loadout;
    let open = !form.busy;
    let close = icon_button("close-loadout", Glyph::Close, "Closes the form. Nothing is imported.").on_click(cx.listener(|this, _, _, cx| this.close_loadout(cx)));
    let address = form.address.read(cx).text();
    let find = match () {
        _ if form.finding => ButtonSize::LARGE.busy("skill-find", "Finding…"),
        _ if !web_address(&address) => ButtonSize::LARGE.idle("skill-find", "Find skills", "Paste an https:// address first"),
        _ => ButtonSize::LARGE.button("skill-find", "Find skills", false).on_click(cx.listener(|this, _, _, cx| this.find_skills(cx))),
    };
    let place = part("Address", div().flex().gap(px(theme::SPACE_8)).child(field(&form.address, false).flex_1().min_w_0()).child(find)).child(hint("A GitHub repository or folder, or a link to a SKILL.md file."));
    let mut picked = 0;
    let found = form.found.as_ref().filter(|(at, ..)| *at == address.trim()).map(|(_, commit, skills)| {
        let rows = skills.iter().enumerate().map(|(i, s)| {
            let why = cannot(l, s);
            let on = why.is_none() && form.picked.contains(&i);
            picked += usize::from(on);
            let shown = form.open.as_ref().filter(|(at, _)| *at == i).map(|(_, shown)| shown);
            let check = crate::controls::checkbox_if(("skill-pick", i), "", on, open && why.is_none(), why.clone().unwrap_or_else(|| "Importing".into())).when(open && why.is_none(), |d| {
                d.on_click(cx.listener(move |this, _, _, cx| {
                    cx.stop_propagation();
                    if let Some(form) = this.loadout.import.as_mut() {
                        match form.picked.iter().position(|p| *p == i) {
                            Some(at) => drop(form.picked.remove(at)),
                            None => form.picked.push(i),
                        }
                    }
                    cx.notify();
                }))
            });
            let says = why.clone().unwrap_or_else(|| s.when.clone());
            let title = if s.name.is_empty() { s.path.clone() } else { s.name.clone() };
            div()
                .when(i > 0, |d| d.border_t_1().border_color(theme::rule()))
                .child(
                    crate::controls::action(("skill-found", i))
                        .px(px(theme::SPACE_12))
                        .py(px(theme::SPACE_8))
                        .flex()
                        .items_center()
                        .gap(px(theme::SPACE_12))
                        .hover(|d| d.bg(theme::wash_hover()))
                        .on_click(cx.listener(move |this, _, _, cx| this.read_found(i, cx)))
                        .child(check.flex_none())
                        .child(
                            div()
                                .flex_1()
                                .min_w_0()
                                .child(div().type_md().font_weight(FontWeight::MEDIUM).text_color(if why.is_some() { theme::muted() } else { theme::text() }).truncate().child(title))
                                .child(div().type_sm().text_color(theme::muted()).truncate().child(says)),
                        )
                        .when(hides(s), |d| d.child(icon(Glyph::Warning, theme::ICON_SM, theme::attention())))
                        .child(icon(if shown.is_some() { Glyph::OpensBelow } else { Glyph::Right }, theme::ICON_SM, theme::muted())),
                )
                .children(shown.map(|shown| {
                    div()
                        .px(px(theme::SPACE_12))
                        .pb(px(theme::SPACE_12))
                        .flex()
                        .flex_col()
                        .gap(px(theme::SPACE_8))
                        .child(reading(shell, "skill-found-text", shown))
                        .child(read_chips("skill-found-file", s, shown, true, cx, Shell::show_found))
                        .when(hides(s), |d| d.child(hidden_note()))
                }))
        });
        let rows: Vec<Div> = rows.collect();
        div()
            .flex()
            .flex_col()
            .gap(px(theme::SPACE_6))
            .child(
                div()
                    .flex()
                    .items_center()
                    .gap(px(theme::SPACE_8))
                    .child(label(format!("{} found", plural(skills.len() as u64, "skill"))))
                    .child(div().flex_1())
                    .when(!commit.is_empty(), |d| d.child(div().type_sm().text_color(theme::muted()).child("at commit")).child(commit_tag(commit))),
            )
            .child(panel_frame().children(rows))
            .child(hint("Read them before you import: agents follow this text. They stay at this version until you update them."))
    });
    let some = found.is_some();
    let body = body_frame(shell, "skill-import-body")
        .child(place)
        .children(found)
        .when(some, |d| d.child(sharing_part(shell, w, (form.all, &form.projects), "", open, cx)))
        .when_some(form.error.clone(), |d, error| d.child(notice(Tone::Warn, if some { "Not imported" } else { "No skills found" }, error)));
    let why = match () {
        _ if !some => Some("Find the skills first".into()),
        _ if picked == 0 => Some("Tick at least one skill".into()),
        _ => None,
    };
    let foot = foot(None, (if picked == 0 { "Import".to_string() } else { format!("Import {}", plural(picked as u64, "skill")) }, "Importing…"), form.busy, why, cx);
    Some(review_frame(("New", theme::muted()), "Skill".to_string(), None, close, "Import from a URL".to_string(), body, Some(foot)))
}

fn panel_frame() -> Div {
    div().flex().flex_col().overflow_hidden().rounded(px(theme::RADIUS_8)).bg(theme::surface()).border_1().border_color(theme::rule())
}

// ---- what the panels do ----

const CHANGED: &str = "Your skills changed while this form was open. Nothing was saved. The form shows what you typed and the rest as it is now: check it, then save once more.";

fn run(what: &'static str, form: Value) -> Option<Value> {
    loadout::ask("__desktop-skills", what, None, Some(Body::new(&form)))
}

impl Shell {
    /// Opens a skill of the library, a project's own one when its folder is given, or a new one.
    pub fn open_skill(&mut self, of: Option<(&str, Option<&str>)>, cx: &mut Context<Self>) {
        let l = self.loadout_now();
        let was = of.and_then(|(name, folder)| {
            let owner = folder.and_then(|f| l.project(f)).map(|p| p.name.as_str());
            l.skills.iter().find(|s| s.name == name && s.own == folder.is_some() && (!s.own || s.projects.first().map(String::as_str) == owner))
        });
        let was = was.cloned();
        if of.is_some() && was.is_none() {
            return self.warn("This skill is no longer there", cx);
        }
        let here = self.scoped_name(&l);
        self.clear_network_panel();
        (self.page, self.loadout.tab) = (Page::Loadout, Some(Kind::Skills));
        let folder = of.and_then(|(_, folder)| folder).unwrap_or_default().to_string();
        let name = was.as_ref().map(|s| s.name.clone()).unwrap_or_default();
        self.loadout.skill = Some(SkillForm {
            digest: l.skills_digest.clone(),
            name: input("release", &name, cx),
            when: cx.new(|cx| TextInput::new("Cut, tag or publish a release", cx).area().dictated()),
            body: cx.new(|cx| TextInput::new("The steps an agent follows, in Markdown", cx).long().dictated()),
            text: None,
            lost: None,
            reading: false,
            shown: None,
            add: Vec::new(),
            remove: Vec::new(),
            all: was.as_ref().is_some_and(|s| s.all),
            projects: match &was {
                None => here.into_iter().collect(),
                Some(s) if s.own => Vec::new(),
                Some(s) => s.projects.clone(),
            },
            folder,
            busy: false,
            error: None,
            armed: false,
            newer: Newer::No,
            raw: was.is_none(),
            sharing: false,
            opened: opening(),
            was,
        });
        if !name.is_empty() {
            self.read_skill(cx);
        }
        cx.notify();
    }

    /// Reads the open skill's texts. A field the person has not touched takes what was read.
    fn read_skill(&mut self, cx: &mut Context<Self>) {
        let demo = self.mode == Mode::Demo;
        let Some(form) = self.loadout.skill.as_mut() else { return };
        let (opened, name, folder) = (form.opened, form.name.read(cx).text(), form.folder.clone());
        form.reading = true;
        if demo {
            return self.skill_read(opened, Ok((String::new(), vec![crate::demo::skill_text(&name)])), cx);
        }
        cx.spawn(async move |this, cx| {
            let read = cx.background_executor().spawn(async move { loadout::skill_texts(run("read", json!({"name": name, "folder": folder}))) }).await;
            let _ = this.update(cx, |this, cx| this.skill_read(opened, read, cx));
        })
        .detach();
    }

    fn skill_read(&mut self, opened: u64, read: Result<(String, Vec<SkillText>), String>, cx: &mut Context<Self>) {
        let Some(form) = self.loadout.skill.as_mut().filter(|f| f.opened == opened) else { return };
        form.reading = false;
        match read.map(|(_, skills)| skills.into_iter().next()) {
            Ok(Some(text)) => {
                let was = form.text.take().unwrap_or_default();
                for (field, old, new) in [(&form.when, &was.when, &text.when), (&form.body, &was.body, &text.body)] {
                    if field.read(cx).text() == *old {
                        field.update(cx, |i, cx| i.set_text(new, cx));
                    }
                }
                if form.own() {
                    form.shown = Some(Shown { file: None, field: reader(&text.text, cx) });
                }
                form.remove.retain(|path| text.files.iter().any(|f| f.path == *path));
                // A file coop cannot make sense of can still be written anew, never saved over blindly.
                form.lost = (!text.error.is_empty()).then(|| text.error.clone());
                form.text = Some(text);
            }
            Ok(None) => form.lost = Some("co:op could not read this.".into()),
            Err(why) => form.lost = Some(why),
        }
        cx.notify();
    }

    pub(super) fn show_skill_raw(&mut self, raw: bool, cx: &mut Context<Self>) {
        if let Some(form) = self.loadout.skill.as_mut() {
            form.raw = raw;
        }
        cx.notify();
    }

    fn set_sharing(&mut self, sharing: bool, cx: &mut Context<Self>) {
        if let Some(form) = self.loadout.skill.as_mut() {
            (form.sharing, form.all, form.projects) = (sharing, false, Vec::new());
        }
        self.run_menu = None;
        cx.notify();
    }

    /// Shows one of the skill's other files, or hides the one that shows.
    fn show_own(&mut self, file: Option<String>, cx: &mut Context<Self>) {
        if let Some((form, text)) = self.loadout.skill.as_mut().and_then(|f| f.text.clone().map(|t| (f, t))) {
            let file = file.filter(|f| form.shown.as_ref().is_none_or(|s| s.file.as_ref() != Some(f)));
            form.shown = Some(Shown { field: reader(&text_of(&text, file.as_deref()), cx), file });
        }
        cx.notify();
    }

    fn show_newer(&mut self, file: Option<String>, cx: &mut Context<Self>) {
        if let Some(Newer::Found { skill, shown, .. }) = self.loadout.skill.as_mut().map(|f| &mut f.newer) {
            *shown = Shown { field: reader(&text_of(skill, file.as_deref()), cx), file };
        }
        cx.notify();
    }

    fn show_found(&mut self, file: Option<String>, cx: &mut Context<Self>) {
        if let Some(form) = self.loadout.import.as_mut()
            && let (Some((_, _, skills)), Some((at, shown))) = (&form.found, form.open.as_mut())
            && let Some(skill) = skills.get(*at)
        {
            *shown = Shown { field: reader(&text_of(skill, file.as_deref()), cx), file };
        }
        cx.notify();
    }

    /// Opens a found skill's text below its row, or closes it.
    fn read_found(&mut self, at: usize, cx: &mut Context<Self>) {
        let Some(form) = self.loadout.import.as_mut() else { return };
        let text = form.found.as_ref().and_then(|(_, _, skills)| skills.get(at)).map(|s| s.text.clone()).unwrap_or_default();
        form.open = match form.open.take() {
            Some((was, _)) if was == at => None,
            _ => Some((at, Shown { file: None, field: reader(&text, cx) })),
        };
        cx.notify();
    }

    fn choose_skill_files(&mut self, cx: &mut Context<Self>) {
        let Some(opened) = self.loadout.skill.as_ref().map(|f| f.opened) else { return };
        self.pick_paths(gpui::PathPromptOptions { files: true, directories: false, multiple: true, prompt: Some("Add".into()) }, cx, move |this, paths, cx| {
                    if let Some(form) = this.loadout.skill.as_mut().filter(|f| f.opened == opened) {
                        for path in paths {
                            // The newest choice of a name wins, as it does over the skill's own file.
                            form.add.retain(|p| file_name(p) != file_name(&path));
                            form.add.push(path);
                        }
                    }
                    cx.notify();
                });
    }

    /// Sends the open skill form to coop. `said` is told once it is done.
    fn send_skill(&mut self, what: &'static str, form: Value, said: String, cx: &mut Context<Self>) {
        if self.mode == Mode::Demo {
            self.close_loadout(cx);
            return self.say("The demo changes nothing", cx);
        }
        let Some(open) = self.loadout.skill.as_mut().filter(|f| !f.busy) else { return };
        let opened = open.opened;
        (open.busy, open.error, open.armed) = (true, None, false);
        cx.spawn(async move |this, cx| {
            let saved = cx
                .background_executor()
                .spawn(async move {
                    let saved = loadout::saved(run(what, form));
                    live::refresh_loadout();
                    saved
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                let l = this.loadout_now();
                let open = this.loadout.skill.as_mut().filter(|f| f.opened == opened);
                match (saved, open) {
                    (Saved::Done, open) => {
                        if open.is_some() {
                            this.close_loadout(cx);
                        }
                        crate::diagnostics::note("", "Save skill", 0., "Saved");
                        this.say(said, cx);
                    }
                    (Saved::Changed, Some(open)) => {
                        (open.busy, open.error, open.newer) = (false, Some(CHANGED.into()), Newer::No);
                        open.digest = l.skills_digest.clone();
                        let now = open.was.as_ref().filter(|was| !was.own).and_then(|was| l.skills.iter().find(|s| !s.own && s.name == was.name)).cloned();
                        if let Some(now) = now {
                            (open.all, open.projects) = (now.all, now.projects.clone());
                            open.was = Some(now);
                        }
                        if open.was.is_some() {
                            this.read_skill(cx);
                        }
                    }
                    (Saved::Refused(why), Some(open)) => (open.busy, open.error) = (false, Some(why)),
                    (Saved::Refused(why), None) => this.warn(why, cx),
                    (Saved::Changed, None) => this.warn(CHANGED, cx),
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }

    pub fn save_skill(&mut self, cx: &mut Context<Self>) {
        let l = self.loadout_now();
        let Some(form) = self.loadout.skill.as_ref().filter(|f| !f.busy && f.why_not(&l, cx).is_none()) else { return };
        let name = form.name.read(cx).text().trim().to_string();
        if form.own() {
            let shown = form.text.as_ref().map(|t| t.digest.clone());
            let body = json!({"folder": form.folder, "name": name, "shown": shown, "when": form.when.read(cx).text(), "body": form.body.read(cx).text()});
            return self.send_skill("edit", body, format!("Saved {name} in the project’s repository"), cx);
        }
        let body = form.json(cx);
        self.send_skill("save", body, format!("Saved {name}. Agents get it at their next start"), cx);
    }

    fn share_skill(&mut self, cx: &mut Context<Self>) {
        let l = self.loadout_now();
        let Some(form) = self.loadout.skill.as_ref().filter(|f| f.own() && f.sharing && !f.busy && f.share_why_not(&l, cx).is_none()) else { return };
        let name = form.name.read(cx).text().trim().to_string();
        let shown = form.text.as_ref().map(|t| t.digest.clone());
        let body = json!({"digest": form.digest, "folder": form.folder, "name": name, "shown": shown, "all": form.all, "projects": if form.all { Vec::new() } else { form.projects.clone() }});
        self.send_skill("share", body, format!("Shared {name}. Agents get it at their next start"), cx);
    }

    pub fn delete_skill(&mut self, cx: &mut Context<Self>) {
        let Some(form) = self.loadout.skill.as_ref() else { return };
        let Some(was) = form.was.as_ref().filter(|was| !was.own) else { return };
        let (body, said) = (json!({"digest": form.digest, "name": was.name}), format!("Deleted {}", was.name));
        self.send_skill("delete", body, said, cx);
    }

    fn update_skill(&mut self, cx: &mut Context<Self>) {
        let Some(form) = self.loadout.skill.as_ref() else { return };
        let (Some(was), Newer::Found { commit, skill, .. }) = (&form.was, &form.newer) else { return };
        let body = json!({"digest": form.digest, "name": was.name, "commit": commit, "shown": skill.digest});
        let said = format!("Updated {}. Agents get it at their next start", was.name);
        self.send_skill("update", body, said, cx);
    }

    fn check_skill(&mut self, cx: &mut Context<Self>) {
        if self.mode == Mode::Demo {
            return self.say("The demo connects to nothing", cx);
        }
        let Some(form) = self.loadout.skill.as_mut() else { return };
        let (opened, name) = (form.opened, form.name.read(cx).text());
        form.newer = Newer::Asking;
        cx.spawn(async move |this, cx| {
            let read = cx.background_executor().spawn(async move { loadout::skill_texts(run("check", json!({"name": name}))) }).await;
            let _ = this.update(cx, |this, cx| {
                let newer = match read {
                    Err(why) => Newer::Failed(why),
                    Ok((commit, skills)) => match skills.into_iter().next() {
                        None => Newer::Same,
                        Some(skill) => Newer::Found { commit, shown: Shown { file: None, field: reader(&skill.text, cx) }, skill: Box::new(skill) },
                    },
                };
                if let Some(form) = this.loadout.skill.as_mut().filter(|f| f.opened == opened) {
                    form.newer = newer;
                    cx.notify();
                }
            });
        })
        .detach();
        cx.notify();
    }

    pub fn open_import(&mut self, cx: &mut Context<Self>) {
        let l = self.loadout_now();
        let here = self.scoped_name(&l);
        self.clear_network_panel();
        (self.page, self.loadout.tab) = (Page::Loadout, Some(Kind::Skills));
        self.loadout.import = Some(ImportForm {
            digest: l.skills_digest.clone(),
            address: input("https://github.com/acme/agent-skills", "", cx),
            finding: false,
            found: None,
            picked: Vec::new(),
            open: None,
            all: false,
            projects: here.into_iter().collect(),
            busy: false,
            error: None,
            opened: opening(),
        });
        cx.notify();
    }

    fn find_skills(&mut self, cx: &mut Context<Self>) {
        if self.mode == Mode::Demo {
            return self.say("The demo connects to nothing", cx);
        }
        let Some(form) = self.loadout.import.as_mut().filter(|f| !f.finding && !f.busy) else { return };
        let (opened, address) = (form.opened, form.address.read(cx).text().trim().to_string());
        (form.finding, form.found, form.open, form.error) = (true, None, None, None);
        form.picked.clear();
        cx.spawn(async move |this, cx| {
            let at = address.clone();
            let read = cx.background_executor().spawn(async move { loadout::skill_texts(run("find", json!({"address": at}))) }).await;
            let _ = this.update(cx, |this, cx| {
                let l = this.loadout_now();
                let Some(form) = this.loadout.import.as_mut().filter(|f| f.opened == opened) else { return };
                form.finding = false;
                match read {
                    Ok((commit, skills)) => {
                        // The only one there is the one the person means.
                        if let [one] = skills.as_slice()
                            && cannot(&l, one).is_none()
                        {
                            form.picked = vec![0];
                            form.open = Some((0, Shown { file: None, field: reader(&one.text, cx) }));
                        }
                        form.found = Some((address, commit, skills));
                    }
                    Err(why) => form.error = Some(why),
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }

    pub fn import_skills(&mut self, cx: &mut Context<Self>) {
        let l = self.loadout_now();
        if self.mode == Mode::Demo {
            self.close_loadout(cx);
            return self.say("The demo changes nothing", cx);
        }
        let Some(form) = self.loadout.import.as_mut().filter(|f| !f.busy) else { return };
        let Some((address, commit, skills)) = form.found.as_ref().filter(|(at, ..)| *at == form.address.read(cx).text().trim()) else { return };
        let picks: Vec<&SkillText> = form.picked.iter().filter_map(|i| skills.get(*i)).filter(|s| cannot(&l, s).is_none()).collect();
        if picks.is_empty() {
            return;
        }
        let said = if let [one] = picks.as_slice() { format!("Imported {}", one.name) } else { format!("Imported {} skills", picks.len()) };
        let said = match form.all || !form.projects.is_empty() {
            true => format!("{said}. Agents get {} at their next start", if picks.len() == 1 { "it" } else { "them" }),
            false => format!("{said}. Choose projects to give {} to agents", if picks.len() == 1 { "it" } else { "them" }),
        };
        let picks: Vec<Value> = picks.iter().map(|s| json!({"path": s.path, "name": s.name, "digest": s.digest})).collect();
        let body = json!({"digest": form.digest, "address": address, "commit": commit, "picks": picks, "all": form.all, "projects": if form.all { Vec::new() } else { form.projects.clone() }});
        let opened = form.opened;
        (form.busy, form.error) = (true, None);
        cx.spawn(async move |this, cx| {
            let saved = cx
                .background_executor()
                .spawn(async move {
                    let saved = loadout::saved(run("import", body));
                    live::refresh_loadout();
                    saved
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                let l = this.loadout_now();
                let open = this.loadout.import.as_mut().filter(|f| f.opened == opened);
                let why = match saved {
                    Saved::Done => {
                        if open.is_some() {
                            this.close_loadout(cx);
                        }
                        crate::diagnostics::note("", "Import skills", 0., "Saved");
                        return this.say(said, cx);
                    }
                    Saved::Changed => "Your skills changed while this form was open. Press Import once more.".to_string(),
                    Saved::Refused(why) => why,
                };
                match open {
                    Some(form) => (form.busy, form.error, form.digest) = (false, Some(why), l.skills_digest.clone()),
                    None => this.warn(why, cx),
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }

    /// Gives a skill to one more project, or takes it from it, from the row's switch.
    fn switch_skill(&mut self, name: &str, project: &str, on: bool, cx: &mut Context<Self>) {
        let l = self.loadout_now();
        let Some(skill) = l.skills.iter().find(|s| s.name == name && !s.all && !s.own).filter(|_| self.loadout.switching.is_none()) else { return };
        let mut projects = skill.projects.clone();
        projects.retain(|p| p != project);
        if on {
            projects.push(project.to_string());
        }
        if self.mode == Mode::Demo {
            let name = name.to_string();
            self.shared().update(|w| {
                if let Some(s) = std::sync::Arc::make_mut(&mut w.loadout).skills.iter_mut().find(|s| s.name == name && !s.own) {
                    s.projects = projects;
                }
            });
            return cx.notify();
        }
        let form = json!({"digest": l.skills_digest, "new": false, "name": name, "when": null, "all": false, "projects": projects});
        self.loadout.switching = Some((Kind::Skills, name.to_string(), on));
        cx.spawn(async move |this, cx| {
            let saved = cx
                .background_executor()
                .spawn(async move {
                    let saved = loadout::saved(run("save", form));
                    live::refresh_loadout();
                    saved
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                this.loadout.switching = None;
                match saved {
                    Saved::Done => {}
                    Saved::Changed => this.warn("Your skills changed. Press the switch again", cx),
                    Saved::Refused(why) => this.warn(why, cx),
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }

    /// The import form of the demo, with skills found.
    pub fn demo_import(&mut self, cx: &mut Context<Self>) {
        let Some(form) = self.loadout.import.as_mut() else { return };
        const ADDRESS: &str = "https://github.com/acme/more-skills";
        form.address.update(cx, |i, cx| i.set_text(ADDRESS, cx));
        let skills = crate::demo::found_skills();
        form.open = Some((0, Shown { file: None, field: reader(&skills[0].text, cx) }));
        form.found = Some((ADDRESS.into(), "4f2a91c03b7de5a8c1f60924be7d3a5f18c2e640".into(), skills));
        form.picked = vec![0];
        cx.notify();
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_skill_is_named_and_found_by_the_same_rules() {
        assert!(name_fault("a b", false).is_some() && name_fault("-a", false).is_some() && name_fault("release", true).is_some() && name_fault("code-review_2", false).is_none());
        let l = Loadout { skills: vec![Skill { name: "release".into(), ..Default::default() }, Skill { name: "style".into(), own: true, ..Default::default() }], ..Default::default() };
        let found = |name: &str, error: &str| SkillText { name: name.into(), error: error.into(), ..Default::default() };
        assert!(cannot(&l, &found("Release", "")).is_some(), "a disk that ignores case has one folder for both");
        assert!(cannot(&l, &found("style", "")).is_none(), "a project's own skill takes no name");
        assert!(cannot(&l, &found("", "")).is_some() && cannot(&l, &found("x", "A link.")).is_some());
    }

    #[test]
    fn only_a_web_address_is_looked_at() {
        assert!(web_address(" https://github.com/acme/skills "));
        assert!(!web_address("http://github.com/a") && !web_address("github.com/a") && !web_address("https://") && !web_address("file:///etc"));
    }

    #[test]
    fn a_skill_shows_the_file_that_was_pressed() {
        let skill = SkillText { text: "main".into(), files: vec![SkillFile { path: "a.sh".into(), text: Some("run".into()), hidden: true, ..Default::default() }], ..Default::default() };
        assert_eq!((text_of(&skill, None).as_str(), text_of(&skill, Some("a.sh")).as_str(), text_of(&skill, Some("gone")).as_str()), ("main", "run", ""));
        assert!(hides(&skill));
    }
}
