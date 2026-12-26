use gpui::{Context, Div, FontWeight, IntoElement, SharedString, div, prelude::*, px};

use crate::model::*;
use crate::theme;
use crate::ui::*;
use gpui::Focusable;

use super::loadout::{field, hint, part};
use super::secrets::{SecretValue, ValueIn, ValueOf, fault_line, value_field};
use crate::loadout::{self, Body, Saved};

fn limit_row(l: &Limit) -> Div {
    let used = l.used.filter(|_| l.resets.is_none_or(|at| at > std::time::SystemTime::now()));
    let (color, word) = limit_look(used);
    let detail = l.detail();
    let pace = l.pace();
    // Money left, as a server's credit is told ("$28.51 left of $75.00"): the amount is the figure,
    // and what it is out of goes under it.
    let money = l.money().map(|(left, of)| (format!("{left} left"), format!("of {of}")));
    let detail = money.as_ref().map_or(detail, |m| m.1.clone());
    div()
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_6))
        .child(
            div()
                .flex()
                .items_center()
                .gap(px(theme::SPACE_8))
                .child(div().flex_1().min_w_0().text_color(theme::body()).clipped(l.label.clone()))
                .child(
                    num(match used {
                        _ if money.is_some() => money.as_ref().map(|m| m.0.clone()).unwrap_or_default(),
                        Some(u) => format!("{u:.0}% used"),
                        // An amount left says more than "unknown": it is on the line below.
                        None if !detail.is_empty() => String::new(),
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
                    .gap(px(theme::SPACE_8))
                    .type_sm()
                    .text_color(theme::muted())
                    .child(div().flex_1().min_w_0().child(detail))
                    // A limit that is used up says so here, where one still running says when it ends.
                    .when(!word.is_empty(), |d| {
                        d.child(
                            div()
                                .flex()
                                .flex_none()
                                .items_center()
                                .gap(px(theme::SPACE_4))
                                .text_color(color)
                                // Used up is a failure; nearly used, a warning.
                                .child(icon(if used.is_some_and(|u| u >= 99.5) { Glyph::Failed } else { Glyph::Warning }, theme::ICON_SM, color))
                                .child(word),
                        )
                    })
                    .when_some(pace.filter(|_| word.is_empty()), |d, pace| {
                        d.child(div().flex().flex_none().items_center().gap(px(theme::SPACE_4)).child(icon(Glyph::Usage, theme::ICON_SM, theme::danger())).child(pace))
                    }),
            )
        })
}

/// The plan as a person names it: "Claude Max" for Claude's "max".
fn plan_name(provider: &str, plan: &str) -> String {
    if plan.to_lowercase().starts_with(&provider.to_lowercase()) {
        return plan.to_string();
    }
    let words: Vec<String> = plan
        .split(['_', '-', ' '])
        .filter(|w| !w.is_empty())
        .map(|w| {
            let mut c = w.chars();
            c.next().map(|f| f.to_uppercase().collect::<String>() + c.as_str()).unwrap_or_default()
        })
        .collect();
    format!("{provider} {}", words.join(" "))
}

