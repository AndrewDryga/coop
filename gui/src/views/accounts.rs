use gpui::{Context, Div, FontWeight, IntoElement, SharedString, div, prelude::*, px};

use crate::model::*;
use crate::theme::{self, MONO};
use crate::ui::*;

fn limit_row(l: &Limit) -> Div {
    let used = l.used.filter(|_| l.resets.is_none_or(|at| at > std::time::SystemTime::now()));
    let (color, word) = limit_look(used);
    let detail = l.detail();
    let pace = l.pace();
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
                .child(
                    num(match used {
                        Some(u) => format!("{u:.0}% used"),
                        None => "usage unknown".to_string(),
                    })
                    .text_color(theme::text())
                    .font_weight(FontWeight::MEDIUM),
                ),
        )
        .when_some(used, |d, u| d.child(meter(u / 100.0, color)))
        .when(!detail.is_empty() || pace.is_some() || !word.is_empty(), |d| {
            d.child(
                div()
                    .flex()
                    .items_center()
                    .gap(px(8.))
                    .text_size(px(12.))
                    .text_color(theme::muted())
                    .child(div().flex_1().min_w_0().child(detail))
                    // A limit that is used up says so here, where one still running says when it ends.
                    .when(!word.is_empty(), |d| {
                        d.child(
                            div()
                                .flex()
                                .flex_none()
                                .items_center()
                                .gap(px(4.))
                                .text_color(color)
                                .child(icon("flame", 12., color))
                                .child(word),
                        )
                    })
                    .when_some(pace.filter(|_| word.is_empty()), |d, pace| {
                        d.child(div().flex().flex_none().items_center().gap(px(4.)).child(icon("flame", 12., theme::danger())).child(pace))
                    }),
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
                .child(div().min_w_0().truncate().font_family(MONO).text_size(px(13.)).text_color(theme::text()).child(format!(
                    "{}@{}",
                    provider.to_lowercase(),
                    a.name
                )))
                .when(a.default, |d| d.child(tag("default")))
                .child(div().flex_1())
                .child(if a.ok { status("Signed in", theme::success()) } else { status("Sign in again", theme::warning()) }),
        )
        .children(a.limits.iter().map(limit_row))
        .when(!a.facts.is_empty(), |d| {
            d.child(div().flex().flex_col().gap(px(4.)).children(a.facts.iter().map(|(k, v)| {
                div()
                    .flex()
                    .items_center()
                    .justify_between()
                    .gap(px(12.))
                    .child(div().text_color(theme::muted()).child(k.clone()))
                    .child(num(v.clone()).text_color(theme::body()))
            })))
        })
        .when(a.limits.is_empty() && a.ok && a.facts.is_empty(), |d| {
            d.child(div().text_size(px(12.5)).text_color(theme::muted()).child("No limits reported for this account."))
        })
        .when(!a.ok, |d| {
            d.child(notice(Tone::Warn, "Signed out", "Its limits show once you sign in. Until then a loop skips this account."))
        })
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
                .when_some(a.estimate.clone(), |d, e| {
                    d.child(num(fmt_money(&e).trim_end_matches("/30d").to_string()).text_size(px(12.5)).text_color(theme::body()))
                })
                .when_some(command, |d, c| {
                    d.child(
                        button(SharedString::from(format!("login-{provider}-{ix}")), "Sign in", true)
                            .on_click(cx.listener(move |this, _, _, cx| this.run_in_terminal("This Mac", &words(&c), cx))),
                    )
                }),
        )
}

fn breakdown(w: &World, cx: &mut Context<Shell>) -> Div {
    let quota = w.quota();
    let summary = match quota.remaining() {
        Some(left) => format!("{left:.0}% left · Average across {} {}", quota.known, if quota.known == 1 { "account" } else { "accounts" }),
        None => "No current limits to average".into(),
    };
    panel()
        .flex_none()
        .flex()
        .flex_col()
        .p(px(16.))
        .gap(px(10.))
        .child(div().flex().items_center().child(div().flex_1().font_weight(FontWeight::SEMIBOLD).child(summary)).child(
            icon_button("close-quota", "x", "Close breakdown").on_click(cx.listener(|this, _, _, cx| {
                this.quota_open = false;
                cx.notify()
            })),
        ))
        .child(
            div()
                .text_size(px(12.5))
                .text_color(theme::muted())
                .child("Each signed-in account counts once, using the limit with the least remaining."),
        )
        .children(w.providers.iter().flat_map(|p| {
            p.accounts.iter().map(move |a| {
                let limit = a.tightest();
                let read = a.limits_read.map(fmt_when).unwrap_or_else(|| "unknown".to_owned());
                let reason = match limit {
                    Some(l) => {
                        let resets = l
                            .resets
                            .map(|t| format!("Resets {}", fmt_when(t)))
                            .unwrap_or_else(|| if w.demo && !l.note.is_empty() { l.note.clone() } else { "Reset time unavailable".into() });
                        format!("{} · {resets}", l.label)
                    }
                    None if !a.ok => "Excluded · Sign in required".into(),
                    None if a.facts.iter().any(|(k, _)| k == "Limits") => "Excluded · Limits unavailable".into(),
                    None if a.limits.iter().any(|l| l.used.is_some() && l.resets.is_some_and(|at| at <= std::time::SystemTime::now())) => {
                        "Excluded · Reset passed".into()
                    }
                    None => "Excluded · No percentage reported".into(),
                };
                let left =
                    limit.and_then(|l| l.used).map(|u| format!("{:.0}% left", 100. - u.clamp(0., 100.))).unwrap_or_else(|| "—".into());
                div()
                    .pt(px(10.))
                    .border_t_1()
                    .border_color(theme::rule())
                    .flex()
                    .flex_wrap()
                    .gap(px(12.))
                    .items_center()
                    .text_size(px(12.5))
                    .child(div().w(px(180.)).truncate().text_color(theme::text()).child(format!("{} · {}", p.name, a.name)))
                    .child(num(left).w(px(75.)).text_color(if limit.is_some() { theme::cyan() } else { theme::muted() }))
                    .child(div().flex_1().min_w(px(170.)).text_color(theme::body()).child(reason))
                    .child(
                        div()
                            .text_color(theme::muted())
                            .child(format!("Last successful read {read}{}", if a.cached { " · cached" } else { "" })),
                    )
            })
        }))
}

