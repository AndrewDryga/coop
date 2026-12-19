//! The quick switcher: cmd-k opens one filtered list of every project, fork, task and command tab,
//! and Return opens the one picked.
use std::hash::{Hash, Hasher};
use std::rc::Rc;
use std::sync::Arc;

use gpui::{AnyElement, Context, Focusable, FontWeight, IntoElement, Window, div, prelude::*, px};

use crate::controls::{menu_row, search_field};
use crate::model::*;
use crate::theme;
use crate::ui::{Console, Glyph, RAIL, Shell, agent_icon, icon};
use crate::views;

type Matches = (Vec<usize>, usize);

/// The menu's name in `Shell::run_menu`.
pub const MENU: &str = "switch";
/// What the switcher's filter field says while it is empty.
pub const PLACEHOLDER: &str = "Go to a project, fork or task";

/// The rows drawn at most. Past them a line counts the rest, and typing narrows the list.
pub const SHOWN: usize = 50;

#[derive(Clone)]
pub enum Pick {
    Project(String),
    Fork { project: String, name: String },
    Task { project: String, id: String },
    Console(Arc<Console>),
}

pub struct Entry {
    pub pick: Pick,
    pub name: String,
    pub note: String,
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
    found: std::cell::RefCell<Option<(String, Rc<Matches>)>>,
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

fn entry(pick: Pick, name: String, note: String, extra: &str, agent: String) -> Entry {
    let name_lc = name.to_lowercase();
    let hay = format!("{name_lc} {} {}", note.to_lowercase(), extra.to_lowercase());
    Entry { pick, name, note, name_lc, hay, agent }
}

/// Projects in the rail's order, then forks, command tabs, open tasks, backlog ideas, and the
/// archive newest first: the order rows of the same rank are listed in.
pub fn build(projects: &[Project], consoles: &[Arc<Console>]) -> Vec<Entry> {
    let mut out = Vec::new();
    for p in projects {
        let note = if p.worktree_of.is_empty() { "Project".to_string() } else { "Worktree".to_string() };
        // The folder's name, not its path: every project under ~/Projects/os would hold "os".
        let folder = std::path::Path::new(&p.path).file_name().map(|f| f.to_string_lossy().into_owned()).unwrap_or_default();
        out.push(entry(Pick::Project(p.name.clone()), p.name.clone(), note, &folder, String::new()));
    }
    for p in projects {
        for f in &p.forks {
            let pick = Pick::Fork { project: p.name.clone(), name: f.name.clone() };
            out.push(entry(pick, f.name.clone(), format!("Fork · {}", p.name), &f.branch, agent_of(&f.agent)));
        }
    }
    for c in consoles {
        out.push(entry(Pick::Console(c.clone()), c.label.clone(), "Command".into(), &c.title, String::new()));
    }
    let task = |p: &Project, t: &Task, note: &str| {
        let pick = Pick::Task { project: p.name.clone(), id: t.id.clone() };
        entry(pick, t.title.clone(), format!("{note} · {}", p.name), &t.id, String::new())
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

/// The entries that hold every word typed, best first and at most `SHOWN` of them, and how many
/// hold them in all. Only the rows drawn are sorted.
pub fn find(entries: &[Entry], typed: &str) -> Matches {
    let typed = typed.trim().to_lowercase();
    let words: Vec<&str> = typed.split_whitespace().collect();
    let first = words.first().copied().unwrap_or("");
    let mut hits: Vec<(u8, usize)> = entries
        .iter()
        .enumerate()
        .filter(|(_, e)| words.iter().all(|w| e.hay.contains(w)))
        .map(|(i, e)| (if typed.is_empty() { 0 } else { rank(e, &typed, first) }, i))
        .collect();
    let total = hits.len();
    if hits.len() > SHOWN {
        hits.select_nth_unstable(SHOWN - 1);
        hits.truncate(SHOWN);
    }
    hits.sort_unstable();
    (hits.into_iter().map(|(_, i)| i).collect(), total)
}

/// The switcher's entries for this frame: the ones kept, unless what they are made from changed.
fn index_for(shell: &Shell, w: &World) -> Rc<Index> {
    let key = Key::of(&w.projects, &shell.consoles);
    let mut kept = shell.switcher.borrow_mut();
    if let Some(index) = kept.as_ref().filter(|i| i.key.same(&key)) {
        return index.clone();
    }
    let made = Rc::new(Index { entries: build(&w.projects, &shell.consoles), key, found: Default::default() });
    *kept = Some(made.clone());
    made
}

/// The rows found for the text typed, worked out once per text.
fn found(index: &Index, typed: &str) -> Rc<Matches> {
    let mut kept = index.found.borrow_mut();
    if let Some((_, rows)) = kept.as_ref().filter(|(t, _)| t == typed) {
        return rows.clone();
    }
    let rows = Rc::new(find(&index.entries, typed));
    *kept = Some((typed.to_string(), rows.clone()));
    rows
}

/// The best row for what is typed, which Return in the filter opens.
pub fn first(shell: &Shell, w: &World, typed: &str) -> Option<Pick> {
    let index = index_for(shell, w);
    let rows = found(&index, typed);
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
    }
}

/// The switcher over the page: a filter field, the rows found, and a count of those not drawn.
pub fn render(shell: &Shell, w: &World, window: &Window, cx: &mut Context<Shell>) -> AnyElement {
    let index = index_for(shell, w);
    let typed = shell.menu_filter.read(cx).text();
    // Return in the filter opens the first row, so that row shows the highlight while it has focus.
    let filter_focused = shell.menu_filter.read(cx).focus_handle(cx).is_focused(window);
    let rows = found(&index, &typed);
    let (shown, total) = (&rows.0, rows.1);
    // Each row has its own focus handle, so the row Up or Down moved to can be scrolled into view.
    let scroll = shell.scroll("switch-rows");
    let handles = {
        let mut kept = shell.switch_rows.borrow_mut();
        while kept.0.len() < shown.len() {
            kept.0.push(cx.focus_handle().tab_index(0).tab_stop(true));
        }
        let at = kept.0.iter().take(shown.len()).position(|h| h.is_focused(window));
        if let Some(at) = at.filter(|_| at != kept.1) {
            scroll.handle.scroll_to_item(at);
        }
        kept.1 = at;
        kept.0.clone()
    };
    let line = |text: String| {
        div().h(px(26.)).px(px(theme::SPACE_8)).flex().flex_none().items_center().text_size(px(theme::TEXT_SM)).text_color(theme::muted()).child(text)
    };
    let card = crate::pieces::menu_card("menu-switch", theme::MENU_WIDE, cx)
        .relative()
        .max_h(px(460.))
        .child(search_field("menu-filter-clear", &shell.menu_filter, cx).mb(px(theme::SPACE_4)))
        .when(shown.is_empty(), |d| d.child(line("Nothing matches".into())));
    // The rows scroll under the filter field, which stays in view, and keep clear of the bar's strip.
    let list = div()
        .id("switch-rows")
        .min_h_0()
        .flex()
        .flex_col()
        .children(shown.iter().enumerate().map(|(n, &i)| {
            let e = &index.entries[i];
            let mark = match &e.pick {
                Pick::Project(_) => icon(Glyph::Folder, theme::ICON_SM, theme::muted()),
                Pick::Fork { .. } => agent_icon(&e.agent, RunKind::Fork, theme::ICON_SM, theme::muted()),
                Pick::Task { .. } => icon(if e.note.starts_with("Done") { Glyph::TaskDone } else { Glyph::Tasks }, theme::ICON_SM, theme::muted()),
                Pick::Console(_) => icon(Glyph::Console, theme::ICON_SM, theme::muted()),
            };
            let pick = e.pick.clone();
            menu_row(("switch", n), Some(mark.into_any_element()), e.name.clone(), Some(e.note.clone()), false)
                .when(n == 0 && filter_focused, |d| d.bg(theme::wash_control_hover()))
                .track_focus(&handles[n])
                .on_click(cx.listener(move |this, _, _, cx| open(this, pick.clone(), cx)))
        }))
        .when(total > shown.len(), |d| {
            d.child(line(format!("{} more. Type to narrow the list.", total - shown.len())).font_weight(FontWeight::MEDIUM))
        });
    let list = crate::pieces::menu_scrolled_with(list, &scroll);
    let card = card.child(list);
    div().absolute().top(px(64.)).left(px(RAIL)).right_0().flex().justify_center().child(card).into_any_element()
}

impl Shell {
    /// cmd-k: opens the quick switcher with its filter empty and focused, or closes it.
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
        find(entries, typed).0.into_iter().map(|i| entries[i].name.clone()).collect()
    }

    #[test]
    fn every_kind_is_listed_in_order_and_done_tasks_newest_first() {
        let entries = build(&projects(), &[]);
        assert_eq!(
            names(&entries, ""),
            ["atlas-api", "ledger", "search", "quota", "csv-export", "Add research notes", "Fix the quota search", "Search the archive"]
        );
    }

    #[test]
    fn a_name_that_starts_with_the_text_comes_first_then_a_word_then_anywhere() {
        let entries = build(&projects(), &[]);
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
    fn a_large_archive_draws_a_capped_page_of_the_best_rows_and_counts_the_rest() {
        let tasks: Vec<Task> =
            (0..5000).map(|i| task(&format!("2026-11-{:02}-t{i}", 1 + i % 28), &format!("Task number {i}"), TaskState::Done)).collect();
        let mut many = projects();
        many[1].tasks = tasks.into();
        let entries = build(&many, &[]);
        let (rows, total) = find(&entries, "");
        assert_eq!((rows.len(), total), (SHOWN, entries.len()));
        // The cap keeps the best: the projects still come first.
        assert_eq!(entries[rows[0]].name, "atlas-api");
        let (rows, total) = find(&entries, "number 4999");
        assert_eq!((rows.len(), total), (1, 1));
        let (rows, total) = find(&entries, "task");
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
