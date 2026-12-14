use gpui::{Context, IntoElement, div, prelude::*, px};

use crate::model::*;
use crate::theme;
use crate::ui::*;

/// The kinds in the order the page lists them: what holds a running agent back first, then what
/// holds queued work back, then finished work that waits to land.
pub const KINDS: [(NeedKind, &str); 8] = [
    (NeedKind::Approval, "Approvals"),
    (NeedKind::Blocked, "Blocked hosts"),
    (NeedKind::SignIn, "Sign-ins"),
    (NeedKind::Decision, "Decisions"),
    (NeedKind::Host, "Host sessions"),
    (NeedKind::Reply, "Replies"),
    (NeedKind::Review, "Reviews"),
    (NeedKind::Unsigned, "Not pushed"),
];

pub fn render(shell: &Shell, w: &World, cx: &mut Context<Shell>) -> impl IntoElement {
    let rank = |kind: NeedKind| KINDS.iter().position(|k| k.0 == kind).unwrap_or(KINDS.len());
    let mut all: Vec<&Need> = w.needs_in(&shell.scope).collect();
    // Within a kind, the one that has waited longest comes first.
    all.sort_by(|a, b| rank(a.kind).cmp(&rank(b.kind)).then(a.since.is_none().cmp(&b.since.is_none())).then(a.since.cmp(&b.since)));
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
        needs.iter().enumerate().map(|(i, n)| need_row(i, n, true, cx).into_any_element()).collect()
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
