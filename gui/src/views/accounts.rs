use gpui::{Context, Div, FontWeight, IntoElement, SharedString, div, prelude::*, px};

use crate::model::*;
use crate::theme::{self, MONO};
use crate::ui::*;

fn limit_row(l: &Limit) -> Div {
    let (color, word) = limit_look(l.used);
    div()
        .flex()
        .flex_col()
        .gap(px(6.))
        .child(
            div()
                .flex()
                .items_center()
                .gap(px(8.))
                .child(div().flex_1().min_w_0().truncate().text_color(theme::body()).child(l.label.clone()))
                .child(num(match l.used {
                    Some(u) => format!("{u:.0}% used"),
                    None => "usage unknown".to_string(),
                })
                .text_color(theme::text())
                .font_weight(FontWeight::MEDIUM)),
        )
        .child(meter(l.used.unwrap_or(0.0) / 100.0, color))
        .when(!l.note.is_empty() || l.pace.is_some() || !word.is_empty(), |d| {
            d.child(
                div()
                    .flex()
                    .items_center()
                    .gap(px(8.))
                    .text_size(px(12.))
                    .text_color(theme::muted())
                    .child(div().flex_1().min_w_0().truncate().child(l.note.clone()))
                    // A limit that is used up says so here, where one still running says when it ends.
                    .when(!word.is_empty(), |d| d.child(div().flex().flex_none().items_center().gap(px(4.)).text_color(color).child(icon("flame", 12., color)).child(word)))
                    .when_some(l.pace.clone().filter(|_| word.is_empty()), |d, pace| d.child(div().flex().flex_none().items_center().gap(px(4.)).child(icon("flame", 12., theme::danger())).child(pace))),
            )
        })
}

fn account(provider: &str, a: &Account, ix: usize, cx: &mut Context<Shell>) -> Div {
    let command = a.command.clone();
    panel()
        .w(px(372.))
        .flex_none()
        .p(px(16.))
        .flex()
        .flex_col()
        .gap(px(14.))
        .child(
            div()
                .flex()
                .items_center()
                .gap(px(8.))
                .child(div().min_w_0().truncate().font_family(MONO).text_size(px(13.)).text_color(theme::text()).child(format!("{}@{}", provider.to_lowercase(), a.name)))
                .when(a.default, |d| d.child(tag("default")))
                .child(div().flex_1())
                .child(if a.ok { status("Signed in", theme::success()) } else { status("Sign in again", theme::warning()) }),
        )
        .children(a.limits.iter().map(limit_row))
        .when(!a.facts.is_empty(), |d| {
            d.child(div().flex().flex_col().gap(px(4.)).children(a.facts.iter().map(|(k, v)| div().flex().items_center().justify_between().gap(px(12.)).child(div().text_color(theme::muted()).child(k.clone())).child(num(v.clone()).text_color(theme::body())))))
        })
        .when(a.limits.is_empty() && a.ok && a.facts.is_empty(), |d| d.child(div().text_size(px(12.5)).text_color(theme::muted()).child("No limits reported for this account.")))
        .when(!a.ok, |d| d.child(div().text_size(px(12.5)).text_color(theme::muted()).child("Limits are unavailable until you sign in. A loop skips this account.")))
        .child(
            div()
                .mt_auto()
                .pt(px(12.))
                .border_t_1()
                .border_color(theme::rule())
                .flex()
                .items_center()
                .gap(px(10.))
                .child(div().flex_1().min_w_0().truncate().text_size(px(12.)).text_color(theme::muted()).child(a.status.clone()))
                .when_some(a.estimate.clone(), |d, e| d.child(num(fmt_money(&e).trim_end_matches("/30d").to_string()).text_size(px(12.5)).text_color(theme::body())))
                .when_some(command, |d, c| d.child(button(SharedString::from(format!("login-{provider}-{ix}")), "Sign in", true).on_click(cx.listener(move |this, _, _, cx| this.run_in_terminal("This Mac", &words(&c), cx))))),
        )
}

