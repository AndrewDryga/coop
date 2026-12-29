use gpui::{AnyElement, Context, FontWeight, IntoElement, SharedString, div, prelude::*, px};

use crate::model::*;
use crate::theme;
use crate::ui::*;

pub(super) const EMPTY_TITLE: &str = "Nothing waits for you";

/// The kinds in the order the page lists them: what holds a running agent back first, then what
/// holds queued work back, then finished work that waits to land.
pub const KINDS: [(NeedKind, &str); 11] = [
    // A full disk stops every agent at once.
    (NeedKind::Disk, "Disk space"),
    (NeedKind::Build, "Box builds"),
    (NeedKind::Files, "Service files"),
    (NeedKind::Approval, "Approvals"),
    (NeedKind::Secret, "Secrets"),
    (NeedKind::SignIn, "Sign-ins"),
    (NeedKind::Decision, "Decisions"),
    (NeedKind::Host, "Outside a box"),
    (NeedKind::Reply, "Replies"),
    (NeedKind::Review, "Reviews"),
    (NeedKind::Unsigned, "Not pushed"),
];

struct Group<'a> {
    key: String,
    family: &'static str,
    items: Vec<(usize, &'a Need)>,
}

// Group only after applying the scope and kind filters. Each original request
// keeps its own route (including the exact fork, host or question).
/// From this many projects on, their box builds are one row.
const MANY_BUILDS: usize = 3;
const ALL_BUILDS: &str = "all-builds";

fn groups<'a>(needs: &[&'a Need]) -> Vec<Group<'a>> {
    let mut groups: Vec<Group<'a>> = Vec::new();
    // The same request from many projects is one row to open, not a page of them. A project whose
    // setup also lacks files keeps its own row.
    let mut setup = std::collections::HashMap::new();
    for &n in needs.iter().filter(|n| matches!(n.kind, NeedKind::Build | NeedKind::Files)) {
        let first = setup.entry(n.project.as_str()).or_insert(Some(n));
        if first.is_some_and(|other| !std::ptr::eq(n, other)) {
            *first = None;
        }
    }
    let builds_only = |n: &Need| n.kind == NeedKind::Build && setup[n.project.as_str()].is_some();
    let many_builds = needs.iter().filter(|n| builds_only(n)).count() >= MANY_BUILDS;
    let mut indices = std::collections::HashMap::new();
    for (i, &n) in needs.iter().enumerate() {
        let family = match n.kind {
            NeedKind::Approval if n.argv.iter().any(|a| a == crate::approve::FILES_FLAG) => "File access",
            NeedKind::Approval if n.title == crate::model::HOST_FILES_WAIT => "Proposed files",
            NeedKind::Approval if n.title == crate::model::HIDDEN_FILES_WAIT => crate::model::HIDDEN_FILES,
            NeedKind::Approval => "Network access",
            NeedKind::Build | NeedKind::Files => "Box setup",
            NeedKind::Host => "Outside a box",
            NeedKind::Decision if n.task.is_some() => "Decisions",
            _ => "",
        };
        let task = if n.kind == NeedKind::Decision { n.task.as_deref() } else { None };
        let key = if many_builds && builds_only(n) { ALL_BUILDS.to_string() } else if family.is_empty() { format!("single-{i}") } else { format!("{family}-{:?}", (&n.project, task)) };
        let at = *indices.entry(key.clone()).or_insert_with(|| {
            groups.push(Group { key, family, items: Vec::new() });
            groups.len() - 1
        });
        groups[at].items.push((i, n));
    }
    groups
}

// Only rendered rows need task details. Counts in the rail and filter
// chips depend on the grouping alone.
fn affected_tasks<'a>(w: &'a World, group: &Group) -> Vec<&'a Task> {
    let first = group.items[0].1;
    let Some(project) = w.project(&first.project) else { return Vec::new() };
    // Its rows are of many projects; each one's tasks are in that project.
    if group.key == ALL_BUILDS
        || group.family.is_empty()
        || (group.items.len() == 1 && matches!(first.kind, NeedKind::Decision | NeedKind::Host | NeedKind::Files))
    {
        return Vec::new();
    }
    let has = |kind| group.items.iter().any(|(_, n)| n.kind == kind);
    let network = has(NeedKind::Approval);
    let build = has(NeedKind::Build);
    let ids: std::collections::HashSet<_> = group.items.iter().filter_map(|(_, n)| n.task.as_deref()).collect();
    // Never count the whole project queue. A need names its own task; project-wide causes
    // use the task's own reported stop reason.
    project
        .tasks
        .iter()
        .filter(|t| {
            t.state != TaskState::Done
                && (ids.contains(t.id.as_str())
                    || t.more.standing.as_ref().is_some_and(|s| {
                        s.section == "stopped"
                            && match s.reason.as_str() {
                                "network_not_approved" => network,
                                "build_needed" | "build_refused" => build,
                                _ => false,
                            }
                    }))
        })
        .collect()
}

