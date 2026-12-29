//! The presets of the Loadout page: the table, and the page of one preset with its lead and
//! helpers as rows and the two texts of each. Edits stay in a draft until Save hands them to coop, which writes the files.

use std::collections::HashMap;

use gpui::{Context, Div, Entity, Focusable, FontWeight, SharedString, Stateful, div, prelude::*, px, relative};
use serde_json::{Value, json};

use super::loadout::{
    Kind, PROJECTS, PROJECTS_BESIDE, add_button, blank_button, blank_page, cell, column, field, hint, input, name_cell, none_yet, part, project_label, project_tags, row_frame, table_frame,
};
use super::secrets::{fault_line, label};
use crate::input::TextInput;
use crate::loadout::{Body, Saved, ask, saved};
use crate::model::*;
use crate::presets::{self, ADVISES, EDITS, INSIDE, Preset, Role, Rung};
use crate::theme;
use crate::ui::*;

/// Its menus lie over the page's other deferred parts.
const OVER: usize = 2;

const LEAD: f32 = 150.;
const HELPERS: f32 = 230.;

/// The agent, model and effort pickers of one row.
const RUNS: f32 = 300.;
/// The agent picker within it. Every row has the same widths, so the pickers line up.
const RUNS_AGENT: f32 = 136.;
const CAN: f32 = 122.;
const ENDS: f32 = 60.;

const AGENT_MENU: &str = "preset-agent";
const MODEL_MENU: &str = "preset-model";
const EFFORT_MENU: &str = "preset-effort";
const CAN_MENU: &str = "preset-can";
const WHERE_MENU: &str = "preset-where";

const CHANGED: &str = "The preset’s files changed since you opened it. Nothing was saved. Undo shows them as they are now.";

const FIRST: &str = "Save or undo your changes first";

type Key = (String, String);

struct RoleDraft {
    role: Role,
    /// The reason being typed. The others are in the role.
    when: Entity<TextInput>,
    prompt: Entity<TextInput>,
}

impl RoleDraft {
    fn new(role: &Role, cx: &mut Context<Shell>) -> Self {
        let when = cx.new(|cx| TextInput::new("Add a reason", cx).bare().fit().tab_adds());
        cx.subscribe(&when, |this, field, _: &crate::input::Submitted, cx| this.add_reason(&field, cx)).detach();
        cx.subscribe(&when, |this, field, key: &crate::input::Nudge, cx| match key {
            crate::input::Nudge::BackspaceEmpty => this.reasons(&field, cx, |when| drop(when.pop())),
            crate::input::Nudge::Escape => field.update(cx, |i, cx| i.set_text("", cx)),
            _ => {}
        })
        .detach();
        cx.observe(&when, |_, _, cx| cx.notify()).detach();
        let prompt = cx.new(|cx| TextInput::new("What it does and how, in Markdown", cx).long().dictated());
        prompt.update(cx, |i, cx| i.set_text(&role.prompt, cx));
        RoleDraft { role: role.clone(), when, prompt }
    }

    /// The role with its two texts as they are typed now.
    fn now(&self, cx: &gpui::App) -> Role {
        let mut role = self.role.clone();
        let prompt = self.prompt.read(cx).text();
        // A reason typed and not added yet counts too.
        let typed = self.when.read(cx).text().trim().to_string();
        if !typed.is_empty() && !role.when.contains(&typed) {
            role.when.push(typed);
        }
        // An untouched text goes back as coop read it, its last line break too.
        if prompt.trim() != role.prompt.trim() {
            role.prompt = prompt.trim().to_string();
        }
        role
    }
}

pub struct Draft {
    was: Preset,
    /// The lead, then the helpers.
    roles: Vec<RoleDraft>,
    busy: bool,
    /// What the running save was given, to tell what was typed after it.
    sent: Vec<Role>,
    error: Option<String>,
    armed: bool,
}

impl Draft {
    fn new(was: &Preset, cx: &mut Context<Shell>) -> Self {
        let roles: Vec<Role> = std::iter::once(&was.lead).chain(&was.roles).cloned().collect();
        Draft::with(was.clone(), &roles, cx)
    }

    fn with(was: Preset, roles: &[Role], cx: &mut Context<Shell>) -> Self {
        let roles = roles.iter().map(|r| RoleDraft::new(r, cx)).collect();
        Draft { was, roles, busy: false, sent: Vec::new(), error: None, armed: false }
    }

    fn now(&self, cx: &gpui::App) -> Vec<Role> {
        self.roles.iter().map(|r| r.now(cx)).collect()
    }

    fn problem(&self) -> Option<String> {
        self.roles.iter().skip(1).filter(|r| r.role.mode == INSIDE).find_map(|r| {
            presets::join_problem(&self.roles[0].role, &r.role)
                .map(|why| format!("{} cannot join the lead. {why}.", r.role.name))
        })
    }

    fn changed(&self, cx: &gpui::App) -> bool {
        self.roles.len() != self.was.roles.len() + 1 || self.roles.iter().zip(std::iter::once(&self.was.lead).chain(&self.was.roles)).any(|(d, was)| d.now(cx) != *was)
    }
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum Naming {
    New,
    Copy,
    Rename,
}

/// The name being typed for a new preset, a copy or the open one, and where it goes.
struct NameForm {
    what: Naming,
    /// The preset it copies or renames.
    of: Key,
    name: Entity<TextInput>,
    folder: String,
    busy: bool,
    error: Option<String>,
}

#[derive(Default)]
pub struct State {
    list: Vec<Preset>,
    /// The first read has ended.
    read: bool,
    reading: bool,
    failed: bool,
    /// The projects the last read asked about.
    asked: Option<Vec<String>>,
    /// The preset whose page is open. None shows the table.
    picked: Option<Key>,
    drafts: HashMap<Key, Draft>,
    /// Edits the last run of the app did not save: the preset they began from, and its roles.
    kept: Vec<(Preset, Vec<Role>)>,
    /// The row that shows its texts: 0 is the lead.
    open: Option<usize>,
    /// The row and the agent of its list whose menu is open.
    at: (usize, usize),
    naming: Option<NameForm>,
    helper: Option<Entity<TextInput>>,
}

impl State {
    fn preset(&self) -> Option<&Preset> {
        let key = self.picked.as_ref()?;
        // Edits of a preset whose files are gone stay in view until the person drops them.
        self.list.iter().find(|p| p.key() == *key).or_else(|| Some(&self.drafts.get(key)?.was))
    }

    fn gone(&self, key: &Key) -> bool {
        self.read && !self.list.iter().any(|p| p.key() == *key)
    }

    /// The presets with files, then the edits whose preset has none any more.
    fn shown(&self) -> impl Iterator<Item = &Preset> {
        let mut lost: Vec<&Preset> = self.drafts.iter().filter(|(key, _)| self.gone(key)).map(|(_, d)| &d.was).collect();
        lost.sort_by_key(|p| p.key());
        self.list.iter().chain(lost)
    }

    pub fn saving(&self) -> bool {
        self.drafts.values().any(|d| d.busy) || self.naming.as_ref().is_some_and(|f| f.busy)
    }

    /// The edits not saved yet, as the drafts file keeps them.
    pub fn unsaved(&self, cx: &gpui::App) -> Vec<Value> {
        let open = self.drafts.values().filter(|d| d.changed(cx)).map(|d| (d.was.clone(), d.now(cx)));
        let mut all: Vec<_> = open.chain(self.kept.iter().cloned()).collect();
        all.sort_by_key(|(was, _)| was.key());
        all.into_iter().map(|(was, now)| json!({"was": was, "now": now})).collect()
    }