/// One account: who it is and its plan, then its limits, then when they were read and what its
/// requests would cost.
fn account(provider: &str, a: &Account, ix: usize, plan_row: bool, models: Option<usize>, cx: &mut Context<Shell>) -> gpui::Stateful<Div> {
    let command = a.command.clone();
    // A server's group already names it, so its card does not repeat how it signs in.
    let facts: Vec<&(String, String)> = a.facts.iter().filter(|(k, _)| a.server.is_none() || k != "Sign-in").collect();
    let spent = a.estimate.as_ref().map(|e| fmt_money(e).trim_end_matches("/30d").to_string());
    let models = models.filter(|n| *n > 0).map(|n| format!("{n} model{}", if n == 1 { "" } else { "s" }));
    panel()
        .id(SharedString::from(format!("account-{provider}-{ix}")))
        .flex_1()
        .min_w_0()
        .flex()
        .flex_col()
        .child(
            div()
                .p(px(theme::SPACE_16))
                .flex()
                .flex_col()
                .gap(px(theme::SPACE_4))
                .child(
                    div()
                        // The row is as tall as the "default" tag, so a card without one starts its
                        // plan line at the same height as its neighbour.
                        .h(px(theme::HEIGHT_INLINE))
                        .flex()
                        .items_center()
                        .gap(px(theme::SPACE_8))
                        .child(div().min_w_0().type_md().text_color(theme::text()).clipped(match &a.server {
                            Some(server) => server.clone(),
                            None => format!("{}@{}", provider.to_lowercase(), a.name),
                        }))
                        .when(a.default && a.server.is_none(), |d| d.child(tag("default")))
                        .child(div().flex_1())
                        // A signed-out account says so once, in the notice that holds its Sign in.
                        .when(a.ok, |d| d.child(status("Signed in", theme::success()))),
                )
                .when(plan_row, |d| {
                    let plan = if a.plan.is_empty() { String::new() } else { plan_name(provider, &a.plan) };
                    d.child(div().h(px(18.)).type_base().text_color(theme::muted()).clipped(plan))
                }),
        )
        .child(
            div()
                .flex_1()
                .p(px(theme::SPACE_16))
                .border_t_1()
                .border_color(theme::rule())
                .flex()
                .flex_col()
                .gap(px(theme::SPACE_16))
                .children(a.limits.iter().enumerate().map(|(i, l)| limit_row(l).id(("limit", i))))
                // What coop's own history says a server cost. With the server's own figures above
                // and nothing priced here, a bare "$0" would only contradict them.
                .when(a.server.is_some() && a.ok && (spent.is_some() || a.limits.is_empty()), |d| {
                    d.child(
                        div()
                            .flex()
                            .flex_col()
                            .gap(px(theme::SPACE_4))
                            .child(num(spent.clone().unwrap_or_else(|| "$0".into())).type_xl().font_weight(FontWeight::SEMIBOLD).text_color(theme::text()))
                            .child(div().type_base().text_color(theme::muted()).child("Spent in 30 days")),
                    )
                })
                .when(!facts.is_empty(), |d| {
                    d.child(div().flex().flex_col().gap(px(theme::SPACE_4)).children(facts.iter().map(|(k, v)| {
                        div()
                            .flex()
                            .items_center()
                            .justify_between()
                            .gap(px(theme::SPACE_12))
                            .child(div().text_color(theme::muted()).child(k.clone()))
                            .child(num(v.clone()).text_color(theme::body()))
                    })))
                })
                .when(a.limits.is_empty() && a.ok && facts.is_empty() && a.server.is_none(), |d| {
                    d.child(div().type_base().text_color(theme::muted()).child("No limits reported for this account."))
                })
                .when(!a.ok, |d| {
                    d.child(
                        notice(Tone::Warn, SIGNED_OUT, "Agents skip this account until you sign in.")
                            .when_some(command, |d, c| {
                                // The card's own command names the account; a plain agent@name is the fallback.
                                let target = login_target(&words(&c)).unwrap_or_else(|| format!("{}@{}", provider.to_lowercase(), a.name));
                                let place = format!("sign-in {target}");
                                d.child(crate::controls::probe(
                                    button(SharedString::from(format!("login-{provider}-{ix}")), "Sign in", true)
                                        .tipped(format!("Opens the sign-in for {target} in the panel below."))
                                        .on_click(cx.listener(move |this, _, _, cx| this.sign_in(&target, cx))),
                                    || place,
                                ))
                            }),
                    )
                }),
        )
        .child(
            div()
                .px(px(theme::SPACE_16))
                .min_h(px(46.))
                .py(px(theme::SPACE_8))
                .border_t_1()
                .border_color(theme::rule())
                .flex()
                .items_center()
                .gap(px(theme::SPACE_8))
                // When it was read; a signed-out account's state is in its notice above.
                .child(div().flex_1().min_w_0().type_sm().text_color(theme::muted()).when(a.ok, |d| match a.refreshed {
                    Some(at) => d.child(ago_after(SharedString::from(format!("refreshed-{provider}-{ix}")), "refreshed", at)),
                    None => d.clipped(a.status.clone()),
                }))
                .when_some(models, |d, m| d.child(div().flex_none().type_sm().text_color(theme::muted()).child(m)))
                .when_some(a.estimate.clone().filter(|_| a.server.is_none()), |d, e| {
                    d.child(
                        num(fmt_money(&e).trim_end_matches("/30d").to_string())
                            .id(SharedString::from(format!("estimate-{provider}-{ix}")))
                            .type_base()
                            .text_color(theme::body())
                            .tipped(estimate_tip(&a.plan)),
                    )
                }),
        )
}