/// How many rows Needs you lists for these needs: every count of needs is in rows.
pub fn row_count(needs: &[&Need]) -> usize {
    groups(needs).len()
}

/// The rows a project has on this page, counted by kind in the page's own order, and the same in
/// words: "2 questions · 1 approval".
pub fn kind_counts(needs: &[&Need]) -> (Vec<(NeedKind, usize)>, String) {
    let groups = groups(needs);
    let counts: Vec<(NeedKind, usize)> = KINDS
        .iter()
        .map(|(kind, _)| (*kind, groups.iter().filter(|g| g.items[0].1.kind == *kind).count()))
        .filter(|(_, n)| *n > 0)
        .collect();
    let words = counts.iter().map(|(kind, n)| format!("{n} {}", kind_words(*kind, *n))).collect::<Vec<_>>().join(" · ");
    (counts, words)
}

/// What a group of `n` needs of one kind is called in its title.
fn kind_words(kind: NeedKind, n: usize) -> &'static str {
    let one = n == 1;
    match kind {
        NeedKind::Decision => if one { "question" } else { "questions" },
        NeedKind::Approval => if one { "approval" } else { "approvals" },
        NeedKind::Build => if one { "box build" } else { "box builds" },
        NeedKind::Files => if one { "missing service file" } else { "missing service files" },
        NeedKind::Host => if one { "task outside a box" } else { "tasks outside a box" },
        NeedKind::SignIn => if one { "sign-in" } else { "sign-ins" },
        NeedKind::Reply => if one { "reply" } else { "replies" },
        NeedKind::Review => if one { "review" } else { "reviews" },
        NeedKind::Unsigned => if one { "branch to push" } else { "branches to push" },
        NeedKind::Disk => "low disk space",
        NeedKind::Secret => if one { "secret to save" } else { "secrets to save" },
    }
}

/// A group's title: how many of what, and the task or project they are from. The project is left
/// out when it is the one chosen, as Review and the Tasks cards leave it out; a worktree keeps its name.
fn group_title(w: &World, scope: &Scope, group: &Group) -> String {
    let first = group.items[0].1;
    let kind = first.kind;
    if group.key == ALL_BUILDS {
        return format!("{} project boxes need a build", group.items.len());
    }
    // Each kind with its own count, in the order the kinds first appear: a mixed group of one
    // family reads "1 box build and 1 missing service file", never a total that names only the plurals.
    let mut counts: Vec<(NeedKind, usize)> = Vec::new();
    for (_, x) in &group.items {
        match counts.iter_mut().find(|(k, _)| *k == x.kind) {
            Some((_, c)) => *c += 1,
            None => counts.push((x.kind, 1)),
        }
    }
    let words = counts.iter().map(|(k, c)| format!("{c} {}", kind_words(*k, *c))).collect::<Vec<_>>().join(" and ");
    let task = first.task.as_deref().filter(|_| kind == NeedKind::Decision).and_then(|id| {
        w.project(&first.project).and_then(|p| p.tasks.iter().find(|t| t.id == id)).map(|t| t.title.clone())
    });
    match task {
        Some(title) => format!("{words} from {title}"),
        None => match super::review::shown_label(w, scope, first.project.clone()) {
            Some(project) => format!("{words} in {project}"),
            None => words,
        },
    }
}

/// The need Up or Down chose: lit, and brought into view as it is chosen.
fn chosen_row(shell: &Shell, row: gpui::Stateful<gpui::Div>) -> gpui::Stateful<gpui::Div> {
    crate::controls::probe(row.bg(theme::raised()).child(shell.reveal_stepped("needs")), || "chosen need")
}