    pub fn restore(&mut self, kept: &Value) {
        let one = |v: &Value| Some((serde_json::from_value(v["was"].clone()).ok()?, serde_json::from_value(v["now"].clone()).ok()?));
        self.kept = kept.as_array().into_iter().flatten().filter_map(one).filter(|(_, now): &(Preset, Vec<Role>)| !now.is_empty()).collect();
    }

    fn draft(&self) -> Option<&Draft> {
        self.drafts.get(self.picked.as_ref()?)
    }

    fn draft_mut(&mut self) -> Option<&mut Draft> {
        self.drafts.get_mut(self.picked.as_ref()?)
    }

    fn taken(&self, folder: &str, name: &str) -> bool {
        self.list.iter().any(|p| p.folder == folder && p.name == name)
    }

    /// The field dictation writes to: the open row's instructions.
    pub fn dictates(&self) -> Option<(Entity<TextInput>, String)> {
        let (key, at) = (self.picked.as_ref()?, self.open?);
        let role = self.draft().filter(|d| !d.busy)?.roles.get(at)?;
        Some((role.prompt.clone(), format!("preset-{}-{}-{}", key.0, key.1, role.role.name)))
    }

    pub fn edited_target(&self, row: usize) -> Option<&Rung> {
        self.draft()?.roles.get(row)?.role.targets.first()
    }

    /// For the self-test: the open row's field for one more reason to call it.
    pub fn reason_field(&self) -> Option<Entity<TextInput>> {
        Some(self.draft()?.roles.get(self.open?)?.when.clone())
    }

    /// Whether the preset in view has changes to save, and the row that shows its texts.
    pub fn editing(&self, cx: &gpui::App) -> (bool, Option<usize>) {
        (self.draft().is_some_and(|d| d.changed(cx)), self.open)
    }

    /// For the self-test: drops the files of the preset in view, and says whether its edits stay.
    pub fn lose_picked(&mut self, cx: &gpui::App) -> bool {
        let Some(key) = self.picked.clone() else { return false };
        self.list.retain(|p| p.key() != key);
        self.preset().is_some_and(|p| p.key() == key) && self.shown().last().is_some_and(|p| p.key() == key) && self.draft().is_some_and(|d| d.changed(cx))
    }
}

pub fn owner(w: &World, folder: &str) -> String {
    if folder.is_empty() { "All projects".into() } else { project_label(w, folder) }
}

fn scope_hint(folder: &str) -> &'static str {
    if folder.is_empty() {
        "Available in every project unless the repository has its own preset with this name. Duplicate makes a separate copy for one project."
    } else {
        "Saved in this project’s repository. Duplicate makes a separate copy for another project or for all projects."
    }
}

fn capital(text: &str) -> String {
    let mut chars = text.chars();
    chars.next().map(|c| c.to_uppercase().chain(chars).collect()).unwrap_or_default()
}

fn can_label(mode: &str) -> &'static str {
    match mode {
        ADVISES => "Only advise",
        EDITS => "Edit files",
        _ => "Join the lead",
    }
}

fn server<'a>(shell: &'a Shell, rung: &Rung) -> Option<&'a ModelServer> {
    let [account] = rung.accounts.as_slice() else { return None };
    shell.models.get(&rung.agent)?.server(Some(account))
}

/// The menus of one agent to run: who, which model and how much effort.
fn rung_controls(shell: &Shell, w: &World, at: (usize, usize), rung: &Rung, cx: &mut Context<Shell>) -> Div {
    let (row, n) = at;
    let id = row * 100 + n;
    let on = |menu: &'static str| shell.run_menu == Some(menu) && shell.presets.at == at;
    let server_now = server(shell, rung);
    let empty = ModelList::default();
    let own = server_now.map(|s| s.list());
    let models = own.as_ref().or_else(|| shell.models.get(&rung.agent)).unwrap_or(&empty);
    let who = server_now.map_or_else(|| rung.agent.clone(), |s| s.label());
    let account_picker = server_now.is_none() && (row == 0 || rung.agent == "codex");
    let who_icon = |agent: &str| agent_icon(agent, RunKind::Run, theme::ICON_SM, theme::text());
    let chevron = || icon(Glyph::OpensBelow, theme::ICON_SM, theme::muted());
    let agent = div()
        .relative()
        .flex_none()
        .w(px(RUNS_AGENT))
        .child(
            picker(("preset-agent", id), on(AGENT_MENU))
                .w_full()
                .child(if server_now.is_some() { icon(Glyph::Network, theme::ICON_SM, theme::text()) } else { who_icon(&rung.agent) })
                .child(div().flex_1().min_w_0().clipped(who))
                .child(chevron())
                .on_click(cx.listener(move |this, _, window, cx| this.preset_menu(AGENT_MENU, at, window, cx))),
        )
        .when(on(AGENT_MENU), |d| {
            let signed: Vec<String> = w.providers.iter().filter(|p| p.accounts.iter().any(|a| a.ok)).map(|p| p.name.to_lowercase()).collect();
            let mut agents = if signed.is_empty() { ["claude", "codex", "antigravity", "grok"].map(String::from).to_vec() } else { signed };
            if !agents.contains(&rung.agent) {
                agents.push(rung.agent.clone());
            }
            let servers: Vec<(String, String, String)> = agents.iter()
                .flat_map(|a| shell.models.get(a).into_iter().flat_map(move |m| m.servers.iter().map(move |s| (a.clone(), s.account.clone(), s.label()))))
                .collect();
            let choices = agents.into_iter().map(|a| (a.clone(), Vec::new(), a))
                .chain(servers.into_iter().map(|(a, account, name)| (a, vec![account], name)));
            let rows = choices.enumerate().map(|(i, (agent, accounts, name))| {
                let same = agent == rung.agent && (rung.accounts == accounts || account_picker && accounts.is_empty());
                let server = shell.models.get(&agent).and_then(|m| m.server(accounts.first().map(String::as_str)));
                let mark = if server.is_some() { icon(Glyph::Network, theme::ICON_SM, theme::text()) } else { who_icon(&agent) };
                let model = server.and_then(ModelServer::first);
                probe(menu_row(("preset-agent-choice", i), Some(mark.into_any_element()), name.clone(), None, same), || format!("preset provider {name}")).on_click(cx.listener(move |this, _, _, cx| {
                    let next = Rung { agent: agent.clone(), accounts: accounts.clone(), model: model.clone().unwrap_or_default(), ..Default::default() };
                    this.set_rung(at, cx, |rung| {
                        if !same {
                            *rung = next;
                        }
                    })
                }))
            });
            let rows: Vec<_> = rows.collect();
            d.child(gpui::deferred(below("menu-preset-agent", 210., cx).child(menu_head("Agent")).children(rows)).with_priority(OVER))
        });
    let shown = if rung.model.is_empty() { "Default".to_string() } else { models.shown(Some(&rung.model)) };
    let model = div()
        .relative()
        .flex_1()
        .min_w_0()
        .child(
            picker(("preset-model", id), on(MODEL_MENU))
                .w_full()
                .min_w_0()
                .child(div().flex_1().min_w_0().clipped(shown))
                .child(chevron())
                .when(!rung.model.is_empty() && !on(MODEL_MENU), |d| d.tipped(rung.model.clone()))
                .on_click(cx.listener(move |this, _, window, cx| this.preset_menu(MODEL_MENU, at, window, cx))),
        )
        .when(on(MODEL_MENU), |d| {
            let pick = std::rc::Rc::new(move |this: &mut Shell, model: Option<String>, cx: &mut Context<Shell>| this.set_rung(at, cx, |rung| rung.model = model.unwrap_or_default()));
            let now = Some(rung.model.as_str()).filter(|m| !m.is_empty());
            let card = with_menus_below(|| model_menu(&rung.agent, models, server_now, now, &shell.menu_filter, pick, cx));
            d.child(gpui::deferred(card).with_priority(OVER))
        });
    let effort_now = if rung.effort.is_empty() { "default".into() } else { effort_name(&rung.effort).to_string() };
    let effort = div()
        .relative()
        .flex_none()
        .child(
            picker(("preset-effort", id), on(EFFORT_MENU))
                .px(px(theme::SPACE_6))
                .child(icon(Glyph::Options, theme::ICON_SM, if account_picker && !rung.accounts.is_empty() { theme::cyan() } else { theme::body() }))
                .when(!on(EFFORT_MENU), |d| {
                    if account_picker { d.tipped("Account and effort") } else { d.tipped(format!("Effort: {effort_now}")) }
                })
                .on_click(cx.listener(move |this, _, window, cx| this.preset_menu(EFFORT_MENU, at, window, cx))),
        )
        .when(on(EFFORT_MENU), |d| {
            // A model on another server takes three levels.
            let levels = ["", "low", "medium", "high", "xhigh", "max"];
            let rows: Vec<_> = (levels.into_iter().take(if server_now.is_some() { 4 } else { 6 }).enumerate())
                .map(|(i, level)| {
                    let name = if level.is_empty() { "Default".into() } else { capital(&effort_name(level)) };
                    menu_row(("preset-effort-choice", i), None, name, None, level == rung.effort)
                        .on_click(cx.listener(move |this, _, _, cx| this.set_rung(at, cx, |rung| rung.effort = level.into())))
                })
                .collect();
            let mut menu = below("menu-preset-effort", if account_picker { theme::MENU_PICKER } else { 160. }, cx);
            if account_picker {
                // A native login is a choice within Codex. Changing it keeps the
                // role's model, effort and speed. Custom servers own their models.
                let accounts = w.providers.iter().filter(|p| p.name.eq_ignore_ascii_case(&rung.agent))
                    .flat_map(|p| p.accounts.iter()).filter(|a| a.ok && a.server.is_none());
                let choices = std::iter::once(None).chain(accounts.map(|a| Some(a.name.clone())));
                menu = menu.child(menu_head("Account")).children(choices.enumerate().map(|(i, account)| {
                    let name = account.clone().unwrap_or_else(|| "Automatic".into());
                    let selected = rung.accounts.as_slice() == account.as_slice();
                    probe(menu_row(("preset-account", i), None, name.clone(), None, selected), || format!("preset account {name}"))
                        .on_click(cx.listener(move |this, _, _, cx| {
                            this.set_rung(at, cx, |rung| rung.accounts = account.clone().into_iter().collect())
                        }))
                }).collect::<Vec<_>>());
            }
            d.child(gpui::deferred(menu.child(menu_head("Effort")).children(rows)).with_priority(OVER))
        });
    div().flex().flex_none().w(px(RUNS)).items_center().gap(px(theme::SPACE_2)).child(agent).child(model).child(effort)
}