/// The most account columns that fit the Usage tile at a readable width.
const TILE_COLUMNS: usize = 11;

/// Which accounts the Usage tile draws a column for, by their place in `accounts`, and how
/// many it counts instead. Past `TILE_COLUMNS` it draws nine, the signed-out ones and then the
/// ones with least left first, in their order, and a count of the rest beside them.
fn tile_columns(accounts: &[&Account]) -> (Vec<usize>, usize) {
    if accounts.len() <= TILE_COLUMNS {
        return ((0..accounts.len()).collect(), 0);
    }
    let fullness = |a: &Account| if a.ok { a.tightest().and_then(|l| l.used).unwrap_or(-1.0) } else { f32::MAX };
    let mut shown: Vec<usize> = (0..accounts.len()).collect();
    shown.sort_by(|&x, &y| fullness(accounts[y]).total_cmp(&fullness(accounts[x])));
    shown.truncate(TILE_COLUMNS - 2);
    shown.sort_unstable();
    (shown, accounts.len() - (TILE_COLUMNS - 2))
}

/// What a card's estimate is: the value of the use, not a bill, and covered by a plan when it has one.
fn estimate_tip(plan: &str) -> String {
    let value = "Value of what this account used in 30 days, at API prices.";
    if plan.is_empty() { value.into() } else { format!("{value} Its subscription covers it.") }
}

/// The estimate tile's line: that the subscriptions cover the value when every signed-in account
/// has a plan, then why the figure may be low.
fn covered_why(accounts: &[&Account], why: &str) -> String {
    let covered = accounts.iter().any(|a| a.ok) && accounts.iter().filter(|a| a.ok).all(|a| !a.plan.is_empty());
    match (covered, why.is_empty()) {
        (true, true) => "Your subscription covers it".into(),
        (true, false) => format!("Your subscription covers it · {why}"),
        (false, _) => why.to_string(),
    }
}