pub fn render(shell: &Shell, w: &World, cx: &mut Context<Shell>) -> impl IntoElement {
    let accounts: usize = w.providers.iter().map(|p| p.accounts.len()).sum();
    let need_login = w.providers.iter().flat_map(|p| &p.accounts).filter(|a| !a.ok).count();
    // The same tiles as the Overview: a figure, what is behind it, and a small picture.
    let marks = div().size_full().flex().items_end().justify_end().gap(px(6.)).children(w.providers.iter().take(4).map(|p| {
        let out = p.accounts.iter().any(|a| !a.ok);
        div()
            .size(px(26.))
            .flex()
            .items_center()
            .justify_center()
            .rounded(px(7.))
            .bg(if out { theme::alpha(theme::warning(), 0.12) } else { theme::white(0.06) })
            .child(agent_icon(&p.name, RunKind::Run, 14., if out { theme::warning() } else { theme::text() }))
    }));
    // One thin column per account: how much of its tightest limit is left.
    let quota = w.quota();
    let columns =
        div().size_full().flex().items_end().justify_end().gap(px(4.)).children(w.providers.iter().flat_map(|p| &p.accounts).map(|a| {
            let Some(used) = a.tightest().and_then(|l| l.used) else {
                return div().w(px(7.)).h_full().rounded(px(2.)).bg(if a.ok {
                    theme::white(0.08)
                } else {
                    theme::alpha(theme::warning(), 0.35)
                });
            };
            let color = if used >= 99.5 {
                theme::danger()
            } else if used >= 79.5 {
                theme::warning()
            } else {
                theme::success()
            };
            div()
                .w(px(7.))
                .h_full()
                .flex()
                .flex_col()
                .justify_end()
                .rounded(px(2.))
                .bg(theme::white(0.08))
                .overflow_hidden()
                .child(div().w_full().h(gpui::relative(((100.0 - used) / 100.0).clamp(0., 1.))).bg(color.opacity(0.85)))
        }));
    let estimate = w.total_estimate.as_deref().map(|e| fmt_money(e).trim_end_matches("/30d").to_string());
    let summary = div()
        .flex()
        .flex_none()
        .gap(px(16.))
        .child(stat_tile(
            "accounts",
            "Accounts",
            accounts.to_string(),
            match need_login {
                0 => String::new(),
                1 => "1 needs a sign-in".into(),
                n => format!("{n} need a sign-in"),
            },
            marks,
        ))
        .child(
            interactive(
                stat_tile(
                    "gauge",
                    "Usage left",
                    quota.remaining().map(|l| format!("{l:.0}%")).unwrap_or_else(|| "–".into()),
                    if shell.quota_open { "Hide breakdown".into() } else { format!("{} with known limits · Details", quota.known) },
                    columns,
                )
                .id("quota-summary"),
            )
            .hover(|s| s.border_color(theme::cyan()))
            .when(shell.quota_open, |d| d.border_color(theme::cyan()))
            .tooltip(tip("Show how remaining usage is calculated"))
            .on_click(cx.listener(|this, _, _, cx| {
                this.quota_open = !this.quota_open;
                cx.notify()
            })),
        )
        .child(stat_tile(
            "bolt",
            "30-day estimate at API prices",
            estimate.unwrap_or_else(|| if w.usage_loaded { "none".into() } else { "–".into() }),
            String::new(),
            div(),
        ));

    let details = shell.quota_open.then(|| breakdown(w, cx));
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
                    .child(
                        div()
                            .size(px(28.))
                            .flex_none()
                            .flex()
                            .items_center()
                            .justify_center()
                            .rounded(px(7.))
                            .bg(theme::white(0.06))
                            .child(agent_icon(&p.name, RunKind::Run, 15., theme::text())),
                    )
                    .child(div().text_size(px(15.)).font_weight(FontWeight::SEMIBOLD).text_color(theme::text()).child(p.name.clone()))
                    .when_some(p.subtotal.clone(), |d, s| {
                        d.child(num(fmt_money(&s).trim_end_matches("/30d").to_string()).text_size(px(12.5)).text_color(theme::muted()))
                    }),
            )
            .child(
                div()
                    .flex()
                    .flex_wrap()
                    .items_stretch()
                    .gap(px(16.))
                    .children(p.accounts.iter().enumerate().map(|(i, a)| account(&p.name, a, i, cx))),
            )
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
        .children(details)
        .children(sections)
        .when(w.providers.is_empty(), |d| {
            d.child(empty(if w.usage_loaded { "No accounts" } else { "Reading accounts…" }, "coop login <agent> signs one in."))
        })
        .children(super::overview::notes(w))
        .scrolled(&shell.scroll("accounts"))
}