fn below(id: &'static str, width: f32, cx: &mut Context<Shell>) -> Stateful<Div> {
    menu_card(id, width, cx).top(relative(1.)).left_0().below_gap(4.)
}

/// What a helper may do, as a menu whose choices say it.
fn can_control(shell: &Shell, row: usize, role: &Role, lead: &Role, cx: &mut Context<Shell>) -> Div {
    let open = shell.run_menu == Some(CAN_MENU) && shell.presets.at == (row, 0);
    div()
        .relative()
        .flex_none()
        .w(px(CAN))
        .flex()
        .child(
            picker(("preset-can", row), open)
                .w_full()
                .child(div().flex_1().min_w_0().child(can_label(&role.mode)))
                .child(icon(Glyph::OpensBelow, theme::ICON_SM, theme::muted()))
                .on_click(cx.listener(move |this, _, window, cx| this.preset_menu(CAN_MENU, (row, 0), window, cx))),
        )
        .when(open, |d| {
            let why = presets::join_problem(lead, role).map(SharedString::from);
            let choices = [
                (ADVISES, "Reads the project and answers. It changes nothing.", None),
                (EDITS, "Changes files. The lead reviews and commits.", None),
                (INSIDE, "Works inside the lead’s own session, with its permissions.", why),
            ];
            let rows = choices.into_iter().enumerate().map(|(i, (mode, does, why))| {
                let stuck = why.is_some();
                crate::controls::menu_choice(("preset-can-choice", i), can_label(mode), does, why).when(!stuck, |d| {
                    d.on_click(cx.listener(move |this, _, _, cx| {
                        this.set_role(row, cx, |role| {
                            role.mode = mode.into();
                            if mode != INSIDE {
                                role.subagent.clear();
                            }
                        })
                    }))
                })
            });
            let rows: Vec<_> = rows.collect();
            d.child(gpui::deferred(below("menu-preset-can", 290., cx).children(rows)).with_priority(OVER))
        })
}

fn heads() -> Div {
    let head = |text: &'static str, width: f32| label(text).flex_none().w(px(width)).pl(px(theme::SPACE_8));
    div()
        .px(px(theme::SPACE_16))
        .py(px(theme::SPACE_8))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        .child(label("Role").flex_1().min_w_0())
        .child(head("Agent", RUNS))
        .child(head("Can", CAN))
        .child(div().flex_none().w(px(ENDS)))
}

fn role_row(shell: &Shell, w: &World, draft: &Draft, at: usize, cx: &mut Context<Shell>) -> Div {
    let role = &draft.roles[at];
    let (lead, open) = (at == 0, shell.presets.open == Some(at));
    let now = role.now(cx);
    let name = if lead { "lead".to_string() } else { now.name.clone() };
    let mut says: Vec<String> = now.targets.first().and_then(Rung::held).into_iter().collect();
    if now.targets.len() > 1 {
        says.push(super::loadout::plural(now.targets.len() as u64 - 1, "fallback"));
    }
    says.push(match (lead, now.when.is_empty()) {
        (true, _) => "Does the work".into(),
        (_, true) => "Does not say when to call it".into(),
        _ => now.when.join(", "),
    });
    let first = now.targets.first().cloned().unwrap_or_default();
    let leader = &draft.roles[0].role;
    let toggle = move |this: &mut Shell, cx: &mut Context<Shell>| {
        this.presets.open = (this.presets.open != Some(at)).then_some(at);
        cx.notify();
    };
    let title = action(("preset-role", at))
        .flex_1()
        .min_w_0()
        .rounded(px(theme::RADIUS_6))
        .child(div().type_md().font_weight(FontWeight::MEDIUM).text_color(theme::text()).truncate().child(name.clone()))
        .child(div().type_sm().text_color(theme::muted()).truncate().child(says.join(" · ")))
        .on_click(cx.listener(move |this, _, _, cx| toggle(this, cx)));
    let title = crate::controls::probe(title, || format!("preset role {name}"));
    let can = if lead {
        div().flex_none().w(px(CAN)).px(px(theme::SPACE_8)).type_base().text_color(theme::muted()).child("Edit and commit")
    } else {
        can_control(shell, at, &now, leader, cx)
    };
    let ends = div()
        .flex_none()
        .w(px(ENDS))
        .flex()
        .items_center()
        .justify_end()
        .gap(px(theme::SPACE_4))
        .when(!lead, |d| {
            d.child(IconSize::SMALL.button(("preset-role-drop", at), Glyph::Close, "Removes this helper when you save").on_click(cx.listener(move |this, _, _, cx| {
                if let Some(draft) = this.presets.draft_mut().filter(|d| !d.busy && at < d.roles.len()) {
                    draft.roles.remove(at);
                    this.presets.open = None;
                    this.run_menu = None;
                }
                cx.notify();
            })))
        })
        .child(
            IconSize::SMALL
                .button(("preset-role-open", at), if open { Glyph::OpensBelow } else { Glyph::Right }, if open { "Hides its texts" } else { "Shows when to call it and its instructions" })
                .on_click(cx.listener(move |this, _, _, cx| toggle(this, cx))),
        );
    let row = div()
        .px(px(theme::SPACE_16))
        .py(px(theme::SPACE_8))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        .child(title)
        .child(div().flex().flex_none().w(px(RUNS)).child(rung_controls(shell, w, (at, 0), &first, cx)))
        .child(can)
        .child(ends);
    div().border_t_1().border_color(theme::rule()).when(open, |d| d.bg(theme::wash_hover())).child(row).when(open, |d| d.child(texts(shell, w, role, &now, at, cx)))
}