pub fn render(shell: &Shell, w: &World, window: &gpui::Window, cx: &mut Context<Shell>) -> impl IntoElement {
    let accounts: usize = w.providers.iter().map(|p| p.accounts.len()).sum();
    let need_login = w.providers.iter().flat_map(|p| &p.accounts).filter(|a| !a.ok).count();
    // The same tiles as the Overview: a figure, what is behind it, and a small picture.
    let (drawn, more) = tile_marks(w.providers.len());
    let marks = div().size_full().flex().items_end().justify_end().gap(px(theme::SPACE_6)).children(w.providers.iter().take(drawn).map(|p| {
        let out = p.accounts.iter().any(|a| !a.ok);
        div()
            .size(px(26.))
            .flex()
            .items_center()
            .justify_center()
            .rounded(px(theme::RADIUS_6))
            .bg(if out { theme::alpha(theme::attention(), 0.12) } else { theme::fill_control() })
            .child(agent_icon(&p.name, RunKind::Run, theme::ICON_SM, if out { theme::attention() } else { theme::text() }))
    }))
    .when(more > 0, |d| d.child(more_mark(more)));
    // One thin column per account: how much of its tightest limit is used, filling upward with use.
    let quota = w.quota();
    let all: Vec<&Account> = w.providers.iter().flat_map(|p| &p.accounts).collect();
    let (shown, rest) = tile_columns(&all);
    let columns = div().size_full().flex().items_end().justify_end().gap(px(theme::SPACE_4)).children(shown.into_iter().map(|i| all[i]).map(|a| {
            let Some(used) = a.tightest().and_then(|l| l.used) else {
                return div().w(px(7.)).h_full().rounded(px(theme::RADIUS_2)).bg(if a.ok {
                    theme::white(0.08) // wash: the empty track of an account's limit column
                } else {
                    theme::alpha(theme::attention(), 0.35)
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
                .rounded(px(theme::RADIUS_2))
                .bg(theme::white(0.08)) // wash: the empty track of an account's limit column
                .overflow_hidden()
                .child(div().w_full().h(gpui::relative((used / 100.0).clamp(0., 1.))).bg(color.opacity(0.85))) // opacity: a chart fill
    }))
    .when(rest > 0, |d| {
        d.child(num(format!("+{rest}")).flex_none().type_xs().line_height(px(theme::LINE_MARK)).text_color(theme::muted())) // tighter: the "+N" sits at the foot of the limit columns, as tight as its text
    });
    let estimate = w.total_estimate.as_deref().map(|e| fmt_money(e).trim_end_matches("/30d").to_string());
    let summary = div()
        .flex()
        .flex_none()
        .gap(px(theme::SPACE_16))
        .child(stat_tile(
            Glyph::Accounts,
            "Accounts",
            accounts.to_string(),
            match need_login {
                0 => String::new(),
                1 => "1 needs a sign-in".into(),
                n => format!("{n} need a sign-in"),
            },
            marks,
        ))
        .child(stat_tile(
            Glyph::Usage,
            "Usage",
            quota.average_used().map(|u| format!("{u:.0}% used")).unwrap_or_else(|| "—".into()),
            if quota.unknown > 0 { format!("{} with known limits", quota.known) } else { String::new() },
            columns,
        ))
        .child(stat_tile(
            Glyph::Value,
            "30-day value at API prices",
            estimate.unwrap_or_else(|| "—".into()),
            covered_why(&all, &w.estimate_why),
            div(),
        ));

    // Every agent coop runs has a section, signed in or not, so signing in to one more is one
    // press. A provider coop names that is not one of these follows them.
    let known = ["claude", "codex", "antigravity", "grok"];
    let of = |agent: &str| w.providers.iter()
        .find(|p| p.name.eq_ignore_ascii_case(agent) || p.name.eq_ignore_ascii_case(&crate::setup::agent_name(agent)));
    let others = w.providers.iter().filter(|p| !known.iter().any(|k| of(k).is_some_and(|known| known.name == p.name)));
    let listed: Vec<(String, String, Option<&Provider>)> = known
        .iter()
        .map(|agent| (agent.to_string(), crate::setup::agent_name(agent), of(agent)))
        .chain(others.map(|p| (p.name.to_lowercase(), p.name.clone(), Some(p))))
        .collect();
    let content = f32::from(window.viewport_size().width) - RAIL - 56.;
    let columns = (((content + 16.) / (340. + 16.)) as usize).clamp(1, 3);
    let sections = listed.into_iter().enumerate().map(|(ix, (agent, name, p))| {
        // A server's account is listed under the servers, by the server's name.
        let own: Vec<Account> = p.map(|p| p.accounts.iter().filter(|a| a.server.is_none()).cloned().collect()).unwrap_or_default();
        let accounts: &[Account] = &own;
        let lit = if accounts.is_empty() { theme::muted() } else { theme::text() };
        let head = div()
            .h(px(30.))
            .flex()
            .items_center()
            .gap(px(theme::SPACE_12))
            .child(
                div()
                    .size(px(28.))
                    .flex_none()
                    .flex()
                    .items_center()
                    .justify_center()
                    .rounded(px(theme::RADIUS_6))
                    .bg(theme::fill_control())
                    .child(agent_icon(&name, RunKind::Run, theme::ICON_MD, lit)),
            )
            .child(div().type_lg().font_weight(FontWeight::SEMIBOLD).text_color(lit).child(name.clone()))
            .when_some(p.and_then(|p| p.subtotal.clone()), |d, s| {
                d.child(num(fmt_money(&s).trim_end_matches("/30d").to_string()).type_base().text_color(theme::muted()))
            })
            .when(accounts.is_empty() && w.usage_loaded, |d| d.child(div().type_base().text_color(theme::muted())
                .child("Not signed in")))
            .child(div().flex_1());
        let head = if !w.usage_loaded {
            head
        } else if accounts.is_empty() {
            let agent = agent.clone();
            head.child(
                button(("sign-in", ix), "Sign in", false)
                    .tipped(format!("Runs  coop login {agent}  in a tab below."))
                    .on_click(cx.listener(move |this, _, _, cx| this.sign_in(&agent, cx))),
            )
        } else {
            let agent = agent.clone();
            head.child(
                button(("add-account", ix), "Add an account", false)
                    .tipped(format!("Signs in to another {name} account, under a name you give it."))
                    .on_click(cx.listener(move |this, _, _, cx| this.open_login(LoginKind::Agent(agent.clone()), None, cx))),
            )
        };
        div().flex().flex_col().gap(px(theme::SPACE_12)).child(head).when(!accounts.is_empty(), |d| {
            d.children(accounts.chunks(columns).enumerate().map(|(row, cards)| {
                let plan_row = cards.iter().any(|a| !a.plan.is_empty());
                div()
                    .flex()
                    .items_stretch()
                    .gap(px(theme::SPACE_16))
                    .children(cards.iter().enumerate().map(|(i, a)| account(&name, a, row * columns + i, plan_row, None, cx)))
                    .children((cards.len()..columns).map(|_| div().flex_1()))
            }))
        })
    });

    div()
        .id("accounts")
        .flex_1()
        .min_h_0()
        .overflow_y_scroll()
        .px(px(theme::SPACE_28))
        .pb(px(theme::SPACE_28))
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_24))
        .child(summary)
        .children(sections)
        .child(servers(shell, w, columns, cx))
        .children(super::overview::notes(w, cx))
        .scrolled(&shell.scroll("accounts"))
}

/// The other inference servers: OpenRouter, or any server that speaks the OpenAI API.
fn servers(shell: &Shell, w: &World, columns: usize, cx: &mut Context<Shell>) -> Div {
    // The signed-in servers, each a card under its own name.
    let held: Vec<(String, &Account)> =
        w.providers.iter().flat_map(|p| p.accounts.iter().filter(|a| a.server.is_some()).map(move |a| (p.name.clone(), a))).collect();
    // Each server is a provider of its own: a group under its name, like an agent's.
    let mut names: Vec<String> = Vec::new();
    for (_, a) in &held {
        let name = a.server.clone().unwrap_or_default();
        if !names.contains(&name) {
            names.push(name);
        }
    }
    let mut groups: Vec<Div> = Vec::new();
    for (g, name) in names.iter().enumerate() {
        let own: Vec<&(String, &Account)> = held.iter().filter(|(_, a)| a.server.as_deref() == Some(name.as_str())).collect();
        let count = shell.models.values().flat_map(|l| l.servers.iter()).find(|s| &s.name == name).map(|s| s.models.len());
        let title = if name == "openrouter" { "OpenRouter".to_string() } else { name.clone() };
        let head = div()
            .h(px(30.))
            .flex()
            .items_center()
            .gap(px(theme::SPACE_12))
            .child(
                div()
                    .size(px(28.))
                    .flex_none()
                    .flex()
                    .items_center()
                    .justify_center()
                    .rounded(px(theme::RADIUS_6))
                    .bg(theme::fill_control())
                    .child(icon(Glyph::Network, theme::ICON_MD, theme::text())),
            )
            .child(div().type_lg().font_weight(FontWeight::SEMIBOLD).text_color(theme::text()).child(title));
        let rows = own.chunks(columns).enumerate().map(|(row, cards)| {
            div()
                .flex()
                .items_stretch()
                .gap(px(theme::SPACE_16))
                .children(cards.iter().enumerate().map(|(i, (provider, a))| account(&format!("server-{g}-{provider}"), a, row * columns + i, false, count, cx)))
                .children((cards.len()..columns).map(|_| div().flex_1()))
        });
        groups.push(div().flex().flex_col().gap(px(theme::SPACE_12)).child(head).children(rows));
    }
    let head = div()
        .h(px(30.))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_12))
        .child(
            div()
                .size(px(28.))
                .flex_none()
                .flex()
                .items_center()
                .justify_center()
                .rounded(px(theme::RADIUS_6))
                .bg(theme::fill_control())
                .child(icon(Glyph::Network, theme::ICON_MD, theme::muted())),
        )
        .child(div().type_lg().font_weight(FontWeight::SEMIBOLD).text_color(theme::muted()).child("Other servers"))
        .child(div().flex_1())
        .child(
            button("server-openrouter", "Add OpenRouter", false)
                .tipped("Runs any OpenRouter model with your own key")
                .on_click(cx.listener(|this, _, _, cx| {
                    let more = this.live.world.lock().is_ok_and(|w| w.providers.iter().flat_map(|p| &p.accounts).any(|a| a.server.as_deref() == Some("openrouter")));
                    this.open_login(LoginKind::OpenRouter, (!more).then_some(""), cx)
                })),
        )
        .child(
            button("server-other", "Add a server", false)
                .tipped("Runs Codex on any server that speaks the OpenAI API, such as one on this Mac")
                .on_click(cx.listener(|this, _, _, cx| this.open_login(LoginKind::Server, None, cx))),
        );
    div().flex().flex_col().gap(px(theme::SPACE_24)).children(groups).child(div().flex().flex_col().gap(px(theme::SPACE_12)).child(head))
}