pub fn render(shell: &Shell, w: &World, cx: &mut Context<Shell>) -> impl IntoElement {
    let accounts: usize = w.providers.iter().map(|p| p.accounts.len()).sum();
    let need_login = w.providers.iter().flat_map(|p| &p.accounts).filter(|a| !a.ok).count();
    // The same tiles as the Overview: a figure, what is behind it, and a small picture.
    let marks = div().size_full().flex().items_end().justify_end().gap(px(6.)).children(w.providers.iter().take(4).map(|p| {
        let out = p.accounts.iter().any(|a| !a.ok);
        div().size(px(26.)).flex().items_center().justify_center().rounded(px(7.)).bg(if out { theme::alpha(theme::warning(), 0.12) } else { theme::white(0.06) }).child(agent_icon(&p.name, RunKind::Run, 14., if out { theme::warning() } else { theme::text() }))
    }));
    // One thin column per account: how much of its tightest limit is left.
    let signed_in: Vec<&Account> = w.providers.iter().flat_map(|p| &p.accounts).filter(|a| a.ok).collect();
    let used_of = |a: &Account| a.tightest().and_then(|l| l.used).unwrap_or(0.0).clamp(0.0, 100.0);
    let left = if signed_in.is_empty() { None } else { Some(signed_in.iter().map(|a| 100.0 - used_of(a)).sum::<f32>() / signed_in.len() as f32) };
    let columns = div().size_full().flex().items_end().justify_end().gap(px(4.)).children(w.providers.iter().flat_map(|p| &p.accounts).map(|a| {
        let used = used_of(a);
        let color = if !a.ok { theme::warning() } else if used >= 99.5 { theme::danger() } else if used >= 79.5 { theme::warning() } else { theme::success() };
        div().w(px(7.)).h_full().flex().flex_col().justify_end().rounded(px(2.)).bg(theme::white(0.08)).overflow_hidden().child(div().w_full().h(gpui::relative(if a.ok { ((100.0 - used) / 100.0).max(0.06) } else { 1.0 })).bg(color.opacity(if a.ok { 0.85 } else { 0.35 })))
    }));
    let estimate = w.total_estimate.as_deref().map(|e| fmt_money(e).trim_end_matches("/30d").to_string());
    let summary = div()
        .flex()
        .flex_none()
        .gap(px(16.))
        .child(stat_tile("accounts", "Accounts", accounts.to_string(), if need_login > 0 { format!("{need_login} need a sign-in") } else { String::new() }, marks))
        .child(stat_tile(
            "gauge",
            "Usage left",
            left.map(|l| format!("{l:.0}%")).unwrap_or_else(|| "–".into()),
            String::new(),
            columns,
        ))
        .child(stat_tile("bolt", "30-day estimate at API prices", estimate.unwrap_or_else(|| if w.usage_loaded { "none".into() } else { "–".into() }), String::new(), div()));

    let sections = w.providers.iter().map(|p| {
        div()
            .flex()
            .flex_col()
            .gap(px(10.))
            .child(
                div()
                    .flex()
                    .items_center()
                    .gap(px(10.))
                    .child(div().size(px(28.)).flex_none().flex().items_center().justify_center().rounded(px(7.)).bg(theme::white(0.06)).child(agent_icon(&p.name, RunKind::Run, 15., theme::text())))
                    .child(div().text_size(px(15.)).font_weight(FontWeight::SEMIBOLD).text_color(theme::text()).child(p.name.clone()))
                    .when_some(p.subtotal.clone(), |d, s| d.child(num(fmt_money(&s).trim_end_matches("/30d").to_string()).text_size(px(12.5)).text_color(theme::muted()))),
            )
            .child(div().flex().flex_wrap().items_stretch().gap(px(16.)).children(p.accounts.iter().enumerate().map(|(i, a)| account(&p.name, a, i, cx))))
    });

    div()
        .id("accounts")
        .flex_1()
        .min_h_0()
        .overflow_y_scroll()
        .px(px(28.))
        .pb(px(28.))
        .flex()
        .flex_col()
        .gap(px(22.))
        .child(summary)
        .children(sections)
        .when(w.providers.is_empty(), |d| d.child(empty(if w.usage_loaded { "No accounts" } else { "Reading accounts…" }, "coop login <agent> signs one in.")))
        .children(super::overview::notes(w)).scrolled(&shell.scroll("accounts"))
}