/// An open row: what runs when its agent is out of quota, and its texts.
fn texts(shell: &Shell, w: &World, role: &RoleDraft, now: &Role, at: usize, cx: &mut Context<Shell>) -> Div {
    let more = now.targets.iter().enumerate().skip(1).map(|(n, rung)| {
        div()
            .flex()
            .items_center()
            .gap(px(theme::SPACE_8))
            .child(rung_controls(shell, w, (at, n), rung, cx))
            .child(IconSize::SMALL.button(("preset-rung-drop", at * 100 + n), Glyph::Close, "Removes this fallback").on_click(cx.listener(move |this, _, _, cx| {
                this.set_role(at, cx, |role| {
                    if n < role.targets.len() {
                        role.targets.remove(n);
                    }
                })
            })))
            .children(rung.held().map(hint))
    });
    let more: Vec<_> = more.collect();
    let add = |able: bool| {
        let face = ButtonSize::SMALL.icon(icon(Glyph::Add, theme::ICON_SM, if able { theme::text() } else { theme::text_disabled() }));
        match able {
            true => face.button(("preset-rung-add", at), "Add a fallback", false).on_click(cx.listener(move |this, _, _, cx| {
                let agents: Vec<String> = ["claude", "codex", "grok", "antigravity"].map(String::from).to_vec();
                this.set_role(at, cx, |role| {
                    let next = agents.into_iter().find(|a| !role.targets.iter().any(|t| t.agent == *a)).unwrap_or_else(|| "claude".into());
                    role.targets.push(Rung { agent: next, ..Default::default() });
                })
            })),
            false => ButtonSize::SMALL.idle(("preset-rung-add", at), "Add a fallback", "A helper inside the lead’s session has one agent"),
        }
    };
    let falls = part("When its agent hits a limit", div().flex().flex_col().gap(px(theme::SPACE_8)).children(more).child(div().flex().child(add(now.mode != INSIDE))));
    let instructions = part("Instructions", crate::voice::inside(role.prompt.clone(), crate::voice::tools(shell, 16, cx)));
    let when = (at > 0).then(|| part("When to call it", reasons_field(role, at, cx)));
    div()
        .px(px(theme::SPACE_16))
        .pb(px(theme::SPACE_16))
        .pt(px(theme::SPACE_4))
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_16))
        .children(when)
        .child(instructions)
        .child(falls)
        .when(!now.subagent.is_empty(), |d| d.child(hint(format!("Runs the subagent {} the project already has.", now.subagent))))
}

/// The reasons to call a helper as chips, and after them the place to type one more.
fn reasons_field(role: &RoleDraft, at: usize, cx: &mut Context<Shell>) -> Div {
    let chips = role.role.when.iter().enumerate().map(|(i, reason)| {
        tag_sized(PillSize::Regular).max_w_full().pr(px(theme::SPACE_2)).gap(px(theme::SPACE_2)).child(div().min_w_0().clipped(reason.clone())).child(
            crate::controls::remove_x(("preset-reason-drop", at * 100 + i)).tipped("Removes this reason").on_click(cx.listener(move |this, _, _, cx| {
                this.set_role(at, cx, |role| {
                    if i < role.when.len() {
                        role.when.remove(i);
                    }
                })
            })),
        )
    });
    let chips: Vec<_> = chips.collect();
    super::tasks::chip_box().children(chips).child(super::tasks::add_field("preset-reason-add", &role.when, cx))
}

fn name_form(shell: &Shell, w: &World, form: &NameForm, cx: &mut Context<Shell>) -> Div {
    let name = form.name.read(cx).text().trim().to_string();
    let same = form.what == Naming::Rename && name == form.of.1;
    let dirty = form.what != Naming::New && shell.presets.drafts.get(&form.of).is_some_and(|d| d.busy || d.changed(cx));
    let fault = presets::name_fault(&name, !same && shell.presets.taken(&form.folder, &name));
    let why = match () {
        _ if name.is_empty() => Some("Give it a name"),
        _ if fault.is_some() => Some("Fix the name first"),
        _ if same => Some("Nothing has changed"),
        _ if dirty => Some(FIRST),
        _ => None,
    };
    let (title, does, doing) = match form.what {
        Naming::New => ("New preset", "Create", "Creating…"),
        Naming::Copy => ("Duplicate", "Duplicate", "Copying…"),
        Naming::Rename => ("Rename", "Rename", "Renaming…"),
    };
    let picking = shell.run_menu == Some(WHERE_MENU);
    let place = (form.what != Naming::Rename).then(|| {
        div()
            .relative()
            .child(picker("preset-where", picking).max_w(px(180.)).h(px(36.)).child(div().min_w_0().clipped(owner(w, &form.folder))).child(icon(Glyph::OpensBelow, theme::ICON_SM, theme::muted())).on_click(cx.listener(|this, _, window, cx| this.toggle_filter_menu(WHERE_MENU, window, cx))))
            .when(picking, |d| {
                let query = shell.menu_filter.read(cx).text().trim().to_lowercase();
                let places = std::iter::once(String::new()).chain(w.projects.iter().map(|p| p.path.clone()));
                let rows: Vec<_> = places
                    .map(|folder| (owner(w, &folder), folder))
                    .filter(|(name, _)| name.to_lowercase().contains(&query))
                    .enumerate()
                    .map(|(i, (name, folder))| {
                        menu_row(("preset-where-choice", i), None, name, None, folder == form.folder).on_click(cx.listener(move |this, _, _, cx| {
                            this.shut_run_menu(cx);
                            if let Some(form) = this.presets.naming.as_mut() {
                                form.folder = folder.clone();
                            }
                            cx.notify();
                        }))
                    })
                    .collect();
                let card = below("menu-preset-where", 240., cx)
                    .child(crate::controls::search_field("menu-filter-clear", &shell.menu_filter, cx).mb(px(theme::SPACE_4)))
                    .child(menu_rows("preset-where-rows").children(rows));
                d.child(gpui::deferred(card).with_priority(OVER))
            })
    });
    let go = match (form.busy, why) {
        (true, _) => ButtonSize::LARGE.busy("preset-name-go", doing),
        (_, Some(why)) => ButtonSize::LARGE.idle("preset-name-go", does, why),
        _ => ButtonSize::LARGE.button("preset-name-go", does, true).on_click(cx.listener(|this, _, _, cx| this.name_preset(cx))).when(form.what == Naming::Rename, |d| {
            d.tipped("A loop or a command that names the preset keeps the old name")
        }),
    };
    div()
        .p(px(theme::SPACE_16))
        .rounded(px(theme::RADIUS_12))
        .border_1()
        .border_color(theme::ring())
        .bg(theme::surface())
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_8))
        .child(label(title))
        .child(
            div()
                .flex()
                .items_center()
                .gap(px(theme::SPACE_8))
                .child(field(&form.name, fault.is_some()).flex_1().min_w_0())
                .children(place)
                .child(ButtonSize::LARGE.button("preset-name-cancel", "Cancel", false).on_click(cx.listener(|this, _, _, cx| {
                    this.presets.naming = None;
                    cx.notify();
                })))
                .child(go),
        )
        .map(|d| match (&form.error, fault) {
            (Some(error), _) => d.child(div().type_sm().text_color(theme::danger()).child(error.clone())),
            (_, Some(fault)) => d.child(fault_line(fault)),
            _ => d,
        })
}

