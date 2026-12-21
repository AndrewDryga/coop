//! The palette: cmd-p opens one filtered list of every command, project, fork, task and command
//! tab, and Return opens or runs the one picked. What belongs to the project in view comes before
//! the other projects', and a first character narrows the list to one kind: `#` tasks, `@`
//! projects and forks, `>` commands.
use std::hash::{Hash, Hasher};
use std::rc::Rc;
use std::sync::Arc;

use gpui::{AnyElement, Context, Focusable, FontWeight, IntoElement, Window, div, prelude::*, px};

use crate::controls::menu_row;
use crate::model::*;
use crate::theme::{self, Typeset};
use crate::ui::{Console, Glyph, Shell, agent_icon, icon};
use crate::views;

type Matches = (Vec<usize>, usize);

/// The menu's name in `Shell::run_menu`.
pub const MENU: &str = "switch";
/// What the switcher's filter field says while it is empty.
pub const PLACEHOLDER: &str = "Go to a task, project or fork, or run a command";

/// The rows drawn at most. Past them a line counts the rest, and typing narrows the list.
pub const SHOWN: usize = 50;

#[derive(Clone)]
pub enum Pick {
    Project(String),
    Fork { project: String, name: String },
    Task { project: String, id: String },
    Console(Arc<Console>),
    /// A command, by its place in `main::palette_commands`.
    Command(usize),
}

pub struct Entry {
    pub pick: Pick,
    pub name: String,
    /// What it is: "Project", "Fork", "Command", or a task's state.
    pub note: String,
    /// The project a fork or a task belongs to. Empty for the rest.
    pub project: String,
    /// The name in lower case, for ranking.
    name_lc: String,
    /// Everything a person may type to find it, in lower case.
    hay: String,
    /// A fork's agent, for its mark.
    agent: String,
}

/// Every item the switcher can open, made once while what it lists is unchanged, and the rows
/// found for the last text typed.
pub struct Index {
    key: Key,
    pub entries: Vec<Entry>,
    commands: Vec<(&'static str, Box<dyn gpui::Action>)>,
    found: std::cell::RefCell<Option<(String, Scope, Rc<Matches>)>>,
}

/// What the entries are made from: each project's task lists (shared until one changes), a hash of
/// the names, and the command tabs.
struct Key {
    lists: Vec<(TaskList, TaskList)>,
    names: u64,
    consoles: Vec<usize>,
}

impl Key {
    fn of(projects: &[Project], consoles: &[Arc<Console>]) -> Key {
        let mut h = std::collections::hash_map::DefaultHasher::new();
        for p in projects {
            (&p.name, &p.path, &p.worktree_of).hash(&mut h);
            for f in &p.forks {
                (&f.name, &f.agent, &f.branch).hash(&mut h);
            }
        }
        for c in consoles {
            (&c.label, &c.title).hash(&mut h);
        }
        Key {
            lists: projects.iter().map(|p| (p.tasks.clone(), p.backlog.clone())).collect(),
            names: h.finish(),
            consoles: consoles.iter().map(|c| Arc::as_ptr(c) as usize).collect(),
        }
    }

    fn same(&self, other: &Key) -> bool {
        self.names == other.names
            && self.consoles == other.consoles
            && self.lists.len() == other.lists.len()
            && self.lists.iter().zip(&other.lists).all(|(a, b)| a.0.same(&b.0) && a.1.same(&b.1))
    }
}

fn entry(pick: Pick, name: String, note: &str, project: &str, extra: &str, agent: String) -> Entry {
    let name_lc = name.to_lowercase();
    let hay = format!("{name_lc} {} {} {}", note.to_lowercase(), project.to_lowercase(), extra.to_lowercase());
    Entry { pick, name, note: note.to_string(), project: project.to_string(), name_lc, hay, agent }
}

/// The kinds a first character narrows the list to.
#[derive(Clone, Copy, PartialEq)]
enum Only {
    Tasks,
    Places,
    Commands,
}

/// The kind the first character asks for, and the text after it.
fn narrowed(typed: &str) -> (Option<Only>, &str) {
    let typed = typed.trim_start();
    match typed.chars().next() {
        Some('#') => (Some(Only::Tasks), &typed[1..]),
        Some('@') => (Some(Only::Places), &typed[1..]),
        Some('>') => (Some(Only::Commands), &typed[1..]),
        _ => (None, typed),
    }
}

impl Entry {
    fn is(&self, only: Only) -> bool {
        match (&self.pick, only) {
            (Pick::Task { .. }, Only::Tasks) => true,
            (Pick::Project(_) | Pick::Fork { .. }, Only::Places) => true,
            (Pick::Command(_) | Pick::Console(_), Only::Commands) => true,
            _ => false,
        }
    }