/// The rows of a sorted list of needs, each group as one row the person opens. `limit` is how many
/// rows the list starts with: a group counts as one.
pub fn rows(shell: &Shell, w: &World, needs: &[&Need], limit: usize, cx: &mut Context<Shell>) -> Vec<AnyElement> {
    let mut rows = Vec::new();
    // Only the first action drawn is filled.
    let mut lead = true;
    // On its own page a need is chosen with Up and Down, and opened with Return.
    let chosen = |n: &Need| {
        let key = need_key(n);
        let on = shell.page == Page::Needs && shell.need_cursor.as_ref() == Some(&key);
        // On its page the list is one Tab stop, and a row's buttons are stops on the chosen row
        // only. Elsewhere the needs are not a list the arrows move in.
        let mark = if shell.page == Page::Needs { shell.step_row(ListStep::Need(key), "", 0) } else { crate::controls::RowMark::new(false, true) };
        (on, mark)
    };
    for group in groups(needs).into_iter().take(limit) {
        let (ix, first) = group.items[0];
        let (on, mark) = chosen(first);
        let many = group.items.len() > 1;
        let tasks = affected_tasks(w, &group);
        let affected = tasks.len();
        let explain = affected > 0 && (many || matches!(first.kind, NeedKind::Build | NeedKind::Approval));
        let key = group.key.clone();
        let expanded = shell.open_needs.contains(&key);
        let affected_text = format!("{affected} {} affected", if affected == 1 { "task" } else { "tasks" });
        if many {
            // The group's row is a need row: the kind's icon, what it holds, the oldest time, and
            // the first need's button.
            let across = group.key == ALL_BUILDS;
            let head = Need {
                title: group_title(w, &shell.scope, &group),
                detail: if explain { affected_text.clone() } else { group.family.to_string() },
                since: group.items.iter().filter_map(|(_, x)| x.since).min(),
                ..first.clone()
            };
            let head = if across {
                let names = group.items.iter().map(|(_, x)| x.project.as_str()).collect::<Vec<_>>().join(", ");
                Need { project: String::new(), detail: names, action: "", argv: Vec::new(), ..head }
            } else {
                head
            };
            let unread = group.items.iter().filter(|(_, x)| shell.need_unread(x)).map(|(_, x)| need_key(x)).collect();
            let row = need_row_in(shell, w, ix, &head, true, !across && std::mem::take(&mut lead), Some((key.clone(), expanded, unread)), cx);
            rows.push(crate::controls::ring_row(row.when(on, |d| chosen_row(shell, d)), &mark).into_any_element());
        } else {
            rows.push(
                crate::controls::ring_row(need_row(shell, w, ix, first, true, std::mem::take(&mut lead), cx).when(on, |d| chosen_row(shell, d)), &mark)
                    .into_any_element(),
            );
            if !explain {
                continue;
            }
            let summary = tasks.iter().map(|t| t.title.as_str()).take(3).collect::<Vec<_>>().join(" · ");
            rows.push(
                action(SharedString::from(format!("needs-{key}")))
                    .flex_none()
                    .pl(px(60.))
                    .pr(px(theme::SPACE_16))
                    .py(px(theme::SPACE_8))
                    .flex()
                    .items_center()
                    .gap(px(theme::SPACE_8))
                    .hover(|s| s.bg(theme::wash_hover()))
                    .child(icon(if expanded { Glyph::OpensBelow } else { Glyph::Right }, theme::ICON_SM, theme::muted()))
                    .child(div().min_w_0().type_base().font_weight(FontWeight::MEDIUM).text_color(theme::body()).clipped(affected_text))
                    .when(!summary.is_empty() && !expanded, |d| {
                        d.child(div().flex_1().min_w_0().type_sm().text_color(theme::muted()).clipped(summary))
                    })
                    .on_click(cx.listener(move |this, _, _, cx| {
                        if !this.open_needs.remove(&key) {
                            this.open_needs.insert(key.clone());
                        }
                        cx.notify();
                    }))
                    .into_any_element(),
            );
        }
        if expanded {
            // The tasks a group holds back, unless its title already names the one task.
            let named = many && first.kind == NeedKind::Decision;
            for (index, task) in tasks.iter().enumerate().filter(|_| !named) {
                let (project, id) = (first.project.clone(), task.id.clone());
                rows.push(
                    action(SharedString::from(format!("needs-task-{ix}-{index}")))
                        .flex_none()
                        .pl(px(60.))
                        .pr(px(theme::SPACE_16))
                        .py(px(theme::SPACE_6))
                        .type_base()
                        .text_color(theme::cyan())
                        .hover(|s| s.bg(theme::wash_hover()))
                        .clipped(task.title.clone())
                        .on_click(cx.listener(move |this, _, _, cx| this.open_task(&project, &id, cx)))
                        .into_any_element(),
                );
            }
            if many {
                // Members sit under the group's row, indented past its icon.
                // The first one is the group's own row. The indent is a need row's
                // 32-point mark and its gap, so a member's mark sits under the title.
                for (k, (id, n)) in group.items.into_iter().enumerate() {
                    let (on, mark) = if k > 0 { chosen(n) } else { (false, crate::controls::RowMark::new(false, on)) };
                    let row = crate::controls::ring_row(need_row(shell, w, id, n, true, std::mem::take(&mut lead), cx).when(on, |d| chosen_row(shell, d)), &mark);
                    rows.push(div().flex_none().pl(px(theme::HEIGHT_LARGE + theme::SPACE_12)).child(row).into_any_element());
                }
            }
        }
    }
    rows
}