fn card(shell: &Shell, w: &World, preset: &Preset, cx: &mut Context<Shell>) -> Div {
    let state = &shell.presets;
    let draft = state.draft();
    let dirty = draft.is_some_and(|d| d.changed(cx));
    let busy = draft.is_some_and(|d| d.busy);
    let armed = draft.is_some_and(|d| d.armed);
    let act = |id: &'static str, text: &'static str| match (busy, dirty) {
        (true, _) => ButtonSize::REGULAR.idle(id, text, "Saving"),
        (_, true) => ButtonSize::REGULAR.idle(id, text, FIRST),
        _ => ButtonSize::REGULAR.button(id, text, false),
    };
    let able = !busy && !dirty;
    let twice = |button, cx: &Context<Shell>| {
        let waits = |s: &Shell| s.presets.draft().is_some_and(|d| d.armed);
        crate::ui::tipped_twice(button, armed, waits, "Deletes the preset’s files. Asks once more first.", "Deletes the preset’s files.", cx)
    };
    let gone = state.gone(&preset.key());
    let path = preset.path.clone();
    let name = |what: Naming| {
        cx.listener(move |this: &mut Shell, _: &gpui::ClickEvent, window: &mut gpui::Window, cx: &mut Context<Shell>| this.start_naming(what, window, cx))
    };
    let show = ButtonSize::REGULAR.button("preset-show", "Show the files", false).tipped("Shows preset.yaml in Finder").on_click(cx.listener(move |this, _, _, cx| {
        if this.mode == Mode::Demo {
            return this.say("The demo has no files", cx);
        }
        this.reveal(&path, cx)
    }));
    let head = div()
        .px(px(theme::SPACE_16))
        .py(px(theme::SPACE_12))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        .child(div().min_w_0().truncate().type_lg().font_weight(FontWeight::SEMIBOLD).text_color(theme::text()).child(preset.name.clone()))
        .when(draft.is_some(), |d| {
            d.child(IconSize::SMALL.button_if("preset-rename", Glyph::Edit, "Renames this preset", able, FIRST).when(able, |d| d.on_click(name(Naming::Rename))))
        })
        .child(project_tags(&[owner(w, &preset.folder)], true).id("preset-scope").tipped(scope_hint(&preset.folder)))
        .child(div().flex_1())
        .child(show)
        .when(draft.is_some(), |d| {
            d.child(act("preset-copy", "Duplicate").when(able, |d| d.tipped("Choose a project for the copy. The original keeps its access.").on_click(name(Naming::Copy)))).map(|d| match armed && able {
                true => d
                    .child(twice(crate::controls::destroys(ButtonSize::REGULAR.button("preset-delete", "Delete it", false), "preset-delete"), cx).text_color(theme::danger()).on_click(cx.listener(
                        |this, _, _, cx| {
                            if let Some(p) = this.presets.preset().cloned() {
                                this.send_preset("delete", p.form(), None, format!("Deleted {}", p.name), cx)
                            }
                        },
                    )))
                    .child(ButtonSize::REGULAR.button("preset-keep", "Keep", false).on_click(cx.listener(|this, _, _, cx| this.arm_preset(false, cx)))),
                false => d.child(act("preset-delete", "Delete").when(able, |d| {
                    twice(d, cx).text_color(theme::danger()).on_click(cx.listener(|this, _, _, cx| this.arm_preset(true, cx)))
                })),
            })
        });
    let frame = div().rounded(px(theme::RADIUS_12)).border_1().border_color(theme::ring()).bg(theme::surface()).child(head);
    if !preset.error.is_empty() && draft.is_none() {
        return frame.child(div().p(px(theme::SPACE_16)).border_t_1().border_color(theme::rule()).child(notice(Tone::Warn, "co:op cannot open this preset", preset.error.clone())));
    }
    let Some(draft) = draft else { return frame };
    let problem = draft.problem();
    let rows: Vec<Div> = (0..draft.roles.len()).map(|at| role_row(shell, w, draft, at, cx)).collect();
    let foot = div()
        .px(px(theme::SPACE_16))
        .py(px(theme::SPACE_12))
        .border_t_1()
        .border_color(theme::rule())
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        .map(|d| match &state.helper {
            Some(input) => {
                let name = input.read(cx).text().trim().to_string();
                let fault = presets::helper_fault(&name, draft.roles.iter().skip(1).any(|r| r.role.name == name));
                let add = match (name.is_empty(), fault) {
                    (true, _) => ButtonSize::REGULAR.idle("preset-helper-go", "Add", "Give the helper a name"),
                    (_, Some(why)) => ButtonSize::REGULAR.idle("preset-helper-go", "Add", why),
                    _ => ButtonSize::REGULAR.button("preset-helper-go", "Add", false).on_click(cx.listener(|this, _, _, cx| this.add_helper(cx))),
                };
                d.child(field(input, fault.is_some()).h(px(theme::HEIGHT_REGULAR)).w(px(200.)))
                    .child(add)
                    .child(ButtonSize::REGULAR.ghost("preset-helper-cancel", "Cancel", false).on_click(cx.listener(|this, _, _, cx| {
                        this.presets.helper = None;
                        cx.notify();
                    })))
                    .children(fault.map(fault_line))
            }
            None => d.child(
                ButtonSize::REGULAR
                    .icon(icon(Glyph::Add, theme::ICON_SM, theme::text()))
                    .button("preset-helper-add", "Add a helper", false)
                    .on_click(cx.listener(|this, _, window, cx| {
                        let name = input("tests", "", cx);
                        cx.subscribe(&name, |this, _, _: &crate::input::Submitted, cx| this.add_helper(cx)).detach();
                        window.focus(&name.read(cx).focus_handle(cx), cx);
                        this.presets.helper = Some(name);
                        cx.notify();
                    })),
            ),
        })
        .child(div().flex_1())
        .child(match busy || !dirty {
            true => ButtonSize::REGULAR.idle("preset-undo", "Undo", if busy { "Saving" } else { "Nothing has changed" }),
            false => ButtonSize::REGULAR.button("preset-undo", "Undo", false).tipped("Puts back what the files say").on_click(cx.listener(|this, _, _, cx| {
                if let Some(key) = this.presets.picked.clone() {
                    this.presets.drafts.remove(&key);
                }
                this.presets.open = None;
                this.draft_presets(cx);
            })),
        })
        .child(match (busy, dirty, problem.as_ref()) {
            (true, _, _) => ButtonSize::REGULAR.busy("preset-save", "Saving…"),
            (_, false, _) => ButtonSize::REGULAR.idle("preset-save", "Save", "Nothing has changed"),
            _ if gone => ButtonSize::REGULAR.idle("preset-save", "Save", "The preset’s files were deleted"),
            (_, _, Some(why)) => ButtonSize::REGULAR.idle("preset-save", "Save", why.clone()),
            _ => ButtonSize::REGULAR.button("preset-save", "Save", true).on_click(cx.listener(|this, _, _, cx| this.save_preset(cx))),
        });
    frame
        .child(heads().border_t_1().border_color(theme::rule()))
        .children(rows)
        .when(!preset.error.is_empty(), |d| {
            d.child(div().px(px(theme::SPACE_16)).py(px(theme::SPACE_12)).border_t_1().border_color(theme::rule()).child(notice(Tone::Warn, "This preset cannot run", preset.error.clone())))
        })
        .when(gone, |d| {
            let says = "Your changes are still here. Copy what you need, then Undo removes them.";
            d.child(div().px(px(theme::SPACE_16)).py(px(theme::SPACE_12)).border_t_1().border_color(theme::rule()).child(notice(Tone::Warn, "This preset’s files were deleted", says)))
        })
        .when_some(problem.or_else(|| draft.error.clone()), |d, error| d.child(div().px(px(theme::SPACE_16)).py(px(theme::SPACE_12)).border_t_1().border_color(theme::rule()).type_base().text_color(theme::danger()).child(error)))
        .child(foot)
}