    /// A fork or a task of a project that is not the one in view. `mine` is false for every
    /// project while all projects are in view, so nothing is another project's then.
    fn elsewhere(&self, scope: &Scope) -> bool {
        !self.project.is_empty() && scope.project.is_some() && !scope.has_project(&self.project)
    }
}

/// Commands, then projects in the rail's order, forks, command tabs, open tasks, backlog ideas,
/// and the archive newest first: the order rows of the same rank are listed in.
pub fn build(projects: &[Project], consoles: &[Arc<Console>], commands: &[&str]) -> Vec<Entry> {
    let mut out = Vec::new();
    for (i, label) in commands.iter().enumerate() {
        out.push(entry(Pick::Command(i), label.to_string(), "Command", "", "", String::new()));
    }
    for p in projects {
        let note = if p.worktree_of.is_empty() { "Project" } else { "Worktree" };
        // The folder's name, not its path: every project under ~/Projects/os would hold "os".
        let folder = std::path::Path::new(&p.path).file_name().map(|f| f.to_string_lossy().into_owned()).unwrap_or_default();
        out.push(entry(Pick::Project(p.name.clone()), p.name.clone(), note, "", &folder, String::new()));
    }
    for p in projects {
        for f in &p.forks {
            let pick = Pick::Fork { project: p.name.clone(), name: f.name.clone() };
            out.push(entry(pick, f.name.clone(), "Fork", &p.name, &f.branch, agent_of(&f.agent)));
        }
    }
    for c in consoles {
        out.push(entry(Pick::Console(c.clone()), c.label.clone(), "Command tab", "", &c.title, String::new()));
    }
    let task = |p: &Project, t: &Task, note: &str| {
        let pick = Pick::Task { project: p.name.clone(), id: t.id.clone() };
        entry(pick, t.title.clone(), note, &p.name, &t.id, String::new())
    };
    for p in projects {
        out.extend(p.tasks.iter().filter(|t| t.state != TaskState::Done).map(|t| task(p, t, t.state.label())));
    }
    for p in projects {
        out.extend(p.backlog.iter().map(|t| task(p, t, "Backlog")));
    }
    let mut done: Vec<(&Project, &Task)> =
        projects.iter().flat_map(|p| p.tasks.iter().filter(|t| t.state == TaskState::Done).map(move |t| (p, t))).collect();
    // Ids start with the day a task was filed.
    done.sort_by(|a, b| task_target(&b.1.id).1.cmp(task_target(&a.1.id).1));
    out.extend(done.into_iter().map(|(p, t)| task(p, t, "Done")));
    out
}

/// How well an entry's name meets what was typed: 0 when it starts with it, 1 when a word in it
/// starts with the first word typed, 2 when it holds the text, 3 when only its note or id does.
fn rank(e: &Entry, typed: &str, first: &str) -> u8 {
    if e.name_lc.starts_with(typed) {
        0
    } else if e.name_lc.split(|c: char| !c.is_alphanumeric()).any(|w| w.starts_with(first)) {
        1
    } else if e.name_lc.contains(typed) {
        2
    } else {
        3
    }
}

/// The entries of the kind asked for that hold every word typed, at most `SHOWN` of them, and how
/// many hold them in all. The project in view's come before the other projects', and the best
/// match first within each. Only the rows drawn are sorted.
pub fn find(entries: &[Entry], typed: &str, scope: &Scope) -> Matches {
    let (only, typed) = narrowed(typed);
    let typed = typed.trim().to_lowercase();
    let words: Vec<&str> = typed.split_whitespace().collect();
    let first = words.first().copied().unwrap_or("");
    let mut hits: Vec<(bool, u8, usize)> = entries
        .iter()
        .enumerate()
        .filter(|(_, e)| only.is_none_or(|only| e.is(only)) && words.iter().all(|w| e.hay.contains(w)))
        .map(|(i, e)| (e.elsewhere(scope), if typed.is_empty() { 0 } else { rank(e, &typed, first) }, i))
        .collect();
    let total = hits.len();
    if hits.len() > SHOWN {
        hits.select_nth_unstable(SHOWN - 1);
        hits.truncate(SHOWN);
    }
    hits.sort_unstable();
    (hits.into_iter().map(|(_, _, i)| i).collect(), total)
}

/// The switcher's entries for this frame: the ones kept, unless what they are made from changed.
fn index_for(shell: &Shell, w: &World) -> Rc<Index> {
    let key = Key::of(&w.projects, &shell.consoles);
    let mut kept = shell.switcher.borrow_mut();
    if let Some(index) = kept.as_ref().filter(|i| i.key.same(&key)) {
        return index.clone();
    }
    let commands = crate::palette_commands();
    let labels: Vec<&str> = commands.iter().map(|c| c.0).collect();
    let made = Rc::new(Index { entries: build(&w.projects, &shell.consoles, &labels), commands, key, found: Default::default() });
    *kept = Some(made.clone());
    made
}

/// The rows found for the text typed, worked out once per text.
fn found(index: &Index, typed: &str, scope: &Scope) -> Rc<Matches> {
    let mut kept = index.found.borrow_mut();
    if let Some((_, _, rows)) = kept.as_ref().filter(|(t, s, _)| t == typed && s == scope) {
        return rows.clone();
    }
    let rows = Rc::new(find(&index.entries, typed, scope));
    *kept = Some((typed.to_string(), scope.clone(), rows.clone()));
    rows
}

/// The best row for what is typed, which Return in the filter opens.
pub fn first(shell: &Shell, w: &World, typed: &str) -> Option<Pick> {
    let index = index_for(shell, w);
    let rows = found(&index, typed, &shell.scope);
    rows.0.first().map(|&i| index.entries[i].pick.clone())
}

/// Opens what was picked and closes the switcher.
pub fn open(shell: &mut Shell, pick: Pick, cx: &mut Context<Shell>) {
    shell.shut_run_menu(cx);
    match pick {
        Pick::Project(name) => shell.set_scope(Some(name), None, cx),
        Pick::Fork { project, name } => {
            // The Review page lists only the projects in scope.
            if !shell.scope.has_project(&project) || shell.scope.run.is_some() {
                shell.set_scope(Some(project.clone()), None, cx);
            }
            shell.open_fork(&project, &name, cx);
        }
        Pick::Task { project, id } => shell.open_task(&project, &id, cx),
        Pick::Console(console) => shell.show_console(console, cx),
        Pick::Command(at) => {
            // The action's own handler reaches the window, which this call still holds: run it after.
            if let Some((_, action)) = crate::palette_commands().into_iter().nth(at) {
                cx.defer(move |cx| cx.dispatch_action(&*action));
            }
        }
    }
}

/// The palette over the page: a large field, the rows found with what each is on the right, a
/// heading where the other projects' rows begin, and a line of the keys that narrow the list.
pub fn render(shell: &Shell, w: &World, window: &Window, cx: &mut Context<Shell>) -> AnyElement {
    let index = index_for(shell, w);
    let typed = shell.menu_filter.read(cx).text();
    // Return in the filter opens the first row, so that row shows the highlight while it has focus.
    let filter_focused = shell.menu_filter.read(cx).focus_handle(cx).is_focused(window);
    let rows = found(&index, &typed, &shell.scope);
    let (shown, total) = (&rows.0, rows.1);
    // Where the other projects' rows begin: a heading stands before that row.
    let split = shown.iter().position(|&i| index.entries[i].elsewhere(&shell.scope)).filter(|at| *at > 0);
    // Each row has its own focus handle, so the row Up or Down moved to can be scrolled into view.
    let scroll = shell.scroll("switch-rows");
    let handles = {
        let mut kept = shell.switch_rows.borrow_mut();
        while kept.0.len() < shown.len() {
            kept.0.push(cx.focus_handle().tab_index(0).tab_stop(true));
        }
        let at = kept.0.iter().take(shown.len()).position(|h| h.is_focused(window));
        if let Some(at) = at.filter(|_| at != kept.1) {
            // The heading is a child of the list too.
            scroll.handle.scroll_to_item(at + usize::from(split.is_some_and(|s| at >= s)));
        }
        kept.1 = at;
        kept.0.clone()
    };
    let line = |text: String| {
        div().h(px(26.)).px(px(theme::SPACE_8)).flex().flex_none().items_center().type_sm().text_color(theme::muted()).child(text)
    };
    let field = &shell.menu_filter;
    let input = div()
        .h(px(44.))
        .px(px(theme::SPACE_12))
        .mb(px(theme::SPACE_6))
        .flex()
        .flex_none()
        .items_center()
        .gap(px(theme::SPACE_8))
        .rounded(px(theme::RADIUS_8))
        .bg(theme::wash_hover())
        .border_1()
        .map(|d| crate::input::framed(d, field, theme::ring()))
        .type_lg()
        .child(icon(Glyph::Search, theme::ICON_MD, theme::muted()))
        .child(div().flex_1().min_w_0().child(field.clone()));
    let card = crate::pieces::menu_card("menu-switch", PALETTE_WIDTH, cx)
        .relative()
        .max_h(px(560.))
        .child(input)
        .when(shown.is_empty(), |d| d.child(line("Nothing matches".into())));
    let keymap = cx.key_bindings();
    let keymap = keymap.borrow();
    let narrowed_to_one = shell.scope.project.is_some();
    let mut items: Vec<AnyElement> = Vec::new();
    for (n, &i) in shown.iter().enumerate() {
        if split == Some(n) {
            items.push(line("Other projects".into()).mt(px(theme::SPACE_4)).font_weight(FontWeight::MEDIUM).into_any_element());
        }
        let e = &index.entries[i];
        let mark = match &e.pick {
            Pick::Project(_) => icon(Glyph::Folder, theme::ICON_SM, theme::muted()),
            Pick::Fork { .. } => agent_icon(&e.agent, RunKind::Fork, theme::ICON_SM, theme::muted()),
            Pick::Task { .. } => icon(if e.note.starts_with("Done") { Glyph::TaskDone } else { Glyph::Tasks }, theme::ICON_SM, theme::muted()),
            Pick::Console(_) => icon(Glyph::Console, theme::ICON_SM, theme::muted()),
            Pick::Command(_) => icon(Glyph::Right, theme::ICON_SM, theme::muted()),
        };
        // The project is named only where it tells rows apart: on another project's row, and on
        // every row while all projects are in view.
        let note = match &e.pick {
            Pick::Command(_) => String::new(),
            _ if e.project.is_empty() || (narrowed_to_one && !e.elsewhere(&shell.scope)) => e.note.clone(),
            _ => format!("{} · {}", e.note, e.project),
        };
        let key = match &e.pick {
            Pick::Command(at) => index.commands.get(*at).and_then(|(_, action)| crate::ui::shortcuts::shown_key(&keymap, &**action)),
            _ => None,
        };
        let pick = e.pick.clone();
        items.push(
            menu_row(("switch", n), Some(mark.into_any_element()), e.name.clone(), None, false)
                .h(px(theme::HEIGHT_REGULAR + 4.))
                .when(n == 0 && filter_focused, |d| d.bg(theme::wash_control_hover()))
                .when(!note.is_empty(), |d| d.child(div().flex_none().pl(px(theme::SPACE_12)).type_sm().text_color(theme::muted()).child(note)))
                .when_some(key, |d, key| d.child(crate::pieces::keycap(key, theme::muted())))
                .track_focus(&handles[n])
                .on_click(cx.listener(move |this, _, _, cx| open(this, pick.clone(), cx)))
                .into_any_element(),
        );
    }
    drop(keymap);
    // The rows scroll under the filter field, which stays in view, and keep clear of the bar's strip.
    let list = div().id("switch-rows").min_h_0().flex().flex_col().children(items).when(total > shown.len(), |d| {
        d.child(line(format!("{} more. Type to narrow the list.", total - shown.len())).font_weight(FontWeight::MEDIUM))
    });
    let list = crate::pieces::menu_scrolled_with(list, &scroll);
    let hint = |key: &'static str, says: &'static str| {
        div().flex().flex_none().items_center().gap(px(theme::SPACE_6)).child(crate::pieces::keycap(key, theme::muted())).child(says)
    };
    let foot = div()
        .mt(px(theme::SPACE_6))
        .pt(px(theme::SPACE_8))
        .pb(px(theme::SPACE_2))
        .px(px(theme::SPACE_8))
        .flex()
        .flex_none()
        .items_center()
        .gap(px(theme::SPACE_16))
        .border_t_1()
        .border_color(theme::rule())
        .type_sm()
        .text_color(theme::muted())
        .child(hint("#", "Tasks"))
        .child(hint("@", "Projects and forks"))
        .child(hint(">", "Commands"))
        .child(div().flex_1())
        .child(hint("↑↓", "Move"))
        .child(hint("↵", "Open"));
    let card = card.child(list).child(foot);
    div().absolute().top(px(88.)).left_0().right_0().flex().justify_center().child(card).into_any_element()
}

/// How wide the palette is: room for a task's whole title beside what it is.
const PALETTE_WIDTH: f32 = 720.;

impl Shell {
    /// cmd-p: opens the palette with its filter empty and focused, or closes it.
    pub fn toggle_switcher(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        if self.lightbox.is_none() && self.setup.is_none() && self.sheet.is_none() && !self.is_bare() {
            // A key is not a click outside the menu that just closed it: it always toggles.
            self.run_menu_shut = ("", 0.);
            self.toggle_filter_menu(views::switcher::MENU, window, cx);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn task(id: &str, title: &str, state: TaskState) -> Task {
        Task {
            id: id.into(),
            title: title.into(),
            state,
            path: format!("/q/{id}"),
            done: 0,
            total: 0,
            waits: None,
            needs_answer: false,
            worker: None,
            docs: None,
            fork: None,
            phase: String::new(),
            subtasks: Vec::new(),
            more: TaskMore::default(),
        }
    }

    fn projects() -> Vec<Project> {
        let fork = |name: &str| Fork { name: name.into(), agent: "codex".into(), ..Default::default() };
        vec![
            Project {
                name: "atlas-api".into(),
                forks: vec![fork("search"), fork("quota")],
                tasks: vec![
                    task("2026-12-01-a", "Search the archive", TaskState::Done),
                    task("2026-12-03-b", "Add research notes", TaskState::Todo),
                    task("2026-12-02-c", "Fix the quota search", TaskState::Done),
                ]
                .into(),
                ..Default::default()
            },
            Project { name: "ledger".into(), forks: vec![fork("csv-export")], ..Default::default() },
        ]
    }

    fn names(entries: &[Entry], typed: &str) -> Vec<String> {
        find(entries, typed, &Scope::default()).0.into_iter().map(|i| entries[i].name.clone()).collect()
    }

    #[test]
    fn every_kind_is_listed_in_order_and_done_tasks_newest_first() {
        let entries = build(&projects(), &[], &[]);
        assert_eq!(
            names(&entries, ""),
            ["atlas-api", "ledger", "search", "quota", "csv-export", "Add research notes", "Fix the quota search", "Search the archive"]
        );
    }

    #[test]
    fn a_name_that_starts_with_the_text_comes_first_then_a_word_then_anywhere() {
        let entries = build(&projects(), &[], &[]);
        // "search" starts the fork's name and a done task's; it starts a word in "Fix the quota search";
        // "research" only holds it.
        assert_eq!(names(&entries, "sea"), ["search", "Search the archive", "Fix the quota search", "Add research notes"]);
        // Every word must be there, in the name, the note or the id.
        assert_eq!(names(&entries, "quota done"), ["Fix the quota search"]);
        assert_eq!(names(&entries, "LEDGER"), ["ledger", "csv-export"]);
        assert_eq!(names(&entries, "2026-12-03"), ["Add research notes"]);
        assert!(names(&entries, "nothing like it").is_empty());
    }

    #[test]
    fn the_project_in_view_comes_first_and_a_first_character_narrows_to_one_kind() {
        let entries = build(&projects(), &[], &["New task", "Go to Tasks"]);
        let names_in = |typed: &str, scope: &Scope| -> Vec<String> { find(&entries, typed, scope).0.into_iter().map(|i| entries[i].name.clone()).collect() };
        let ledger = Scope { project: Some("ledger".into()), ..Default::default() };
        let all = Scope::default();
        // In ledger, its fork comes before atlas-api's; with all projects in view the list's order holds.
        assert_eq!(names_in("fork", &ledger), ["csv-export", "search", "quota"]);
        assert_eq!(names_in("fork", &all), ["search", "quota", "csv-export"]);
        // Another project's rows are still found, best match first.
        assert_eq!(names_in("search", &ledger), ["search", "Search the archive", "Fix the quota search", "Add research notes"]);
        assert_eq!(names_in("#", &all), ["Add research notes", "Fix the quota search", "Search the archive"]);
        assert_eq!(names_in("# quota", &all), ["Fix the quota search"]);
        assert_eq!(names_in("@", &all), ["atlas-api", "ledger", "search", "quota", "csv-export"]);
        assert_eq!(names_in(">", &all), ["New task", "Go to Tasks"]);
        assert_eq!(names_in("> tasks", &all), ["Go to Tasks"]);
        // Without a first character every kind is found, commands first among equals.
        assert_eq!(names_in("task", &all), ["New task", "Go to Tasks"]);
    }

    #[test]
    fn a_large_archive_draws_a_capped_page_of_the_best_rows_and_counts_the_rest() {
        let tasks: Vec<Task> =
            (0..5000).map(|i| task(&format!("2026-11-{:02}-t{i}", 1 + i % 28), &format!("Task number {i}"), TaskState::Done)).collect();
        let mut many = projects();
        many[1].tasks = tasks.into();
        let entries = build(&many, &[], &[]);
        let (rows, total) = find(&entries, "", &Scope::default());
        assert_eq!((rows.len(), total), (SHOWN, entries.len()));
        // The cap keeps the best: the projects still come first.
        assert_eq!(entries[rows[0]].name, "atlas-api");
        let (rows, total) = find(&entries, "number 4999", &Scope::default());
        assert_eq!((rows.len(), total), (1, 1));
        let (rows, total) = find(&entries, "task", &Scope::default());
        assert_eq!((rows.len(), total), (SHOWN, 5000));
        assert!(rows.windows(2).all(|w| w[0] < w[1]), "rows of one rank keep the list's order");
    }

    #[test]
    fn the_index_is_kept_until_a_list_or_a_name_changes() {
        let mut ps = projects();
        let key = Key::of(&ps, &[]);
        assert!(key.same(&Key::of(&ps, &[])));
        ps[0].forks.push(Fork { name: "new".into(), ..Default::default() });
        assert!(!key.same(&Key::of(&ps, &[])));
        let key = Key::of(&ps, &[]);
        ps[1].tasks = vec![task("2026-12-09-z", "New", TaskState::Todo)].into();
        assert!(!key.same(&Key::of(&ps, &[])));
    }
}