/// The needs in scope in the page's order, which cmd-shift-n and the Overview follow too.
pub fn in_order<'a>(w: &'a World, scope: &'a Scope) -> Vec<&'a Need> {
    let rank = |kind: NeedKind| KINDS.iter().position(|k| k.0 == kind).unwrap_or(KINDS.len());
    let mut all: Vec<&Need> = w.needs_in(scope).collect();
    // Within a kind, the one that has waited longest comes first.
    all.sort_by(|a, b| rank(a.kind).cmp(&rank(b.kind)).then(a.since.is_none().cmp(&b.since.is_none())).then(a.since.cmp(&b.since)));
    all
}

pub fn render(shell: &Shell, w: &World, cx: &mut Context<Shell>) -> impl IntoElement {
    let all = in_order(w, &shell.scope);
    // Each chip counts the rows the list shows with it picked.
    let count = |kind: NeedKind| row_count(&all.iter().copied().filter(|n| n.kind == kind).collect::<Vec<_>>());
    // A kind that emptied while it was the filter shows everything again.
    let only = shell.needs_kind.filter(|kind| count(*kind) > 0);
    let kinds: Vec<(NeedKind, &str, usize)> = KINDS.iter().map(|(kind, name)| (*kind, *name, count(*kind))).filter(|k| k.2 > 0).collect();
    let filters = crate::controls::strip(crate::controls::Strip::Chips, || div()
        .flex()
        .flex_none()
        .flex_wrap()
        .items_center()
        .gap(px(theme::SPACE_8))
        .child(toggle_chip("needs-all", "All", Some(row_count(&all)), only.is_none(), theme::cyan()).on_click(cx.listener(|this, _, _, cx| {
            this.needs_kind = None;
            cx.notify();
        })))
        .children(kinds.iter().enumerate().map(|(i, (kind, name, n))| {
            let kind = *kind;
            toggle_chip(("needs-kind", i), *name, Some(*n), only == Some(kind), theme::cyan()).on_click(cx.listener(
                move |this, _, _, cx| {
                    this.needs_kind = if this.needs_kind == Some(kind) { None } else { Some(kind) };
                    cx.notify();
                },
            ))
        })));
    let needs: Vec<&Need> = all.iter().copied().filter(|n| only.is_none_or(|kind| n.kind == kind)).collect();
    let list = panel().flex().flex_col().children(if needs.is_empty() {
        vec![empty_state(Glyph::NeedsYou.at(State::Empty), EMPTY_TITLE, "").into_any_element()]
    } else {
        rows(shell, w, &needs, usize::MAX, cx)
    });
    shell.list_root(crate::panels::List::Main, div().id("needs"))
        .flex_1()
        .min_h_0()
        .overflow_y_scroll()
        .px(px(theme::SPACE_28))
        .pb(px(theme::SPACE_28))
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_12))
        .when(kinds.len() > 1, |d| d.child(filters))
        .child(list)
        .children(super::overview::notes(w, cx))
        .scrolled(&shell.scroll("needs"))
}