/// The presets the page lists: all of them, or those the selected project can run.
fn here<'a>(shell: &'a Shell, w: &World) -> Vec<&'a Preset> {
    let only = shell.scope.project.as_deref();
    let folder = only.and_then(|name| w.project(name)).map(|p| p.path.as_str());
    shell.presets.shown().filter(|p| only.is_none() || p.folder.is_empty() || Some(p.folder.as_str()) == folder).collect()
}

/// The tile's figure, once the presets were read, and where they come from.
pub fn tile(shell: &Shell, w: &World) -> (Option<usize>, String) {
    let presets = here(shell, w);
    let own = presets.iter().filter(|p| !p.folder.is_empty()).count();
    let says = match (own, presets.len() - own) {
        _ if shell.presets.failed => "Could not be read".to_string(),
        (0, 0) => "None yet".into(),
        (0, _) => "For all projects".into(),
        (own, 0) => format!("{own} from project files"),
        (own, all) => format!("{all} for all projects · {own} from project files"),
    };
    (shell.presets.read.then_some(presets.len()), says)
}

pub fn table(shell: &Shell, w: &World, beside: bool, cx: &mut Context<Shell>) -> Div {
    let state = &shell.presets;
    let presets = here(shell, w);
    let total = presets.len();
    let naming = state.naming.as_ref().filter(|f| f.what == Naming::New).map(|form| name_form(shell, w, form, cx));
    if state.failed && total == 0 {
        return div().flex().flex_col().gap(px(theme::SPACE_16)).children(naming).child(notice(Tone::Fail, "Could not read the presets", "co:op gave no list."));
    }
    let new = cx.listener(|this: &mut Shell, _: &gpui::ClickEvent, window: &mut gpui::Window, cx: &mut Context<Shell>| this.start_naming(Naming::New, window, cx));
    if total == 0 && state.read {
        return match naming {
            Some(form) => form,
            None => blank_page(
                none_yet(shell, "presets"),
                "A preset is a lead agent and the helpers it can call for advice, reviews or small edits. Pick one wherever you pick an agent.",
                [blank_button("preset-new", "New preset", true).on_click(new)],
            ),
        };
    }
    let rows: Vec<gpui::AnyElement> = presets
        .into_iter()
        .enumerate()
        .map(|(i, p)| {
            let key = p.key();
            let unsaved = state.drafts.get(&key).is_some_and(|d| d.changed(cx));
            let mark = match () {
                _ if state.gone(&key) => Some("Files deleted"),
                _ if !p.error.is_empty() => Some(if p.digest.is_empty() { "Cannot open" } else { "Cannot run" }),
                _ if unsaved => Some("Not saved"),
                _ => None,
            };
            let lead = p.lead.targets.first().map_or_else(|| "None".to_string(), |t| match t.model.is_empty() {
                true => t.agent.clone(),
                false => format!("{} · {}", t.agent, t.model),
            });
            let helpers = if p.roles.is_empty() { "None".to_string() } else { p.roles.iter().map(|r| r.name.as_str()).collect::<Vec<_>>().join(", ") };
            let row = row_frame(action(("preset-row", i)))
                .tipped(format!("{}\n{}", owner(w, &p.folder), scope_hint(&p.folder)))
                .hover(|d| d.bg(theme::wash_hover()))
                .on_click(cx.listener(move |this, _, _, cx| this.pick_preset(key.clone(), cx)))
                .child(name_cell(p.name.clone(), mark, Some(p.error.clone()).filter(|e| !e.is_empty())))
                .child(cell(LEAD).child(lead))
                .when(!beside, |d| d.child(cell(HELPERS).child(helpers)))
                .child(cell(if beside { PROJECTS_BESIDE } else { PROJECTS }).child(project_tags(&[owner(w, &p.folder)], !beside)));
            crate::controls::probe(row, || format!("preset row {}", p.name)).into_any_element()
        })
        .collect();
    let mut columns = vec![column("Name", None), column("Lead", Some(LEAD))];
    if !beside {
        columns.push(column("Helpers", Some(HELPERS)));
    }
    columns.push(column("Projects", Some(if beside { PROJECTS_BESIDE } else { PROJECTS })));
    let add = match state.naming.is_some() {
        true => ButtonSize::SMALL.icon(icon(Glyph::Add, theme::ICON_SM, theme::text_disabled())).idle("preset-new", "Add", "Finish the name above first"),
        false => add_button("preset-new", "Adds a preset: a lead agent and its helpers").on_click(new),
    };
    let list = table_frame(Kind::Presets, total, add, columns, rows, empty("Reading the presets", ""));
    div().flex().flex_col().gap(px(theme::SPACE_16)).children(naming).child(list)
}

/// The open preset, in place of the tiles and the table.
pub fn editor(shell: &Shell, w: &World, cx: &mut Context<Shell>) -> Option<Div> {
    let preset = shell.presets.preset().filter(|_| shell.on_preset())?;
    let naming = shell.presets.naming.as_ref().filter(|f| f.what != Naming::New).map(|form| name_form(shell, w, form, cx));
    Some(div().flex().flex_col().gap(px(theme::SPACE_16)).children(naming).child(card(shell, w, preset, cx)))
}

impl Shell {
    /// Reads every preset: the person's own, and each project's.
    pub fn read_presets(&mut self, cx: &mut Context<Self>) {
        let projects = self.preset_projects();
        if self.mode == Mode::Demo {
            self.presets.asked = Some(projects);
            if !self.presets.read {
                (self.presets.list, self.presets.read) = (crate::demo::presets(), true);
            }
            return self.draft_presets(cx);
        }
        if std::mem::replace(&mut self.presets.reading, true) {
            return;
        }
        self.presets.asked = Some(projects.clone());
        cx.spawn(async move |this, cx| {
            let list = cx.background_executor().spawn(async move { read(projects) }).await;
            let _ = this.update(cx, |this, cx| this.presets_read(list, cx));
        })
        .detach();
    }

    /// Reads the presets when the Loadout page is in view and has not read those of every project.
    pub fn presets_follow(&mut self, cx: &mut Context<Self>) {
        if self.page == Page::Loadout && !self.presets.reading && self.presets.asked.as_ref() != Some(&self.preset_projects()) {
            self.read_presets(cx);
        }
    }