/// What a page shows in place of accounts when there are none: a way to sign in to each agent.
pub fn sign_in_offer(cx: &mut Context<Shell>) -> Div {
    let buttons = ["claude", "codex", "antigravity", "grok"].into_iter().enumerate().map(|(i, agent)| {
        ButtonSize::REGULAR
            .icon(agent_icon(agent, RunKind::Run, theme::ICON_SM, theme::text()))
            .button(("sign-in", i), crate::setup::agent_name(agent), false)
            .on_click(cx.listener(move |this, _, _, cx| this.sign_in(agent, cx)))
    });
    empty_state(Glyph::SignIn, "No account is signed in", "Agents run on a subscription you already have. co:op keeps the sign-in on this Mac.")
        .child(div().mt(px(theme::SPACE_12)).flex().flex_wrap().justify_center().gap(px(theme::SPACE_8)).children(buttons))
}

impl Shell {
    /// Opens the sign-in form beside the Accounts page. `name` is the account when it is
    /// known already: "" for a server's first one.
    pub fn open_login(&mut self, kind: LoginKind, name: Option<&str>, cx: &mut Context<Self>) {
        self.clear_network_panel();
        if self.page != Page::Accounts {
            self.go(Page::Accounts, cx);
        }
        let named = name.is_some();
        let name = name.unwrap_or_default();
        self.account_name.update(cx, |i, cx| i.set_text(name, cx));
        self.server_name.update(cx, |i, cx| i.set_text("", cx));
        self.server_url.update(cx, |i, cx| i.set_text("", cx));
        let key = cx.focus_handle();
        let first = match kind {
            LoginKind::Agent(_) => self.account_name.read(cx).focus_handle(cx),
            LoginKind::OpenRouter if named => key.clone(),
            LoginKind::OpenRouter => self.account_name.read(cx).focus_handle(cx),
            LoginKind::Server => self.server_name.read(cx).focus_handle(cx),
        };
        self.login_opened += 1;
        self.login = Some(LoginForm { kind, named, key: SecretValue::default(), focus: key, first: Some(first), busy: false, error: None, opened: self.login_opened });
        cx.notify();
    }

