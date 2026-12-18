use gpui::{AnyElement, Context, FontWeight, IntoElement, SharedString, div, prelude::*, px};

use crate::model::*;
use crate::theme;
use crate::ui::*;

/// The kinds in the order the page lists them: what holds a running agent back first, then what
/// holds queued work back, then finished work that waits to land.
pub const KINDS: [(NeedKind, &str); 10] = [
    (NeedKind::Build, "Box builds"),
    (NeedKind::Files, "Service files"),
    (NeedKind::Approval, "Approvals"),
    (NeedKind::Blocked, "Blocked hosts"),
    (NeedKind::SignIn, "Sign-ins"),
    (NeedKind::Decision, "Decisions"),
    (NeedKind::Host, "Host sessions"),
    (NeedKind::Reply, "Replies"),
    (NeedKind::Review, "Reviews"),
    (NeedKind::Unsigned, "Not pushed"),
];

struct Group<'a> {
    key: String,
    family: &'static str,
    items: Vec<(usize, &'a Need)>,
    tasks: Vec<&'a Task>,
}

// Group only after applying the scope and kind filters. Each original request
// keeps its own route (including the exact fork, host or question).
fn groups<'a>(w: &'a World, needs: &[&'a Need]) -> Vec<Group<'a>> {
    let mut groups: Vec<Group<'a>> = Vec::new();
    let mut indices = std::collections::HashMap::new();
    for (i, &n) in needs.iter().enumerate() {
        let family = match n.kind {
            NeedKind::Approval | NeedKind::Blocked => "Network access",
            NeedKind::Build | NeedKind::Files => "Box setup",
            NeedKind::Host => "Host sessions",
            NeedKind::Decision if n.task.is_some() => "Decisions",
            _ => "",
        };
        let task = if n.kind == NeedKind::Decision { n.task.as_deref() } else { None };
        let key = if family.is_empty() { format!("single-{i}") } else { format!("{family}-{:?}", (&n.project, task)) };
        let at = *indices.entry(key.clone()).or_insert_with(|| {
            groups.push(Group { key, family, items: Vec::new(), tasks: Vec::new() });
            groups.len() - 1
        });
        groups[at].items.push((i, n));
    }
    for group in &mut groups {
        let first = group.items[0].1;
        let Some(project) = w.project(&first.project) else { continue };
        if group.family.is_empty()
            || (group.items.len() == 1 && matches!(first.kind, NeedKind::Decision | NeedKind::Host | NeedKind::Files))
        {
            continue;
        }
        let has = |kind| group.items.iter().any(|(_, n)| n.kind == kind);
        let network = has(NeedKind::Approval);
        let build = has(NeedKind::Build);
        let ids: std::collections::HashSet<_> = group.items.iter().filter_map(|(_, n)| n.task.as_deref()).collect();
        // Never count the whole project queue. A blocked host belongs to its named
        // execution; project-wide causes use the task's own reported stop reason.
        group.tasks = project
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
            .collect();
    }
    groups
}

fn grouped_rows(shell: &Shell, w: &World, needs: &[&Need], cx: &mut Context<Shell>) -> Vec<AnyElement> {
    let mut rows = Vec::new();
    // Only the first action drawn is filled.
    let mut lead = true;
    for group in groups(w, needs) {
        let (ix, first) = group.items[0];
        let many = group.items.len() > 1;
        let affected = group.tasks.len();
        let explain = affected > 0 && (many || matches!(first.kind, NeedKind::Build | NeedKind::Approval | NeedKind::Blocked));
        if !many {
            rows.push(need_row(shell, w, ix, first, true, std::mem::take(&mut lead), cx).into_any_element());
            if !explain {
                continue;
            }
        }
        let key = group.key;
        let expanded = shell.open_needs.contains(&key);
        let mut text =
            if many { format!("{} · {} · {} requests", first.project, group.family, group.items.len()) } else { String::new() };
        if explain {
            if many {
                text.push_str(" · ");
            }
            text.push_str(&format!("{affected} {} affected", if affected == 1 { "task" } else { "tasks" }));
        }
        let summary = group.tasks.iter().map(|t| t.title.as_str()).take(3).collect::<Vec<_>>().join(" · ");
        rows.push(
            action(SharedString::from(format!("needs-{key}")))
                .flex_none()
                .px(px(16.))
                .py(px(9.))
                .flex()
                .items_center()
                .gap(px(10.))
                .when(many, |d| d.bg(theme::white(0.025)))
                .when(many && !rows.is_empty(), |d| d.border_t_1().border_color(theme::rule()))
                .when(rows.is_empty(), |d| d.rounded_t(px(11.)))
                .hover(|s| s.bg(theme::white(0.05)))
                .child(icon(if expanded { "chevron-down" } else { "right" }, 14., theme::muted()))
                .child(div().min_w_0().text_size(px(12.5)).font_weight(FontWeight::SEMIBOLD).text_color(theme::body()).clipped(text))
                .when(!summary.is_empty() && !expanded, |d| {
                    d.child(div().flex_1().min_w_0().text_size(px(12.)).text_color(theme::muted()).clipped(summary))
                })
                .on_click(cx.listener(move |this, _, _, cx| {
                    if !this.open_needs.remove(&key) {
                        this.open_needs.insert(key.clone());
                    }
                    cx.notify();
                }))
                .into_any_element(),
        );
        if expanded {
            for (index, task) in group.tasks.iter().enumerate() {
                let (project, id) = (first.project.clone(), task.id.clone());
                rows.push(
                    action(SharedString::from(format!("needs-task-{ix}-{index}")))
                        .flex_none()
                        .pl(px(40.))
                        .pr(px(16.))
                        .py(px(6.))
                        .text_size(px(12.5))
                        .text_color(theme::cyan())
                        .hover(|s| s.bg(theme::white(0.04)))
                        .clipped(task.title.clone())
                        .on_click(cx.listener(move |this, _, _, cx| this.open_task(&project, &id, cx)))
                        .into_any_element(),
                );
            }
            if many {
                for (id, n) in group.items {
                    rows.push(need_row(shell, w, id, n, true, std::mem::take(&mut lead), cx).into_any_element());
                }
            }
        }
    }
    rows
}

/// The needs in scope in the page's order, which cmd-shift-n follows too.
pub fn in_order<'a>(w: &'a World, scope: &'a Scope) -> Vec<&'a Need> {
    let rank = |kind: NeedKind| KINDS.iter().position(|k| k.0 == kind).unwrap_or(KINDS.len());
    let mut all: Vec<&Need> = w.needs_in(scope).collect();
    // Within a kind, the one that has waited longest comes first.
    all.sort_by(|a, b| rank(a.kind).cmp(&rank(b.kind)).then(a.since.is_none().cmp(&b.since.is_none())).then(a.since.cmp(&b.since)));
    all
}

pub fn render(shell: &Shell, w: &World, cx: &mut Context<Shell>) -> impl IntoElement {
    let all = in_order(w, &shell.scope);
    let count = |kind: NeedKind| all.iter().filter(|n| n.kind == kind).count();
    // A kind that emptied while it was the filter shows everything again.
    let only = shell.needs_kind.filter(|kind| count(*kind) > 0);
    let kinds: Vec<(NeedKind, &str, usize)> = KINDS.iter().map(|(kind, name)| (*kind, *name, count(*kind))).filter(|k| k.2 > 0).collect();
    let filters = div()
        .flex()
        .flex_none()
        .flex_wrap()
        .items_center()
        .gap(px(8.))
        .child(toggle_chip("needs-all", "All", Some(all.len()), only.is_none(), theme::cyan()).on_click(cx.listener(|this, _, _, cx| {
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
        }));
    let needs: Vec<&Need> = all.iter().copied().filter(|n| only.is_none_or(|kind| n.kind == kind)).collect();
    let list = panel().flex().flex_col().children(if needs.is_empty() {
        vec![empty_state("check-circle", "Nothing waits for you",
            "Questions from agents, work to review and sign-ins show here.").into_any_element()]
    } else {
        grouped_rows(shell, w, &needs, cx)
    });
    div()
        .id("needs")
        .flex_1()
        .min_h_0()
        .overflow_y_scroll()
        .px(px(28.))
        .pb(px(28.))
        .flex()
        .flex_col()
        .gap(px(12.))
        .when(kinds.len() > 1, |d| d.child(filters))
        .child(list)
        .children(super::overview::notes(w, cx))
        .scrolled(&shell.scroll("needs"))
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
        let request = Need {
            kind: NeedKind::Blocked,
            task: Some("request".into()),
            fork: Some("trial".into()),
            argv: words("coop net blocked example.org"),
            ..approval.clone()
        };
        let other = Need { project: "other".into(), ..approval.clone() };
        let rows = groups(&w, &[&approval, &request, &request, &other]);
        assert_eq!(rows.len(), 2);
        assert_eq!(rows[0].items.len(), 3);
        assert_eq!(rows[0].items[1].1.fork.as_deref(), Some("trial"));
        assert_eq!(rows[0].tasks.iter().map(|t| t.id.as_str()).collect::<Vec<_>>(), ["approval", "request"]);
        assert!(rows[1].tasks.is_empty());
        let only = groups(&w, &[&request]);
        assert_eq!(only[0].tasks.len(), 1);
        assert_eq!(only[0].tasks[0].id, "request");
    }
}