    /// Whether the page of one preset is in view.
    pub fn on_preset(&self) -> bool {
        self.page == Page::Loadout && self.loadout.tab == Some(Kind::Presets) && self.presets.preset().is_some()
    }

    /// Goes back from a preset's page to the table. Its unsaved changes stay.
    pub fn leave_preset(&mut self, cx: &mut Context<Self>) -> bool {
        let on = self.on_preset();
        if on {
            self.shut_preset(cx);
        }
        on
    }

    pub fn manage_presets(&mut self, add: bool, window: &mut gpui::Window, cx: &mut Context<Self>) {
        self.shut_run_menu(cx);
        self.queue_with = None;
        self.switch_agent(None, cx);
        self.go(Page::Loadout, cx);
        self.loadout.tab = Some(Kind::Presets);
        self.shut_preset(cx);
        if add && self.presets.naming.is_none() {
            self.start_naming(Naming::New, window, cx);
        }
    }

    pub fn shut_preset(&mut self, cx: &mut Context<Self>) {
        self.arm_preset(false, cx);
        self.leave_preset_name();
        (self.presets.picked, self.presets.open, self.run_menu) = (None, None, None);
    }

    /// Another project chosen shows no preset of the last one.
    pub fn preset_follows_scope(&mut self, cx: &mut Context<Self>) {
        let folder = self.scope.project.as_ref().and_then(|name| self.project_folder(name));
        let Some((of, _)) = &self.presets.picked else { return };
        if self.scope.project.is_some() && !of.is_empty() && Some(of) != folder.as_ref() {
            self.shut_preset(cx);
        }
    }

    fn preset_projects(&self) -> Vec<String> {
        let shared = self.shared();
        let world = shared.world.lock().unwrap_or_else(|e| e.into_inner());
        world.projects.iter().map(|p| p.path.clone()).collect()
    }

    fn presets_read(&mut self, list: Option<Vec<Preset>>, cx: &mut Context<Self>) {
        let state = &mut self.presets;
        (state.reading, state.read, state.failed) = (false, true, list.is_none());
        if let Some(list) = list {
            state.list = list;
        }
        self.draft_presets(cx);
    }

    /// Gives the preset in view a draft of the files as they are. One with typed changes stays.
    fn draft_presets(&mut self, cx: &mut Context<Self>) {
        for (was, roles) in std::mem::take(&mut self.presets.kept) {
            let draft = Draft::with(was, &roles, cx);
            self.presets.drafts.entry(draft.was.key()).or_insert(draft);
        }
        let stale: Vec<Key> = (self.presets.drafts.iter())
            .filter(|(key, d)| !d.busy && !d.changed(cx) && !self.presets.list.iter().any(|p| p.key() == **key && *p == d.was))
            .map(|(key, _)| key.clone())
            .collect();
        for key in stale {
            self.presets.drafts.remove(&key);
        }
        if self.presets.preset().is_none() {
            (self.presets.picked, self.presets.open) = (None, None);
        }
        if self.presets.naming.as_ref().is_some_and(|f| f.what != Naming::New && !f.busy && self.presets.gone(&f.of)) {
            self.presets.naming = None;
        }
        if let Some(p) = self.presets.preset().filter(|p| !p.digest.is_empty()).cloned() {
            if !self.presets.drafts.contains_key(&p.key()) {
                let draft = Draft::new(&p, cx);
                self.presets.drafts.insert(p.key(), draft);
            }
        }
        cx.notify();
    }

    pub fn pick_preset(&mut self, key: Key, cx: &mut Context<Self>) {
        self.arm_preset(false, cx);
        (self.presets.picked, self.presets.open, self.presets.helper, self.presets.naming) = (Some(key), None, None, None);
        self.run_menu = None;
        self.draft_presets(cx);
    }

    fn arm_preset(&mut self, armed: bool, cx: &mut Context<Self>) {
        if let Some(draft) = self.presets.draft_mut() {
            draft.armed = armed;
        }
        cx.notify();
    }

    /// Whether this agent's models come from a server, whose list has a search field.
    fn preset_server(&self, (row, n): (usize, usize)) -> bool {
        self.presets.draft().and_then(|d| d.roles.get(row)?.role.targets.get(n)).is_some_and(|rung| server(self, rung).is_some())
    }

    fn preset_menu(&mut self, menu: &'static str, at: (usize, usize), window: &mut gpui::Window, cx: &mut Context<Self>) {
        let moved = std::mem::replace(&mut self.presets.at, at) != at;
        if moved && self.run_menu == Some(menu) {
            self.run_menu = None;
        }
        if moved && self.run_menu_shut.0 == menu {
            // The press that closed another row's menu is no press on this one.
            self.run_menu_shut.1 = f64::MIN;
        }
        if menu == MODEL_MENU && self.preset_server(at) { self.toggle_filter_menu(menu, window, cx) } else { self.toggle_run_menu(menu, "", cx) }
    }

    fn set_role(&mut self, at: usize, cx: &mut Context<Self>, change: impl FnOnce(&mut Role)) {
        self.run_menu = None;
        if let Some(draft) = self.presets.draft_mut().filter(|d| !d.busy) {
            draft.error = None;
            if let Some(role) = draft.roles.get_mut(at) {
                change(&mut role.role);
            }
        }
        cx.notify();
    }

    fn set_rung(&mut self, (row, n): (usize, usize), cx: &mut Context<Self>, change: impl FnOnce(&mut Rung)) {
        self.set_role(row, cx, |role| {
            if let Some(rung) = role.targets.get_mut(n) {
                change(rung);
            }
        });
    }

    /// Changes the reasons of the helper whose field for one more this is.
    fn reasons(&mut self, field: &Entity<TextInput>, cx: &mut Context<Self>, change: impl FnOnce(&mut Vec<String>)) {
        let at = self.presets.draft().and_then(|d| d.roles.iter().position(|r| r.when == *field));
        if let Some(at) = at {
            self.set_role(at, cx, |role| change(&mut role.when));
        }
    }

    fn add_reason(&mut self, field: &Entity<TextInput>, cx: &mut Context<Self>) {
        let typed = field.read(cx).text().trim().to_string();
        if typed.is_empty() || self.presets.draft().is_none_or(|d| d.busy) {
            return;
        }
        field.update(cx, |i, cx| i.set_text("", cx));
        self.reasons(field, cx, |when| {
            if !when.contains(&typed) {
                when.push(typed);
            }
        });
    }

    pub(crate) fn add_helper(&mut self, cx: &mut Context<Self>) {
        let Some(input) = self.presets.helper.clone() else { return };
        let name = input.read(cx).text().trim().to_string();
        let Some(draft) = self.presets.draft().filter(|d| !d.busy) else { return };
        if name.is_empty() || presets::helper_fault(&name, draft.roles.iter().skip(1).any(|r| r.role.name == name)).is_some() {
            return;
        }
        let agent = draft.roles[0].role.targets.first().map_or_else(|| "claude".into(), |t| t.agent.clone());
        let role = Role { name, mode: ADVISES.into(), targets: vec![Rung { agent, ..Default::default() }], ..Default::default() };
        let role = RoleDraft::new(&role, cx);
        if let Some(draft) = self.presets.draft_mut() {
            draft.roles.push(role);
            let at = draft.roles.len() - 1;
            (self.presets.open, self.presets.helper) = (Some(at), None);
        }
        cx.notify();
    }