    pub fn close_login(&mut self, cx: &mut Context<Self>) {
        self.login = None;
        cx.notify();
    }

    /// Signs in with what the form holds. An agent signs in through the browser, in a tab of the
    /// console; a server only needs its key, which goes to coop on standard input.
    pub fn save_login(&mut self, cx: &mut Context<Self>) {
        let why = {
            let w = self.live.world.lock().unwrap_or_else(|e| e.into_inner());
            login_wait(self, &w, cx)
        };
        if why.is_some() {
            return;
        }
        let Some(form) = self.login.as_mut().filter(|f| !f.busy) else { return };
        let account = self.account_name.read(cx).text().trim().to_string();
        let (name, label, url) = match &form.kind {
            LoginKind::Agent(agent) => {
                let target = format!("{agent}@{account}");
                self.login = None;
                return self.sign_in(&target, cx);
            }
            LoginKind::OpenRouter => ("openrouter".to_string(), account, String::new()),
            LoginKind::Server => (self.server_name.read(cx).text().trim().to_string(), String::new(), self.server_url.read(cx).text().trim().to_string()),
        };
        if self.mode == Mode::Demo {
            self.login = None;
            return self.say("The demo changes nothing", cx);
        }
        let shown = if form.kind == LoginKind::OpenRouter { "OpenRouter".to_string() } else { name.clone() };
        let body = Body::with_token(&serde_json::json!({"name": name, "label": label, "url": url}), form.key.text());
        let opened = form.opened;
        (form.busy, form.error) = (true, None);
        cx.spawn(async move |this, cx| {
            let saved = cx.background_executor().spawn(async move { loadout::saved(loadout::ask("__desktop-login", "server", None, Some(body))) }).await;
            let _ = this.update(cx, |this, cx| {
                let form = this.login.as_mut().filter(|f| f.opened == opened);
                match (saved, form) {
                    (Saved::Done, form) => {
                        if form.is_some() {
                            this.login = None;
                        }
                        this.live.poke.store(true, std::sync::atomic::Ordering::Relaxed);
                        this.say(format!("Signed in to {shown}"), cx);
                    }
                    (Saved::Refused(why), Some(form)) => (form.busy, form.error) = (false, Some(why)),
                    (Saved::Refused(why), None) => this.warn(why, cx),
                    (Saved::Changed, Some(form)) => form.busy = false,
                    (Saved::Changed, None) => {}
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }
}

/// What the sign-in form is for.
#[derive(Clone, PartialEq, Debug)]
pub enum LoginKind {
    /// One more account of this agent.
    Agent(String),
    OpenRouter,
    /// A server that speaks the OpenAI API.
    Server,
}

pub struct LoginForm {
    kind: LoginKind,
    /// The account's name is known already, or it is the first one and needs none.
    named: bool,
    pub key: SecretValue,
    focus: gpui::FocusHandle,
    /// The field the keyboard goes to once the form is drawn.
    pub first: Option<gpui::FocusHandle>,
    pub busy: bool,
    pub error: Option<String>,
    opened: u64,
}

/// What is wrong with a name as typed, or None. An empty one is no fault yet.
fn name_fault(name: &str, taken: bool) -> Option<&'static str> {
    match name {
        "" => None,
        _ if !account_name_ok(name) => Some("Use letters, digits, - and _"),
        _ if taken => Some("This name is taken"),
        _ => None,
    }
}

fn address_fault(url: &str) -> Option<&'static str> {
    let starts = ["https://", "http://"].iter().any(|s| url.starts_with(s) || s.starts_with(url));
    (!url.is_empty() && (!starts || url.chars().any(|c| c.is_whitespace() || c.is_control()))).then_some("Use a full address, such as https://llm.example.com/v1")
}

/// Whether another account holds the name in the form.
fn login_taken(form: &LoginForm, w: &World, name: &str) -> bool {
    let mut held = w.providers.iter().flat_map(|p| p.accounts.iter().map(move |a| (p, a)));
    match &form.kind {
        LoginKind::Agent(agent) => held.any(|(p, a)| a.server.is_none() && a.name == name && (p.name.eq_ignore_ascii_case(agent) || p.name.eq_ignore_ascii_case(&crate::setup::agent_name(agent)))),
        // A known account that signs in again keeps its name.
        LoginKind::OpenRouter => !form.named && held.any(|(_, a)| a.server.as_deref() == Some("openrouter") && a.name.rsplit('@').next() == Some(name)),
        LoginKind::Server => held.any(|(_, a)| a.server.as_deref() == Some(name)),
    }
}

/// Why the form cannot be sent yet, or None.
fn login_wait(shell: &Shell, w: &World, cx: &gpui::App) -> Option<&'static str> {
    let form = shell.login.as_ref()?;
    let (account, server) = (shell.account_name.read(cx).text(), shell.server_name.read(cx).text());
    let url = shell.server_url.read(cx).text();
    let (account, server, url) = (account.trim(), server.trim(), url.trim());
    match form.kind {
        LoginKind::Agent(_) if account.is_empty() => Some("Give the account a name"),
        LoginKind::Agent(_) => name_fault(account, login_taken(form, w, account)),
        LoginKind::OpenRouter if !form.named && account.is_empty() => Some("Give the account a name"),
        LoginKind::OpenRouter if !form.named && name_fault(account, login_taken(form, w, account)).is_some() => name_fault(account, login_taken(form, w, account)),
        LoginKind::OpenRouter => form.key.is_empty().then_some("Paste the key"),
        LoginKind::Server if server.is_empty() => Some("Give the server a name"),
        LoginKind::Server if name_fault(server, login_taken(form, w, server)).is_some() => name_fault(server, login_taken(form, w, server)),
        LoginKind::Server if !["https://", "http://"].iter().any(|s| url.strip_prefix(s).is_some_and(|rest| !rest.is_empty())) => Some("Give the server’s address"),
        LoginKind::Server => address_fault(url),
    }
}

/// The sign-in form, beside the Accounts page.
pub fn login_panel(shell: &Shell, w: &World, cx: &mut Context<Shell>) -> Option<Div> {
    let form = shell.login.as_ref()?;
    let close = crate::controls::icon_button("close-login", Glyph::Close, "Closes the form. Nothing is saved.").on_click(cx.listener(|this, _, _, cx| this.close_login(cx)));
    let text = |input: &gpui::Entity<crate::input::TextInput>| input.read(cx).text().trim().to_string();
    let (account, server, url) = (text(&shell.account_name), text(&shell.server_name), text(&shell.server_url));
    let named = |title: &'static str, input: &gpui::Entity<crate::input::TextInput>, fault: Option<&'static str>| part(title, field(input, fault.is_some())).children(fault.map(fault_line));
    let key = |empty: &'static str, cx: &mut Context<Shell>| {
        part("API key", value_field(ValueOf { of: ValueIn::Login, value: &form.key, sent: 0, focus: &form.focus, empty, bad: false }, cx)).child(hint("Kept on this Mac. No sandbox gets it."))
    };
    let body = super::loadout::body_frame(shell, "login-body");
    let (kind, title, body) = match &form.kind {
        LoginKind::Agent(agent) => {
            let name = crate::setup::agent_name(agent);
            let body = body.child(named("Account name", &shell.account_name, name_fault(&account, login_taken(form, w, &account)))).child(hint(format!("{name} opens your browser to sign in.")));
            ("Account".to_string(), format!("Add a {name} account"), body)
        }
        LoginKind::OpenRouter => {
            let fault = name_fault(&account, login_taken(form, w, &account));
            let body = body.when(!form.named, |d| d.child(named("Account name", &shell.account_name, fault))).child(key("Paste it from openrouter.ai/keys", cx));
            ("Account".to_string(), "Sign in to OpenRouter".to_string(), body)
        }
        LoginKind::Server => {
            let body = body
                .child(named("Name", &shell.server_name, name_fault(&server, login_taken(form, w, &server))))
                .child(named("Address", &shell.server_url, address_fault(&url)))
                .child(key("Leave empty if it needs none", cx));
            ("Server".to_string(), "Add a server".to_string(), body)
        }
    };
    let body = body.when_some(form.error.clone(), |d, error| d.child(crate::pieces::notice(Tone::Warn, "Not signed in", error)));
    let save = match (form.busy, login_wait(shell, w, cx)) {
        (true, _) => ButtonSize::LARGE.busy("login-go", "Signing in…"),
        (_, Some(why)) => ButtonSize::LARGE.idle("login-go", "Sign in", why),
        _ => ButtonSize::LARGE.button("login-go", "Sign in", true).on_click(cx.listener(|this, _, _, cx| this.save_login(cx))),
    };
    let foot = div()
        .flex_none()
        .px(px(theme::SPACE_20))
        .py(px(theme::SPACE_16))
        .flex()
        .items_center()
        .justify_end()
        .gap(px(theme::SPACE_8))
        .border_t_1()
        .border_color(theme::rule())
        .child(ButtonSize::LARGE.button("login-cancel", "Cancel", false).on_click(cx.listener(|this, _, _, cx| this.close_login(cx))))
        .child(save);
    Some(super::network::review_frame(("New", theme::muted()), kind, None, close, title, body, Some(foot)))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn account(ok: bool, used: f32) -> Account {
        Account { ok, limits: vec![Limit { used: Some(used), ..Default::default() }], ..Default::default() }
    }

    /// Eleven accounts get a column each; twenty get nine, signed out and fullest first, kept in
    /// their order, and a count of the eleven others.
    #[test]
    fn many_accounts_draw_the_fullest_and_count_the_rest() {
        let few: Vec<Account> = (0..11).map(|n| account(true, n as f32)).collect();
        assert_eq!(tile_columns(&few.iter().collect::<Vec<_>>()), ((0..11).collect(), 0));
        let mut many: Vec<Account> = (0..20).map(|n| account(true, n as f32)).collect();
        many[3] = account(false, 0.);
        assert_eq!(tile_columns(&many.iter().collect::<Vec<_>>()), (vec![3, 12, 13, 14, 15, 16, 17, 18, 19], 11));
    }

    /// The estimate says a subscription covers it only when every signed-in account has a plan.
    #[test]
    fn estimate_is_covered_only_when_every_signed_in_account_has_a_plan() {
        let plan = |ok: bool, plan: &str| Account { ok, plan: plan.into(), ..Default::default() };
        let (max, key, out) = (plan(true, "max"), plan(true, ""), plan(false, ""));
        assert_eq!(covered_why(&[&max, &out], ""), "Your subscription covers it");
        assert_eq!(covered_why(&[&max], "2 requests have no known price"), "Your subscription covers it · 2 requests have no known price");
        assert_eq!(covered_why(&[&max, &key], "why"), "why");
        assert_eq!(covered_why(&[&out], ""), "");
        assert!(estimate_tip("max").ends_with("Its subscription covers it."));
        assert!(!estimate_tip("").contains("subscription"));
    }
}