impl Shell {
    /// Drawn over the chosen row of a list that cannot scroll to it by its place, as a need inside
    /// its panel: right after Up or Down chose it, scrolls `list` until the whole row shows.
    pub fn reveal_stepped(&self, list: &str) -> gpui::Canvas<()> {
        let (reveal, handle) = (self.step_reveal.clone(), self.scroll(list).handle);
        gpui::canvas(
            move |row, window, _| {
                if !reveal.replace(false) {
                    return;
                }
                let view = handle.bounds();
                let mut at = handle.offset();
                if row.top() < view.top() {
                    at.y += view.top() - row.top();
                } else if row.bottom() > view.bottom() {
                    at.y -= (row.bottom() - view.bottom()).min(row.top() - view.top());
                } else {
                    return;
                }
                handle.set_offset(at);
                window.refresh();
            },
            |_, _, _, _| {},
        )
        .absolute()
        .inset_0()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn network_groups_keep_actions_and_only_count_tasks_with_evidence() {
        let (tasks, _) = crate::live::tasks_from(&serde_json::json!({"tasks":[
            {"id":"approval","state":"in_progress","standing":{"section":"stopped","reason":"network_not_approved"}},
            {"id":"request","state":"in_progress"},
            {"id":"elsewhere","state":"in_progress"},
            {"id":"closed","state":"done","standing":{"section":"stopped","reason":"network_not_approved"}}
        ]}));
        let project = Project { name: "web".into(), tasks: tasks.into(), ..Default::default() };
        let w = World { projects: vec![project], ..Default::default() };
        let approval = Need {
            kind: NeedKind::Approval,
            title: String::new(),
            project: "web".into(),
            detail: String::new(),
            since: None,
            action: "Review",
            argv: words("coop approve"),
            task: None,
            fork: None,
        };
        let request = Need { task: Some("request".into()), fork: Some("trial".into()), ..approval.clone() };
        let other = Need { project: "other".into(), ..approval.clone() };
        let rows = groups(&[&approval, &request, &request, &other]);
        assert_eq!(rows.len(), 2);
        assert_eq!(rows[0].items.len(), 3);
        assert_eq!(rows[0].items[1].1.fork.as_deref(), Some("trial"));
        assert_eq!(affected_tasks(&w, &rows[0]).iter().map(|t| t.id.as_str()).collect::<Vec<_>>(), ["approval", "request"]);
        assert!(affected_tasks(&w, &rows[1]).is_empty());
        let only = groups(&[&request]);
        assert_eq!(affected_tasks(&w, &only[0]).iter().map(|t| t.id.as_str()).collect::<Vec<_>>(), ["approval", "request"]);
    }

    #[test]
    fn builds_of_three_projects_are_one_row_and_of_two_are_not() {
        let w = World::default();
        let build = |project: &str| Need {
            kind: NeedKind::Build,
            title: "Project box needs a build".into(),
            project: project.into(),
            detail: String::new(),
            since: None,
            action: "Build box",
            argv: words("coop build"),
            task: None,
            fork: None,
        };
        let (a, b, c, d) = (build("a"), build("b"), build("c"), build("d"));
        assert_eq!(row_count(&[&a, &b]), 2);
        let three = [&a, &b, &c];
        assert_eq!(row_count(&three), 1);
        assert_eq!(group_title(&w, &Scope::default(), &groups(&three)[0]), "3 project boxes need a build");
        // A project that also lacks a file keeps its own row, with both.
        let files = Need { kind: NeedKind::Files, ..build("d") };
        let rows = groups(&[&a, &b, &c, &d, &files]);
        assert_eq!(rows.iter().map(|g| g.items.len()).collect::<Vec<_>>(), [3, 2]);
    }

    #[test]
    fn every_needs_count_is_in_the_rows_the_list_shows() {
        let question = Need {
            kind: NeedKind::Decision,
            title: String::new(),
            project: "web".into(),
            detail: String::new(),
            since: None,
            action: "Answer",
            argv: Vec::new(),
            task: Some("pick".into()),
            fork: None,
        };
        let other = Need { task: Some("store".into()), ..question.clone() };
        let sign_in = Need { kind: NeedKind::SignIn, task: None, ..question.clone() };
        // Two questions on one task are one row: three rows, not four needs.
        let all = [&question, &question, &other, &sign_in];
        assert_eq!(groups(&all).len(), 3);
        assert_eq!(row_count(&all), 3);
        assert_eq!(row_count(&[&question, &question, &other]), 2);
        assert_eq!(row_count(&[]), 0);
    }

    #[test]
    fn both_pages_take_one_order_and_a_group_names_its_kind() {
        let (tasks, _) = crate::live::tasks_from(&serde_json::json!({"tasks":[{"id":"cal","title":"Pick the date library","state":"blocked"}]}));
        let project = Project { name: "web".into(), tasks: tasks.into(), ..Default::default() };
        let ago = |m: u64| Some(std::time::SystemTime::now() - std::time::Duration::from_secs(m * 60));
        let need = |kind, since| Need {
            kind,
            title: String::new(),
            project: "web".into(),
            detail: String::new(),
            since,
            action: "Answer",
            argv: Vec::new(),
            task: None,
            fork: None,
        };
        let question = |m| Need { task: Some("cal".into()), ..need(NeedKind::Decision, ago(m)) };
        let mut w = World { projects: vec![project], ..Default::default() };
        w.needs = vec![need(NeedKind::Review, ago(90)), question(5), need(NeedKind::SignIn, ago(1)), question(30)];
        let scope = Scope::default();
        let all = in_order(&w, &scope);
        // A sign-in that stops a loop comes before questions, and a review last; within a kind the oldest first.
        let kinds: Vec<NeedKind> = all.iter().map(|n| n.kind).collect();
        assert!(kinds == [NeedKind::SignIn, NeedKind::Decision, NeedKind::Decision, NeedKind::Review]);
        assert!(all[1].since < all[2].since);
        let grouped = groups(&all);
        assert_eq!(grouped.len(), 3, "the two questions of one task are one row");
        assert_eq!(group_title(&w, &scope, &grouped[1]), "2 questions from Pick the date library");
    }

    #[test]
    fn a_mixed_groups_title_counts_each_kind() {
        let w = World::default();
        let need = |kind| Need {
            kind,
            title: String::new(),
            project: "orbit-web".into(),
            detail: String::new(),
            since: None,
            action: "Review",
            argv: Vec::new(),
            task: None,
            fork: None,
        };
        let (build, files) = (need(NeedKind::Build), need(NeedKind::Files));
        let title = |items: &[&Need]| {
            let grouped = groups(items);
            assert_eq!(grouped.len(), 1, "one family in one project is one row");
            group_title(&w, &Scope::default(), &grouped[0])
        };
        assert_eq!(title(&[&build, &files]), "1 box build and 1 missing service file in orbit-web");
        assert_eq!(title(&[&build, &files, &build]), "2 box builds and 1 missing service file in orbit-web");
        assert_eq!(title(&[&files, &build, &build]), "1 missing service file and 2 box builds in orbit-web");
        assert_eq!(title(&[&build, &build]), "2 box builds in orbit-web");
    }

    #[test]
    fn a_groups_title_leaves_out_the_chosen_project() {
        let project = |name: &str, path: &str, of: &str| Project { name: name.into(), path: path.into(), worktree_of: of.into(), ..Default::default() };
        let w = World {
            projects: vec![project("orbit-web", "/src/orbit-web", ""), project("orbit-web-rollout", "/src/orbit-web-rollout", "/src/orbit-web")],
            ..Default::default()
        };
        let need = |project: &str| Need {
            kind: NeedKind::Approval,
            title: String::new(),
            project: project.into(),
            detail: String::new(),
            since: None,
            action: "Review",
            argv: Vec::new(),
            task: None,
            fork: None,
        };
        let (main, worktree) = (need("orbit-web"), need("orbit-web-rollout"));
        let title = |n: &Need, scope: &Scope| group_title(&w, scope, &groups(&[n, n])[0]);
        let chosen = Scope { project: Some("orbit-web".into()), also: vec!["orbit-web-rollout".into()], ..Default::default() };
        // All projects: the name says where.
        assert_eq!(title(&main, &Scope::default()), "2 approvals in orbit-web");
        // The chosen project: the scope already says it.
        assert_eq!(title(&main, &chosen), "2 approvals");
        // Its worktree keeps its name, which tells it apart.
        assert_eq!(title(&worktree, &chosen), "2 approvals in orbit-web-rollout");
    }
}