    fn start_naming(&mut self, what: Naming, window: &mut gpui::Window, cx: &mut Context<Self>) {
        let now = self.presets.preset().cloned().unwrap_or_default();
        let of = now.key();
        let (text, folder) = match what {
            Naming::New => (String::new(), String::new()),
            Naming::Copy => (format!("{}-copy", now.name), now.folder),
            Naming::Rename => (now.name, now.folder),
        };
        let name = input("two-reviewers", &text, cx);
        cx.subscribe(&name, |this, _, _: &crate::input::Submitted, cx| this.name_preset(cx)).detach();
        window.focus(&name.read(cx).focus_handle(cx), cx);
        self.presets.naming = Some(NameForm { what, of, name, folder, busy: false, error: None });
        cx.notify();
    }

    /// Escape takes back a name being typed before it leaves the page.
    pub fn leave_preset_name(&mut self) -> bool {
        self.presets.naming.take_if(|f| !f.busy).is_some() | self.presets.helper.take().is_some()
    }

    fn name_preset(&mut self, cx: &mut Context<Self>) {
        let Some(form) = self.presets.naming.as_ref().filter(|f| !f.busy) else { return };
        let old = self.presets.list.iter().find(|p| p.key() == form.of).cloned();
        if form.what != Naming::New && (old.is_none() || self.presets.drafts.get(&form.of).is_some_and(|d| d.busy || d.changed(cx))) {
            return;
        }
        let old = old.unwrap_or_default();
        let (what, to, folder) = (form.what, form.name.read(cx).text().trim().to_string(), form.folder.clone());
        if to.is_empty() || presets::name_fault(&to, self.presets.taken(&folder, &to)).is_some() {
            return;
        }
        let (op, said, body) = match what {
            Naming::New => {
                let agent = self.first_signed_in();
                ("new", format!("Created {to}"), json!({"folder": folder, "to": to, "lead": {"targets": [{"agent": agent}], "prompt": ""}}))
            }
            Naming::Copy => ("copy", format!("Copied {} to {to}", old.name), json!({"folder": old.folder, "name": old.name, "digest": old.digest, "to": to, "to_folder": folder})),
            Naming::Rename => ("rename", format!("Renamed {} to {to}", old.name), json!({"folder": old.folder, "name": old.name, "digest": old.digest, "to": to})),
        };
        self.send_preset(op, body, Some((folder, to)), said, cx);
    }

    fn first_signed_in(&self) -> String {
        let shared = self.shared();
        let world = shared.world.lock().unwrap_or_else(|e| e.into_inner());
        world.providers.iter().find(|p| p.accounts.iter().any(|a| a.ok)).map_or_else(|| "claude".into(), |p| p.name.to_lowercase())
    }

    pub(crate) fn save_preset(&mut self, cx: &mut Context<Self>) {
        let Some(draft) = self.presets.draft().filter(|d| !d.busy && d.changed(cx) && d.problem().is_none()) else { return };
        let (mut body, now) = (draft.was.form(), draft.now(cx));
        (body["lead"], body["roles"]) = (json!(now[0]), json!(now[1..]));
        let said = format!("Saved {}", draft.was.name);
        if let Some(draft) = self.presets.draft_mut() {
            draft.sent = now;
        }
        self.send_preset("save", body, None, said, cx);
    }

    /// Runs one change. `next` is the preset to show after it.
    fn send_preset(&mut self, what: &'static str, body: Value, next: Option<Key>, said: String, cx: &mut Context<Self>) {
        self.run_menu = None;
        if self.mode == Mode::Demo {
            self.presets.naming = None;
            self.arm_preset(false, cx);
            return self.say("The demo changes nothing", cx);
        }
        let key = self.presets.picked.clone();
        let naming = next.is_some();
        let asked = self.presets.naming.as_ref().filter(|_| naming).map(|f| (f.name.entity_id(), f.of.clone()));
        if let Some(form) = self.presets.naming.as_mut().filter(|_| naming) {
            (form.busy, form.error) = (true, None);
        } else if let Some(draft) = self.presets.draft_mut() {
            (draft.busy, draft.error, draft.armed) = (true, None, false);
        }
        let projects = self.preset_projects();
        cx.spawn(async move |this, cx| {
            let (done, list) = cx.background_executor().spawn(async move { (saved(ask("__desktop-presets", what, None, Some(Body::new(&body)))), read(projects)) }).await;
            let _ = this.update(cx, |this, cx| {
                let error = match done {
                    Saved::Done => None,
                    Saved::Changed => Some(CHANGED.to_string()),
                    Saved::Refused(why) => Some(why),
                };
                let failed = error.is_some();
                let find = |key: &Key| list.iter().flatten().find(|p| p.key() == *key);
                if let Some((form_id, of)) = asked {
                    // Typed since: those edits go on under the new name.
                    if let Some((mut draft, to)) = (!failed && what == "rename").then(|| this.presets.drafts.remove(&of).zip(next.clone())).flatten() {
                        if draft.changed(cx) {
                            match find(&to).filter(|p| p.lead == draft.was.lead && p.roles == draft.was.roles) {
                                Some(p) => draft.was = p.clone(),
                                None => draft.was.name = to.1.clone(),
                            }
                            this.presets.drafts.insert(to, draft);
                        }
                    }
                    // A form opened since is another one, and what it shows stays.
                    if this.presets.naming.as_ref().is_some_and(|f| f.name.entity_id() == form_id) {
                        if failed {
                            if let Some(form) = this.presets.naming.as_mut() {
                                (form.busy, form.error) = (false, error);
                            }
                        } else {
                            this.presets.naming = None;
                            (this.presets.picked, this.presets.open) = (next, None);
                        }
                    }
                } else if let Some(key) = key {
                    let typed = this.presets.drafts.get(&key).is_some_and(|d| what == "save" && d.now(cx) != d.sent);
                    if failed || typed {
                        if let Some(draft) = this.presets.drafts.get_mut(&key) {
                            (draft.busy, draft.error) = (false, error);
                            if let Some(p) = find(&key).filter(|_| !failed) {
                                draft.was = p.clone();
                            }
                        }
                    } else {
                        this.presets.drafts.remove(&key);
                    }
                }
                if !failed {
                    this.say(said, cx);
                }
                this.presets_read(list, cx);
            });
        })
        .detach();
        cx.notify();
    }

    /// The table, or the first preset's page with a row or a menu open, for a screenshot.
    pub fn stage_presets(&mut self, how: &str, window: &mut gpui::Window, cx: &mut Context<Self>) {
        self.read_presets(cx);
        if !matches!(how, "" | "new" | "empty")
            && let Some(first) = self.presets.list.first().map(Preset::key)
        {
            self.pick_preset(first, cx);
        }
        match how {
            "row" => self.presets.open = Some(1),
            "lead" => self.presets.open = Some(0),
            "new" => {
                self.presets.picked = None;
                self.start_naming(Naming::New, window, cx)
            }
            "model" => self.preset_menu(MODEL_MENU, (1, 0), window, cx),
            "effort" => self.preset_menu(EFFORT_MENU, (1, 0), window, cx),
            "agent" => self.preset_menu(AGENT_MENU, (0, 0), window, cx),
            "helper" => self.preset_menu(AGENT_MENU, (1, 0), window, cx),
            "cross" => self.preset_menu(CAN_MENU, (2, 0), window, cx),
            "can" => self.preset_menu(CAN_MENU, (3, 0), window, cx),
            "empty" => (self.presets.list, self.presets.picked) = (Vec::new(), None),
            _ => {}
        }
        cx.notify();
    }
}

/// Blocking: call it on the background executor.
fn read(projects: Vec<String>) -> Option<Vec<Preset>> {
    presets::parse(ask("__desktop-presets", "read", None, Some(Body::new(&json!({"projects": projects})))))
}
